package conformance

import (
	"bytes"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// Storage scenarios follow the edge cases ceph/s3-tests covers for the
// operations the contract has: listing with delimiters and paging, ranges,
// conditionals, multipart ordering and sizes, hostile keys.

func storageClient(t *T) storagev1connect.StorageServiceClient {
	c := t.Conn()
	return storagev1connect.NewStorageServiceClient(c.HTTPClient, c.BaseURL)
}

// bucketName is a gateway-style backend name: "kild-" and 26 characters.
func bucketName() string { return "kild-" + randID() + randID() + randID() + "cf" }

// newBucket makes a bucket that is force-deleted after the scenario.
func newBucket(t *T, labels map[string]string) string {
	c := storageClient(t)
	name := bucketName()
	_, err := c.CreateBucket(t.Context(), connect.NewRequest(&storagev1.CreateBucketRequest{Spec: &storagev1.BucketSpec{Bucket: name, Labels: labels}}))
	t.Must(err, "CreateBucket "+name)
	t.Cleanup(func() {
		_, _ = c.DeleteBucket(t.Context(), connect.NewRequest(&storagev1.DeleteBucketRequest{Bucket: name, Force: true}))
	})
	return name
}

func md5hex(b []byte) string {
	s := md5.Sum(b) //nolint:gosec // S3 ETag
	return hex.EncodeToString(s[:])
}

// payload is n deterministic bytes that differ per seed.
func payload(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31) ^ seed
	}
	return b
}

const sendChunk = 64 << 10

// putObject streams data in 64 KiB chunks; size -2 sends the real length.
func putObject(t *T, bucket, key string, data []byte, size int64, h *storagev1.ObjectHeaders, contentMD5 string) (*storagev1.ObjectInfo, error) {
	if size == -2 {
		size = int64(len(data))
	}
	s := storageClient(t).PutObject(t.Context())
	err := s.Send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Header{Header: &storagev1.PutObjectHeader{
		Bucket: bucket, Key: key, Headers: h, Size: size, ContentMd5: contentMD5}}})
	for off := 0; err == nil && off < len(data); off += sendChunk {
		err = s.Send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Chunk{Chunk: data[off:min(off+sendChunk, len(data))]}})
	}
	res, err := s.CloseAndReceive() // the server's error wins over a Send error
	if err != nil {
		return nil, err
	}
	return res.Msg.Object, nil
}

func mustPut(t *T, bucket, key string, data []byte) *storagev1.ObjectInfo {
	o, err := putObject(t, bucket, key, data, -2, nil, "")
	t.Must(err, fmt.Sprintf("PutObject %q", key))
	return o
}

func getObject(t *T, req *storagev1.GetObjectRequest) (*storagev1.ObjectInfo, []byte, error) {
	s, err := storageClient(t).GetObject(t.Context(), connect.NewRequest(req))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = s.Close() }()
	var info *storagev1.ObjectInfo
	var buf bytes.Buffer
	for s.Receive() {
		if i := s.Msg().GetInfo(); i != nil {
			if info != nil || buf.Len() > 0 {
				return nil, nil, errors.New("GetObject sent info after the first message")
			}
			info = i
			continue
		}
		if info == nil {
			return nil, nil, errors.New("GetObject's first message must carry the info")
		}
		buf.Write(s.Msg().GetChunk())
	}
	if err := s.Err(); err != nil {
		return nil, nil, err
	}
	if info == nil {
		return nil, nil, errors.New("GetObject sent no info")
	}
	return info, buf.Bytes(), nil
}

func mustGet(t *T, bucket, key string) (*storagev1.ObjectInfo, []byte) {
	info, data, err := getObject(t, &storagev1.GetObjectRequest{Bucket: bucket, Key: key})
	t.Must(err, fmt.Sprintf("GetObject %q", key))
	return info, data
}

// wantNotFound checks the code and the contract's message prefix ("bucket: ", "object: ", "upload: ").
func wantNotFound(t *T, err error, prefix, what string) {
	var ce *connect.Error
	switch {
	case err == nil:
		t.Errorf("%s succeeded, want NotFound %q", what, prefix)
	case !errors.As(err, &ce) || ce.Code() != connect.CodeNotFound:
		t.Errorf("%s: got %v, want NotFound", what, err)
	case !strings.HasPrefix(ce.Message(), prefix):
		t.Errorf("%s: NotFound message %q must start with %q (the gateway maps it to an S3 error by that prefix)", what, ce.Message(), prefix)
	}
}

// listAll pages through a listing with maxKeys per page, checking each page.
func listAll(t *T, req *storagev1.ListObjectsRequest) (keys, prefixes []string, pages int) {
	c := storageClient(t)
	for pages = 1; pages < 1000; pages++ {
		res, err := c.ListObjects(t.Context(), connect.NewRequest(req))
		t.Must(err, "ListObjects")
		m := res.Msg
		if n := len(m.Objects) + len(m.CommonPrefixes); req.MaxKeys > 0 && n > int(req.MaxKeys) {
			t.Errorf("page %d has %d entries, over max_keys %d", pages, n, req.MaxKeys)
		}
		for _, o := range m.Objects {
			keys = append(keys, o.Key)
		}
		prefixes = append(prefixes, m.CommonPrefixes...)
		if !m.Truncated {
			return keys, prefixes, pages
		}
		if m.NextContinuationToken == "" {
			t.Fatalf("truncated page %d has no next_continuation_token", pages)
		}
		req.ContinuationToken = m.NextContinuationToken
	}
	t.Fatalf("listing never ended")
	return nil, nil, 0
}

