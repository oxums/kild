package s3

import (
	"context"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/minio/minio-go/v7"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/plugins/storage/internal/blob"
)

// singlePutMax is S3's largest single PUT; bigger objects go in parts.
const singlePutMax = 5 << 30

func (d *driver) GetCapabilities(context.Context, *connect.Request[storagev1.GetCapabilitiesRequest]) (*connect.Response[storagev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&storagev1.GetCapabilitiesResponse{Capabilities: &storagev1.Capabilities{Multipart: true, MinPartBytes: blob.DefaultMinPart,
		MaxObjectBytes: d.opts.MaxObjectBytes, ServerSideCopy: true, UserMetadata: true, Location: "remote"}}), nil
}

func (d *driver) validateSpec(c *conn, spec *storagev1.BucketSpec) *componentv1.Diagnostics {
	diag := blob.ValidateSpec(spec)
	if len(diag.Errors) > 0 {
		return diag
	}
	if c != nil && !c.shared() {
		if bkt, _ := c.loc(spec.Bucket); blob.BucketProblem(bkt) != "" {
			diag.Errors = append(diag.Errors, &componentv1.FieldError{Path: "/bucket", Code: "pattern",
				Message: fmt.Sprintf("with bucketPrefix %q the provider bucket would be %q, which is not a valid bucket name (%s): shorten bucketPrefix", c.cfg.BucketPrefix, bkt, blob.BucketProblem(bkt))})
		}
	}
	for _, n := range d.opts.Notes {
		diag.Warnings = append(diag.Warnings, &componentv1.FieldError{Code: "provider", Message: n})
	}
	return diag
}

func (d *driver) Validate(_ context.Context, req *connect.Request[storagev1.ValidateRequest]) (*connect.Response[storagev1.ValidateResponse], error) {
	c, _ := d.conn()
	return connect.NewResponse(&storagev1.ValidateResponse{Diagnostics: d.validateSpec(c, req.Msg.Spec)}), nil
}

// ---- objects ----

func putOpts(h *storagev1.ObjectHeaders) minio.PutObjectOptions {
	if h == nil {
		return minio.PutObjectOptions{}
	}
	return minio.PutObjectOptions{ContentType: h.ContentType, CacheControl: h.CacheControl, ContentDisposition: h.ContentDisposition,
		ContentEncoding: h.ContentEncoding, ContentLanguage: h.ContentLanguage, UserMetadata: h.Metadata}
}

