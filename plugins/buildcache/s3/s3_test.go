package s3

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // checking the client's Content-MD5
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// Known answers: AWS's SigV4 test suite (get-vanilla) and the S3 docs'
// ListObjects example (https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html).
func TestSigV4Vectors(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://example.amazonaws.com/", nil)
	sign(req, "AKIDEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "us-east-1", "service",
		time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC), sha256Hex(nil))
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("get-vanilla:\n got %s\nwant %s", got, want)
	}

	req, _ = http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	req.Header.Set("X-Amz-Content-Sha256", sha256Hex(nil))
	sign(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", "s3",
		time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC), sha256Hex(nil))
	if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7") {
		t.Errorf("S3 list example: %s", got)
	}
	if got := uriEncode("a b/c:d~é", true); got != "a%20b/c%3Ad~%C3%A9" {
		t.Errorf("uriEncode: %s", got)
	}
}

// fakeS3 is an in-memory, path-style S3 with one bucket that checks every
// request's SigV4 signature, and pages listings small to exercise
// continuation tokens.
type fakeS3 struct {
	bucket, key, secret string
	mu                  sync.Mutex
	objs                map[string]fakeObj
	requests            int
}

type fakeObj struct {
	data []byte
	mod  time.Time
	meta http.Header // x-amz-meta-*
}

const fakePage = 3

func newFake(t *testing.T) (*fakeS3, *httptest.Server) {
	f := &fakeS3{bucket: "cache", key: "AKFAKE", secret: "fake/secret+key", objs: map[string]fakeObj{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func s3Fail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, msg)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	// Recompute the signature from what arrived.
	if r.Header.Get("X-Amz-Content-Sha256") != sha256Hex(body) {
		s3Fail(w, 400, "XAmzContentSHA256Mismatch", "payload hash")
		return
	}
	at, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		s3Fail(w, 403, "AccessDenied", "no date")
		return
	}
	check := r.Clone(context.Background())
	check.Header = r.Header.Clone()
	check.Header.Del("Authorization")
	sign(check, f.key, f.secret, "us-east-1", "s3", at, sha256Hex(body))
	got := r.Header.Get("Authorization")
	switch {
	case !strings.HasPrefix(got, "AWS4-HMAC-SHA256 Credential="+f.key+"/"):
		s3Fail(w, 403, "InvalidAccessKeyId", "unknown key")
		return
	case got != check.Header.Get("Authorization"):
		s3Fail(w, 403, "SignatureDoesNotMatch", "bad signature")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != f.bucket {
		s3Fail(w, 404, "NoSuchBucket", "no bucket")
		return
	}
	q := r.URL.Query()
	switch {
	case key == "" && r.Method == http.MethodGet && q.Get("list-type") == "2":
		f.list(w, q)
	case key == "" && r.Method == http.MethodPost && q.Has("delete"):
		sum := md5.Sum(body) //nolint:gosec // protocol check
		if r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(sum[:]) {
			s3Fail(w, 400, "InvalidDigest", "Content-MD5")
			return
		}
		var d struct {
			Objects []struct{ Key string } `xml:"Object"`
		}
		if err := xml.Unmarshal(body, &d); err != nil {
			s3Fail(w, 400, "MalformedXML", err.Error())
			return
		}
		for _, o := range d.Objects {
			delete(f.objs, o.Key)
		}
		_, _ = w.Write([]byte(`<DeleteResult></DeleteResult>`))
	case key != "" && r.Method == http.MethodPut:
		meta := http.Header{}
		for k, v := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-amz-meta-") {
				meta[k] = v
			}
		}
		f.objs[key] = fakeObj{body, time.Now(), meta}
	case key != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		o, ok := f.objs[key]
		if !ok {
			if r.Method == http.MethodHead {
				w.WriteHeader(404) // HEAD answers carry no body
				return
			}
			s3Fail(w, 404, "NoSuchKey", "no key")
			return
		}
		for k, v := range o.meta {
			w.Header()[k] = v
		}
		w.Header().Set("Last-Modified", o.mod.UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(o.data)
		}
	default:
		s3Fail(w, 501, "NotImplemented", r.Method+" "+r.URL.String())
	}
}

