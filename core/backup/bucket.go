package backup

// Kind "bucket": backups in a Kild bucket, through a storage component's
// kild.storage.v1 contract (proto/kild/storage/v1/storage.proto).

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// Defaults for bucket destinations; the server overrides them from settings.
var (
	// DefaultBucketChunkSize is the bytes per data message on PutObject and
	// UploadPart streams (the contract's storage.stream.chunk_bytes).
	DefaultBucketChunkSize = 1 << 20
	// DefaultBucketPartSize is the part size for unknown-length uploads to a
	// component that supports multipart; raised to its min_part_bytes.
	DefaultBucketPartSize int64 = 16 << 20
	// DefaultBucketAbortTimeout bounds aborting a failed multipart upload
	// (it runs even after the backup's context is cancelled).
	DefaultBucketAbortTimeout = 60 * time.Second
)

type bucketConfig struct {
	InstanceID string `json:"instanceId"`
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
}

type bucketDest struct {
	c        storagev1connect.StorageServiceClient
	instance string
	bucket   string
	prefix   string

	mu      sync.Mutex
	ensured bool
}

func init() { RegisterKind(KindBucket, openBucket) }

func openBucket(_ context.Context, env OpenEnv, raw json.RawMessage) (Destination, error) {
	var c bucketConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, problemf("bucket_config", "The bucket destination's config is not valid JSON", err.Error(),
			`Fix the config, e.g. {"instanceId":"<storage component instance id>","bucket":"kild-backups"}.`, err)
	}
	if c.InstanceID == "" || c.Bucket == "" {
		return nil, problemf("bucket_config", "The bucket destination is not configured correctly", "instanceId or bucket is empty.",
			`Set "instanceId" to a storage component instance (Settings → Components) and "bucket" to the bucket name to use.`, nil)
	}
	prefix, err := normPrefix(c.Prefix)
	if err != nil {
		return nil, problemf("bucket_config", "The bucket destination is not configured correctly",
			fmt.Sprintf("The prefix %q is not a clean key path.", c.Prefix), `Use a prefix like "kild-backups/" (no "..", "." or empty segments).`, err)
	}
	if env.Storage == nil {
		return nil, problemf("bucket_no_storage", "Bucket destinations are not available on this server",
			"They store backups through a storage component, and this server runs no component host.",
			"Add a storage component in Settings → Components, or use a destination of kind s3 or local.", nil)
	}
	client, err := env.Storage(c.InstanceID)
	if err != nil || client == nil {
		return nil, problemf("bucket_unreachable", fmt.Sprintf("Cannot reach storage component %q", c.InstanceID),
			fmt.Sprintf("The component host could not connect to it (%v).", err),
			fmt.Sprintf("Check that the instance %s exists and is running in Settings → Components, or pick another instanceId.", c.InstanceID), err)
	}
	return &bucketDest{c: client, instance: c.InstanceID, bucket: c.Bucket, prefix: prefix}, nil
}

func (d *bucketDest) key(key string) (string, error) {
	k, err := cleanKey(key)
	if err != nil {
		return "", err
	}
	return d.prefix + k, nil
}

// notFound reports a NotFound error whose message starts with what ("bucket", "object", "upload").
func notFound(err error, what string) bool {
	var ce *connect.Error
	return errors.As(err, &ce) && ce.Code() == connect.CodeNotFound && strings.HasPrefix(ce.Message(), what+":")
}

func (d *bucketDest) explain(op, key string, err error) error {
	if err == nil {
		return nil
	}
	var p *Problem
	if errors.As(err, &p) || errors.Is(err, errSource) || errors.Is(err, context.Canceled) {
		return err
	}
	if notFound(err, "object") || (notFound(err, "bucket") && (op == "download" || op == "stat")) {
		return fmt.Errorf("%w: %s", ErrObjectNotFound, key)
	}
	what := fmt.Sprintf("Could not %s %s in bucket %s (storage component %s)", op, key, d.bucket, d.instance)
	msg := err.Error()
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		return problemf("bucket_unavailable", what, "The storage component did not answer: "+msg+".",
			fmt.Sprintf("Check that instance %s is running and healthy in Settings → Components, then run the backup again.", d.instance), err)
	case connect.CodeResourceExhausted:
		return problemf("bucket_full", what, "The storage component is out of space or over its quota: "+msg+".",
			"Free space on the component's storage or raise its quota, or prune old backups (lower the retention).", err)
	case connect.CodePermissionDenied, connect.CodeUnauthenticated:
		return problemf("bucket_denied", what, "The storage component refused the request: "+msg+".",
			fmt.Sprintf("Check the component's credentials and settings for instance %s in Settings → Components.", d.instance), err)
	case connect.CodeUnimplemented:
		return problemf("bucket_unsupported", what, "The storage component does not implement this operation: "+msg+".",
			"Update the storage component, or use a destination of kind s3 or local.", err)
	case connect.CodeNotFound:
		return problemf("bucket_missing", what, "The storage component has no such bucket or upload: "+msg+".",
			"Run the backup again (the bucket is created on the next upload), or fix \"bucket\" in the destination.", err)
	}
	return problemf("bucket_error", what, msg+".",
		fmt.Sprintf("Check the logs of storage component %s, fix the cause and run the backup again.", d.instance), err)
}