func md5b64(hexSum string) (string, error) {
	if hexSum == "" {
		return "", nil
	}
	b, err := hex.DecodeString(blob.NormETag(hexSum))
	if err != nil || len(b) != md5.Size {
		return "", blob.Invalid("content_md5 %q is not a hex MD5 (32 hex characters)", hexSum)
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// countingReader counts what minio-go read, to catch bodies longer or shorter than declared.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// spool copies r to a temp file, returning it rewound with its size and MD5.
func (d *driver) spool(r io.Reader) (*os.File, int64, string, error) {
	f, err := d.spoolFile()
	if err != nil {
		return nil, 0, "", connect.NewError(connect.CodeInternal, fmt.Errorf("make a spool file for an upload of unknown size: %w", err))
	}
	h := md5.New() //nolint:gosec // S3 ETag
	n, err := io.Copy(io.MultiWriter(f, h), r)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		closeSpool(f)
		var ce *connect.Error
		if errors.As(err, &ce) {
			return nil, 0, "", err
		}
		return nil, 0, "", connect.NewError(connect.CodeInternal, fmt.Errorf("spool upload: %w (check free space in %s)", err, os.TempDir()))
	}
	return f, n, hex.EncodeToString(h.Sum(nil)), nil
}

func closeSpool(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// putData stores r at bkt/key. Known sizes up to 5 GiB stream in one PUT and
// the provider checks content_md5; the rest are spooled (unknown size, or a
// digest to verify before anything is overwritten) or sent in parts.
func (d *driver) putData(ctx context.Context, c *conn, bkt, key string, r io.Reader, size int64, wantMD5 string, opts minio.PutObjectOptions) (minio.UploadInfo, int64, error) {
	if size < 0 || size > singlePutMax && wantMD5 != "" {
		f, n, sum, err := d.spool(r)
		if err != nil {
			return minio.UploadInfo{}, 0, err
		}
		defer closeSpool(f)
		if size >= 0 && n != size {
			return minio.UploadInfo{}, 0, blob.Invalid("incomplete body: the header announced %d bytes but %d arrived; nothing was stored, resend it", size, n)
		}
		if wantMD5 != "" && blob.NormETag(wantMD5) != sum {
			return minio.UploadInfo{}, 0, blob.BadDigest(blob.NormETag(wantMD5), sum)
		}
		return d.putData(ctx, c, bkt, key, f, n, "", opts)
	}
	cr := &countingReader{r: r}
	var info minio.UploadInfo
	var err error
	if size <= singlePutMax {
		var sum string
		if sum, err = md5b64(wantMD5); err != nil {
			return info, 0, err
		}
		info, err = c.core.PutObject(ctx, bkt, key, cr, size, sum, "", opts)
	} else {
		opts.PartSize = uint64(c.cfg.PartSizeMiB * (1 << 20))
		info, err = c.core.Client.PutObject(ctx, bkt, key, cr, size, opts)
	}
	if err != nil {
		if cr.n < size && minio.ToErrorResponse(err).Code == "" && ctx.Err() == nil {
			return info, 0, blob.Invalid("incomplete body: the header announced %d bytes but the stream ended after %d (%v); resend it", size, cr.n, err)
		}
		return info, 0, err
	}
	if extra, _ := io.Copy(io.Discard, r); extra > 0 { // the declared size was too small: what was stored is cut short
		_ = c.core.RemoveObject(ctx, bkt, key, minio.RemoveObjectOptions{})
		return info, 0, blob.Invalid("body longer than declared: the header announced %d bytes but %d more followed; the truncated object was removed, resend with the right size", size, extra)
	}
	return info, size, nil
}

func (d *driver) PutObject(ctx context.Context, s *connect.ClientStream[storagev1.PutObjectRequest]) (*connect.Response[storagev1.PutObjectResponse], error) {
	h, r, err := blob.PutStream(s)
	if err != nil {
		return nil, err
	}
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	key, err := c.objKey(h.Bucket, h.Key)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, h.Bucket); err != nil {
		return nil, err
	}
	bkt, _ := c.loc(h.Bucket)
	info, n, err := d.putData(ctx, c, bkt, key, r, h.Size, h.ContentMd5, putOpts(h.Headers))
	if err != nil {
		return nil, d.mapErr(err, where{bucket: h.Bucket, key: h.Key})
	}
	d.changed(h.Bucket)
	o := objectInfo(h.Key, n, info.ETag, time.Now(), h.Headers)
	return connect.NewResponse(&storagev1.PutObjectResponse{Object: o}), nil
}

func objectInfo(key string, size int64, etag string, mod time.Time, h *storagev1.ObjectHeaders) *storagev1.ObjectInfo {
	o := &storagev1.ObjectInfo{Key: key, Size: uint64(max(size, 0)), Etag: blob.NormETag(etag), LastModifiedMs: mod.UnixMilli(), Parts: partsOf(etag)}
	if h != nil {
		o.ContentType, o.CacheControl, o.ContentDisposition, o.ContentEncoding, o.ContentLanguage =
			h.ContentType, h.CacheControl, h.ContentDisposition, h.ContentEncoding, h.ContentLanguage
		o.Metadata = lower(h.Metadata)
	}
	return o
}

// partsOf reads the part count from a multipart ETag ("<md5>-<n>").
func partsOf(etag string) uint32 {
	_, n, ok := strings.Cut(blob.NormETag(etag), "-")
	if !ok {
		return 0
	}
	p, _ := strconv.ParseUint(n, 10, 32)
	return uint32(p)
}

func lower(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}

// infoFrom converts a provider object (from HEAD or GET) to the contract's.
func infoFrom(key string, oi minio.ObjectInfo, size int64) *storagev1.ObjectInfo {
	o := &storagev1.ObjectInfo{Key: key, Size: uint64(max(size, 0)), Etag: blob.NormETag(oi.ETag), LastModifiedMs: oi.LastModified.UnixMilli(),
		Parts: partsOf(oi.ETag), ContentType: oi.ContentType, ContentEncoding: oi.Metadata.Get("Content-Encoding"),
		CacheControl: oi.Metadata.Get("Cache-Control"), ContentDisposition: oi.Metadata.Get("Content-Disposition"), ContentLanguage: oi.Metadata.Get("Content-Language")}
	if o.ContentEncoding == "" {
		o.ContentEncoding = oi.ContentEncoding
	}
	o.Metadata = lower(oi.UserMetadata)
	if len(o.Metadata) == 0 { // non-MinIO servers: read x-amz-meta-* headers
		for k, v := range oi.Metadata {
			if m, ok := strings.CutPrefix(strings.ToLower(k), "x-amz-meta-"); ok && len(v) > 0 {
				if o.Metadata == nil {
					o.Metadata = map[string]string{}
				}
				o.Metadata[m] = v[0]
			}
		}
	}
	return o
}

// totalSize reads the whole object's size from a ranged response's Content-Range.
func totalSize(oi minio.ObjectInfo) int64 {
	cr := oi.Metadata.Get("Content-Range")
	if cr == "" && oi.Headers != nil {
		cr = oi.Headers.Get("Content-Range")
	}
	if i := strings.LastIndexByte(cr, '/'); i >= 0 {
		if n, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
			return n
		}
	}
	return oi.Size
}

