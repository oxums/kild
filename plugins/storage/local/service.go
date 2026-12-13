package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/plugins/storage/internal/blob"
)

func (d *driver) caps() *storagev1.Capabilities {
	_, cfg, _ := d.state()
	return &storagev1.Capabilities{Multipart: true, MinPartBytes: uint64(cfg.MinPartKiB * 1024), MaxObjectBytes: gib(cfg.MaxObjectGiB),
		ServerSideCopy: true, UserMetadata: true, Location: "local"}
}

func (d *driver) GetCapabilities(context.Context, *connect.Request[storagev1.GetCapabilitiesRequest]) (*connect.Response[storagev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&storagev1.GetCapabilitiesResponse{Capabilities: d.caps()}), nil
}

func (d *driver) Validate(_ context.Context, req *connect.Request[storagev1.ValidateRequest]) (*connect.Response[storagev1.ValidateResponse], error) {
	return connect.NewResponse(&storagev1.ValidateResponse{Diagnostics: blob.ValidateSpec(req.Msg.Spec)}), nil
}

// ---- buckets ----

func (d *driver) CreateBucket(_ context.Context, req *connect.Request[storagev1.CreateBucketRequest]) (*connect.Response[storagev1.CreateBucketResponse], error) {
	root, _, err := d.state()
	if err != nil {
		return nil, err
	}
	spec := req.Msg.Spec
	if diag := blob.ValidateSpec(spec); len(diag.Errors) > 0 {
		return nil, blob.Invalid("%s: %s", diag.Errors[0].Path, diag.Errors[0].Message)
	}
	if b, _, err := d.bucket(spec.Bucket); err == nil { // idempotent
		return connect.NewResponse(&storagev1.CreateBucketResponse{Bucket: b.meta.proto()}), nil
	} else if connect.CodeOf(err) != connect.CodeNotFound {
		return nil, err
	}
	// Build in a temp directory and rename, so a crash never leaves a half-made bucket.
	tmp, err := os.MkdirTemp(root, ".creating-"+spec.Bucket+"-")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create bucket directory in %s: %w", root, err))
	}
	m := bucketMeta{Bucket: spec.Bucket, CreatedMs: nowMs(), Labels: spec.Labels}
	for _, sub := range []string{"objects", "uploads", "tmp"} {
		if err == nil {
			err = os.Mkdir(filepath.Join(tmp, sub), 0o750)
		}
	}
	if err == nil {
		err = writeJSON(filepath.Join(tmp, "tmp"), filepath.Join(tmp, "bucket.json"), m, true)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(root, spec.Bucket))
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
		if b, _, gerr := d.bucket(spec.Bucket); gerr == nil { // lost a race with another create
			return connect.NewResponse(&storagev1.CreateBucketResponse{Bucket: b.meta.proto()}), nil
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create bucket %s: %w", spec.Bucket, err))
	}
	d.env.Logger.Info("created bucket", "bucket", spec.Bucket)
	return connect.NewResponse(&storagev1.CreateBucketResponse{Bucket: m.proto()}), nil
}

func (d *driver) GetBucket(_ context.Context, req *connect.Request[storagev1.GetBucketRequest]) (*connect.Response[storagev1.GetBucketResponse], error) {
	b, _, err := d.bucket(req.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.GetBucketResponse{Bucket: b.meta.proto()}), nil
}

func (d *driver) ListBuckets(_ context.Context, req *connect.Request[storagev1.ListBucketsRequest]) (*connect.Response[storagev1.ListBucketsResponse], error) {
	root, _, err := d.state()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := &storagev1.ListBucketsResponse{}
	for _, e := range entries { // ReadDir sorts by name
		if !e.IsDir() || blob.BucketProblem(e.Name()) != "" {
			continue // .creating-*, .deleting-* and strays
		}
		b, _, err := d.bucket(e.Name())
		if err != nil {
			d.env.Logger.Warn("skipping unreadable bucket", "bucket", e.Name(), "err", err)
			continue
		}
		match := true
		for k, v := range req.Msg.Labels {
			if b.meta.Labels[k] != v {
				match = false
			}
		}
		if match {
			out.Buckets = append(out.Buckets, b.meta.proto())
		}
	}
	return connect.NewResponse(out), nil
}

