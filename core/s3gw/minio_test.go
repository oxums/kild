package s3gw

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func (e *env) minio(id, secret string, trailing bool) *minio.Client {
	e.t.Helper()
	u, _ := url.Parse(e.srv.URL)
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(id, secret, ""), Region: "kild",
		BucketLookup: minio.BucketLookupPath, TrailingHeaders: trailing})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func s3code(err error) string { return minio.ToErrorResponse(err).Code }

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestMinioObjects(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.minio(rwID, rwSecret, false)

	data := []byte("hello, kild buckets!")
	info, err := c.PutObject(ctx, "photos", "dir/hello.txt", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{
		ContentType: "text/plain", UserMetadata: map[string]string{"Owner": "ada"}, CacheControl: "max-age=60"})
	if err != nil {
		t.Fatal(err)
	}
	if info.ETag != md5hex(data) {
		t.Fatalf("etag %s", info.ETag)
	}
	st, err := c.StatObject(ctx, "photos", "dir/hello.txt", minio.StatObjectOptions{})
	if err != nil || st.Size != int64(len(data)) || st.ContentType != "text/plain" || st.UserMetadata["Owner"] != "ada" {
		t.Fatalf("stat %+v %v", st, err)
	}

	get := func(opts minio.GetObjectOptions) (string, error) {
		o, err := c.GetObject(ctx, "photos", "dir/hello.txt", opts)
		if err != nil {
			return "", err
		}
		defer func() { _ = o.Close() }()
		b, err := io.ReadAll(o)
		return string(b), err
	}
	if got, err := get(minio.GetObjectOptions{}); err != nil || got != string(data) {
		t.Fatalf("get %q %v", got, err)
	}
	// Ranges: a-b, a-, -n.
	for _, rc := range []struct {
		start, end int64
		want       string
	}{{0, 4, "hello"}, {7, 0, "kild buckets!"}, {0, -8, "buckets!"}} {
		var o minio.GetObjectOptions
		_ = o.SetRange(rc.start, rc.end)
		if got, err := get(o); err != nil || got != rc.want {
			t.Fatalf("range %d-%d: %q %v", rc.start, rc.end, got, err)
		}
	}
	// Conditionals.
	var o minio.GetObjectOptions
	_ = o.SetMatchETag(info.ETag)
	if _, err := get(o); err != nil {
		t.Fatal(err)
	}
	o = minio.GetObjectOptions{}
	_ = o.SetMatchETag("nope")
	if _, err := get(o); s3code(err) != "PreconditionFailed" {
		t.Fatalf("If-Match mismatch: %v", err)
	}
	o = minio.GetObjectOptions{}
	_ = o.SetUnmodified(time.Now().UTC().Add(-time.Hour)) // minio-go formats local time as GMT
	if _, err := get(o); s3code(err) != "PreconditionFailed" {
		t.Fatalf("If-Unmodified-Since: %v", err)
	}

	// CopyObject with REPLACE.
	if _, err := c.CopyObject(ctx, minio.CopyDestOptions{Bucket: "photos", Object: "dir/copy of hello.txt", ReplaceMetadata: true, UserMetadata: map[string]string{"Copied": "yes"}},
		minio.CopySrcOptions{Bucket: "photos", Object: "dir/hello.txt"}); err != nil {
		t.Fatal(err)
	}
	st, err = c.StatObject(ctx, "photos", "dir/copy of hello.txt", minio.StatObjectOptions{})
	if err != nil || st.UserMetadata["Copied"] != "yes" || st.ETag != info.ETag {
		t.Fatalf("copy stat %+v %v", st, err)
	}
	// Copy-source conditional.
	_, err = c.CopyObject(ctx, minio.CopyDestOptions{Bucket: "photos", Object: "x"}, minio.CopySrcOptions{Bucket: "photos", Object: "dir/hello.txt", MatchETag: "nope"})
	if s3code(err) != "PreconditionFailed" {
		t.Fatalf("copy-source-if-match: %v", err)
	}

	// Delete, DeleteObjects (minio-go sends Content-MD5 and Quiet).
	if err := c.RemoveObject(ctx, "photos", "dir/copy of hello.txt", minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "b", "c"} {
		if _, err := c.PutObject(ctx, "photos", "del/"+k, bytes.NewReader(nil), 0, minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ch := make(chan minio.ObjectInfo, 3)
	for _, k := range []string{"a", "b", "c"} {
		ch <- minio.ObjectInfo{Key: "del/" + k}
	}
	close(ch)
	for rerr := range c.RemoveObjects(ctx, "photos", ch, minio.RemoveObjectsOptions{}) {
		t.Fatalf("RemoveObjects: %v", rerr.Err)
	}
	if n := len(e.store.buckets["kild-photos"]); n != 1 {
		t.Fatalf("%d objects left, want 1", n)
	}
	if _, err := c.StatObject(ctx, "photos", "missing", minio.StatObjectOptions{}); s3code(err) != "NoSuchKey" {
		t.Fatalf("missing: %v", err)
	}
	// Accounting reached the resolver.
	e.res.mu.Lock()
	defer e.res.mu.Unlock()
	if !slices.ContainsFunc(e.res.used, func(u usedCall) bool { return u.op == "PutObject" && u.in == int64(len(data)) }) {
		t.Fatalf("Used not called for PutObject: %+v", e.res.used)
	}
}

func TestMinioListing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.minio(rwID, rwSecret, false)
	keys := []string{"a/1", "a/2", "a/b/3", "b/1", "c", "d e+f%g/x y", "d e+f%g/ü", "z\x01ctl"} // byte order
	for _, k := range keys {
		if _, err := c.PutObject(ctx, "photos", k, bytes.NewReader([]byte(k)), int64(len(k)), minio.PutObjectOptions{}); err != nil {
			t.Fatalf("%q: %v", k, err)
		}
	}
	list := func(opts minio.ListObjectsOptions) []string {
		var out []string
		for o := range c.ListObjects(ctx, "photos", opts) {
			if o.Err != nil {
				t.Fatal(o.Err)
			}
			out = append(out, o.Key)
		}
		return out
	}
	for _, v1 := range []bool{false, true} {
		got := list(minio.ListObjectsOptions{Recursive: true, MaxKeys: 2, UseV1: v1})
		if !slices.Equal(got, keys) {
			t.Fatalf("v1=%v recursive: %q", v1, got)
		}
		got = list(minio.ListObjectsOptions{MaxKeys: 1, UseV1: v1})
		if want := []string{"a/", "b/", "c", "d e+f%g/", "z\x01ctl"}; !slices.Equal(got, want) {
			t.Fatalf("v1=%v delimiter, 1 per page: %q want %q", v1, got, want)
		}
		got = list(minio.ListObjectsOptions{Prefix: "d e+f%g/", UseV1: v1})
		if want := []string{"d e+f%g/x y", "d e+f%g/ü"}; !slices.Equal(got, want) {
			t.Fatalf("v1=%v prefix: %q", v1, got)
		}
		got = list(minio.ListObjectsOptions{Recursive: true, StartAfter: "b/1", UseV1: v1})
		if want := keys[4:]; !slices.Equal(got, want) {
			t.Fatalf("v1=%v start-after: %q", v1, got)
		}
	}

	// Raw V2 with encoding-type=url: keys, prefixes and the delimiter are encoded; KeyCount counts both.
	r := mustReq(t, "GET", e.srv.URL+"/photos?list-type=2&delimiter=%2F&encoding-type=url&prefix=d%20e", nil)
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	status, body, _ := do(t, r)
	for _, want := range []string{"<KeyCount>1</KeyCount>", "<Prefix>d%20e%2Bf%25g/</Prefix>", "<Prefix>d%20e</Prefix>", "<Delimiter>/</Delimiter>", "<EncodingType>url</EncodingType>",
		`xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`} {
		if status != 200 || !strings.Contains(body, want) {
			t.Fatalf("V2 url encoding: missing %s in %d %s", want, status, body)
		}
	}
	r = mustReq(t, "GET", e.srv.URL+"/photos?list-type=2&prefix=z", nil)
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	if _, body, _ = do(t, r); !strings.Contains(body, "<LastModified>") || !strings.Contains(body, `<ETag>&#34;`) || !strings.Contains(body, ".000Z</LastModified>") && !strings.Contains(body, "Z</LastModified>") {
		t.Fatalf("V2 object fields: %s", body)
	}
	// V1 paging by marker over a common prefix: each prefix once.
	marker, seen := "", []string{}
	for range 10 {
		r = mustReq(t, "GET", e.srv.URL+"/photos?delimiter=/&max-keys=1&marker="+url.QueryEscape(marker), nil)
		sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
		_, body, _ = do(t, r)
		if i := strings.Index(body, "<CommonPrefixes><Prefix>"); i >= 0 {
			seen = append(seen, body[i+24:i+24+strings.Index(body[i+24:], "<")])
		}
		if !strings.Contains(body, "<IsTruncated>true</IsTruncated>") {
			break
		}
		j := strings.Index(body, "<NextMarker>")
		marker = body[j+12 : j+12+strings.Index(body[j+12:], "<")]
	}
	if want := []string{"a/", "b/", "d e+f%g/"}; !slices.Equal(seen, want) {
		t.Fatalf("V1 marker paging prefixes %q", seen)
	}
	// Bad parameters.
	r = mustReq(t, "GET", e.srv.URL+"/photos?encoding-type=base64", nil)
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	status, body, _ = do(t, r)
	wantCode(t, status, body, 400, "InvalidArgument")
}

func TestMinioMultipart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, trailing := range []bool{false, true} {
		c := e.minio(rwID, rwSecret, trailing)
		data := randBytes(12 << 20)
		opts := minio.PutObjectOptions{PartSize: 5 << 20, ContentType: "application/x-big"}
		if trailing {
			opts.Checksum = minio.ChecksumCRC32C
		}
		info, err := c.PutObject(ctx, "photos", "big.bin", bytes.NewReader(data), int64(len(data)), opts)
		if err != nil {
			t.Fatalf("trailing=%v: %v", trailing, err)
		}
		if !strings.HasSuffix(info.ETag, "-3") {
			t.Fatalf("multipart etag %q", info.ETag)
		}
		o, err := c.GetObject(ctx, "photos", "big.bin", minio.GetObjectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(o)
		_ = o.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("multipart round trip: %d bytes, %v", len(got), err)
		}
	}

	// UploadPartCopy through ComposeObject: a 6 MiB source copied in two ranges plus a small tail.
	c := e.minio(rwID, rwSecret, false)
	src := randBytes(6 << 20)
	if _, err := c.PutObject(ctx, "photos", "src.bin", bytes.NewReader(src), int64(len(src)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutObject(ctx, "photos", "tail.bin", strings.NewReader("tail"), 4, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ComposeObject(ctx, minio.CopyDestOptions{Bucket: "photos", Object: "composed.bin"},
		minio.CopySrcOptions{Bucket: "photos", Object: "src.bin"}, minio.CopySrcOptions{Bucket: "photos", Object: "tail.bin"}); err != nil {
		t.Fatal(err)
	}
	if got := e.store.buckets["kild-photos"]["composed.bin"].data; !bytes.Equal(got, append(slices.Clone(src), "tail"...)) {
		t.Fatalf("composed object is %d bytes", len(got))
	}

	// Raw multipart XML: create, list uploads, list parts, bad order, abort.
	core := minio.Core{Client: c}
	id, err := core.NewMultipartUpload(ctx, "photos", "raw.bin", minio.PutObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p1, err := core.PutObjectPart(ctx, "photos", "raw.bin", id, 1, bytes.NewReader(randBytes(5<<20)), 5<<20, minio.PutObjectPartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := core.PutObjectPart(ctx, "photos", "raw.bin", id, 2, strings.NewReader("end"), 3, minio.PutObjectPartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	parts, err := core.ListObjectParts(ctx, "photos", "raw.bin", id, 0, 1000)
	if err != nil || len(parts.ObjectParts) != 2 || parts.ObjectParts[1].Size != 3 {
		t.Fatalf("ListParts %+v %v", parts, err)
	}
	ups, err := core.ListMultipartUploads(ctx, "photos", "", "", "", "", 1000)
	if err != nil || len(ups.Uploads) != 1 || ups.Uploads[0].UploadID != id {
		t.Fatalf("ListMultipartUploads %+v %v", ups, err)
	}
	_, err = core.CompleteMultipartUpload(ctx, "photos", "raw.bin", id, []minio.CompletePart{{PartNumber: 2, ETag: p2.ETag}, {PartNumber: 1, ETag: p1.ETag}}, minio.PutObjectOptions{})
	if s3code(err) != "InvalidPartOrder" {
		t.Fatalf("out of order: %v", err)
	}
	if err := core.AbortMultipartUpload(ctx, "photos", "raw.bin", id); err != nil {
		t.Fatal(err)
	}
	if _, err := core.ListObjectParts(ctx, "photos", "raw.bin", id, 0, 1000); s3code(err) != "NoSuchUpload" {
		t.Fatalf("after abort: %v", err)
	}
}

func TestMinioChecksums(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.minio(rwID, rwSecret, true)
	for _, ck := range []minio.ChecksumType{minio.ChecksumCRC32, minio.ChecksumCRC32C, minio.ChecksumSHA1, minio.ChecksumSHA256, minio.ChecksumCRC64NVME} {
		data := randBytes(300 << 10)
		if _, err := c.PutObject(ctx, "photos", "ck-"+ck.String(), bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{Checksum: ck}); err != nil {
			t.Fatalf("%s: %v", ck, err)
		}
		if got := e.store.buckets["kild-photos"]["ck-"+ck.String()].data; !bytes.Equal(got, data) {
			t.Fatalf("%s: stored data differs", ck)
		}
	}
	// Single PUT with Content-MD5.
	data := randBytes(1000)
	if _, err := c.PutObject(ctx, "photos", "md5", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{SendContentMd5: true}); err != nil {
		t.Fatal(err)
	}
}

func TestMinioPresigned(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.minio(rwID, rwSecret, false)
	pu, err := c.PresignedPutObject(ctx, "photos", "up/file name.txt", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	status, body, _ := do(t, mustReq(t, "PUT", pu.String(), []byte("via presigned put")))
	if status != 200 {
		t.Fatalf("presigned PUT: %d %s", status, body)
	}
	gu, err := c.PresignedGetObject(ctx, "photos", "up/file name.txt", time.Hour, url.Values{"response-content-disposition": {`attachment; filename="x.txt"`}})
	if err != nil {
		t.Fatal(err)
	}
	status, body, h := do(t, mustReq(t, "GET", gu.String(), nil))
	if status != 200 || body != "via presigned put" || h.Get("Content-Disposition") != `attachment; filename="x.txt"` {
		t.Fatalf("presigned GET: %d %q %v", status, body, h)
	}
	// Our own Presign, path-style, against the gateway.
	own, err := Presign(PresignInput{Key: Key{AccessKeyID: roID, Secret: roSecret}, Endpoint: e.srv.URL, Region: e.gw.Region(), Bucket: "photos", Object: "up/file name.txt", Method: "GET", Expires: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if status, body, _ = do(t, mustReq(t, "GET", own, nil)); status != 200 || body != "via presigned put" {
		t.Fatalf("Presign GET: %d %s", status, body)
	}
	// Tampering with the URL breaks the signature.
	status, body, _ = do(t, mustReq(t, "GET", strings.Replace(own, "file%20name", "file%20nam", 1), nil))
	wantCode(t, status, body, 403, "SignatureDoesNotMatch")
	// Over max expiry.
	e.set("s3.gateway.presign.max_expiry", "1h")
	long, _ := Presign(PresignInput{Key: Key{AccessKeyID: roID, Secret: roSecret}, Endpoint: e.srv.URL, Region: "kild", Bucket: "photos", Object: "x", Expires: 2 * time.Hour})
	status, body, _ = do(t, mustReq(t, "GET", long, nil))
	wantCode(t, status, body, 400, "AuthorizationQueryParametersError")
	// Expired.
	old, _ := Presign(PresignInput{Key: Key{AccessKeyID: roID, Secret: roSecret}, Endpoint: e.srv.URL, Region: "kild", Bucket: "photos", Object: "up/file name.txt", Expires: time.Minute, Now: time.Now().Add(-2 * time.Minute)})
	status, body, _ = do(t, mustReq(t, "GET", old, nil))
	wantCode(t, status, body, 403, "AccessDenied")
	// A read key's presigned PUT is refused.
	put, _ := Presign(PresignInput{Key: Key{AccessKeyID: roID, Secret: roSecret}, Endpoint: e.srv.URL, Region: "kild", Bucket: "photos", Object: "y", Method: "PUT", Expires: time.Minute})
	status, body, _ = do(t, mustReq(t, "PUT", put, []byte("x")))
	wantCode(t, status, body, 403, "AccessDenied")
}

func TestAuthFailures(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	put := func(c *minio.Client, bucket string) error {
		_, err := c.PutObject(ctx, bucket, "k", strings.NewReader("v"), 1, minio.PutObjectOptions{})
		return err
	}
	if err := put(e.minio(rwID, "wrong", false), "photos"); s3code(err) != "SignatureDoesNotMatch" {
		t.Fatalf("wrong secret: %v", err)
	}
	if err := put(e.minio("KILDNOSUCHKEY000", "x", false), "photos"); s3code(err) != "InvalidAccessKeyId" {
		t.Fatalf("unknown key: %v", err)
	}
	err := put(e.minio(otherID, otherSecret, false), "photos")
	if s3code(err) != "AccessDenied" || !strings.Contains(minio.ToErrorResponse(err).Message, `belongs to bucket "other"`) {
		t.Fatalf("wrong bucket: %v", err)
	}
	ro := e.minio(roID, roSecret, false)
	if err := put(ro, "photos"); s3code(err) != "AccessDenied" || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("read key writing: %v", err)
	}
	if err := put(e.minio(rwID, rwSecret, false), "photos"); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.StatObject(ctx, "photos", "k", minio.StatObjectOptions{}); err != nil {
		t.Fatalf("read key reading: %v", err)
	}
	// Expired key.
	e.res.keys[roID].ExpiresAt = time.Now().Add(-time.Second)
	if _, err := ro.StatObject(ctx, "photos", "k", minio.StatObjectOptions{}); err == nil {
		t.Fatal("expired key accepted")
	}
	// Clock skew.
	e.gw.now = func() time.Time { return time.Now().Add(time.Hour) }
	if err := put(e.minio(rwID, rwSecret, false), "photos"); s3code(err) != "RequestTimeTooSkewed" {
		t.Fatalf("skew: %v", err)
	}
	e.gw.now = time.Now
	// Region policy.
	e.set("s3.gateway.accept_any_region", false)
	r := mustReq(t, "GET", e.srv.URL+"/photos/k", nil)
	sign(r, rwID, rwSecret, "eu-west-1", emptySHA256, time.Now())
	status, body, _ := do(t, r)
	wantCode(t, status, body, 400, "AuthorizationHeaderMalformed")
	r = mustReq(t, "GET", e.srv.URL+"/photos/k", nil)
	sign(r, rwID, rwSecret, "us-east-1", emptySHA256, time.Now())
	if status, body, _ = do(t, r); status != 200 {
		t.Fatalf("us-east-1: %d %s", status, body)
	}
	// SigV2 refused with a helpful message.
	r = mustReq(t, "GET", e.srv.URL+"/photos/k", nil)
	r.Header.Set("Authorization", "AWS "+rwID+":c2lnbmF0dXJl")
	status, body, _ = do(t, r)
	wantCode(t, status, body, 400, "InvalidRequest")
	if !strings.Contains(body, "AWS4-HMAC-SHA256") {
		t.Fatalf("SigV2 message: %s", body)
	}
	// Anonymous: private refused, public readable but not writable.
	status, body, _ = do(t, mustReq(t, "GET", e.srv.URL+"/photos/k", nil))
	wantCode(t, status, body, 403, "AccessDenied")
	e.store.buckets["kild-public"]["pub.txt"] = &memObject{info: infoFrom("pub.txt", nil, []byte("hi"), md5hex([]byte("hi")), 0), data: []byte("hi")}
	if status, body, _ = do(t, mustReq(t, "GET", e.srv.URL+"/public/pub.txt", nil)); status != 200 || body != "hi" {
		t.Fatalf("public GET: %d %s", status, body)
	}
	status, body, _ = do(t, mustReq(t, "GET", e.srv.URL+"/public?list-type=2", nil)) // listing is its own switch (D164)
	wantCode(t, status, body, 403, "AccessDenied")
	e.bucket("public").PublicList = true
	if status, body, _ = do(t, mustReq(t, "GET", e.srv.URL+"/public?list-type=2", nil)); status != 200 || !strings.Contains(body, "pub.txt") {
		t.Fatalf("public list: %d %s", status, body)
	}
	status, body, _ = do(t, mustReq(t, "PUT", e.srv.URL+"/public/x", []byte("x")))
	wantCode(t, status, body, 403, "AccessDenied")
	// Missing payload hash header.
	r = mustReq(t, "GET", e.srv.URL+"/photos/k", nil)
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	r.Header.Del("x-amz-content-sha256")
	status, body, _ = do(t, r)
	wantCode(t, status, body, 400, "InvalidRequest")
	// ListBuckets shows only the key's bucket.
	bs, err := e.minio(rwID, rwSecret, false).ListBuckets(ctx)
	if err != nil || len(bs) != 1 || bs[0].Name != "photos" {
		t.Fatalf("ListBuckets %+v %v", bs, err)
	}
}

func TestQuotaAndLimits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.minio(rwID, rwSecret, false)
	e.bucket("photos").MaxBytes = 1000
	if _, err := c.PutObject(ctx, "photos", "a", bytes.NewReader(randBytes(600)), 600, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := c.PutObject(ctx, "photos", "b", bytes.NewReader(randBytes(600)), 600, minio.PutObjectOptions{})
	if s3code(err) != "QuotaExceeded" || !strings.Contains(err.Error(), "s3.buckets.default_max_bytes") || !strings.Contains(err.Error(), "Max size") {
		t.Fatalf("quota: %v", err)
	}
	e.bucket("photos").MaxBytes = 0
	e.set("s3.gateway.max_object_bytes", 100)
	_, err = c.PutObject(ctx, "photos", "c", bytes.NewReader(randBytes(200)), 200, minio.PutObjectOptions{})
	if s3code(err) != "EntityTooLarge" {
		t.Fatalf("max object: %v", err)
	}
}

func TestNotImplementedAndCORS(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct{ method, path, op string }{
		{"GET", "/photos?acl", "GetBucketAcl"}, {"PUT", "/photos/k?tagging", "PutObjectTagging"}, {"GET", "/photos?versions", "ListObjectVersions"},
		{"DELETE", "/photos", "DeleteBucket"}, {"PUT", "/photos?versioning", "PutBucketVersioning"},
	} {
		r := mustReq(t, c.method, e.srv.URL+c.path, nil)
		sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
		status, body, _ := do(t, r)
		wantCode(t, status, body, 501, "NotImplemented")
		if !strings.Contains(body, c.op) {
			t.Fatalf("501 for %s %s does not name %s: %s", c.method, c.path, c.op, body)
		}
	}
	// GetBucketVersioning and GetBucketLocation are implemented.
	r := mustReq(t, "GET", e.srv.URL+"/photos?location", nil)
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	if status, body, _ := do(t, r); status != 200 || !strings.Contains(body, ">kild</LocationConstraint>") {
		t.Fatalf("location: %d %s", status, body)
	}

	pre := mustReq(t, "OPTIONS", e.srv.URL+"/photos/k", nil)
	pre.Header.Set("Origin", "https://app.example.com")
	pre.Header.Set("Access-Control-Request-Method", "PUT")
	pre.Header.Set("Access-Control-Request-Headers", "content-type,x-amz-date")
	status, _, h := do(t, pre)
	if status != 200 || h.Get("Access-Control-Allow-Origin") != "https://app.example.com" || !strings.Contains(h.Get("Access-Control-Allow-Methods"), "PUT") ||
		h.Get("Access-Control-Allow-Headers") != "content-type,x-amz-date" || h.Get("Access-Control-Max-Age") != "3600" {
		t.Fatalf("preflight: %d %v", status, h)
	}
	e.set("s3.gateway.cors.origins", "https://only.example.com")
	status, body, _ := do(t, pre)
	wantCode(t, status, body, 403, "AccessForbidden")
	// Simple request: CORS headers on the actual response, request ids always.
	r = mustReq(t, "GET", e.srv.URL+"/photos?location", nil)
	r.Header.Set("Origin", "https://only.example.com")
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	_, _, h = do(t, r)
	if h.Get("Access-Control-Allow-Origin") != "https://only.example.com" || !strings.Contains(h.Get("Access-Control-Expose-Headers"), "ETag") ||
		h.Get("x-amz-request-id") == "" || h.Get("x-amz-id-2") == "" {
		t.Fatalf("CORS/request id headers: %v", h)
	}
}

func TestConditionalsAndRangesRaw(t *testing.T) {
	e := newEnv(t)
	data := []byte("0123456789")
	e.store.buckets["kild-photos"]["r"] = &memObject{info: infoFrom("r", nil, data, md5hex(data), 0), data: data}
	mod := time.UnixMilli(e.store.buckets["kild-photos"]["r"].info.LastModifiedMs).UTC()
	get := func(method string, hdr map[string]string) (int, string, http.Header) {
		r := mustReq(t, method, e.srv.URL+"/photos/r", nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
		return do(t, r)
	}
	etag := `"` + md5hex(data) + `"`
	cases := []struct {
		hdr    map[string]string
		status int
		body   string
	}{
		{map[string]string{"Range": "bytes=2-4"}, 206, "234"},
		{map[string]string{"Range": "bytes=7-"}, 206, "789"},
		{map[string]string{"Range": "bytes=-3"}, 206, "789"},
		{map[string]string{"Range": "bytes=-30"}, 206, "0123456789"},
		{map[string]string{"Range": "bytes=5-100"}, 206, "56789"},
		{map[string]string{"Range": "bytes=0-1,4-5"}, 200, "0123456789"},
		{map[string]string{"Range": "bytes=10-"}, 416, ""},
		{map[string]string{"If-None-Match": etag}, 304, ""},
		{map[string]string{"If-None-Match": `"other"`}, 200, "0123456789"},
		{map[string]string{"If-Match": "*"}, 200, "0123456789"},
		{map[string]string{"If-Modified-Since": mod.Add(time.Hour).Format(http.TimeFormat)}, 200, "0123456789"}, // in the future: ignored
		{map[string]string{"If-Modified-Since": mod.Format(http.TimeFormat)}, 304, ""},
		{map[string]string{"If-Modified-Since": mod.Add(-time.Hour).Format(http.TimeFormat)}, 200, "0123456789"},
		// If-Match wins over If-Unmodified-Since; If-None-Match wins over If-Modified-Since.
		{map[string]string{"If-Match": etag, "If-Unmodified-Since": mod.Add(-time.Hour).Format(http.TimeFormat)}, 200, "0123456789"},
		{map[string]string{"If-None-Match": `"other"`, "If-Modified-Since": mod.Format(http.TimeFormat)}, 200, "0123456789"},
		{map[string]string{"If-Match": `"other"`, "Range": "bytes=50-"}, 412, ""},
	}
	for _, c := range cases {
		status, body, h := get("GET", c.hdr)
		if status != c.status || c.body != "" && body != c.body {
			t.Fatalf("%v: %d %q, want %d %q", c.hdr, status, body, c.status, c.body)
		}
		if status == 416 && h.Get("Content-Range") != "bytes */10" {
			t.Fatalf("416 Content-Range %q", h.Get("Content-Range"))
		}
		if status == 206 && !strings.HasPrefix(h.Get("Content-Range"), "bytes ") {
			t.Fatalf("206 without Content-Range")
		}
	}
	status, body, h := get("HEAD", map[string]string{"Range": "bytes=0-3"})
	if status != 206 || body != "" || h.Get("Content-Length") != "4" {
		t.Fatalf("HEAD range: %d %q %v", status, body, h)
	}
	status, body, _ = get("HEAD", map[string]string{"If-Match": `"x"`})
	if status != 412 || body != "" {
		t.Fatalf("HEAD 412 must have no body: %d %q", status, body)
	}
}

func TestServe(t *testing.T) {
	e := newEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.gw.Serve(ctx, ln) }()
	r := mustReq(t, "GET", "http://"+ln.Addr().String()+"/photos?location", nil)
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	if status, body, _ := do(t, r); status != 200 {
		t.Fatalf("Serve: %d %s", status, body)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
}
