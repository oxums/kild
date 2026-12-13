package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/minio/minio-go/v7"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/plugins/storage/internal/blob"
)

// markerKey holds Kild's bucket record inside each bucket in bucketPrefix mode.
const markerKey = ".kild-bucket.json"

// marker is Kild's record of a bucket: what S3 cannot store on a bucket.
type marker struct {
	Bucket    string            `json:"bucket"`
	CreatedMs int64             `json:"createdMs"`
	Labels    map[string]string `json:"labels,omitempty"`
	synth     bool              // the provider bucket exists but Kild never recorded it
}

func (m *marker) proto() *storagev1.Bucket {
	return &storagev1.Bucket{Bucket: m.Bucket, CreatedAtMs: m.CreatedMs, Labels: m.Labels}
}

func (c *conn) shared() bool { return c.cfg.SharedBucket != "" }

// loc is the provider bucket and key prefix of a Kild bucket.
func (c *conn) loc(name string) (bucket, prefix string) {
	if c.shared() {
		return c.cfg.SharedBucket, name + "/"
	}
	return c.cfg.BucketPrefix + strings.TrimPrefix(name, "kild-"), ""
}

// markerLoc is where name's record lives.
func (c *conn) markerLoc(name string) (bucket, key string) {
	if c.shared() {
		return c.cfg.SharedBucket, ".kild/buckets/" + name + ".json"
	}
	b, _ := c.loc(name)
	return b, markerKey
}

// objKey checks a client key and returns the provider key.
func (c *conn) objKey(name, key string) (string, error) {
	if err := blob.CheckKey(key); err != nil {
		return "", err
	}
	_, prefix := c.loc(name)
	switch {
	case !c.shared() && key == markerKey:
		return "", blob.Invalid("the key %s is reserved: s/s3 keeps the bucket's Kild record there in bucketPrefix mode. Use another key", markerKey)
	case len(prefix)+len(key) > blob.MaxKeyBytes:
		return "", blob.Invalid("key too long for sharedBucket mode: %d bytes, and each Kild bucket is the %d-byte folder %q in the shared bucket, so keys are limited to %d bytes. "+
			"Use a shorter key, or switch the instance to bucketPrefix mode", len(key), len(prefix), prefix, blob.MaxKeyBytes-len(prefix))
	}
	return prefix + key, nil
}

func (c *conn) unary(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, secs(c.cfg.RequestTimeoutSeconds))
}

// readMarker returns a bucket's record, cached for bucketCacheSeconds. In
// shared mode a missing record means no bucket; in prefix mode a provider
// bucket without one is returned with synth set.
func (d *driver) readMarker(ctx context.Context, c *conn, name string, fresh bool) (*marker, error) {
	if err := blob.CheckBucket(name); err != nil {
		return nil, err
	}
	d.mu.Lock()
	cm, ok := d.markers[name]
	d.mu.Unlock()
	if ok && !fresh && time.Since(cm.at) <= secs(c.cfg.BucketCacheSeconds) {
		return cm.m, nil
	}
	ctx, cancel := c.unary(ctx)
	defer cancel()
	bkt, key := c.markerLoc(name)
	rc, _, _, err := c.core.GetObject(ctx, bkt, key, minio.GetObjectOptions{})
	var m marker
	if err == nil {
		data, rerr := io.ReadAll(io.LimitReader(rc, 1<<20))
		_ = rc.Close()
		if rerr == nil {
			rerr = json.Unmarshal(data, &m)
		}
		if rerr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("bucket %s: Kild's record %s/%s is unreadable (%v). Delete it to let Kild rewrite it", name, bkt, key, rerr))
		}
	} else {
		code := minio.ToErrorResponse(err).Code
		switch {
		case code == "NoSuchBucket" && c.shared():
			return nil, d.noSharedBucket(c)
		case code == "NoSuchKey" && !c.shared():
			m = marker{Bucket: name, synth: true}
		case code == "NoSuchKey":
			return nil, blob.NoBucket(name)
		default:
			return nil, d.mapErr(err, where{bucket: name})
		}
	}
	if !m.synth {
		d.mu.Lock()
		d.markers[name] = cachedMarker{m: &m, at: time.Now()}
		d.mu.Unlock()
	}
	return &m, nil
}

func (d *driver) noSharedBucket(c *conn) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
		"the shared bucket %s does not exist on %s: create it in the provider's console (or with: aws s3 mb s3://%s --endpoint-url %s), or fix sharedBucket in the instance config",
		c.cfg.SharedBucket, c.cfg.Endpoint, c.cfg.SharedBucket, c.cfg.Endpoint))
}

// exists checks name before object calls in shared mode, where the provider
// cannot tell a missing Kild bucket from an empty prefix.
func (d *driver) exists(ctx context.Context, c *conn, name string) error {
	if !c.shared() {
		return blob.CheckBucket(name)
	}
	_, err := d.readMarker(ctx, c, name, false)
	return err
}