func (d *driver) GetObject(ctx context.Context, req *connect.Request[storagev1.GetObjectRequest], s *connect.ServerStream[storagev1.GetObjectResponse]) error {
	m := req.Msg
	c, err := d.conn()
	if err != nil {
		return err
	}
	key, err := c.objKey(m.Bucket, m.Key)
	if err != nil {
		return err
	}
	if err := d.exists(ctx, c, m.Bucket); err != nil {
		return err
	}
	var opts minio.GetObjectOptions
	if m.HasRange {
		if m.RangeEnd < m.RangeStart {
			return blob.Invalid("range end %d is before its start %d", m.RangeEnd, m.RangeStart)
		}
		opts.Set("Range", fmt.Sprintf("bytes=%d-%d", m.RangeStart, m.RangeEnd))
	}
	if m.IfMatch != "" {
		opts.Set("If-Match", `"`+blob.NormETag(m.IfMatch)+`"`)
	}
	bkt, _ := c.loc(m.Bucket)
	body, oi, _, err := c.core.GetObject(ctx, bkt, key, opts)
	if err != nil {
		if minio.ToErrorResponse(err).Code == "InvalidRange" {
			return blob.Invalid("range start %d is beyond the object's last byte", m.RangeStart)
		}
		return d.mapErr(err, where{bucket: m.Bucket, key: m.Key})
	}
	defer func() { _ = body.Close() }()
	if err := blob.SendInfo(s, infoFrom(m.Key, oi, totalSize(oi))); err != nil {
		return err
	}
	return blob.Send(s, body, c.cfg.ReadChunkKiB*1024)
}

// stat HEADs an object; a 404 is told apart (bucket or key) with one more call.
func (d *driver) stat(ctx context.Context, c *conn, name, key string) (minio.ObjectInfo, error) {
	pk, err := c.objKey(name, key)
	if err != nil {
		return minio.ObjectInfo{}, err
	}
	if err := d.exists(ctx, c, name); err != nil {
		return minio.ObjectInfo{}, err
	}
	bkt, _ := c.loc(name)
	ctx, cancel := c.unary(ctx)
	defer cancel()
	oi, err := c.core.StatObject(ctx, bkt, pk, minio.StatObjectOptions{})
	if err == nil {
		return oi, nil
	}
	if r := minio.ToErrorResponse(err); r.StatusCode == 404 && !c.shared() {
		if ok, berr := c.core.BucketExists(ctx, bkt); berr == nil && !ok {
			return oi, blob.NoBucket(name)
		}
		return oi, blob.NoObject(key)
	}
	return oi, d.mapErr(err, where{bucket: name, key: key})
}