func caps(t *T) *storagev1.Capabilities {
	res, err := storageClient(t).GetCapabilities(t.Context(), connect.NewRequest(&storagev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

func uploadPart(t *T, bucket, key, id string, n uint32, data []byte) (string, error) {
	s := storageClient(t).UploadPart(t.Context())
	err := s.Send(&storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Header{Header: &storagev1.UploadPartHeader{
		Bucket: bucket, Key: key, UploadId: id, PartNumber: n, Size: int64(len(data))}}})
	for off := 0; err == nil && off < len(data); off += sendChunk {
		err = s.Send(&storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Chunk{Chunk: data[off:min(off+sendChunk, len(data))]}})
	}
	res, err := s.CloseAndReceive()
	if err != nil {
		return "", err
	}
	return res.Msg.Etag, nil
}

func createUpload(t *T, bucket, key string, h *storagev1.ObjectHeaders) string {
	c := storageClient(t)
	res, err := c.CreateMultipartUpload(t.Context(), connect.NewRequest(&storagev1.CreateMultipartUploadRequest{Bucket: bucket, Key: key, Headers: h}))
	t.Must(err, "CreateMultipartUpload")
	id := res.Msg.UploadId
	t.Cleanup(func() {
		_, _ = c.AbortMultipartUpload(t.Context(), connect.NewRequest(&storagev1.AbortMultipartUploadRequest{Bucket: bucket, Key: key, UploadId: id}))
	})
	return id
}

// partSize is the smallest part the component accepts for every part but the last.
func partSize(cp *storagev1.Capabilities) int {
	return max(int(cp.GetMinPartBytes()), 64<<10) //nolint:gosec // at most 5 GiB
}

func init() {
	Register("storage",
		Scenario{Name: "capabilities", Description: "capabilities say where data lives and what the store supports", Run: func(t *T) {
			cp := caps(t)
			if l := cp.GetLocation(); l != "local" && l != "remote" {
				t.Errorf("location %q, want local or remote", l)
			}
			if cp.GetMultipart() && cp.GetMinPartBytes() > 5<<30 {
				t.Errorf("min_part_bytes %d is above S3's 5 GiB part limit", cp.GetMinPartBytes())
			}
		}},
		Scenario{Name: "validate", Description: "Validate and CreateBucket refuse names that break S3's bucket rules, by JSON pointer", Run: func(t *T) {
			c := storageClient(t)
			for _, name := range []string{"", "ab", "Upper-Case", "under_score", "-lead", "trail-", "a..b", "192.168.1.1", strings.Repeat("a", 64), "../escape"} {
				res, err := c.Validate(t.Context(), connect.NewRequest(&storagev1.ValidateRequest{Spec: &storagev1.BucketSpec{Bucket: name}}))
				t.Must(err, "Validate")
				errs := res.Msg.Diagnostics.GetErrors()
				if len(errs) == 0 || errs[0].Path != "/bucket" {
					t.Errorf("bucket name %q accepted (errors %v)", name, errs)
				}
			}
			res, err := c.Validate(t.Context(), connect.NewRequest(&storagev1.ValidateRequest{Spec: &storagev1.BucketSpec{Bucket: bucketName()}}))
			t.Must(err, "Validate good name")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) > 0 {
				t.Errorf("a gateway-style name was refused: %v", errs)
			}
			_, err = c.CreateBucket(t.Context(), connect.NewRequest(&storagev1.CreateBucketRequest{Spec: &storagev1.BucketSpec{Bucket: "../escape"}}))
			wantCode(t, err, connect.CodeInvalidArgument, "CreateBucket ../escape")
		}},
		// Provider divergence (not skipped): SeaweedFS 4.57 creates a bucket implicitly on PUT, so "PutObject into a deleted bucket" fails there.
		Scenario{Name: "bucket-lifecycle", Description: "Create (idempotent) → Get → List by label → delete refused while not empty → force delete → gone", Run: func(t *T) {
			c := storageClient(t)
			tag := randID()
			name := newBucket(t, map[string]string{"kild/conformance": tag})
			again, err := c.CreateBucket(t.Context(), connect.NewRequest(&storagev1.CreateBucketRequest{Spec: &storagev1.BucketSpec{Bucket: name, Labels: map[string]string{"kild/conformance": tag}}}))
			t.Must(err, "second CreateBucket")
			g, err := c.GetBucket(t.Context(), connect.NewRequest(&storagev1.GetBucketRequest{Bucket: name}))
			t.Must(err, "GetBucket")
			if g.Msg.Bucket.GetBucket() != name || g.Msg.Bucket.GetCreatedAtMs() == 0 {
				t.Errorf("GetBucket = %v", g.Msg.Bucket)
			}
			if again.Msg.Bucket.GetCreatedAtMs() != g.Msg.Bucket.GetCreatedAtMs() {
				t.Errorf("second CreateBucket made a new bucket (created %d, then %d)", g.Msg.Bucket.GetCreatedAtMs(), again.Msg.Bucket.GetCreatedAtMs())
			}
			l, err := c.ListBuckets(t.Context(), connect.NewRequest(&storagev1.ListBucketsRequest{Labels: map[string]string{"kild/conformance": tag}}))
			t.Must(err, "ListBuckets")
			if len(l.Msg.Buckets) != 1 || l.Msg.Buckets[0].Bucket != name || l.Msg.Buckets[0].Labels["kild/conformance"] != tag {
				t.Errorf("ListBuckets by label = %v, want just %s with its labels", l.Msg.Buckets, name)
			}
			l, err = c.ListBuckets(t.Context(), connect.NewRequest(&storagev1.ListBucketsRequest{Labels: map[string]string{"kild/conformance": "other-" + tag}}))
			t.Must(err, "ListBuckets other label")
			if len(l.Msg.Buckets) != 0 {
				t.Errorf("ListBuckets with a label no bucket has = %v", l.Msg.Buckets)
			}
			mustPut(t, name, "a.txt", []byte("a"))
			_, err = c.DeleteBucket(t.Context(), connect.NewRequest(&storagev1.DeleteBucketRequest{Bucket: name}))
			wantCode(t, err, connect.CodeFailedPrecondition, "DeleteBucket of a non-empty bucket without force")
			_, err = c.DeleteBucket(t.Context(), connect.NewRequest(&storagev1.DeleteBucketRequest{Bucket: name, Force: true}))
			t.Must(err, "DeleteBucket force")
			_, err = c.GetBucket(t.Context(), connect.NewRequest(&storagev1.GetBucketRequest{Bucket: name}))
			wantNotFound(t, err, "bucket: ", "GetBucket after delete")
			_, err = c.HeadObject(t.Context(), connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: name, Key: "a.txt"}))
			wantNotFound(t, err, "bucket: ", "HeadObject in a deleted bucket")
			_, err = putObject(t, name, "b.txt", []byte("b"), -2, nil, "")
			wantNotFound(t, err, "bucket: ", "PutObject into a deleted bucket")
		}},
		Scenario{Name: "object-roundtrip", Description: "Put → Get → Head keep data, ETag (MD5), system headers and lowercased user metadata; unknown sizes and empty objects work", Run: func(t *T) {
			c := storageClient(t)
			b := newBucket(t, nil)
			data := payload(300<<10, 7)
			h := &storagev1.ObjectHeaders{ContentType: "image/png", CacheControl: "max-age=60", ContentDisposition: `attachment; filename="x.png"`,
				ContentEncoding: "identity", ContentLanguage: "it", Metadata: map[string]string{"Owner": "Kild", "x-trace": "42"}}
			put, err := putObject(t, b, "dir/photo.png", data, -2, h, md5hex(data))
			t.Must(err, "PutObject")
			if put.Etag != md5hex(data) || put.Size != uint64(len(data)) {
				t.Errorf("PutObject returned etag %q size %d, want %q %d", put.Etag, put.Size, md5hex(data), len(data))
			}
			info, got := mustGet(t, b, "dir/photo.png")
			if !bytes.Equal(got, data) {
				t.Errorf("GetObject returned %d bytes that differ from the %d put", len(got), len(data))
			}
			head, err := c.HeadObject(t.Context(), connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: b, Key: "dir/photo.png"}))
			t.Must(err, "HeadObject")
			for what, o := range map[string]*storagev1.ObjectInfo{"GetObject": info, "HeadObject": head.Msg.Object} {
				if o.Key != "dir/photo.png" || o.Size != uint64(len(data)) || o.Etag != md5hex(data) || o.LastModifiedMs == 0 || o.Parts != 0 {
					t.Errorf("%s info key %q size %d etag %q modified %d parts %d", what, o.Key, o.Size, o.Etag, o.LastModifiedMs, o.Parts)
				}
				if o.ContentType != h.ContentType || o.CacheControl != h.CacheControl || o.ContentDisposition != h.ContentDisposition ||
					o.ContentEncoding != h.ContentEncoding || o.ContentLanguage != h.ContentLanguage {
					t.Errorf("%s lost system headers: %v", what, o)
				}
				if caps(t).GetUserMetadata() && (o.Metadata["owner"] != "Kild" || o.Metadata["x-trace"] != "42") {
					t.Errorf("%s user metadata %v, want owner=Kild and x-trace=42 (keys lowercased)", what, o.Metadata)
				}
			}
			streamed := payload(200<<10, 9)
			o, err := putObject(t, b, "streamed.bin", streamed, -1, nil, "")
			t.Must(err, "PutObject with unknown size")
			if _, got := mustGet(t, b, "streamed.bin"); !bytes.Equal(got, streamed) || o.Size != uint64(len(streamed)) {
				t.Errorf("unknown-size put: size %d, read back %d bytes, want %d", o.Size, len(got), len(streamed))
			}
			if o := mustPut(t, b, "empty", nil); o.Size != 0 || o.Etag != md5hex(nil) {
				t.Errorf("empty object: size %d etag %q, want 0 %q", o.Size, o.Etag, md5hex(nil))
			}
			if _, got := mustGet(t, b, "empty"); len(got) != 0 {
				t.Errorf("empty object read back %d bytes", len(got))
			}
			mustPut(t, b, "dir/photo.png", []byte("replaced"))
			if _, got := mustGet(t, b, "dir/photo.png"); string(got) != "replaced" {
				t.Errorf("overwrite read back %q", got)
			}
			_, err = c.HeadObject(t.Context(), connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: b, Key: "missing"}))
			wantNotFound(t, err, "object: ", "HeadObject of a missing key")
			_, _, err = getObject(t, &storagev1.GetObjectRequest{Bucket: b, Key: "missing"})
			wantNotFound(t, err, "object: ", "GetObject of a missing key")
		}},
		Scenario{Name: "content-md5", Description: "data that does not match content_md5 or the declared size is refused and leaves nothing behind", Run: func(t *T) {
			c := storageClient(t)
			b := newBucket(t, nil)
			data := []byte("hello, bucket")
			_, err := putObject(t, b, "k", data, -2, nil, md5hex([]byte("something else")))
			wantCode(t, err, connect.CodeInvalidArgument, "PutObject with a wrong content_md5")
			_, err = c.HeadObject(t.Context(), connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: b, Key: "k"}))
			wantNotFound(t, err, "object: ", "HeadObject after a refused put")
			_, err = putObject(t, b, "k", data, int64(len(data))+5, nil, "")
			if err == nil {
				t.Errorf("PutObject with fewer bytes than the declared size succeeded")
			}
			_, err = putObject(t, b, "k", data, -2, nil, md5hex(data))
			t.Must(err, "PutObject with the right content_md5")
		}},
		Scenario{Name: "ranges", Description: "ranges read the middle, clamp an end past the object, and refuse a start beyond it", Run: func(t *T) {
			b := newBucket(t, nil)
			data := payload(1000, 3)
			mustPut(t, b, "r", data)
			for _, tc := range []struct{ start, end uint64 }{{10, 19}, {0, 0}, {990, 5000}, {999, 999}} {
				info, got, err := getObject(t, &storagev1.GetObjectRequest{Bucket: b, Key: "r", HasRange: true, RangeStart: tc.start, RangeEnd: tc.end})
				t.Must(err, fmt.Sprintf("GetObject range %d-%d", tc.start, tc.end))
				want := data[tc.start:min(tc.end+1, uint64(len(data)))]
				if !bytes.Equal(got, want) {
					t.Errorf("range %d-%d returned %d bytes, want %d", tc.start, tc.end, len(got), len(want))
				}
				if info.Size != uint64(len(data)) {
					t.Errorf("range info size %d, want the whole object's %d", info.Size, len(data))
				}
			}
			_, _, err := getObject(t, &storagev1.GetObjectRequest{Bucket: b, Key: "r", HasRange: true, RangeStart: 1000, RangeEnd: 2000})
			wantCode(t, err, connect.CodeInvalidArgument, "GetObject with a range starting past the end")
		}},
		Scenario{Name: "if-match", Description: "if_match reads only the expected version", Run: func(t *T) {
			b := newBucket(t, nil)
			o := mustPut(t, b, "v", []byte("one"))
			_, got, err := getObject(t, &storagev1.GetObjectRequest{Bucket: b, Key: "v", IfMatch: o.Etag})
			t.Must(err, "GetObject if_match current etag")
			if string(got) != "one" {
				t.Errorf("if_match read %q", got)
			}
			_, _, err = getObject(t, &storagev1.GetObjectRequest{Bucket: b, Key: "v", IfMatch: `"` + o.Etag + `"`})
			t.Must(err, "GetObject if_match with a quoted etag")
			mustPut(t, b, "v", []byte("two"))
			_, _, err = getObject(t, &storagev1.GetObjectRequest{Bucket: b, Key: "v", IfMatch: o.Etag})
			wantCode(t, err, connect.CodeFailedPrecondition, "GetObject if_match an old etag")
		}},
		// Provider divergence (not skipped): filesystem-backed stores cannot hold an object and a prefix of the same name ("a" and "a/b").
		// MinIO accepts both puts and hides one from listings; SeaweedFS refuses the second with ExistingObjectIsFile. AWS S3 and R2 keep both.
		Scenario{Name: "list", Description: "listing is sorted by UTF-8 bytes, pages with max_keys and tokens without gaps or repeats, and rolls keys up into common prefixes", Run: func(t *T) {
			b := newBucket(t, nil)
			keys := []string{"a", "a/", "a/b", "a/b/c", "a/b/d", "a/c", "ab", "a-b", "b", "b/1", "b/2", "b/3/x", "c.txt", "d/e/f/g",
				"photos/2024/jan.jpg", "photos/2024/feb.jpg", "photos/2025/mar.jpg", "photos/cover.jpg", "z", "Z", "0",
				"é", "日本/語", "emoji/😀", "space here"}
			for _, k := range keys {
				mustPut(t, b, k, []byte(k))
			}
			want := slices.Clone(keys)
			slices.Sort(want)
			all, _, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b})
			if !slices.Equal(all, want) {
				t.Errorf("full listing\n got %q\nwant %q", all, want)
			}
			paged, _, pages := listAll(t, &storagev1.ListObjectsRequest{Bucket: b, MaxKeys: 7})
			if !slices.Equal(paged, want) || pages < 4 {
				t.Errorf("max_keys 7: %d pages\n got %q\nwant %q", pages, paged, want)
			}
			top, prefixes, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b, Delimiter: "/", MaxKeys: 3})
			if w := []string{"0", "Z", "a", "a-b", "ab", "b", "c.txt", "space here", "z", "é"}; !slices.Equal(top, w) {
				t.Errorf("delimiter listing objects\n got %q\nwant %q", top, w)
			}
			if w := []string{"a/", "b/", "d/", "emoji/", "photos/", "日本/"}; !slices.Equal(prefixes, w) {
				t.Errorf("delimiter listing common prefixes\n got %q\nwant %q", prefixes, w)
			}
			objs, prefixes, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b, Prefix: "photos/", Delimiter: "/"})
			if !slices.Equal(objs, []string{"photos/cover.jpg"}) || !slices.Equal(prefixes, []string{"photos/2024/", "photos/2025/"}) {
				t.Errorf("prefix photos/ with delimiter: objects %q prefixes %q", objs, prefixes)
			}
			after, _, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b, Prefix: "b", StartAfter: "b/1"})
			if !slices.Equal(after, []string{"b/2", "b/3/x"}) {
				t.Errorf("start_after b/1 in prefix b: %q", after)
			}
			none, _, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b, Prefix: "nothing-here/"})
			if len(none) != 0 {
				t.Errorf("listing a prefix with no keys: %q", none)
			}
		}},
		// Provider divergence (not skipped): MinIO hides "a/b" next to "a" (see list); SeaweedFS rewrites keys ("a//b"→"a/b", "/lead"→"lead", `\`→"/").
		Scenario{Name: "hostile-keys", Description: "keys like ../x, a//b, /lead and 1024-byte keys round trip and never appear outside their bucket", Run: func(t *T) {
			c := storageClient(t)
			b, other := newBucket(t, nil), newBucket(t, nil)
			local := caps(t).GetLocation() == "local"
			keys := []string{"../x", "../../etc/passwd", "a//b", "/lead", "..", ".", "a/./b", `back\slash`, "trailing/", "q?#%&=+ ;",
				strings.Repeat("k", 1024), strings.Repeat("é", 512), "a", "a/b"}
			var stored []string
			for _, k := range keys {
				data := []byte("v:" + k)
				if _, err := putObject(t, b, k, data, -2, nil, ""); err != nil {
					if !local && connect.CodeOf(err) == connect.CodeInvalidArgument {
						t.Logf("the provider refuses key %.40q: %v", k, err) // remote stores may limit keys; a local one may not
						continue
					}
					t.Errorf("PutObject %.40q: %v", k, err)
					continue
				}
				stored = append(stored, k)
				if _, got, err := getObject(t, &storagev1.GetObjectRequest{Bucket: b, Key: k}); err != nil || !bytes.Equal(got, data) {
					t.Errorf("GetObject %.40q: %v (read %q)", k, err, got)
				}
				_, err := c.HeadObject(t.Context(), connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: other, Key: k}))
				wantNotFound(t, err, "object: ", fmt.Sprintf("HeadObject %.40q in another bucket", k))
			}
			slices.Sort(stored)
			listed, _, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b})
			if !slices.Equal(listed, stored) {
				t.Errorf("listing after hostile puts\n got %.300q\nwant %.300q", listed, stored)
			}
			if leaked, _, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: other}); len(leaked) != 0 {
				t.Errorf("keys leaked into another bucket: %.300q", leaked)
			}
			for _, k := range []string{"", strings.Repeat("x", 1025)} {
				_, err := putObject(t, b, k, []byte("x"), -2, nil, "")
				wantCode(t, err, connect.CodeInvalidArgument, fmt.Sprintf("PutObject with key %.20q", k))
			}
		}},
		Scenario{Name: "delete", Description: "deletes are idempotent; DeleteObjects reports per key and never fails for a missing one", Run: func(t *T) {
			c := storageClient(t)
			b := newBucket(t, nil)
			for _, k := range []string{"x", "y", "z"} {
				mustPut(t, b, k, []byte(k))
			}
			for range 2 {
				_, err := c.DeleteObject(t.Context(), connect.NewRequest(&storagev1.DeleteObjectRequest{Bucket: b, Key: "x"}))
				t.Must(err, "DeleteObject (twice)")
			}
			_, err := c.DeleteObject(t.Context(), connect.NewRequest(&storagev1.DeleteObjectRequest{Bucket: b, Key: "never-existed"}))
			t.Must(err, "DeleteObject of a missing key")
			res, err := c.DeleteObjects(t.Context(), connect.NewRequest(&storagev1.DeleteObjectsRequest{Bucket: b, Keys: []string{"y", "missing", "z"}}))
			t.Must(err, "DeleteObjects")
			if len(res.Msg.Results) != 3 {
				t.Fatalf("DeleteObjects returned %d results for 3 keys", len(res.Msg.Results))
			}
			for _, r := range res.Msg.Results {
				if r.Error != "" {
					t.Errorf("DeleteObjects %q: %s", r.Key, r.Error)
				}
			}
			if left, _, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b}); len(left) != 0 {
				t.Errorf("objects left after deleting all: %q", left)
			}
		}},
		Scenario{Name: "copy", Description: "CopyObject within and across buckets keeps or replaces headers and honours if_match", Run: func(t *T) {
			c := storageClient(t)
			b, b2 := newBucket(t, nil), newBucket(t, nil)
			data := payload(100<<10, 5)
			src, err := putObject(t, b, "src", data, -2, &storagev1.ObjectHeaders{ContentType: "text/plain", Metadata: map[string]string{"k": "v"}}, "")
			t.Must(err, "PutObject")
			cp := func(dstBucket, dstKey string, replace bool, h *storagev1.ObjectHeaders, ifMatch string) (*storagev1.ObjectInfo, error) {
				res, err := c.CopyObject(t.Context(), connect.NewRequest(&storagev1.CopyObjectRequest{SrcBucket: b, SrcKey: "src",
					DstBucket: dstBucket, DstKey: dstKey, ReplaceHeaders: replace, Headers: h, IfMatch: ifMatch}))
				if err != nil {
					return nil, err
				}
				return res.Msg.Object, nil
			}
			_, err = cp(b, "same", false, nil, src.Etag)
			t.Must(err, "CopyObject in the same bucket")
			info, got := mustGet(t, b, "same")
			if !bytes.Equal(got, data) || info.ContentType != "text/plain" || info.Etag != src.Etag {
				t.Errorf("copy: %d bytes, type %q, etag %q; want the source's", len(got), info.ContentType, info.Etag)
			}
			if caps(t).GetUserMetadata() && info.Metadata["k"] != "v" {
				t.Errorf("copy without replace_headers lost user metadata: %v", info.Metadata)
			}
			_, err = cp(b2, "other/dst", true, &storagev1.ObjectHeaders{ContentType: "application/json", Metadata: map[string]string{"new": "1"}}, "")
			t.Must(err, "CopyObject across buckets with replace_headers")
			info, got = mustGet(t, b2, "other/dst")
			if !bytes.Equal(got, data) || info.ContentType != "application/json" || info.Metadata["k"] != "" {
				t.Errorf("replaced copy: %d bytes, type %q, metadata %v", len(got), info.ContentType, info.Metadata)
			}
			_, err = cp(b, "nope", false, nil, md5hex([]byte("other")))
			wantCode(t, err, connect.CodeFailedPrecondition, "CopyObject with a stale if_match")
			_, err = c.CopyObject(t.Context(), connect.NewRequest(&storagev1.CopyObjectRequest{SrcBucket: b, SrcKey: "missing", DstBucket: b, DstKey: "x"}))
			wantNotFound(t, err, "object: ", "CopyObject of a missing source")
			mustPut(t, b, "src", []byte("changed"))
			if _, got := mustGet(t, b, "same"); !bytes.Equal(got, data) {
				t.Errorf("overwriting the source changed its copy")
			}
		}},
		// Provider divergence (not skipped): MinIO lists multipart uploads only for an exact object key, so the unfiltered listing here is empty;
		// SeaweedFS 4.57 accepts completing an upload twice. AWS S3 and SeaweedFS list uploads by prefix as S3 specifies.
		Scenario{Name: "multipart", Description: "parts upload out of order and replace on re-upload, list with paging, complete with the S3 ETag; abort and size rules hold", Run: func(t *T) {
			c := storageClient(t)
			cp := caps(t)
			if !cp.GetMultipart() {
				t.Skipf("no multipart capability")
			}
			b := newBucket(t, nil)
			size := partSize(cp)
			p1, p2, p2b, p3 := payload(size, 1), payload(size, 2), payload(size, 22), payload(size/2+7, 3)
			id := createUpload(t, b, "big/file.bin", &storagev1.ObjectHeaders{ContentType: "application/x-test", Metadata: map[string]string{"m": "1"}})
			etags := map[uint32]string{}
			for _, p := range []struct {
				n    uint32
				data []byte
			}{{3, p3}, {1, p1}, {2, p2}, {2, p2b}} {
				e, err := uploadPart(t, b, "big/file.bin", id, p.n, p.data)
				t.Must(err, fmt.Sprintf("UploadPart %d", p.n))
				if e != md5hex(p.data) {
					t.Errorf("part %d etag %q, want its MD5 %q", p.n, e, md5hex(p.data))
				}
				etags[p.n] = e
			}
			_, err := uploadPart(t, b, "big/file.bin", id, 10001, []byte("x"))
			wantCode(t, err, connect.CodeInvalidArgument, "UploadPart number 10001")
			lp, err := c.ListParts(t.Context(), connect.NewRequest(&storagev1.ListPartsRequest{Bucket: b, Key: "big/file.bin", UploadId: id, MaxParts: 2}))
			t.Must(err, "ListParts")
			if ps := lp.Msg.Parts; len(ps) != 2 || ps[0].PartNumber != 1 || ps[1].PartNumber != 2 || !lp.Msg.Truncated || ps[1].Etag != md5hex(p2b) || ps[1].Size != uint64(size) {
				t.Errorf("ListParts page 1 = %v truncated %v; want parts 1 and 2 (re-uploaded) and more", ps, lp.Msg.Truncated)
			}
			lp, err = c.ListParts(t.Context(), connect.NewRequest(&storagev1.ListPartsRequest{Bucket: b, Key: "big/file.bin", UploadId: id, MaxParts: 2, PartNumberMarker: lp.Msg.NextPartNumberMarker}))
			t.Must(err, "ListParts page 2")
			if ps := lp.Msg.Parts; len(ps) != 1 || ps[0].PartNumber != 3 || lp.Msg.Truncated {
				t.Errorf("ListParts page 2 = %v truncated %v; want part 3 only", ps, lp.Msg.Truncated)
			}
			lu, err := c.ListMultipartUploads(t.Context(), connect.NewRequest(&storagev1.ListMultipartUploadsRequest{Bucket: b, Prefix: "big/"}))
			t.Must(err, "ListMultipartUploads")
			if len(lu.Msg.Uploads) != 1 || lu.Msg.Uploads[0].UploadId != id || lu.Msg.Uploads[0].Key != "big/file.bin" {
				t.Errorf("ListMultipartUploads = %v, want just %s", lu.Msg.Uploads, id)
			}
			complete := func(parts ...uint32) (*storagev1.ObjectInfo, error) {
				var cps []*storagev1.CompletedPart
				for _, n := range parts {
					cps = append(cps, &storagev1.CompletedPart{PartNumber: n, Etag: `"` + etags[n] + `"`})
				}
				res, err := c.CompleteMultipartUpload(t.Context(), connect.NewRequest(&storagev1.CompleteMultipartUploadRequest{Bucket: b, Key: "big/file.bin", UploadId: id, Parts: cps}))
				if err != nil {
					return nil, err
				}
				return res.Msg.Object, nil
			}
			_, err = complete(2, 1, 3)
			wantCode(t, err, connect.CodeInvalidArgument, "CompleteMultipartUpload with parts out of order")
			obj, err := complete(1, 2, 3)
			t.Must(err, "CompleteMultipartUpload")
			sums := md5.New() //nolint:gosec // S3 ETag
			for _, p := range [][]byte{p1, p2b, p3} {
				s := md5.Sum(p) //nolint:gosec // S3 ETag
				sums.Write(s[:])
			}
			wantETag := hex.EncodeToString(sums.Sum(nil)) + "-3"
			if obj.Etag != wantETag {
				t.Errorf("multipart etag %q, want %q", obj.Etag, wantETag)
			}
			info, got := mustGet(t, b, "big/file.bin")
			if want := slices.Concat(p1, p2b, p3); !bytes.Equal(got, want) || info.Size != uint64(len(want)) {
				t.Errorf("completed object: %d bytes, want %d (parts 1, re-uploaded 2, 3)", len(got), len(want))
			}
			if info.Etag != wantETag || info.ContentType != "application/x-test" {
				t.Errorf("completed object etag %q type %q", info.Etag, info.ContentType)
			}
			if info.Parts != 0 && info.Parts != 3 {
				t.Errorf("completed object parts %d, want 3 (or 0 if the store does not say)", info.Parts)
			}
			_, err = complete(1, 2, 3)
			wantNotFound(t, err, "upload: ", "completing an upload twice")
			lu, err = c.ListMultipartUploads(t.Context(), connect.NewRequest(&storagev1.ListMultipartUploadsRequest{Bucket: b}))
			t.Must(err, "ListMultipartUploads after complete")
			if len(lu.Msg.Uploads) != 0 {
				t.Errorf("uploads left after complete: %v", lu.Msg.Uploads)
			}

			ab := createUpload(t, b, "aborted", nil)
			_, err = uploadPart(t, b, "aborted", ab, 1, []byte("part"))
			t.Must(err, "UploadPart")
			for range 2 {
				_, err = c.AbortMultipartUpload(t.Context(), connect.NewRequest(&storagev1.AbortMultipartUploadRequest{Bucket: b, Key: "aborted", UploadId: ab}))
				t.Must(err, "AbortMultipartUpload (twice)")
			}
			_, err = c.ListParts(t.Context(), connect.NewRequest(&storagev1.ListPartsRequest{Bucket: b, Key: "aborted", UploadId: ab}))
			wantNotFound(t, err, "upload: ", "ListParts of an aborted upload")
			_, err = uploadPart(t, b, "aborted", ab, 2, []byte("late"))
			wantNotFound(t, err, "upload: ", "UploadPart to an aborted upload")

			if cp.GetMinPartBytes() > 0 {
				small := createUpload(t, b, "small", nil)
				e1, err := uploadPart(t, b, "small", small, 1, []byte("tiny-1"))
				t.Must(err, "UploadPart small 1")
				e2, err := uploadPart(t, b, "small", small, 2, []byte("tiny-2"))
				t.Must(err, "UploadPart small 2")
				_, err = c.CompleteMultipartUpload(t.Context(), connect.NewRequest(&storagev1.CompleteMultipartUploadRequest{Bucket: b, Key: "small", UploadId: small,
					Parts: []*storagev1.CompletedPart{{PartNumber: 1, Etag: e1}, {PartNumber: 2, Etag: e2}}}))
				wantCode(t, err, connect.CodeInvalidArgument, "CompleteMultipartUpload with a non-last part under min_part_bytes")
			}
		}},
		// Provider divergence (not skipped): fails on MinIO, which lists multipart uploads only by exact key (see multipart).
		Scenario{Name: "multipart-paging", Description: "ListMultipartUploads pages by key and upload id markers", Run: func(t *T) {
			c := storageClient(t)
			if !caps(t).GetMultipart() {
				t.Skipf("no multipart capability")
			}
			b := newBucket(t, nil)
			want := []string{}
			for _, k := range []string{"u/a", "u/a", "u/b", "u/c", "v/d"} {
				id := createUpload(t, b, k, nil)
				if strings.HasPrefix(k, "u/") {
					want = append(want, k+"#"+id)
				}
			}
			slices.Sort(want) // key, then (time-ordered) id within a key
			var got []string
			req := &storagev1.ListMultipartUploadsRequest{Bucket: b, Prefix: "u/", MaxUploads: 2}
			for range 10 {
				res, err := c.ListMultipartUploads(t.Context(), connect.NewRequest(req))
				t.Must(err, "ListMultipartUploads")
				if len(res.Msg.Uploads) > 2 {
					t.Errorf("page has %d uploads, over max_uploads 2", len(res.Msg.Uploads))
				}
				for _, u := range res.Msg.Uploads {
					got = append(got, u.Key+"#"+u.UploadId)
				}
				if !res.Msg.Truncated {
					break
				}
				req.KeyMarker, req.UploadIdMarker = res.Msg.NextKeyMarker, res.Msg.NextUploadIdMarker
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("paged uploads\n got %q\nwant %q", got, want)
			}
		}},
		// Provider divergence (not skipped): in sharedBucket mode on MinIO the unfinished upload is not counted (prefix-filtered ListMultipartUploads is empty).
		Scenario{Name: "usage", Description: "BucketUsage counts objects, bytes and unfinished uploads", Run: func(t *T) {
			c := storageClient(t)
			b := newBucket(t, nil)
			mustPut(t, b, "one", payload(1000, 1))
			mustPut(t, b, "dir/two", payload(2345, 2))
			mustPut(t, b, "dir/three", nil)
			if caps(t).GetMultipart() {
				id := createUpload(t, b, "pending", nil)
				_, err := uploadPart(t, b, "pending", id, 1, payload(500, 3))
				t.Must(err, "UploadPart")
			}
			u, err := c.BucketUsage(t.Context(), connect.NewRequest(&storagev1.BucketUsageRequest{Bucket: b}))
			t.Must(err, "BucketUsage")
			if u.Msg.Objects != 3 || u.Msg.Bytes != 3345 || u.Msg.MeasuredAtMs == 0 {
				t.Errorf("usage objects %d bytes %d measured %d, want 3, 3345 and a time", u.Msg.Objects, u.Msg.Bytes, u.Msg.MeasuredAtMs)
			}
			if caps(t).GetMultipart() && u.Msg.Uploads != 1 {
				t.Errorf("usage uploads %d, want 1", u.Msg.Uploads)
			}
			_, err = c.BucketUsage(t.Context(), connect.NewRequest(&storagev1.BucketUsageRequest{Bucket: bucketName()}))
			wantNotFound(t, err, "bucket: ", "BucketUsage of a missing bucket")
		}},
		Scenario{Name: "survive-restart", Description: "buckets, objects and unfinished uploads survive a restart of the component", Run: func(t *T) {
			b := newBucket(t, map[string]string{"kild/conformance": "restart"})
			data := payload(70<<10, 4)
			mustPut(t, b, "kept/obj", data)
			var id string
			if caps(t).GetMultipart() {
				id = createUpload(t, b, "kept/upload", nil)
				_, err := uploadPart(t, b, "kept/upload", id, 1, []byte("part one"))
				t.Must(err, "UploadPart")
			}
			t.Restart()
			c := storageClient(t)
			g, err := c.GetBucket(t.Context(), connect.NewRequest(&storagev1.GetBucketRequest{Bucket: b}))
			t.Must(err, "GetBucket after restart")
			if g.Msg.Bucket.Labels["kild/conformance"] != "restart" {
				t.Errorf("labels after restart: %v", g.Msg.Bucket.Labels)
			}
			if _, got := mustGet(t, b, "kept/obj"); !bytes.Equal(got, data) {
				t.Errorf("object after restart: %d bytes, want %d", len(got), len(data))
			}
			if keys, _, _ := listAll(t, &storagev1.ListObjectsRequest{Bucket: b}); !slices.Equal(keys, []string{"kept/obj"}) {
				t.Errorf("listing after restart: %q", keys)
			}
			if id != "" {
				lp, err := c.ListParts(t.Context(), connect.NewRequest(&storagev1.ListPartsRequest{Bucket: b, Key: "kept/upload", UploadId: id}))
				t.Must(err, "ListParts after restart")
				if len(lp.Msg.Parts) != 1 {
					t.Errorf("parts after restart: %v", lp.Msg.Parts)
				}
			}
		}},
	)
}