func (d *driver) forget(name string) {
	d.mu.Lock()
	delete(d.markers, name)
	delete(d.usage, name)
	d.mu.Unlock()
}

func (d *driver) changed(name string) {
	d.mu.Lock()
	delete(d.usage, name)
	d.mu.Unlock()
}

func (d *driver) writeMarker(ctx context.Context, c *conn, m *marker) error {
	data, _ := json.Marshal(m)
	bkt, key := c.markerLoc(m.Bucket)
	ctx, cancel := c.unary(ctx)
	defer cancel()
	_, err := c.core.PutObject(ctx, bkt, key, bytes.NewReader(data), int64(len(data)), "", "", minio.PutObjectOptions{ContentType: "application/json"})
	if minio.ToErrorResponse(err).Code == "NoSuchBucket" && c.shared() {
		return d.noSharedBucket(c)
	}
	return d.mapErr(err, where{bucket: m.Bucket})
}

// ---- service: buckets ----

func (d *driver) CreateBucket(ctx context.Context, req *connect.Request[storagev1.CreateBucketRequest]) (*connect.Response[storagev1.CreateBucketResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	spec := req.Msg.Spec
	if diag := d.validateSpec(c, spec); len(diag.Errors) > 0 {
		return nil, blob.Invalid("%s: %s", diag.Errors[0].Path, diag.Errors[0].Message)
	}
	if !c.shared() {
		bkt, _ := c.loc(spec.Bucket)
		uctx, cancel := c.unary(ctx)
		err := c.core.MakeBucket(uctx, bkt, minio.MakeBucketOptions{Region: c.cfg.Region})
		cancel()
		switch minio.ToErrorResponse(err).Code {
		case "", "BucketAlreadyOwnedByYou":
		case "BucketAlreadyExists":
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf(
				"the provider bucket %s belongs to another account (bucket names are global on %s): set a more unique bucketPrefix in the instance config", bkt, d.opts.Provider))
		default:
			return nil, d.mapErr(err, where{bucket: spec.Bucket})
		}
	}
	m, err := d.readMarker(ctx, c, spec.Bucket, true)
	switch {
	case err == nil && !m.synth: // idempotent
		return connect.NewResponse(&storagev1.CreateBucketResponse{Bucket: m.proto()}), nil
	case err != nil && connect.CodeOf(err) != connect.CodeNotFound:
		return nil, err
	}
	m = &marker{Bucket: spec.Bucket, CreatedMs: time.Now().UnixMilli(), Labels: spec.Labels}
	if err := d.writeMarker(ctx, c, m); err != nil {
		return nil, err
	}
	d.forget(spec.Bucket)
	d.env.Logger.Info("created bucket", "bucket", spec.Bucket)
	return connect.NewResponse(&storagev1.CreateBucketResponse{Bucket: m.proto()}), nil
}

func (d *driver) GetBucket(ctx context.Context, req *connect.Request[storagev1.GetBucketRequest]) (*connect.Response[storagev1.GetBucketResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	m, err := d.readMarker(ctx, c, req.Msg.Bucket, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.GetBucketResponse{Bucket: m.proto()}), nil
}

func (d *driver) ListBuckets(ctx context.Context, req *connect.Request[storagev1.ListBucketsRequest]) (*connect.Response[storagev1.ListBucketsResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	var names []string
	uctx, cancel := c.unary(ctx)
	defer cancel()
	if c.shared() {
		for o := range c.core.Client.ListObjects(uctx, c.cfg.SharedBucket, minio.ListObjectsOptions{Prefix: ".kild/buckets/", Recursive: true}) {
			if o.Err != nil {
				if minio.ToErrorResponse(o.Err).Code == "NoSuchBucket" {
					return nil, d.noSharedBucket(c)
				}
				return nil, d.mapErr(o.Err, where{})
			}
			if n, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, ".kild/buckets/"), ".json"); ok && blob.BucketProblem(n) == "" {
				names = append(names, n)
			}
		}
	} else {
		bs, err := c.core.ListBuckets(uctx)
		if err != nil {
			return nil, d.mapErr(err, where{})
		}
		for _, b := range bs {
			if rest, ok := strings.CutPrefix(b.Name, c.cfg.BucketPrefix); ok {
				names = append(names, "kild-"+rest) // the record names the real gateway name
			}
		}
	}
	// One record read per bucket not in the cache, 8 at a time; records are cached after.
	ms := make([]*marker, len(names))
	errs := make([]error, len(names))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			ms[i], errs[i] = d.readMarker(ctx, c, n, false)
		}()
	}
	wg.Wait()
	out := &storagev1.ListBucketsResponse{}
	for i, m := range ms {
		if errs[i] != nil || m.synth {
			continue // not a Kild bucket, or gone meanwhile
		}
		match := true
		for k, v := range req.Msg.Labels {
			if m.Labels[k] != v {
				match = false
			}
		}
		if match {
			out.Buckets = append(out.Buckets, m.proto())
		}
	}
	sortBuckets(out.Buckets)
	return connect.NewResponse(out), nil
}