func (d *driver) HeadObject(ctx context.Context, req *connect.Request[storagev1.HeadObjectRequest]) (*connect.Response[storagev1.HeadObjectResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	oi, err := d.stat(ctx, c, req.Msg.Bucket, req.Msg.Key)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.HeadObjectResponse{Object: infoFrom(req.Msg.Key, oi, oi.Size)}), nil
}

func (d *driver) ListObjects(ctx context.Context, req *connect.Request[storagev1.ListObjectsRequest]) (*connect.Response[storagev1.ListObjectsResponse], error) {
	m := req.Msg
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, m.Bucket); err != nil {
		return nil, err
	}
	bkt, prefix := c.loc(m.Bucket)
	after := ""
	if m.StartAfter != "" && m.ContinuationToken == "" {
		after = prefix + m.StartAfter
	}
	// shortcut: Core.ListObjectsV2 takes no context; the transport's response timeout bounds it.
	res, err := c.core.ListObjectsV2(bkt, prefix+m.Prefix, after, m.ContinuationToken, m.Delimiter, blob.ListLimit(m.MaxKeys, blob.MaxListKeys))
	if err != nil {
		return nil, d.mapErr(err, where{bucket: m.Bucket})
	}
	out := &storagev1.ListObjectsResponse{Truncated: res.IsTruncated, NextContinuationToken: res.NextContinuationToken}
	for _, o := range res.Contents {
		if !c.shared() && o.Key == markerKey {
			continue
		}
		out.Objects = append(out.Objects, &storagev1.ObjectInfo{Key: strings.TrimPrefix(o.Key, prefix), Size: uint64(max(o.Size, 0)),
			Etag: blob.NormETag(o.ETag), LastModifiedMs: o.LastModified.UnixMilli(), Parts: partsOf(o.ETag)})
	}
	for _, p := range res.CommonPrefixes {
		out.CommonPrefixes = append(out.CommonPrefixes, strings.TrimPrefix(p.Prefix, prefix))
	}
	return connect.NewResponse(out), nil
}

func (d *driver) DeleteObject(ctx context.Context, req *connect.Request[storagev1.DeleteObjectRequest]) (*connect.Response[storagev1.DeleteObjectResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	key, err := c.objKey(req.Msg.Bucket, req.Msg.Key)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, req.Msg.Bucket); err != nil {
		return nil, err
	}
	bkt, _ := c.loc(req.Msg.Bucket)
	ctx, cancel := c.unary(ctx)
	defer cancel()
	if err := c.core.RemoveObject(ctx, bkt, key, minio.RemoveObjectOptions{}); err != nil && minio.ToErrorResponse(err).Code != "NoSuchKey" {
		return nil, d.mapErr(err, where{bucket: req.Msg.Bucket, key: req.Msg.Key})
	}
	d.changed(req.Msg.Bucket)
	return connect.NewResponse(&storagev1.DeleteObjectResponse{}), nil
}

func (d *driver) DeleteObjects(ctx context.Context, req *connect.Request[storagev1.DeleteObjectsRequest]) (*connect.Response[storagev1.DeleteObjectsResponse], error) {
	if len(req.Msg.Keys) > blob.MaxDeleteKeys {
		return nil, blob.Invalid("%d keys in one DeleteObjects call: the limit is %d, send them in batches", len(req.Msg.Keys), blob.MaxDeleteKeys)
	}
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, req.Msg.Bucket); err != nil {
		return nil, err
	}
	bkt, prefix := c.loc(req.Msg.Bucket)
	out := &storagev1.DeleteObjectsResponse{Results: make([]*storagev1.DeleteResult, len(req.Msg.Keys))}
	byKey := map[string]*storagev1.DeleteResult{}
	objs := make(chan minio.ObjectInfo, len(req.Msg.Keys))
	for i, k := range req.Msg.Keys {
		r := &storagev1.DeleteResult{Key: k}
		out.Results[i] = r
		if pk, err := c.objKey(req.Msg.Bucket, k); err != nil {
			r.Error = errText(err)
		} else {
			byKey[pk] = r
			objs <- minio.ObjectInfo{Key: pk}
		}
	}
	close(objs)
	ctx, cancel := c.unary(ctx)
	defer cancel()
	for e := range c.core.RemoveObjects(ctx, bkt, objs, minio.RemoveObjectsOptions{}) {
		if r := byKey[e.ObjectName]; r != nil && minio.ToErrorResponse(e.Err).Code != "NoSuchKey" {
			r.Error = errText(d.mapErr(e.Err, where{bucket: req.Msg.Bucket, key: strings.TrimPrefix(e.ObjectName, prefix)}))
		}
	}
	d.changed(req.Msg.Bucket)
	return connect.NewResponse(out), nil
}