func (d *driver) DeleteBucket(_ context.Context, req *connect.Request[storagev1.DeleteBucketRequest]) (*connect.Response[storagev1.DeleteBucketResponse], error) {
	b, cfg, err := d.bucket(req.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	root, _, _ := d.state()
	if err := b.open(cfg, req.Msg.Bucket); err != nil {
		return nil, err
	}
	defer b.mu.Unlock()
	uploads, _ := os.ReadDir(b.uploadsDir())
	if !req.Msg.Force && (len(b.idx.keys) > 0 || len(uploads) > 0) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"bucket %s is not empty (%d objects, %d unfinished uploads): delete its objects first, or delete with force to destroy them too", req.Msg.Bucket, len(b.idx.keys), len(uploads)))
	}
	// Rename first, so the bucket disappears at once even if removing its files is slow.
	trash := filepath.Join(root, fmt.Sprintf(".deleting-%s-%d", req.Msg.Bucket, time.Now().UnixNano()))
	if err := os.Rename(b.dir, trash); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("delete bucket %s: %w", req.Msg.Bucket, err))
	}
	b.deleted = true
	d.mu.Lock()
	delete(d.buckets, req.Msg.Bucket)
	d.mu.Unlock()
	go func() {
		if err := os.RemoveAll(trash); err != nil { // never follows symlinks
			d.env.Logger.Warn("bucket data left behind; it is removed at the next start", "dir", trash, "err", err)
		}
	}()
	d.env.Logger.Info("deleted bucket", "bucket", req.Msg.Bucket, "objects", len(b.idx.keys))
	return connect.NewResponse(&storagev1.DeleteBucketResponse{}), nil
}

func (d *driver) BucketUsage(_ context.Context, req *connect.Request[storagev1.BucketUsageRequest]) (*connect.Response[storagev1.BucketUsageResponse], error) {
	b, cfg, err := d.bucket(req.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	if err := b.open(cfg, req.Msg.Bucket); err != nil {
		return nil, err
	}
	defer b.mu.Unlock()
	maxAge := time.Duration(cfg.UsageCacheSeconds * float64(time.Second))
	if u := b.usage; u != nil && time.Since(time.UnixMilli(u.MeasuredAtMs)) <= maxAge {
		return connect.NewResponse(u), nil
	}
	u := &storagev1.BucketUsageResponse{Objects: uint64(len(b.idx.keys)), Bytes: b.idx.bytes, MeasuredAtMs: nowMs()}
	ups, _ := os.ReadDir(b.uploadsDir())
	for _, up := range ups {
		u.Uploads++
		parts, _ := b.readParts(up.Name())
		for _, p := range parts {
			u.UploadBytes += p.Size
		}
	}
	b.usage = u
	return connect.NewResponse(u), nil
}

// ---- objects ----

func (d *driver) PutObject(_ context.Context, s *connect.ClientStream[storagev1.PutObjectRequest]) (*connect.Response[storagev1.PutObjectResponse], error) {
	h, r, err := blob.PutStream(s)
	if err != nil {
		return nil, err
	}
	b, cfg, err := d.bucket(h.Bucket)
	if err != nil {
		return nil, err
	}
	if err := blob.CheckKey(h.Key); err != nil {
		return nil, err
	}
	sp, err := b.spool(r, cfg, h.Size, h.ContentMd5)
	if err != nil {
		return nil, err
	}
	e := &entry{Key: h.Key, Size: sp.size, ETag: sp.md5, ModifiedMs: nowMs(), Headers: headersFrom(h.Headers)}
	if err := b.open(cfg, h.Bucket); err != nil {
		sp.discard()
		return nil, err
	}
	defer b.mu.Unlock()
	if err := b.commit(sp.path, e, cfg); err != nil {
		sp.discard()
		return nil, err
	}
	return connect.NewResponse(&storagev1.PutObjectResponse{Object: e.info(true)}), nil
}

func (d *driver) GetObject(_ context.Context, req *connect.Request[storagev1.GetObjectRequest], s *connect.ServerStream[storagev1.GetObjectResponse]) error {
	f, e, cfg, err := d.openData(req.Msg.Bucket, req.Msg.Key)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if req.Msg.IfMatch != "" && blob.NormETag(req.Msg.IfMatch) != e.ETag {
		return blob.ETagMismatch(e.Key, blob.NormETag(req.Msg.IfMatch), e.ETag)
	}
	start, length, err := blob.Range(req.Msg, e.Size)
	if err != nil {
		return err
	}
	if err := blob.SendInfo(s, e.info(true)); err != nil {
		return err
	}
	return blob.Send(s, io.NewSectionReader(f, int64(start), int64(length)), cfg.ReadChunkKiB*1024) //nolint:gosec // within the file's size
}

func (d *driver) HeadObject(_ context.Context, req *connect.Request[storagev1.HeadObjectRequest]) (*connect.Response[storagev1.HeadObjectResponse], error) {
	_, e, _, err := d.lookup(req.Msg.Bucket, req.Msg.Key)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.HeadObjectResponse{Object: e.info(true)}), nil
}