func (d *driver) DeleteBucket(ctx context.Context, req *connect.Request[storagev1.DeleteBucketRequest]) (*connect.Response[storagev1.DeleteBucketResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	name := req.Msg.Bucket
	if _, err := d.readMarker(ctx, c, name, true); err != nil {
		return nil, err
	}
	bkt, prefix := c.loc(name)
	if !req.Msg.Force {
		uctx, cancel := c.unary(ctx)
		objs, err := c.core.ListObjectsV2(bkt, prefix, "", "", "", 2)
		var ups minio.ListMultipartUploadsResult
		if err == nil {
			ups, err = c.core.ListMultipartUploads(uctx, bkt, prefix, "", "", "", 1)
		}
		cancel()
		if err != nil {
			return nil, d.mapErr(err, where{bucket: name})
		}
		n := 0
		for _, o := range objs.Contents {
			if c.shared() || o.Key != markerKey {
				n++
			}
		}
		if n > 0 || len(ups.Uploads) > 0 {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
				"bucket %s is not empty (it has objects or unfinished uploads): delete them first, or delete with force to destroy them too", name))
		}
	} else if err := d.empty(ctx, c, name, bkt, prefix); err != nil {
		return nil, err
	}
	mb, mk := c.markerLoc(name)
	if err := c.core.RemoveObject(ctx, mb, mk, minio.RemoveObjectOptions{}); err != nil && minio.ToErrorResponse(err).Code != "NoSuchKey" {
		return nil, d.mapErr(err, where{bucket: name})
	}
	d.forget(name)
	if !c.shared() {
		if err := c.core.RemoveBucket(ctx, bkt); err != nil && minio.ToErrorResponse(err).Code != "NoSuchBucket" {
			return nil, d.mapErr(err, where{bucket: name})
		}
	}
	d.env.Logger.Info("deleted bucket", "bucket", name, "force", req.Msg.Force)
	return connect.NewResponse(&storagev1.DeleteBucketResponse{}), nil
}

// empty deletes every object (but the record) and unfinished upload under prefix.
func (d *driver) empty(ctx context.Context, c *conn, name, bkt, prefix string) error {
	objs := make(chan minio.ObjectInfo)
	var listErr error
	go func() {
		defer close(objs)
		for o := range c.core.Client.ListObjects(ctx, bkt, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
			if o.Err != nil {
				listErr = o.Err
				return
			}
			if !c.shared() && o.Key == markerKey {
				continue
			}
			objs <- o
		}
	}()
	var rmErr error
	for e := range c.core.RemoveObjects(ctx, bkt, objs, minio.RemoveObjectsOptions{}) {
		if rmErr == nil && minio.ToErrorResponse(e.Err).Code != "NoSuchKey" {
			rmErr = fmt.Errorf("delete %s: %w", strings.TrimPrefix(e.ObjectName, prefix), e.Err)
		}
	}
	if err := errors.Join(listErr, rmErr); err != nil {
		return d.mapErr(err, where{bucket: name})
	}
	for u := range c.core.ListIncompleteUploads(ctx, bkt, prefix, true) {
		if u.Err != nil {
			return d.mapErr(u.Err, where{bucket: name})
		}
		if err := c.core.AbortMultipartUpload(ctx, bkt, u.Key, u.UploadID); err != nil && minio.ToErrorResponse(err).Code != "NoSuchUpload" {
			return d.mapErr(err, where{bucket: name, upload: u.UploadID})
		}
	}
	return nil
}

func (d *driver) BucketUsage(ctx context.Context, req *connect.Request[storagev1.BucketUsageRequest]) (*connect.Response[storagev1.BucketUsageResponse], error) {
	c, err := d.conn()
	if err != nil {
		return nil, err
	}
	name := req.Msg.Bucket
	if _, err := d.readMarker(ctx, c, name, false); err != nil {
		return nil, err
	}
	d.mu.Lock()
	u := d.usage[name]
	d.mu.Unlock()
	if u != nil && time.Since(time.UnixMilli(u.MeasuredAtMs)) <= secs(c.cfg.UsageCacheSeconds) {
		return connect.NewResponse(u), nil
	}
	bkt, prefix := c.loc(name)
	u = &storagev1.BucketUsageResponse{MeasuredAtMs: time.Now().UnixMilli()}
	for o := range c.core.Client.ListObjects(ctx, bkt, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, d.mapErr(o.Err, where{bucket: name})
		}
		if !c.shared() && o.Key == markerKey {
			continue
		}
		u.Objects++
		u.Bytes += uint64(max(o.Size, 0))
	}
	for up := range c.core.ListIncompleteUploads(ctx, bkt, prefix, true) {
		if up.Err != nil {
			return nil, d.mapErr(up.Err, where{bucket: name})
		}
		u.Uploads++
		u.UploadBytes += uint64(max(up.Size, 0))
	}
	d.mu.Lock()
	d.usage[name] = u
	d.mu.Unlock()
	return connect.NewResponse(u), nil
}