func (f *fakeS3) list(w http.ResponseWriter, q map[string][]string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	var keys []string
	for k := range f.objs {
		if strings.HasPrefix(k, get("prefix")) && k > get("continuation-token") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	n := fakePage
	if m, err := strconv.Atoi(get("max-keys")); err == nil && m < n {
		n = m
	}
	truncated := len(keys) > n
	if truncated {
		keys = keys[:n]
	}
	var b strings.Builder
	b.WriteString("<ListBucketResult>")
	for _, k := range keys {
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>%s</LastModified></Contents>", k, len(f.objs[k].data), f.objs[k].mod.UTC().Format("2006-01-02T15:04:05.000Z"))
	}
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", truncated)
	if truncated {
		fmt.Fprintf(&b, "<NextContinuationToken>%s</NextContinuationToken>", keys[len(keys)-1])
	}
	b.WriteString("</ListBucketResult>")
	_, _ = w.Write([]byte(b.String()))
}

func (f *fakeS3) config(srv *httptest.Server) string {
	return fmt.Sprintf(`{"endpoint":%q,"bucket":%q,"accessKeyId":%q,"secretAccessKey":%q}`, srv.URL, f.bucket, f.key, f.secret)
}

func TestConformance(t *testing.T) {
	f, srv := newFake(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "buildcache", Config: json.RawMessage(f.config(srv)),
		Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func serve(t *testing.T, cfg string) buildcachev1connect.BuildCacheServiceClient {
	t.Helper()
	p, err := New(&sdk.Env{InstanceID: "t", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(context.Background(), json.RawMessage(cfg)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return buildcachev1connect.NewBuildCacheServiceClient(srv.Client(), srv.URL)
}

// TestUsagePrune writes objects under a scope's prefix, as BuildKit would,
// and checks Usage sums them (across listing pages) and Prune deletes them.
func TestUsagePrune(t *testing.T) {
	f, srv := newFake(t)
	bc := serve(t, f.config(srv))
	ctx := context.Background()
	scope := &buildcachev1.Scope{WorkspaceId: "ws_a", ProjectId: "p1", ServiceId: "web", Branch: "feat/x", DefaultBranch: "main", Architecture: "amd64"}
	res, err := bc.Resolve(ctx, connect.NewRequest(&buildcachev1.ResolveRequest{Scope: scope}))
	if err != nil {
		t.Fatal(err)
	}
	d := res.Msg.Descriptors
	ex := d.Exports[0].Attrs
	for k, v := range map[string]string{"bucket": "cache", "region": "us-east-1", "name": "cache", "endpoint_url": srv.URL, "use_path_style": "true",
		"mode": "max", "upload_parallelism": "4", "ignore-error": "true"} {
		if ex[k] != v {
			t.Errorf("export %s = %q, want %q", k, ex[k], v)
		}
	}
	sec := d.Exports[0].SecretAttrs
	if sec["access_key_id"] != f.key || sec["secret_access_key"] != f.secret || ex["access_key_id"] != "" || ex["secret_access_key"] != "" {
		t.Errorf("keys must be in secret_attrs only: attrs %v secret %v", ex, sec)
	}
	if _, ok := sec["session_token"]; ok {
		t.Error("empty session_token passed to BuildKit")
	}
	if len(d.Imports) != 3 || d.Imports[0].Attrs["prefix"] != ex["prefix"] || d.Imports[1].Attrs["mode"] != "" {
		t.Fatalf("imports %v", d.Imports)
	}
	if !strings.HasPrefix(ex["prefix"], "kild-cache/ws_a/p1/web/_h") || !strings.HasSuffix(ex["prefix"], "/amd64/") || strings.Contains(d.MountNamespace, "kild-cache") {
		t.Fatalf("prefix %q namespace %q", ex["prefix"], d.MountNamespace)
	}
	f.mu.Lock()
	for i := range 7 { // more than a listing page
		f.objs[fmt.Sprintf("%sblobs/sha256:%02d", ex["prefix"], i)] = fakeObj{bytes.Repeat([]byte("x"), 100), time.Now(), nil}
	}
	f.objs[ex["prefix"]+"manifests/cache"] = fakeObj{[]byte("{}"), time.Now(), nil}
	f.objs["kild-cache/ws_b/p1/web/main/amd64/blobs/x"] = fakeObj{[]byte("other"), time.Now(), nil}
	f.objs["kild-cache/stray"] = fakeObj{[]byte("stray"), time.Now(), nil}
	metaSize := len(f.objs[ex["prefix"]+metaFile].data)
	f.mu.Unlock()

	ws := &buildcachev1.Scope{WorkspaceId: "ws_a"}
	u, err := bc.Usage(ctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: ws}))
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(700 + 2 + metaSize); u.Msg.Bytes != want || u.Msg.Entries != 1 || u.Msg.LastHitMs == 0 {
		t.Fatalf("usage %v, want %d bytes in 1 entry", u.Msg, want)
	}
	if u, _ := bc.Usage(ctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: &buildcachev1.Scope{WorkspaceId: "ws_a", Branch: "main"}})); u.Msg.Entries != 0 {
		t.Fatalf("branch filter ignored: %v", u.Msg)
	}
	pr, err := bc.Prune(ctx, connect.NewRequest(&buildcachev1.PruneRequest{Scope: ws, MaxBytes: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if pr.Msg.RemovedEntries != 1 || pr.Msg.FreedBytes != u.Msg.Bytes {
		t.Fatalf("prune %v", pr.Msg)
	}
	f.mu.Lock()
	left := len(f.objs)
	f.mu.Unlock()
	if left != 2 {
		t.Fatalf("%d objects left, want the other workspace's and the stray one", left)
	}
}

func TestErrors(t *testing.T) {
	f, srv := newFake(t)
	ctx := context.Background()
	for name, c := range map[string]struct{ cfg, want string }{
		"secret": {fmt.Sprintf(`{"endpoint":%q,"bucket":"cache","accessKeyId":%q,"secretAccessKey":"wrong"}`, srv.URL, f.key), "secretAccessKey"},
		"key":    {fmt.Sprintf(`{"endpoint":%q,"bucket":"cache","accessKeyId":"AKNOPE","secretAccessKey":"x"}`, srv.URL), "accessKeyId"},
		"bucket": {fmt.Sprintf(`{"endpoint":%q,"bucket":"nope","accessKeyId":%q,"secretAccessKey":%q}`, srv.URL, f.key, f.secret), "mc mb"},
		"down":   {`{"endpoint":"http://127.0.0.1:1","bucket":"cache","accessKeyId":"a","secretAccessKey":"b","requestTimeoutSeconds":2}`, "could not reach S3"},
	} {
		_, cl, err := load(json.RawMessage(c.cfg))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := cl.check(ctx); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v (want it to mention %q)", name, err, c.want)
		}
	}
	if err := (&client{bucket: "b", region: "r"}).explain("x", &s3Error{Status: 403, Code: "RequestTimeTooSkewed"}); !strings.Contains(err.Error(), "timedatectl set-ntp true") {
		t.Errorf("skew: %v", err)
	}
	for name, cfg := range map[string]string{
		"no bucket":  `{"accessKeyId":"a","secretAccessKey":"b"}`,
		"bad bucket": `{"bucket":"Bad_Bucket","accessKeyId":"a","secretAccessKey":"b"}`,
		"half creds": `{"bucket":"cache","accessKeyId":"a"}`,
		"no creds":   `{"bucket":"cache"}`,
		"endpoint":   `{"bucket":"cache","endpoint":"minio:9000","accessKeyId":"a","secretAccessKey":"b"}`,
		"path":       `{"bucket":"cache","endpoint":"http://minio:9000/cache","accessKeyId":"a","secretAccessKey":"b"}`,
	} {
		if _, _, err := load(json.RawMessage(cfg)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	cfg, cl, err := load(json.RawMessage(`{"bucket":"cache","region":"eu-west-1","prefix":"/c","accessKeyId":"a","secretAccessKey":"b"}`))
	if err != nil || cfg.Prefix != "c/" || cl.endpoint.String() != "https://s3.eu-west-1.amazonaws.com" {
		t.Errorf("AWS defaults: %v %q %v", err, cfg.Prefix, cl)
	}
}
