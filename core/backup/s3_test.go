package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5 by definition
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	fakeAK     = "AKIDTEST"
	fakeSecret = "secret/key+test"
	fakeBucket = "bkt"
)

// fakeS3 is an in-memory, path-style S3 that verifies SigV4 on every request.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	uploads map[string]map[int][]byte
	aborted []string
	nextID  int
	maxKeys int
	noToken bool // says there is more, and not how to go on
	// inject, when set, may answer a request with an error instead.
	inject func(r *http.Request) (status int, code, extra string, ok bool)
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: map[string][]byte{}, uploads: map[string]map[int][]byte{}, maxKeys: 1000}
}

func s3ErrXML(w http.ResponseWriter, status int, code, extra string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>injected %s</Message>%s<RequestId>req-1</RequestId></Error>`, code, code, extra)
}

func (f *fakeS3) verify(r *http.Request, body []byte) string {
	rest, ok := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
	if !ok {
		return "MissingSecurityHeader"
	}
	fields := map[string]string{}
	for _, kv := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		fields[k] = v
	}
	cred := strings.Split(fields["Credential"], "/")
	if len(cred) != 5 || cred[0] != fakeAK {
		return "InvalidAccessKeyId"
	}
	ph := r.Header.Get("X-Amz-Content-Sha256")
	sum := sha256.Sum256(body)
	if ph != hex.EncodeToString(sum[:]) {
		return "XAmzContentSHA256Mismatch"
	}
	signed := strings.Split(fields["SignedHeaders"], ";")
	canon := canonicalRequest(r.Method, r.URL.EscapedPath(), r.URL.Query(), r.Header, r.Host, signed, ph)
	want := sigV4(fakeSecret, cred[2], r.Header.Get("X-Amz-Date"), canon)
	if !hmac.Equal([]byte(want), []byte(fields["Signature"])) {
		return "SignatureDoesNotMatch"
	}
	return ""
}

func etagOf(b []byte) string {
	s := md5.Sum(b) //nolint:gosec // S3 ETag
	return `"` + hex.EncodeToString(s[:]) + `"`
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if code := f.verify(r, body); code != "" {
		s3ErrXML(w, http.StatusForbidden, code, "")
		return
	}
	if f.inject != nil {
		if status, code, extra, ok := f.inject(r); ok {
			if r.Method == http.MethodHead {
				w.WriteHeader(status)
				return
			}
			s3ErrXML(w, status, code, extra)
			return
		}
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/"+fakeBucket)
	if !ok {
		s3ErrXML(w, http.StatusNotFound, "NoSuchBucket", "")
		return
	}
	key := strings.TrimPrefix(rest, "/")
	q := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case key == "" && r.Method == http.MethodGet && q.Get("list-type") == "2":
		f.list(w, q)
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.nextID++
		id := "up-" + strconv.Itoa(f.nextID)
		f.uploads[id] = map[int][]byte{}
		_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, fakeBucket, key, id)
	case r.Method == http.MethodPut && q.Has("uploadId"):
		parts := f.uploads[q.Get("uploadId")]
		if parts == nil {
			s3ErrXML(w, http.StatusNotFound, "NoSuchUpload", "")
			return
		}
		n, _ := strconv.Atoi(q.Get("partNumber"))
		parts[n] = body
		w.Header().Set("ETag", etagOf(body))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		id := q.Get("uploadId")
		parts := f.uploads[id]
		var req struct {
			Parts []struct {
				PartNumber int
				ETag       string
			} `xml:"Part"`
		}
		if parts == nil || xml.Unmarshal(body, &req) != nil {
			s3ErrXML(w, http.StatusNotFound, "NoSuchUpload", "")
			return
		}
		var all []byte
		for i, p := range req.Parts {
			data := parts[p.PartNumber]
			if p.PartNumber != i+1 || etagOf(data) != p.ETag {
				s3ErrXML(w, http.StatusBadRequest, "InvalidPart", "")
				return
			}
			if i < len(req.Parts)-1 && len(data) < s3MinPartSize {
				s3ErrXML(w, http.StatusBadRequest, "EntityTooSmall", "")
				return
			}
			all = append(all, data...)
		}
		delete(f.uploads, id)
		f.objects[key] = all
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"x-1"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodPut:
		f.objects[key] = body
		w.Header().Set("ETag", etagOf(body))
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(f.uploads, q.Get("uploadId"))
		f.aborted = append(f.aborted, q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		data, ok := f.objects[key]
		if !ok {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			s3ErrXML(w, http.StatusNotFound, "NoSuchKey", "")
			return
		}
		http.ServeContent(w, r, "", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), bytes.NewReader(data))
	default:
		s3ErrXML(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "")
	}
}

func (f *fakeS3) list(w http.ResponseWriter, q map[string][]string) {
	prefix, after := "", ""
	if v := q["prefix"]; len(v) > 0 {
		prefix = v[0]
	}
	if v := q["continuation-token"]; len(v) > 0 {
		after = strings.TrimPrefix(v[0], "tok:")
	}
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	truncated := len(keys) > f.maxKeys
	if truncated {
		keys = keys[:f.maxKeys]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<ListBucketResult><IsTruncated>%t</IsTruncated>", truncated)
	if truncated && !f.noToken {
		fmt.Fprintf(&b, "<NextContinuationToken>tok:%s</NextContinuationToken>", keys[len(keys)-1])
	}
	for _, k := range keys {
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-01-02T03:04:05.000Z</LastModified></Contents>", k, len(f.objects[k]))
	}
	b.WriteString("</ListBucketResult>")
	_, _ = io.WriteString(w, b.String())
}

func openFake(t *testing.T, endpoint string, extra map[string]any) *s3Dest {
	t.Helper()
	old := DefaultS3RetryBase
	DefaultS3RetryBase = time.Millisecond
	t.Cleanup(func() { DefaultS3RetryBase = old })
	cfg := map[string]any{"endpoint": endpoint, "region": "us-east-1", "bucket": fakeBucket, "prefix": "kild/",
		"accessKeyId": fakeAK, "secretAccessKey": fakeSecret, "partSizeBytes": s3MinPartSize, "maxParallel": 3}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	d, err := Open(context.Background(), KindS3, OpenEnv{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return d.(*s3Dest)
}

func startFake(t *testing.T) (*fakeS3, *s3Dest) {
	t.Helper()
	f := newFakeS3()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, openFake(t, srv.URL, nil)
}

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// readAll(t)(d.Get(…)) reads a whole Get result or fails the test.
func readAll(t *testing.T) func(io.ReadCloser, error) []byte {
	return func(rc io.ReadCloser, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
}

func wantProblem(t *testing.T, err error, code string, contains ...string) {
	t.Helper()
	var p *Problem
	if !errors.As(err, &p) {
		t.Fatalf("want Problem %s, got %v", code, err)
	}
	if p.Code != code {
		t.Fatalf("want Problem %s, got %s: %v", code, p.Code, p)
	}
	for _, c := range contains {
		if !strings.Contains(p.Error(), c) {
			t.Fatalf("Problem %s does not mention %q: %v", code, c, p)
		}
	}
}

// AWS's documented example: GET /test.txt, Range bytes=0-9, 20130524.
func TestS3SigV4Vector(t *testing.T) {
	d := &s3Dest{accessKey: "AKIAIOSFODNN7EXAMPLE", secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", region: "us-east-1"}
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	d.sign(req, s3EmptySHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestS3MultipartRoundTripAndRanges(t *testing.T) {
	f, d := startFake(t)
	var inflight, peak atomic.Int32
	f.inject = func(r *http.Request) (int, string, string, bool) {
		if r.URL.Query().Has("partNumber") {
			n := inflight.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			// Hold each part until a second one is in flight (once), so the overlap
			// never depends on how fast the client reads and hashes the next part.
			for end := time.Now().Add(5 * time.Second); peak.Load() < 2 && time.Now().Before(end); {
				time.Sleep(5 * time.Millisecond)
			}
			inflight.Add(-1)
		}
		return 0, "", "", false
	}
	ctx := context.Background()
	data := randBytes(t, 2*s3MinPartSize+s3MinPartSize/2+123) // 3 parts
	if err := d.Put(ctx, "env/db/1.kbk", bytes.NewReader(data), -1); err != nil {
		t.Fatal(err)
	}
	if got := f.objects["kild/env/db/1.kbk"]; !bytes.Equal(got, data) {
		t.Fatalf("stored %d bytes, want %d", len(got), len(data))
	}
	if peak.Load() < 2 || peak.Load() > 3 {
		t.Fatalf("parallel parts peak %d, want 2..3", peak.Load())
	}
	f.inject = nil
	// Known size, multipart too.
	if err := d.Put(ctx, "env/db/2.kbk", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	// Known size, too short a stream: refused, upload aborted.
	if err := d.Put(ctx, "env/db/3.kbk", bytes.NewReader(data[:s3MinPartSize+1]), int64(len(data))); err == nil || !errors.Is(err, errSource) {
		t.Fatalf("short stream: %v", err)
	}
	if len(f.aborted) != 1 || f.objects["kild/env/db/3.kbk"] != nil {
		t.Fatalf("short stream left aborted=%v", f.aborted)
	}
	// Small unknown-size and known-size bodies: single PUT.
	if err := d.Put(ctx, "small", strings.NewReader("hello"), -1); err != nil || string(f.objects["kild/small"]) != "hello" {
		t.Fatalf("small put: %v", err)
	}
	if err := d.Put(ctx, "empty", strings.NewReader(""), 0); err != nil {
		t.Fatal(err)
	}
	if len(f.uploads) != 0 {
		t.Fatalf("leftover uploads %v", f.uploads)
	}

	if got := readAll(t)(d.Get(ctx, "env/db/1.kbk", 0, -1)); !bytes.Equal(got, data) {
		t.Fatal("full get differs")
	}
	off := int64(s3MinPartSize - 10)
	if got := readAll(t)(d.Get(ctx, "env/db/1.kbk", off, 100)); !bytes.Equal(got, data[off:off+100]) {
		t.Fatal("ranged get differs")
	}
	if got := readAll(t)(d.Get(ctx, "env/db/1.kbk", int64(len(data))-7, -1)); !bytes.Equal(got, data[len(data)-7:]) {
		t.Fatal("tail get differs")
	}
	if got := readAll(t)(d.Get(ctx, "env/db/1.kbk", int64(len(data)), -1)); len(got) != 0 {
		t.Fatal("get at end not empty")
	}
	st, err := d.Stat(ctx, "env/db/1.kbk")
	if err != nil || st.Size != int64(len(data)) || st.Key != "env/db/1.kbk" || st.ModTime.IsZero() {
		t.Fatalf("stat %+v %v", st, err)
	}
	if _, err := d.Stat(ctx, "nope"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("stat missing: %v", err)
	}
	if _, err := d.Get(ctx, "nope", 0, -1); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	if _, err := d.Get(ctx, "../x", 0, -1); !errors.Is(err, errBadKey) {
		t.Fatalf("bad key: %v", err)
	}
	if free, _ := d.Free(ctx); free != -1 {
		t.Fatal("free")
	}
}

func TestS3ListPaginationAndDelete(t *testing.T) {
	f, d := startFake(t)
	f.maxKeys = 2
	ctx := context.Background()
	for _, k := range []string{"env/e", "env/a", "env/c", "env/b", "env/d", "other/x"} {
		if err := d.Put(ctx, k, strings.NewReader(k), int64(len(k))); err != nil {
			t.Fatal(err)
		}
	}
	f.objects["outside"] = []byte("not under the prefix")
	got, err := d.List(ctx, "env/")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range got {
		keys = append(keys, o.Key)
	}
	if strings.Join(keys, ",") != "env/a,env/b,env/c,env/d,env/e" || got[0].Size != 5 || got[0].ModTime.IsZero() {
		t.Fatalf("list env/: %v", got)
	}
	if all, err := d.List(ctx, ""); err != nil || len(all) != 6 {
		t.Fatalf("list all: %v %v", all, err)
	}
	if _, err := d.List(ctx, "../"); !errors.Is(err, errBadKey) {
		t.Fatalf("bad prefix: %v", err)
	}
	for range 2 {
		if err := d.Delete(ctx, "env/a"); err != nil {
			t.Fatal(err)
		}
	}
	f.inject = func(*http.Request) (int, string, string, bool) { return 404, "NoSuchKey", "", true }
	if err := d.Delete(ctx, "env/b"); err != nil {
		t.Fatalf("delete 404: %v", err)
	}
	f.inject = nil
	if _, ok := f.objects["kild/env/a"]; ok {
		t.Fatal("not deleted")
	}
}

func TestS3ErrorMapping(t *testing.T) {
	f, d := startFake(t)
	ctx := context.Background()
	f.objects["kild/k"] = []byte("v")
	inject := func(status int, code, extra string) {
		f.inject = func(*http.Request) (int, string, string, bool) { return status, code, extra, true }
	}
	inject(403, "AccessDenied", "")
	wantProblem(t, d.Put(ctx, "k", strings.NewReader("v"), 1), "s3_access_denied", "s3:PutObject", fakeAK)
	_, err := d.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_access_denied", "s3:GetObject")
	_, err = d.List(ctx, "")
	wantProblem(t, err, "s3_access_denied", "s3:ListBucket")
	wantProblem(t, d.Delete(ctx, "k"), "s3_access_denied", "s3:DeleteObject")
	_, err = d.Stat(ctx, "k") // HEAD: no body, bare 403
	wantProblem(t, err, "s3_access_denied", "s3:GetObject")

	inject(404, "NoSuchBucket", "")
	_, err = d.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_no_bucket", "aws s3 mb s3://bkt", "--endpoint-url", "mc mb")

	inject(403, "RequestTimeTooSkewed", "<ServerTime>2026-12-13T10:00:00Z</ServerTime>")
	_, err = d.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_clock_skew", "2026-12-13T10:00:00Z", "sudo timedatectl set-ntp true")

	inject(400, "AuthorizationHeaderMalformed", "<Region>eu-west-1</Region>")
	_, err = d.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_region", `"eu-west-1"`)

	inject(301, "PermanentRedirect", "<Endpoint>bkt.s3.eu-central-1.amazonaws.com</Endpoint>")
	_, err = d.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_region", "eu-central-1")

	inject(400, "EntityTooLarge", "")
	wantProblem(t, d.Put(ctx, "k", strings.NewReader("v"), 1), "s3_too_large", "partSizeBytes")

	inject(503, "SlowDown", "")
	_, err = d.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_slow_down", "maxParallel")

	// One SlowDown, then success: retried transparently.
	var calls atomic.Int32
	f.inject = func(*http.Request) (int, string, string, bool) {
		if calls.Add(1) == 1 {
			return 503, "SlowDown", "", true
		}
		return 0, "", "", false
	}
	if got := readAll(t)(d.Get(ctx, "k", 0, -1)); string(got) != "v" || calls.Load() != 2 {
		t.Fatalf("slowdown retry: %q after %d calls", got, calls.Load())
	}
	f.inject = nil

	// A real signature mismatch, detected by the fake's verifier.
	bad := *d
	bad.secret = "wrong"
	_, err = bad.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_bad_credentials", "SignatureDoesNotMatch", "secretAccessKey")
	bad = *d
	bad.accessKey = "AKIDOTHER"
	_, err = bad.Get(ctx, "k", 0, -1)
	wantProblem(t, err, "s3_bad_credentials", "InvalidAccessKeyId")
}

func TestS3AbortOnFailedPart(t *testing.T) {
	f, d := startFake(t)
	f.inject = func(r *http.Request) (int, string, string, bool) {
		return 403, "AccessDenied", "", r.URL.Query().Get("partNumber") == "2"
	}
	data := randBytes(t, 3*s3MinPartSize)
	err := d.Put(context.Background(), "big", bytes.NewReader(data), -1)
	wantProblem(t, err, "s3_access_denied", "s3:PutObject")
	if len(f.aborted) != 1 || len(f.uploads) != 0 || f.objects["kild/big"] != nil {
		t.Fatalf("aborted=%v uploads=%d", f.aborted, len(f.uploads))
	}
}

func TestS3NetworkProblems(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	d := openFake(t, "http://"+addr, map[string]any{})
	d.retries = 0
	_, err = d.Stat(context.Background(), "k")
	wantProblem(t, err, "s3_connect", addr)

	tlsSrv := httptest.NewTLSServer(newFakeS3())
	defer tlsSrv.Close()
	d = openFake(t, tlsSrv.URL, nil)
	d.retries = 0
	_, err = d.Stat(context.Background(), "k")
	wantProblem(t, err, "s3_tls_unknown_ca", "tlsSkipVerify")
	d = openFake(t, tlsSrv.URL, map[string]any{"tlsSkipVerify": true})
	if _, err = d.Stat(context.Background(), "k"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("tlsSkipVerify: %v", err)
	}
}

func TestS3URLStyles(t *testing.T) {
	cases := []struct {
		endpoint, bucket, style, want string
	}{
		{"https://s3.amazonaws.com", "my-bucket", "auto", "https://my-bucket.s3.amazonaws.com/kild/a%20b/c%2B.kbk"},
		{"https://s3.eu-west-1.amazonaws.com", "my.bucket", "auto", "https://s3.eu-west-1.amazonaws.com/my.bucket/kild/a%20b/c%2B.kbk"},
		{"https://s3.amazonaws.com", "my-bucket", "on", "https://s3.amazonaws.com/my-bucket/kild/a%20b/c%2B.kbk"},
		{"http://127.0.0.1:9000", "my-bucket", "auto", "http://127.0.0.1:9000/my-bucket/kild/a%20b/c%2B.kbk"},
		{"https://minio.example.com/s3/", "my-bucket", "", "https://minio.example.com/s3/my-bucket/kild/a%20b/c%2B.kbk"},
		{"https://minio.example.com", "my-bucket", "off", "https://my-bucket.minio.example.com/kild/a%20b/c%2B.kbk"},
	}
	for _, c := range cases {
		d := openFake(t, c.endpoint, map[string]any{"bucket": c.bucket, "pathStyle": c.style})
		k, _ := d.key("a b/c+.kbk")
		if got := d.objectURL(k, nil).String(); got != c.want {
			t.Errorf("%s %s %s: got %s want %s", c.endpoint, c.bucket, c.style, got, c.want)
		}
	}
	d := openFake(t, "https://s3.amazonaws.com", map[string]any{"bucket": "my-bucket"})
	if got := d.objectURL("", map[string][]string{"prefix": {"kild/a b"}, "list-type": {"2"}}).String(); got != "https://my-bucket.s3.amazonaws.com/?list-type=2&prefix=kild%2Fa%20b" {
		t.Errorf("list url %s", got)
	}
	for _, bad := range []map[string]any{{"bucket": ""}, {"pathStyle": "maybe"}, {"partSizeBytes": 1024}, {"secretAccessKey": ""}, {"endpoint": "ftp://x"}, {"prefix": "a/../b"}} {
		cfg := map[string]any{"endpoint": "https://s3.amazonaws.com", "bucket": "b", "accessKeyId": "a", "secretAccessKey": "s"}
		for k, v := range bad {
			cfg[k] = v
		}
		raw, _ := json.Marshal(cfg)
		_, err := Open(context.Background(), KindS3, OpenEnv{}, raw)
		wantProblem(t, err, "s3_config")
	}
}