// ensureBucket creates the bucket once, on the first Put, if it is missing.
func (d *bucketDest) ensureBucket(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ensured {
		return nil
	}
	_, err := d.c.GetBucket(ctx, connect.NewRequest(&storagev1.GetBucketRequest{Bucket: d.bucket}))
	if notFound(err, "bucket") {
		_, err = d.c.CreateBucket(ctx, connect.NewRequest(&storagev1.CreateBucketRequest{Spec: &storagev1.BucketSpec{Bucket: d.bucket}}))
	}
	if err != nil {
		return d.explain("create bucket", d.bucket, err)
	}
	d.ensured = true
	return nil
}

// sendChunks reads src in len(buf) pieces and sends each; source failures
// are wrapped in errSource.
func sendChunks(src io.Reader, buf []byte, send func([]byte) error) (int64, error) {
	var total int64
	for {
		n, err := io.ReadFull(src, buf)
		if n > 0 {
			if serr := send(buf[:n]); serr != nil {
				return total, serr
			}
			total += int64(n)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return total, nil
		}
		if err != nil {
			return total, fmt.Errorf("%w: %w", errSource, err)
		}
	}
}

func (d *bucketDest) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	k, err := d.key(key)
	if err != nil {
		return err
	}
	if err := d.ensureBucket(ctx); err != nil {
		return err
	}
	chunk := max(DefaultBucketChunkSize, 1)
	if size < 0 {
		br := bufio.NewReaderSize(r, chunk)
		head, perr := br.Peek(chunk)
		switch {
		case errors.Is(perr, io.EOF): // fits in one chunk: a plain put of known size
			return d.explain("upload", k, d.putStream(ctx, k, br, int64(len(head)), chunk))
		case perr != nil:
			return fmt.Errorf("%w: %w", errSource, perr)
		}
		caps, cerr := d.c.GetCapabilities(ctx, connect.NewRequest(&storagev1.GetCapabilitiesRequest{}))
		if cerr == nil && caps.Msg.GetCapabilities().GetMultipart() {
			partSize := max(DefaultBucketPartSize, int64(caps.Msg.GetCapabilities().GetMinPartBytes()), 1)
			return d.explain("upload", k, d.putParts(ctx, k, br, partSize, chunk))
		}
		r = br
	}
	return d.explain("upload", k, d.putStream(ctx, k, r, size, chunk))
}

func (d *bucketDest) putStream(ctx context.Context, key string, r io.Reader, size int64, chunk int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := d.c.PutObject(ctx)
	send := func(m *storagev1.PutObjectRequest) error {
		if err := s.Send(m); err != nil {
			if _, rerr := s.CloseAndReceive(); rerr != nil {
				return rerr // the real error; Send only says the stream ended
			}
			return err
		}
		return nil
	}
	if err := send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Header{Header: &storagev1.PutObjectHeader{
		Bucket: d.bucket, Key: key, Size: size, Headers: &storagev1.ObjectHeaders{ContentType: "application/octet-stream"}}}}); err != nil {
		return err
	}
	src := r
	if size >= 0 {
		src = io.LimitReader(r, size)
	}
	n, err := sendChunks(src, make([]byte, chunk), func(b []byte) error {
		return send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Chunk{Chunk: b}})
	})
	if err == nil && size >= 0 && n != size {
		err = fmt.Errorf("%w: it ended after %d of %d bytes", errSource, n, size)
	}
	if err != nil {
		cancel() // never let the component commit a partial object
		return err
	}
	_, err = s.CloseAndReceive()
	return err
}

// putParts streams an unknown-length body as a multipart upload; parts are
// streamed chunk by chunk (one chunk buffered), and any failure aborts.
func (d *bucketDest) putParts(ctx context.Context, key string, br *bufio.Reader, partSize int64, chunk int) error {
	cr, err := d.c.CreateMultipartUpload(ctx, connect.NewRequest(&storagev1.CreateMultipartUploadRequest{
		Bucket: d.bucket, Key: key, Headers: &storagev1.ObjectHeaders{ContentType: "application/octet-stream"}}))
	if err != nil {
		return err
	}
	id := cr.Msg.GetUploadId()
	done := false
	defer func() {
		if !done {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultBucketAbortTimeout)
			defer cancel()
			_, _ = d.c.AbortMultipartUpload(actx, connect.NewRequest(&storagev1.AbortMultipartUploadRequest{Bucket: d.bucket, Key: key, UploadId: id}))
		}
	}()
	buf := make([]byte, chunk)
	var parts []*storagev1.CompletedPart
	for num := uint32(1); ; num++ {
		if _, err := br.Peek(1); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("%w: %w", errSource, err)
		}
		if num > s3MaxParts {
			return problemf("bucket_too_large", "The backup is too large for the storage component's multipart upload",
				fmt.Sprintf("At most %d parts of %d bytes fit.", s3MaxParts, partSize),
				"Raise the bucket destination part size setting, e.g. to 67108864 (64 MiB).", nil)
		}
		etag, err := d.uploadPart(ctx, key, id, num, io.LimitReader(br, partSize), buf)
		if err != nil {
			return err
		}
		parts = append(parts, &storagev1.CompletedPart{PartNumber: num, Etag: etag})
	}
	if _, err := d.c.CompleteMultipartUpload(ctx, connect.NewRequest(&storagev1.CompleteMultipartUploadRequest{
		Bucket: d.bucket, Key: key, UploadId: id, Parts: parts})); err != nil {
		return err
	}
	done = true
	return nil
}

