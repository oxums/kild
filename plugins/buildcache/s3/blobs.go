package s3

// Tool cache blobs (D206) in the bucket, beside the build caches:
// <prefix without its slash>-tools/<workspace>/<project>/<tool>/<scope>/<sha256 of the key>.
// An upload is spooled to a temporary file first (counted, hashed and
// limited there), then sent with its SHA-256 as x-amz-content-sha256, so S3
// stores the whole blob or nothing; a PutObject is atomic, and two writers
// of one key leave the last whole one. The key, hash and meta ride in user
// metadata. S3 cannot record reads, so pruning orders by the last write
// (LastModified).

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/plugins/buildcache/internal/blobs"
)

// maxPut is S3's largest single PutObject (multipart uploads are not used).
const maxPut = 5 << 30

const (
	hdrSHA     = "X-Amz-Meta-Kild-Sha256"
	hdrKey     = "X-Amz-Meta-Kild-Key"
	hdrMeta    = "X-Amz-Meta-Kild-Meta"
	hdrCreated = "X-Amz-Meta-Kild-Created"
)

func (c *cache) BlobStat(ctx context.Context, req *connect.Request[buildcachev1.BlobStatRequest]) (*connect.Response[buildcachev1.BlobStatResponse], error) {
	return blobs.Stat(c.blobBackend(ctx), req)
}

func (c *cache) BlobGet(ctx context.Context, req *connect.Request[buildcachev1.BlobGetRequest], stream *connect.ServerStream[buildcachev1.BlobGetResponse]) error {
	return blobs.Get(ctx, c.blobBackend(ctx), req, stream)
}

func (c *cache) BlobPut(ctx context.Context, stream *connect.ClientStream[buildcachev1.BlobPutRequest]) (*connect.Response[buildcachev1.BlobPutResponse], error) {
	return blobs.Put(c.blobBackend(ctx), stream, maxPut)
}

func (c *cache) BlobDelete(ctx context.Context, req *connect.Request[buildcachev1.BlobDeleteRequest]) (*connect.Response[buildcachev1.BlobDeleteResponse], error) {
	return blobs.Delete(c.blobBackend(ctx), req)
}

// bucketBlobs is blobs.Backend over the bucket, for one call.
type bucketBlobs struct {
	ctx    context.Context
	cfg    Config
	cl     *client
	tmpDir string
}

func (c *cache) blobBackend(ctx context.Context) *bucketBlobs {
	cfg, cl := c.get()
	return &bucketBlobs{ctx: ctx, cfg: cfg, cl: cl, tmpDir: c.env.StateDir}
}

func (b *bucketBlobs) ready() error {
	if b.cl == nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("bc/s3 is not configured yet"))
	}
	return nil
}

func (b *bucketBlobs) root() string {
	return strings.TrimSuffix(b.cfg.Prefix, "/") + "-tools/"
}

func (b *bucketBlobs) objectKey(k *buildcachev1.BlobKey) string {
	return b.root() + strings.Join([]string{blobs.Seg(k.WorkspaceId), blobs.Seg(k.ProjectId), blobs.Seg(k.Tool), blobs.Seg(k.Scope), blobs.KeyHash(k.Key)}, "/")
}

func (b *bucketBlobs) notFound(err error) bool {
	var e *s3Error
	return errors.As(err, &e) && (e.Code == "NoSuchKey" || e.Status == http.StatusNotFound && e.Code != "NoSuchBucket")
}

func infoFrom(h http.Header, size int64, mod time.Time) *buildcachev1.BlobInfo {
	in := &buildcachev1.BlobInfo{Size: uint64(max(size, 0)), Sha256: h.Get(hdrSHA), LastUsedMs: mod.UnixMilli()}
	in.CreatedMs, _ = strconv.ParseInt(h.Get(hdrCreated), 10, 64)
	if raw, err := base64.StdEncoding.DecodeString(h.Get(hdrMeta)); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &in.Meta) // damaged meta only loses the tool's extras
	}
	return in
}