func errText(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

func (d *driver) CopyObject(ctx context.Context, req *connect.Request[storagev1.CopyObjectRequest]) (*connect.Response[storagev1.CopyObjectResponse], error) {
	m := req.Msg
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	dst, err := c.objKey(m.DstBucket, m.DstKey)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, m.DstBucket); err != nil {
		return nil, err
	}
	srcInfo, err := d.stat(ctx, c, m.SrcBucket, m.SrcKey) // size limit, if_match and the headers to return
	if err != nil {
		return nil, err
	}
	if m.IfMatch != "" && blob.NormETag(m.IfMatch) != blob.NormETag(srcInfo.ETag) {
		return nil, blob.ETagMismatch(m.SrcKey, blob.NormETag(m.IfMatch), blob.NormETag(srcInfo.ETag))
	}
	if d.opts.CopyMaxBytes > 0 && uint64(max(srcInfo.Size, 0)) > d.opts.CopyMaxBytes {
		return nil, blob.Invalid("%s copies at most %d GiB in one CopyObject call and this object is %.1f GiB: copy it by reading and writing it (GetObject, then a multipart upload)",
			d.opts.Provider, d.opts.CopyMaxBytes>>30, float64(srcInfo.Size)/(1<<30))
	}
	src, _ := c.objKey(m.SrcBucket, m.SrcKey)
	srcBkt, _ := c.loc(m.SrcBucket)
	dstBkt, _ := c.loc(m.DstBucket)
	hdr := map[string]string{"x-amz-copy-source-if-match": `"` + blob.NormETag(srcInfo.ETag) + `"`} // no race with a concurrent overwrite
	out := infoFrom(m.DstKey, srcInfo, srcInfo.Size)
	if m.ReplaceHeaders {
		hdr["x-amz-metadata-directive"] = "REPLACE"
		h := m.Headers
		if h == nil {
			h = &storagev1.ObjectHeaders{}
		}
		for k, v := range map[string]string{"Content-Type": h.ContentType, "Cache-Control": h.CacheControl, "Content-Disposition": h.ContentDisposition,
			"Content-Encoding": h.ContentEncoding, "Content-Language": h.ContentLanguage} {
			if v != "" {
				hdr[k] = v
			}
		}
		for k, v := range h.Metadata {
			hdr["x-amz-meta-"+strings.ToLower(k)] = v
		}
		repl := objectInfo(m.DstKey, srcInfo.Size, "", time.Now(), h)
		out.ContentType, out.CacheControl, out.ContentDisposition, out.ContentEncoding, out.ContentLanguage, out.Metadata =
			repl.ContentType, repl.CacheControl, repl.ContentDisposition, repl.ContentEncoding, repl.ContentLanguage, repl.Metadata
	}
	uctx, cancel := c.unary(ctx)
	defer cancel()
	res, err := c.core.CopyObject(uctx, srcBkt, src, dstBkt, dst, hdr, minio.CopySrcOptions{}, minio.PutObjectOptions{})
	if err != nil {
		return nil, d.mapErr(err, where{bucket: m.DstBucket, key: m.SrcKey})
	}
	out.Etag, out.LastModifiedMs, out.Parts = blob.NormETag(res.ETag), res.LastModified.UnixMilli(), partsOf(res.ETag)
	d.changed(m.DstBucket)
	return connect.NewResponse(&storagev1.CopyObjectResponse{Object: out}), nil
}

// ---- multipart ----