func (d *bucketDest) uploadPart(ctx context.Context, key, id string, num uint32, src io.Reader, buf []byte) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := d.c.UploadPart(ctx)
	send := func(m *storagev1.UploadPartRequest) error {
		if err := s.Send(m); err != nil {
			if _, rerr := s.CloseAndReceive(); rerr != nil {
				return rerr
			}
			return err
		}
		return nil
	}
	if err := send(&storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Header{Header: &storagev1.UploadPartHeader{
		Bucket: d.bucket, Key: key, UploadId: id, PartNumber: num, Size: -1}}}); err != nil {
		return "", err
	}
	if _, err := sendChunks(src, buf, func(b []byte) error {
		return send(&storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Chunk{Chunk: b}})
	}); err != nil {
		return "", err
	}
	res, err := s.CloseAndReceive()
	if err != nil {
		return "", err
	}
	return res.Msg.GetEtag(), nil
}

func (d *bucketDest) Get(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	k, err := d.key(key)
	if err != nil {
		return nil, err
	}
	if length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	req := &storagev1.GetObjectRequest{Bucket: d.bucket, Key: k}
	if off > 0 || length > 0 {
		req.HasRange, req.RangeStart, req.RangeEnd = true, uint64(off), math.MaxUint64 // end clamps to the last byte
		if length > 0 {
			req.RangeEnd = uint64(off + length - 1)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	s, err := d.c.GetObject(ctx, connect.NewRequest(req))
	if err != nil {
		cancel()
		return nil, d.explain("download", k, err)
	}
	br := &bucketReader{s: s, cancel: cancel, d: d, key: k}
	if !s.Receive() { // the first message (info) carries open errors
		err := s.Err()
		_ = br.Close()
		if err == nil {
			err = errors.New("the stream ended before the object info")
		}
		return nil, d.explain("download", k, err)
	}
	br.pending = s.Msg().GetChunk()
	return br, nil
}

type bucketReader struct {
	s       *connect.ServerStreamForClient[storagev1.GetObjectResponse]
	cancel  context.CancelFunc
	pending []byte
	d       *bucketDest
	key     string
}

func (r *bucketReader) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		if !r.s.Receive() {
			if err := r.s.Err(); err != nil {
				return 0, r.d.explain("download", r.key, err)
			}
			return 0, io.EOF
		}
		r.pending = r.s.Msg().GetChunk()
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *bucketReader) Close() error {
	r.cancel()
	_ = r.s.Close()
	return nil
}

func (d *bucketDest) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	k, err := d.key(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	res, err := d.c.HeadObject(ctx, connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: d.bucket, Key: k}))
	if err != nil {
		return ObjectInfo{}, d.explain("stat", k, err)
	}
	o := res.Msg.GetObject()
	return ObjectInfo{Key: strings.TrimPrefix(k, d.prefix), Size: int64(o.GetSize()), ModTime: time.UnixMilli(o.GetLastModifiedMs()).UTC()}, nil
}

func (d *bucketDest) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	p, err := listPrefix(prefix)
	if err != nil {
		return nil, err
	}
	var out []ObjectInfo
	token := ""
	for {
		res, err := d.c.ListObjects(ctx, connect.NewRequest(&storagev1.ListObjectsRequest{Bucket: d.bucket, Prefix: d.prefix + p, ContinuationToken: token}))
		if notFound(err, "bucket") {
			return nil, nil // nothing was ever stored
		}
		if err != nil {
			return nil, d.explain("list", d.prefix+p, err)
		}
		for _, o := range res.Msg.GetObjects() {
			out = append(out, ObjectInfo{Key: strings.TrimPrefix(o.GetKey(), d.prefix), Size: int64(o.GetSize()), ModTime: time.UnixMilli(o.GetLastModifiedMs()).UTC()})
		}
		if !res.Msg.GetTruncated() {
			break
		}
		if token = res.Msg.GetNextContinuationToken(); token == "" {
			return nil, halfList("The bucket's storage component")
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (d *bucketDest) Delete(ctx context.Context, key string) error {
	k, err := d.key(key)
	if err != nil {
		return err
	}
	_, err = d.c.DeleteObject(ctx, connect.NewRequest(&storagev1.DeleteObjectRequest{Bucket: d.bucket, Key: k}))
	if notFound(err, "bucket") || notFound(err, "object") {
		return nil
	}
	return d.explain("delete", k, err)
}

func (d *bucketDest) Free(context.Context) (int64, error) { return -1, nil }
