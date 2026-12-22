package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// fakeStorage is an in-memory kild.storage.v1 component.
type fakeStorage struct {
	storagev1connect.UnimplementedStorageServiceHandler
	mu        sync.Mutex
	multipart bool
	minPart   uint64
	buckets   map[string]map[string][]byte
	uploads   map[string]map[uint32][]byte
	creates   int
	aborts    int
	puts      int
	failPart  uint32
	noToken   bool // says there is more, and not how to go on
}

func nf(format string, a ...any) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf(format, a...))
}

func (f *fakeStorage) GetCapabilities(context.Context, *connect.Request[storagev1.GetCapabilitiesRequest]) (*connect.Response[storagev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&storagev1.GetCapabilitiesResponse{Capabilities: &storagev1.Capabilities{Multipart: f.multipart, MinPartBytes: f.minPart}}), nil
}

func (f *fakeStorage) GetBucket(_ context.Context, r *connect.Request[storagev1.GetBucketRequest]) (*connect.Response[storagev1.GetBucketResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.buckets[r.Msg.Bucket] == nil {
		return nil, nf("bucket: %s", r.Msg.Bucket)
	}
	return connect.NewResponse(&storagev1.GetBucketResponse{Bucket: &storagev1.Bucket{Bucket: r.Msg.Bucket}}), nil
}

func (f *fakeStorage) CreateBucket(_ context.Context, r *connect.Request[storagev1.CreateBucketRequest]) (*connect.Response[storagev1.CreateBucketResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if f.buckets[r.Msg.Spec.Bucket] == nil {
		f.buckets[r.Msg.Spec.Bucket] = map[string][]byte{}
	}
	return connect.NewResponse(&storagev1.CreateBucketResponse{Bucket: &storagev1.Bucket{Bucket: r.Msg.Spec.Bucket}}), nil
}

func (f *fakeStorage) bucket(name string) (map[string][]byte, error) {
	b := f.buckets[name]
	if b == nil {
		return nil, nf("bucket: %s", name)
	}
	return b, nil
}

func (f *fakeStorage) PutObject(_ context.Context, s *connect.ClientStream[storagev1.PutObjectRequest]) (*connect.Response[storagev1.PutObjectResponse], error) {
	if !s.Receive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no header"))
	}
	h := s.Msg().GetHeader()
	var data []byte
	for s.Receive() {
		data = append(data, s.Msg().GetChunk()...)
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if h.Size >= 0 && int64(len(data)) != h.Size {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("size mismatch"))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.bucket(h.Bucket)
	if err != nil {
		return nil, err
	}
	f.puts++
	b[h.Key] = data
	return connect.NewResponse(&storagev1.PutObjectResponse{Object: &storagev1.ObjectInfo{Key: h.Key, Size: uint64(len(data))}}), nil
}

func (f *fakeStorage) object(bucket, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.bucket(bucket)
	if err != nil {
		return nil, err
	}
	data, ok := b[key]
	if !ok {
		return nil, nf("object: %s", key)
	}
	return data, nil
}

func (f *fakeStorage) GetObject(_ context.Context, r *connect.Request[storagev1.GetObjectRequest], s *connect.ServerStream[storagev1.GetObjectResponse]) error {
	data, err := f.object(r.Msg.Bucket, r.Msg.Key)
	if err != nil {
		return err
	}
	if r.Msg.HasRange {
		end := min(r.Msg.RangeEnd, uint64(len(data))-1)
		if r.Msg.RangeStart > end {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("bad range"))
		}
		data = data[r.Msg.RangeStart : end+1]
	}
	if err := s.Send(&storagev1.GetObjectResponse{Part: &storagev1.GetObjectResponse_Info{Info: &storagev1.ObjectInfo{Key: r.Msg.Key}}}); err != nil {
		return err
	}
	for len(data) > 0 {
		n := min(3, len(data))
		if err := s.Send(&storagev1.GetObjectResponse{Part: &storagev1.GetObjectResponse_Chunk{Chunk: data[:n]}}); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func (f *fakeStorage) HeadObject(_ context.Context, r *connect.Request[storagev1.HeadObjectRequest]) (*connect.Response[storagev1.HeadObjectResponse], error) {
	data, err := f.object(r.Msg.Bucket, r.Msg.Key)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.HeadObjectResponse{Object: &storagev1.ObjectInfo{Key: r.Msg.Key, Size: uint64(len(data)), LastModifiedMs: 1700000000000}}), nil
}

func (f *fakeStorage) ListObjects(_ context.Context, r *connect.Request[storagev1.ListObjectsRequest]) (*connect.Response[storagev1.ListObjectsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.bucket(r.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	var keys []string
	for k := range b {
		if strings.HasPrefix(k, r.Msg.Prefix) && k > r.Msg.ContinuationToken {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	res := &storagev1.ListObjectsResponse{}
	if len(keys) > 2 { // force paging
		keys, res.Truncated, res.NextContinuationToken = keys[:2], true, keys[1]
	}
	if f.noToken {
		res.NextContinuationToken = ""
	}
	for _, k := range keys {
		res.Objects = append(res.Objects, &storagev1.ObjectInfo{Key: k, Size: uint64(len(b[k])), LastModifiedMs: 1700000000000})
	}
	return connect.NewResponse(res), nil
}

func (f *fakeStorage) DeleteObject(_ context.Context, r *connect.Request[storagev1.DeleteObjectRequest]) (*connect.Response[storagev1.DeleteObjectResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.buckets[r.Msg.Bucket]; b != nil {
		delete(b, r.Msg.Key)
	}
	return connect.NewResponse(&storagev1.DeleteObjectResponse{}), nil
}

func (f *fakeStorage) CreateMultipartUpload(_ context.Context, r *connect.Request[storagev1.CreateMultipartUploadRequest]) (*connect.Response[storagev1.CreateMultipartUploadResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.bucket(r.Msg.Bucket); err != nil {
		return nil, err
	}
	id := fmt.Sprintf("u%d", len(f.uploads)+f.aborts+1)
	f.uploads[id] = map[uint32][]byte{}
	return connect.NewResponse(&storagev1.CreateMultipartUploadResponse{UploadId: id}), nil
}

func (f *fakeStorage) UploadPart(_ context.Context, s *connect.ClientStream[storagev1.UploadPartRequest]) (*connect.Response[storagev1.UploadPartResponse], error) {
	if !s.Receive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no header"))
	}
	h := s.Msg().GetHeader()
	var data []byte
	for s.Receive() {
		data = append(data, s.Msg().GetChunk()...)
	}
	if h.PartNumber == f.failPart {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("disk full"))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := f.uploads[h.UploadId]
	if parts == nil {
		return nil, nf("upload: %s", h.UploadId)
	}
	parts[h.PartNumber] = data
	return connect.NewResponse(&storagev1.UploadPartResponse{Etag: fmt.Sprintf("e%d", h.PartNumber)}), nil
}

func (f *fakeStorage) CompleteMultipartUpload(_ context.Context, r *connect.Request[storagev1.CompleteMultipartUploadRequest]) (*connect.Response[storagev1.CompleteMultipartUploadResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := f.uploads[r.Msg.UploadId]
	if parts == nil {
		return nil, nf("upload: %s", r.Msg.UploadId)
	}
	var all []byte
	for i, p := range r.Msg.Parts {
		data := parts[p.PartNumber]
		if p.PartNumber != uint32(i+1) || p.Etag != fmt.Sprintf("e%d", p.PartNumber) || (i < len(r.Msg.Parts)-1 && uint64(len(data)) < f.minPart) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad part %d (%d bytes)", p.PartNumber, len(data)))
		}
		all = append(all, data...)
	}
	delete(f.uploads, r.Msg.UploadId)
	f.buckets[r.Msg.Bucket][r.Msg.Key] = all
	return connect.NewResponse(&storagev1.CompleteMultipartUploadResponse{}), nil
}

func (f *fakeStorage) AbortMultipartUpload(_ context.Context, r *connect.Request[storagev1.AbortMultipartUploadRequest]) (*connect.Response[storagev1.AbortMultipartUploadResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.uploads, r.Msg.UploadId)
	f.aborts++
	return connect.NewResponse(&storagev1.AbortMultipartUploadResponse{}), nil
}

func startStorage(t *testing.T, f *fakeStorage) (*bucketDest, OpenEnv) {
	t.Helper()
	if f.buckets == nil {
		f.buckets = map[string]map[string][]byte{}
	}
	f.uploads = map[string]map[uint32][]byte{}
	mux := http.NewServeMux()
	mux.Handle(storagev1connect.NewStorageServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := storagev1connect.NewStorageServiceClient(srv.Client(), srv.URL)
	env := OpenEnv{Storage: func(id string) (storagev1connect.StorageServiceClient, error) {
		if id != "stor-1" {
			return nil, errors.New("no such instance")
		}
		return client, nil
	}}
	d, err := Open(context.Background(), KindBucket, env, json.RawMessage(`{"instanceId":"stor-1","bucket":"backups","prefix":"kild/"}`))
	if err != nil {
		t.Fatal(err)
	}
	return d.(*bucketDest), env
}

func smallBucketParts(t *testing.T) {
	t.Helper()
	oc, op := DefaultBucketChunkSize, DefaultBucketPartSize
	DefaultBucketChunkSize, DefaultBucketPartSize = 8, 32
	t.Cleanup(func() { DefaultBucketChunkSize, DefaultBucketPartSize = oc, op })
}

func TestBucketRoundTrip(t *testing.T) {
	smallBucketParts(t)
	f := &fakeStorage{multipart: true, minPart: 40}
	d, _ := startStorage(t, f)
	ctx := context.Background()
	data := []byte(strings.Repeat("0123456789abcdef", 9)) // 144 bytes: 4 parts of 40 (min_part_bytes wins over 32)

	if err := d.Put(ctx, "env/db/1.kbk", bytes.NewReader(data), -1); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 || !bytes.Equal(f.buckets["backups"]["kild/env/db/1.kbk"], data) || f.puts != 0 {
		t.Fatalf("multipart put: creates=%d puts=%d stored=%q", f.creates, f.puts, f.buckets["backups"]["kild/env/db/1.kbk"])
	}
	if err := d.Put(ctx, "env/db/2.kbk", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := d.Put(ctx, "tiny", strings.NewReader("hey"), -1); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 || f.puts != 2 || string(f.buckets["backups"]["kild/tiny"]) != "hey" {
		t.Fatalf("creates=%d puts=%d", f.creates, f.puts)
	}
	if err := d.Put(ctx, "short", bytes.NewReader(data[:5]), 10); !errors.Is(err, errSource) {
		t.Fatalf("short stream: %v", err)
	}
	if _, ok := f.buckets["backups"]["kild/short"]; ok {
		t.Fatal("short stream committed")
	}

	if got := readAll(t)(d.Get(ctx, "env/db/1.kbk", 0, -1)); !bytes.Equal(got, data) {
		t.Fatalf("get %q", got)
	}
	if got := readAll(t)(d.Get(ctx, "env/db/1.kbk", 10, 20)); !bytes.Equal(got, data[10:30]) {
		t.Fatalf("range %q", got)
	}
	if got := readAll(t)(d.Get(ctx, "env/db/1.kbk", 140, -1)); !bytes.Equal(got, data[140:]) {
		t.Fatalf("tail %q", got)
	}
	if _, err := d.Get(ctx, "nope", 0, -1); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	st, err := d.Stat(ctx, "env/db/2.kbk")
	if err != nil || st.Size != int64(len(data)) || st.Key != "env/db/2.kbk" || st.ModTime.UnixMilli() != 1700000000000 {
		t.Fatalf("stat %+v %v", st, err)
	}
	if _, err := d.Stat(ctx, "nope"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("stat missing: %v", err)
	}

	for _, k := range []string{"env/c", "env/a", "env/b"} {
		if err := d.Put(ctx, k, strings.NewReader(k), int64(len(k))); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.List(ctx, "env/")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range got {
		keys = append(keys, o.Key)
	}
	if strings.Join(keys, ",") != "env/a,env/b,env/c,env/db/1.kbk,env/db/2.kbk" {
		t.Fatalf("list %v", keys)
	}
	for range 2 {
		if err := d.Delete(ctx, "env/a"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Stat(ctx, "env/a"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatal("not deleted")
	}
	if free, _ := d.Free(ctx); free != -1 {
		t.Fatal("free")
	}
}

func TestBucketAbortAndErrors(t *testing.T) {
	smallBucketParts(t)
	f := &fakeStorage{multipart: true, minPart: 8, failPart: 2}
	d, env := startStorage(t, f)
	ctx := context.Background()
	err := d.Put(ctx, "big", bytes.NewReader(make([]byte, 100)), -1)
	wantProblem(t, err, "bucket_full", "stor-1")
	if f.aborts != 1 || len(f.uploads) != 0 {
		t.Fatalf("aborts=%d uploads=%d", f.aborts, len(f.uploads))
	}

	// Missing bucket: list is empty, delete succeeds.
	d2 := &bucketDest{c: d.c, instance: d.instance, bucket: "never", prefix: d.prefix}
	if l, err := d2.List(ctx, ""); err != nil || len(l) != 0 {
		t.Fatalf("list missing bucket: %v %v", l, err)
	}
	if err := d2.Delete(ctx, "x"); err != nil {
		t.Fatal(err)
	}

	_, err = Open(ctx, KindBucket, OpenEnv{}, json.RawMessage(`{"instanceId":"stor-1","bucket":"b"}`))
	wantProblem(t, err, "bucket_no_storage", "Settings → Components", "s3")
	_, err = Open(ctx, KindBucket, env, json.RawMessage(`{"instanceId":"other","bucket":"b"}`))
	wantProblem(t, err, "bucket_unreachable", "other")
	_, err = Open(ctx, KindBucket, env, json.RawMessage(`{"instanceId":"stor-1"}`))
	wantProblem(t, err, "bucket_config")
	if _, err := d.Get(ctx, "a/../../x", 0, -1); !errors.Is(err, errBadKey) {
		t.Fatalf("bad key: %v", err)
	}
}

func TestBucketNoMultipart(t *testing.T) {
	smallBucketParts(t)
	f := &fakeStorage{}
	d, _ := startStorage(t, f)
	data := bytes.Repeat([]byte("x"), 100)
	if err := d.Put(context.Background(), "k", bytes.NewReader(data), -1); err != nil {
		t.Fatal(err)
	}
	if f.puts != 1 || !bytes.Equal(f.buckets["backups"]["kild/k"], data) {
		t.Fatal("streamed put of unknown size failed")
	}
	rc, err := d.Get(context.Background(), "k", 0, 0)
	if b, _ := io.ReadAll(rc); err != nil || len(b) != 0 {
		t.Fatal("zero-length get")
	}
}