func lastModified(h http.Header) time.Time {
	t, err := http.ParseTime(h.Get("Last-Modified"))
	if err != nil {
		return time.Now()
	}
	return t
}

func (b *bucketBlobs) Stat(k *buildcachev1.BlobKey) (*buildcachev1.BlobStatResponse, error) {
	if err := b.ready(); err != nil {
		return nil, err
	}
	if err := blobs.ValidPrefix(k); err != nil {
		return nil, err
	}
	if k.Key == "" {
		objs, err := b.list(k)
		if err != nil {
			return nil, err
		}
		res := &buildcachev1.BlobStatResponse{}
		for _, o := range objs {
			res.Bytes += uint64(max(o.Size, 0))
			res.Entries++
			res.LastUsedMs = max(res.LastUsedMs, o.LastModified.UnixMilli())
		}
		res.Found = res.Entries > 0
		return res, nil
	}
	if err := blobs.ValidKey(k.Key); err != nil {
		return nil, err
	}
	res, err := b.cl.send(b.ctx, b.cl.hc, http.MethodHead, b.objectKey(k), nil, http.NoBody, 0, sha256Hex(nil), nil)
	if b.notFound(err) {
		return &buildcachev1.BlobStatResponse{}, nil
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, b.cl.explain("look up a tool cache blob", err))
	}
	drain(res)
	in := infoFrom(res.Header, res.ContentLength, lastModified(res.Header))
	return &buildcachev1.BlobStatResponse{Found: true, Info: in, Bytes: in.Size, Entries: 1, LastUsedMs: in.LastUsedMs}, nil
}

// checked reads a body and fails at its end when the length or the hash is off.
type checked struct {
	body io.ReadCloser
	h    hash.Hash
	n    int64
	want int64
	sha  string
}

func (r *checked) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.h.Write(p[:n])
	r.n += int64(n)
	if errors.Is(err, io.EOF) {
		if r.n != r.want || r.sha != "" && hex.EncodeToString(r.h.Sum(nil)) != r.sha {
			return n, errors.New("the blob read from S3 is incomplete or damaged (its length or SHA-256 does not match)")
		}
	}
	return n, err
}

func (r *checked) Close() error { return r.body.Close() }

func (b *bucketBlobs) Open(k *buildcachev1.BlobKey) (*buildcachev1.BlobInfo, io.ReadCloser, error) {
	if err := b.ready(); err != nil {
		return nil, nil, err
	}
	if err := blobs.ValidPrefix(k); err != nil {
		return nil, nil, err
	}
	if err := blobs.ValidKey(k.Key); err != nil {
		return nil, nil, err
	}
	res, err := b.cl.send(b.ctx, b.cl.stream, http.MethodGet, b.objectKey(k), nil, http.NoBody, 0, sha256Hex(nil), nil)
	if b.notFound(err) {
		return nil, nil, blobs.ErrNotFound
	}
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeUnavailable, b.cl.explain("read a tool cache blob", err))
	}
	in := infoFrom(res.Header, res.ContentLength, lastModified(res.Header))
	return in, &checked{body: res.Body, h: sha256.New(), want: res.ContentLength, sha: in.Sha256}, nil
}