func (d *driver) CreateMultipartUpload(ctx context.Context, req *connect.Request[storagev1.CreateMultipartUploadRequest]) (*connect.Response[storagev1.CreateMultipartUploadResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	key, err := c.objKey(req.Msg.Bucket, req.Msg.Key)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, req.Msg.Bucket); err != nil {
		return nil, err
	}
	bkt, _ := c.loc(req.Msg.Bucket)
	uctx, cancel := c.unary(ctx)
	defer cancel()
	id, err := c.core.NewMultipartUpload(uctx, bkt, key, putOpts(req.Msg.Headers))
	if err != nil {
		return nil, d.mapErr(err, where{bucket: req.Msg.Bucket, key: req.Msg.Key})
	}
	d.changed(req.Msg.Bucket)
	return connect.NewResponse(&storagev1.CreateMultipartUploadResponse{UploadId: id}), nil
}

func (d *driver) UploadPart(ctx context.Context, s *connect.ClientStream[storagev1.UploadPartRequest]) (*connect.Response[storagev1.UploadPartResponse], error) {
	h, r, err := blob.PartStream(s)
	if err != nil {
		return nil, err
	}
	if h.PartNumber < 1 || h.PartNumber > blob.MaxPartNumber {
		return nil, blob.Invalid("part number %d is outside 1–%d", h.PartNumber, blob.MaxPartNumber)
	}
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	key, err := c.objKey(h.Bucket, h.Key)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, h.Bucket); err != nil {
		return nil, err
	}
	size, sum := h.Size, h.ContentMd5
	if size < 0 { // a part needs its length up front
		f, n, got, err := d.spool(r)
		if err != nil {
			return nil, err
		}
		defer closeSpool(f)
		if sum != "" && blob.NormETag(sum) != got {
			return nil, blob.BadDigest(blob.NormETag(sum), got)
		}
		r, size, sum = f, n, got
	}
	b64, err := md5b64(sum)
	if err != nil {
		return nil, err
	}
	bkt, _ := c.loc(h.Bucket)
	cr := &countingReader{r: r}
	p, err := c.core.PutObjectPart(ctx, bkt, key, h.UploadId, int(h.PartNumber), cr, size, minio.PutObjectPartOptions{Md5Base64: b64})
	if err != nil {
		if cr.n < size && minio.ToErrorResponse(err).Code == "" && ctx.Err() == nil {
			return nil, blob.Invalid("incomplete part: the header announced %d bytes but the stream ended after %d (%v); resend it", size, cr.n, err)
		}
		return nil, d.mapErr(err, where{bucket: h.Bucket, key: h.Key, upload: h.UploadId})
	}
	if extra, _ := io.Copy(io.Discard, r); extra > 0 {
		return nil, blob.Invalid("part longer than declared: the header announced %d bytes but %d more followed; upload the part again with the right size", size, extra)
	}
	d.changed(h.Bucket)
	return connect.NewResponse(&storagev1.UploadPartResponse{Etag: blob.NormETag(p.ETag)}), nil
}

func (d *driver) CompleteMultipartUpload(ctx context.Context, req *connect.Request[storagev1.CompleteMultipartUploadRequest]) (*connect.Response[storagev1.CompleteMultipartUploadResponse], error) {
	m := req.Msg
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	key, err := c.objKey(m.Bucket, m.Key)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, m.Bucket); err != nil {
		return nil, err
	}
	if len(m.Parts) == 0 {
		return nil, blob.Invalid("CompleteMultipartUpload needs at least one part (MalformedXML)")
	}
	parts := make([]minio.CompletePart, len(m.Parts))
	for i, p := range m.Parts {
		if i > 0 && p.PartNumber <= m.Parts[i-1].PartNumber {
			return nil, blob.Invalid("parts out of order: part %d follows part %d; list parts in ascending order (InvalidPartOrder)", p.PartNumber, m.Parts[i-1].PartNumber)
		}
		parts[i] = minio.CompletePart{PartNumber: int(p.PartNumber), ETag: blob.NormETag(p.Etag)}
	}
	bkt, _ := c.loc(m.Bucket)
	uctx, cancel := c.unary(ctx)
	defer cancel()
	if _, err := c.core.CompleteMultipartUpload(uctx, bkt, key, m.UploadId, parts, minio.PutObjectOptions{}); err != nil {
		return nil, d.mapErr(err, where{bucket: m.Bucket, key: m.Key, upload: m.UploadId})
	}
	d.changed(m.Bucket)
	oi, err := d.stat(ctx, c, m.Bucket, m.Key)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.CompleteMultipartUploadResponse{Object: infoFrom(m.Key, oi, oi.Size)}), nil
}