func (d *driver) ListObjects(_ context.Context, req *connect.Request[storagev1.ListObjectsRequest]) (*connect.Response[storagev1.ListObjectsResponse], error) {
	m := req.Msg
	b, cfg, err := d.bucket(m.Bucket)
	if err != nil {
		return nil, err
	}
	after := m.StartAfter
	if m.ContinuationToken != "" {
		var ok bool
		if after, ok = decodeToken(m.ContinuationToken); !ok {
			return nil, blob.Invalid("continuation token %q was not made by this store: pass back next_continuation_token unchanged", m.ContinuationToken)
		}
	}
	if err := b.open(cfg, m.Bucket); err != nil {
		return nil, err
	}
	l := b.idx.list(m.Prefix, m.Delimiter, after, blob.ListLimit(m.MaxKeys, cfg.ListMaxKeys))
	out := &storagev1.ListObjectsResponse{CommonPrefixes: l.prefixes, Truncated: l.more, NextContinuationToken: l.next}
	out.Objects = make([]*storagev1.ObjectInfo, len(l.objects))
	for i, e := range l.objects {
		out.Objects[i] = e.info(false)
	}
	b.mu.Unlock()
	return connect.NewResponse(out), nil
}

func (d *driver) DeleteObject(_ context.Context, req *connect.Request[storagev1.DeleteObjectRequest]) (*connect.Response[storagev1.DeleteObjectResponse], error) {
	b, cfg, err := d.bucket(req.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	if err := blob.CheckKey(req.Msg.Key); err != nil {
		return nil, err
	}
	if err := b.open(cfg, req.Msg.Bucket); err != nil {
		return nil, err
	}
	defer b.mu.Unlock()
	if err := b.remove(req.Msg.Key); err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.DeleteObjectResponse{}), nil
}

func (d *driver) DeleteObjects(_ context.Context, req *connect.Request[storagev1.DeleteObjectsRequest]) (*connect.Response[storagev1.DeleteObjectsResponse], error) {
	if len(req.Msg.Keys) > blob.MaxDeleteKeys {
		return nil, blob.Invalid("%d keys in one DeleteObjects call: the limit is %d, send them in batches", len(req.Msg.Keys), blob.MaxDeleteKeys)
	}
	b, cfg, err := d.bucket(req.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	if err := b.open(cfg, req.Msg.Bucket); err != nil {
		return nil, err
	}
	defer b.mu.Unlock()
	out := &storagev1.DeleteObjectsResponse{Results: make([]*storagev1.DeleteResult, len(req.Msg.Keys))}
	for i, k := range req.Msg.Keys {
		r := &storagev1.DeleteResult{Key: k}
		if err := blob.CheckKey(k); err != nil {
			r.Error = connect.CodeOf(err).String() + ": " + errMessage(err)
		} else if err := b.remove(k); err != nil {
			r.Error = errMessage(err)
		}
		out.Results[i] = r
	}
	return connect.NewResponse(out), nil
}

func errMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

func (d *driver) CopyObject(_ context.Context, req *connect.Request[storagev1.CopyObjectRequest]) (*connect.Response[storagev1.CopyObjectResponse], error) {
	m := req.Msg
	db, cfg, err := d.bucket(m.DstBucket)
	if err != nil {
		return nil, err
	}
	if err := blob.CheckKey(m.DstKey); err != nil {
		return nil, err
	}
	if err := floor(db.dir, cfg, 0); err != nil {
		return nil, err
	}
	var src entry
	tmp := filepath.Join(db.tmpDir(), "copy-"+randHex(8))
	for attempt := 0; ; attempt++ {
		sb, e, _, err := d.lookup(m.SrcBucket, m.SrcKey)
		if err != nil {
			return nil, err
		}
		if m.IfMatch != "" && blob.NormETag(m.IfMatch) != e.ETag {
			return nil, blob.ETagMismatch(e.Key, blob.NormETag(m.IfMatch), e.ETag)
		}
		err = linkOrCopy(sb.dataPath(&e), tmp, cfg.Fsync)
		if err == nil {
			src = e
			break
		}
		_ = os.Remove(tmp)
		if !errors.Is(err, fs.ErrNotExist) || attempt == 4 {
			return nil, notFoundIfGone(err, db)
		}
	}
	e := &entry{Key: m.DstKey, Size: src.Size, ETag: src.ETag, Parts: src.Parts, ModifiedMs: nowMs(), Headers: src.Headers}
	if m.ReplaceHeaders {
		e.Headers = headersFrom(m.Headers)
	}
	if err := db.open(cfg, m.DstBucket); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	defer db.mu.Unlock()
	if err := db.commit(tmp, e, cfg); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	return connect.NewResponse(&storagev1.CopyObjectResponse{Object: e.info(true)}), nil
}

// sortParts orders part sidecars by number.
func sortParts(ps []*partMeta) {
	sort.Slice(ps, func(i, j int) bool { return ps[i].Number < ps[j].Number })
}