func (b *bucketBlobs) Put(h *buildcachev1.BlobPutHeader, body io.Reader, limit uint64) (*buildcachev1.BlobInfo, error) {
	if err := b.ready(); err != nil {
		return nil, err
	}
	k := h.GetKey()
	if err := blobs.ValidPrefix(k); err != nil {
		return nil, err
	}
	if err := blobs.ValidKey(k.GetKey()); err != nil {
		return nil, err
	}
	// Spool, so nothing reaches the bucket until the whole body is here and checked.
	spool, err := blobs.New(b.spoolDir())
	if err != nil {
		return nil, err
	}
	spool.Fsync = false // a crash loses the spool, never a blob
	// The clock alone repeats on Windows: two uploads would share a spool file.
	sk := &buildcachev1.BlobKey{WorkspaceId: "spool", Tool: "s3", Key: fmt.Sprintf("u%d-%d", time.Now().UnixNano(), spoolSeq.Add(1))}
	in, err := spool.Put(&buildcachev1.BlobPutHeader{Key: sk, Size: h.Size, Sha256: h.Sha256, Meta: h.Meta}, body, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = spool.Delete(sk, 0, 0) }()
	_, r, err := spool.Open(sk)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	hdr := http.Header{hdrSHA: {in.Sha256}, hdrKey: {k.Key}, hdrCreated: {strconv.FormatInt(time.Now().UnixMilli(), 10)}, "Content-Type": {"application/octet-stream"}}
	if len(h.Meta) > 0 {
		raw, _ := json.Marshal(h.Meta)
		hdr[hdrMeta] = []string{base64.StdEncoding.EncodeToString(raw)}
	}
	res, err := b.cl.send(b.ctx, b.cl.stream, http.MethodPut, b.objectKey(k), nil, r, int64(in.Size), in.Sha256, hdr) //nolint:gosec // bounded by maxPut
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, b.cl.explain("write a tool cache blob", err))
	}
	drain(res)
	in.Meta, in.CreatedMs, in.LastUsedMs = h.Meta, time.Now().UnixMilli(), time.Now().UnixMilli()
	return in, nil
}

// spoolSeq tells apart uploads that start in the same clock tick.
var spoolSeq atomic.Uint64

func (b *bucketBlobs) spoolDir() string {
	if b.tmpDir != "" {
		return b.tmpDir + string(os.PathSeparator) + "spool"
	}
	return os.TempDir() + string(os.PathSeparator) + "kild-bc-s3-spool"
}

// list returns the blob objects under k's prefix (empty fields widen), oldest write first.
func (b *bucketBlobs) list(k *buildcachev1.BlobKey) ([]object, error) {
	fields := []string{k.WorkspaceId, k.ProjectId, k.Tool, k.Scope}
	prefix := b.root()
	for _, v := range fields { // narrow the listing while the leading fields are set
		if v == "" {
			break
		}
		prefix += blobs.Seg(v) + "/"
	}
	objs, err := b.cl.list(b.ctx, prefix)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	out := objs[:0]
	for _, o := range objs {
		parts := strings.Split(strings.TrimPrefix(o.Key, b.root()), "/")
		if len(parts) != 5 {
			continue
		}
		ok := true
		for i, v := range fields {
			ok = ok && (v == "" || parts[i] == blobs.Seg(v))
		}
		if ok {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastModified.Before(out[j].LastModified) || out[i].LastModified.Equal(out[j].LastModified) && out[i].Key < out[j].Key
	})
	return out, nil
}

func (b *bucketBlobs) Delete(k *buildcachev1.BlobKey, maxBytes uint64, maxAge time.Duration) (*buildcachev1.BlobDeleteResponse, error) {
	if err := b.ready(); err != nil {
		return nil, err
	}
	if err := blobs.ValidPrefix(k); err != nil {
		return nil, err
	}
	res := &buildcachev1.BlobDeleteResponse{}
	if k.Key != "" {
		st, err := b.Stat(k)
		if err != nil || !st.Found {
			return res, err
		}
		if err := b.cl.deleteKeys(b.ctx, []string{b.objectKey(k)}); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		res.FreedBytes, res.Removed = st.Bytes, 1
		return res, nil
	}
	objs, err := b.list(k)
	if err != nil {
		return nil, err
	}
	var total uint64
	for _, o := range objs {
		total += uint64(max(o.Size, 0))
	}
	now := time.Now()
	var keys []string
	for _, o := range objs { // oldest write first
		if maxBytes > 0 || maxAge > 0 {
			old := maxAge > 0 && now.Sub(o.LastModified) > maxAge
			over := maxBytes > 0 && total > maxBytes
			if !old && !over {
				break
			}
		}
		n := uint64(max(o.Size, 0))
		keys = append(keys, o.Key)
		total -= n
		res.FreedBytes += n
		res.Removed++
	}
	if err := b.cl.deleteKeys(b.ctx, keys); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return res, nil
}