func (d *driver) AbortMultipartUpload(ctx context.Context, req *connect.Request[storagev1.AbortMultipartUploadRequest]) (*connect.Response[storagev1.AbortMultipartUploadResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	key, err := c.objKey(req.Msg.Bucket, req.Msg.Key)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, req.Msg.Bucket); err != nil {
		return nil, err
	}
	bkt, _ := c.loc(req.Msg.Bucket)
	uctx, cancel := c.unary(ctx)
	defer cancel()
	if err := c.core.AbortMultipartUpload(uctx, bkt, key, req.Msg.UploadId); err != nil && minio.ToErrorResponse(err).Code != "NoSuchUpload" {
		return nil, d.mapErr(err, where{bucket: req.Msg.Bucket, key: req.Msg.Key, upload: req.Msg.UploadId})
	}
	d.changed(req.Msg.Bucket)
	return connect.NewResponse(&storagev1.AbortMultipartUploadResponse{}), nil
}

func (d *driver) ListParts(ctx context.Context, req *connect.Request[storagev1.ListPartsRequest]) (*connect.Response[storagev1.ListPartsResponse], error) {
	m := req.Msg
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	key, err := c.objKey(m.Bucket, m.Key)
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, m.Bucket); err != nil {
		return nil, err
	}
	bkt, _ := c.loc(m.Bucket)
	uctx, cancel := c.unary(ctx)
	defer cancel()
	res, err := c.core.ListObjectParts(uctx, bkt, key, m.UploadId, int(m.PartNumberMarker), blob.ListLimit(m.MaxParts, blob.MaxListKeys))
	if err != nil {
		return nil, d.mapErr(err, where{bucket: m.Bucket, key: m.Key, upload: m.UploadId})
	}
	out := &storagev1.ListPartsResponse{Truncated: res.IsTruncated, NextPartNumberMarker: uint32(max(res.NextPartNumberMarker, 0))} //nolint:gosec // ≤ 10000
	for _, p := range res.ObjectParts {
		out.Parts = append(out.Parts, &storagev1.Part{PartNumber: uint32(max(p.PartNumber, 0)), Etag: blob.NormETag(p.ETag), Size: uint64(max(p.Size, 0)), LastModifiedMs: p.LastModified.UnixMilli()}) //nolint:gosec // ≤ 10000
	}
	return connect.NewResponse(out), nil
}

func (d *driver) ListMultipartUploads(ctx context.Context, req *connect.Request[storagev1.ListMultipartUploadsRequest]) (*connect.Response[storagev1.ListMultipartUploadsResponse], error) {
	m := req.Msg
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	if err := d.exists(ctx, c, m.Bucket); err != nil {
		return nil, err
	}
	bkt, prefix := c.loc(m.Bucket)
	keyMarker := ""
	if m.KeyMarker != "" {
		keyMarker = prefix + m.KeyMarker
	}
	uctx, cancel := c.unary(ctx)
	defer cancel()
	res, err := c.core.ListMultipartUploads(uctx, bkt, prefix+m.Prefix, keyMarker, m.UploadIdMarker, "", blob.ListLimit(m.MaxUploads, blob.MaxListKeys))
	if err != nil {
		return nil, d.mapErr(err, where{bucket: m.Bucket})
	}
	out := &storagev1.ListMultipartUploadsResponse{Truncated: res.IsTruncated}
	if res.IsTruncated {
		out.NextKeyMarker, out.NextUploadIdMarker = strings.TrimPrefix(res.NextKeyMarker, prefix), res.NextUploadIDMarker
	}
	for _, u := range res.Uploads {
		out.Uploads = append(out.Uploads, &storagev1.Upload{Key: strings.TrimPrefix(u.Key, prefix), UploadId: u.UploadID, InitiatedMs: u.Initiated.UnixMilli()})
	}
	return connect.NewResponse(out), nil
}

func sortBuckets(bs []*storagev1.Bucket) {
	sort.Slice(bs, func(i, j int) bool { return bs[i].Bucket < bs[j].Bucket })
}
