package s3gw

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// ---- in-memory storage component ----

type memObject struct {
	info *storagev1.ObjectInfo
	data []byte
}

type memUpload struct {
	key     string
	headers *storagev1.ObjectHeaders
	parts   map[uint32]*memObject
	created int64
}

type memStorage struct {
	storagev1connect.UnimplementedStorageServiceHandler
	mu       sync.Mutex
	buckets  map[string]map[string]*memObject
	uploads  map[string]*memUpload // id -> upload (bucket ignored: ids are unique)
	nextID   int
	minPart  int
	putCalls int
}

func newMemStorage(buckets ...string) *memStorage {
	m := &memStorage{buckets: map[string]map[string]*memObject{}, uploads: map[string]*memUpload{}, minPart: 5 << 20}
	for _, b := range buckets {
		m.buckets[b] = map[string]*memObject{}
	}
	return m
}

func (m *memStorage) bucket(name string) (map[string]*memObject, error) {
	b, ok := m.buckets[name]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("bucket: "+name))
	}
	return b, nil
}

func md5hex(b []byte) string { s := md5.Sum(b); return hex.EncodeToString(s[:]) }

func infoFrom(key string, h *storagev1.ObjectHeaders, data []byte, etag string, parts uint32) *storagev1.ObjectInfo {
	if h == nil {
		h = &storagev1.ObjectHeaders{}
	}
	return &storagev1.ObjectInfo{Key: key, Size: uint64(len(data)), Etag: etag, LastModifiedMs: time.Now().UnixMilli(),
		ContentType: h.ContentType, CacheControl: h.CacheControl, ContentDisposition: h.ContentDisposition,
		ContentEncoding: h.ContentEncoding, ContentLanguage: h.ContentLanguage, Metadata: h.Metadata, Parts: parts}
}

func (m *memStorage) PutObject(ctx context.Context, st *connect.ClientStream[storagev1.PutObjectRequest]) (*connect.Response[storagev1.PutObjectResponse], error) {
	if !st.Receive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no header"))
	}
	h := st.Msg().GetHeader()
	var buf bytes.Buffer
	for st.Receive() {
		buf.Write(st.Msg().GetChunk())
	}
	if err := st.Err(); err != nil {
		return nil, err // aborted stream: keep nothing
	}
	if h.Size >= 0 && int64(buf.Len()) != h.Size {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("size %d != %d", buf.Len(), h.Size))
	}
	if h.ContentMd5 != "" && h.ContentMd5 != md5hex(buf.Bytes()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("bad digest"))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putCalls++
	b, err := m.bucket(h.Bucket)
	if err != nil {
		return nil, err
	}
	o := &memObject{info: infoFrom(h.Key, h.Headers, buf.Bytes(), md5hex(buf.Bytes()), 0), data: buf.Bytes()}
	b[h.Key] = o
	return connect.NewResponse(&storagev1.PutObjectResponse{Object: o.info}), nil
}

func (m *memStorage) get(bucket, key string) (*memObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(bucket)
	if err != nil {
		return nil, err
	}
	o, ok := b[key]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("object: "+key))
	}
	return o, nil
}

func (m *memStorage) GetObject(ctx context.Context, r *connect.Request[storagev1.GetObjectRequest], st *connect.ServerStream[storagev1.GetObjectResponse]) error {
	o, err := m.get(r.Msg.Bucket, r.Msg.Key)
	if err != nil {
		return err
	}
	if r.Msg.IfMatch != "" && r.Msg.IfMatch != o.info.Etag {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("etag changed"))
	}
	data := o.data
	if r.Msg.HasRange {
		end := min(r.Msg.RangeEnd, uint64(len(data))-1)
		if r.Msg.RangeStart > end {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("bad range"))
		}
		data = data[r.Msg.RangeStart : end+1]
	}
	if err := st.Send(&storagev1.GetObjectResponse{Part: &storagev1.GetObjectResponse_Info{Info: o.info}}); err != nil {
		return err
	}
	for len(data) > 0 {
		n := min(len(data), 256<<10)
		if err := st.Send(&storagev1.GetObjectResponse{Part: &storagev1.GetObjectResponse_Chunk{Chunk: data[:n]}}); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func (m *memStorage) HeadObject(ctx context.Context, r *connect.Request[storagev1.HeadObjectRequest]) (*connect.Response[storagev1.HeadObjectResponse], error) {
	o, err := m.get(r.Msg.Bucket, r.Msg.Key)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.HeadObjectResponse{Object: o.info}), nil
}

// ListObjects: tokens are "k:<key>" or "p:<prefix>" (the last entry returned).
func (m *memStorage) ListObjects(ctx context.Context, r *connect.Request[storagev1.ListObjectsRequest]) (*connect.Response[storagev1.ListObjectsResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(r.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(b))
	for k := range b {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	after, skipPrefix := r.Msg.StartAfter, ""
	if t := r.Msg.ContinuationToken; t != "" {
		after = t[2:]
		if t[0] == 'p' {
			skipPrefix = after
		}
	}
	maxKeys := int(r.Msg.MaxKeys)
	if maxKeys == 0 || maxKeys > 1000 {
		maxKeys = 1000
	}
	out := &storagev1.ListObjectsResponse{}
	last := ""
	for _, k := range keys {
		if k <= after || !strings.HasPrefix(k, r.Msg.Prefix) || skipPrefix != "" && strings.HasPrefix(k, skipPrefix) {
			continue
		}
		entry, isPrefix := k, false
		if d := r.Msg.Delimiter; d != "" {
			if i := strings.Index(k[len(r.Msg.Prefix):], d); i >= 0 {
				entry, isPrefix = k[:len(r.Msg.Prefix)+i+len(d)], true
				if len(out.CommonPrefixes) > 0 && out.CommonPrefixes[len(out.CommonPrefixes)-1] == entry {
					continue
				}
			}
		}
		if len(out.Objects)+len(out.CommonPrefixes) == maxKeys {
			out.Truncated = true
			out.NextContinuationToken = last
			break
		}
		if isPrefix {
			out.CommonPrefixes = append(out.CommonPrefixes, entry)
			last = "p:" + entry
		} else {
			out.Objects = append(out.Objects, b[k].info)
			last = "k:" + k
		}
	}
	return connect.NewResponse(out), nil
}

func (m *memStorage) DeleteObject(ctx context.Context, r *connect.Request[storagev1.DeleteObjectRequest]) (*connect.Response[storagev1.DeleteObjectResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(r.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	delete(b, r.Msg.Key)
	return connect.NewResponse(&storagev1.DeleteObjectResponse{}), nil
}

func (m *memStorage) DeleteObjects(ctx context.Context, r *connect.Request[storagev1.DeleteObjectsRequest]) (*connect.Response[storagev1.DeleteObjectsResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(r.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	out := &storagev1.DeleteObjectsResponse{}
	for _, k := range r.Msg.Keys {
		delete(b, k)
		out.Results = append(out.Results, &storagev1.DeleteResult{Key: k})
	}
	return connect.NewResponse(out), nil
}

func (m *memStorage) CopyObject(ctx context.Context, r *connect.Request[storagev1.CopyObjectRequest]) (*connect.Response[storagev1.CopyObjectResponse], error) {
	src, err := m.get(r.Msg.SrcBucket, r.Msg.SrcKey)
	if err != nil {
		return nil, err
	}
	if r.Msg.IfMatch != "" && r.Msg.IfMatch != src.info.Etag {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("etag changed"))
	}
	h := &storagev1.ObjectHeaders{ContentType: src.info.ContentType, CacheControl: src.info.CacheControl, ContentDisposition: src.info.ContentDisposition,
		ContentEncoding: src.info.ContentEncoding, ContentLanguage: src.info.ContentLanguage, Metadata: src.info.Metadata}
	if r.Msg.ReplaceHeaders {
		h = r.Msg.Headers
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(r.Msg.DstBucket)
	if err != nil {
		return nil, err
	}
	o := &memObject{info: infoFrom(r.Msg.DstKey, h, src.data, src.info.Etag, src.info.Parts), data: src.data}
	b[r.Msg.DstKey] = o
	return connect.NewResponse(&storagev1.CopyObjectResponse{Object: o.info}), nil
}

func (m *memStorage) CreateMultipartUpload(ctx context.Context, r *connect.Request[storagev1.CreateMultipartUploadRequest]) (*connect.Response[storagev1.CreateMultipartUploadResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.bucket(r.Msg.Bucket); err != nil {
		return nil, err
	}
	m.nextID++
	id := fmt.Sprintf("upload-%d", m.nextID)
	m.uploads[id] = &memUpload{key: r.Msg.Key, headers: r.Msg.Headers, parts: map[uint32]*memObject{}, created: time.Now().UnixMilli()}
	return connect.NewResponse(&storagev1.CreateMultipartUploadResponse{UploadId: id}), nil
}

func (m *memStorage) upload(id string) (*memUpload, error) {
	u, ok := m.uploads[id]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("upload: "+id))
	}
	return u, nil
}

func (m *memStorage) UploadPart(ctx context.Context, st *connect.ClientStream[storagev1.UploadPartRequest]) (*connect.Response[storagev1.UploadPartResponse], error) {
	if !st.Receive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no header"))
	}
	h := st.Msg().GetHeader()
	var buf bytes.Buffer
	for st.Receive() {
		buf.Write(st.Msg().GetChunk())
	}
	if err := st.Err(); err != nil {
		return nil, err
	}
	if h.ContentMd5 != "" && h.ContentMd5 != md5hex(buf.Bytes()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("bad digest"))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.upload(h.UploadId)
	if err != nil {
		return nil, err
	}
	etag := md5hex(buf.Bytes())
	u.parts[h.PartNumber] = &memObject{info: &storagev1.ObjectInfo{Size: uint64(buf.Len()), Etag: etag, LastModifiedMs: time.Now().UnixMilli()}, data: buf.Bytes()}
	return connect.NewResponse(&storagev1.UploadPartResponse{Etag: etag}), nil
}

func (m *memStorage) CompleteMultipartUpload(ctx context.Context, r *connect.Request[storagev1.CompleteMultipartUploadRequest]) (*connect.Response[storagev1.CompleteMultipartUploadResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.upload(r.Msg.UploadId)
	if err != nil {
		return nil, err
	}
	b, err := m.bucket(r.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	var data, sums []byte
	for i, p := range r.Msg.Parts {
		part, ok := u.parts[p.PartNumber]
		if !ok || part.info.Etag != p.Etag {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("part %d not found", p.PartNumber))
		}
		if i < len(r.Msg.Parts)-1 && len(part.data) < m.minPart {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("part %d too small", p.PartNumber))
		}
		data = append(data, part.data...)
		raw, _ := hex.DecodeString(part.info.Etag)
		sums = append(sums, raw...)
	}
	etag := fmt.Sprintf("%s-%d", md5hex(sums), len(r.Msg.Parts))
	o := &memObject{info: infoFrom(u.key, u.headers, data, etag, uint32(len(r.Msg.Parts))), data: data}
	b[u.key] = o
	delete(m.uploads, r.Msg.UploadId)
	return connect.NewResponse(&storagev1.CompleteMultipartUploadResponse{Object: o.info}), nil
}

func (m *memStorage) AbortMultipartUpload(ctx context.Context, r *connect.Request[storagev1.AbortMultipartUploadRequest]) (*connect.Response[storagev1.AbortMultipartUploadResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.uploads, r.Msg.UploadId)
	return connect.NewResponse(&storagev1.AbortMultipartUploadResponse{}), nil
}

func (m *memStorage) ListParts(ctx context.Context, r *connect.Request[storagev1.ListPartsRequest]) (*connect.Response[storagev1.ListPartsResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.upload(r.Msg.UploadId)
	if err != nil {
		return nil, err
	}
	var nums []uint32
	for n := range u.parts {
		if n > r.Msg.PartNumberMarker {
			nums = append(nums, n)
		}
	}
	slices.Sort(nums)
	out := &storagev1.ListPartsResponse{}
	maxParts := int(r.Msg.MaxParts)
	for i, n := range nums {
		if i == maxParts {
			out.Truncated, out.NextPartNumberMarker = true, nums[i-1]
			break
		}
		p := u.parts[n]
		out.Parts = append(out.Parts, &storagev1.Part{PartNumber: n, Etag: p.info.Etag, Size: p.info.Size, LastModifiedMs: p.info.LastModifiedMs})
	}
	return connect.NewResponse(out), nil
}

func (m *memStorage) ListMultipartUploads(ctx context.Context, r *connect.Request[storagev1.ListMultipartUploadsRequest]) (*connect.Response[storagev1.ListMultipartUploadsResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := &storagev1.ListMultipartUploadsResponse{}
	for id, u := range m.uploads {
		if strings.HasPrefix(u.key, r.Msg.Prefix) {
			out.Uploads = append(out.Uploads, &storagev1.Upload{Key: u.key, UploadId: id, InitiatedMs: u.created})
		}
	}
	sort.Slice(out.Uploads, func(i, j int) bool { return out.Uploads[i].Key < out.Uploads[j].Key })
	return connect.NewResponse(out), nil
}

func (m *memStorage) usage(bucket string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, o := range m.buckets[bucket] {
		n += int64(len(o.data))
	}
	return n
}

// ---- in-memory resolver ----

type usedCall struct {
	op      string
	in, out int64
}

type memResolver struct {
	mu      sync.Mutex
	keys    map[string]*Key
	buckets map[string]*Bucket
	store   *memStorage
	used    []usedCall
}

func (r *memResolver) Key(_ context.Context, id string) (*Key, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.keys[id]
	if !ok {
		return nil, ErrNoKey
	}
	return k, nil
}

func (r *memResolver) Bucket(_ context.Context, name string) (*Bucket, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.buckets[name]
	if !ok {
		return nil, ErrNoBucket
	}
	return b, nil
}

func (r *memResolver) Usage(_ context.Context, b *Bucket) (int64, error) {
	return r.store.usage(b.Backend), nil
}

func (r *memResolver) Used(_ context.Context, _ *Key, _ *Bucket, op string, in, out int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.used = append(r.used, usedCall{op, in, out})
}

// ---- environment ----

const (
	rwID, rwSecret       = "KILDRWKEY0000001", "rw-secret-0000000000000000000000000000000"
	roID, roSecret       = "KILDROKEY0000001", "ro-secret-0000000000000000000000000000000"
	otherID, otherSecret = "KILDOTHER0000001", "other-secret-00000000000000000000000000000"
	awsID, awsSecret     = "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
)

type env struct {
	t     *testing.T
	store *memStorage
	res   *memResolver
	cfg   *config.Resolver
	gw    *Gateway
	srv   *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st := newMemStorage("kild-photos", "kild-other", "kild-public", "kild-example")
	path, h := storagev1connect.NewStorageServiceHandler(st)
	mux := http.NewServeMux()
	mux.Handle(path, h)
	cs := httptest.NewUnstartedServer(mux)
	cs.EnableHTTP2 = true
	cs.StartTLS()
	t.Cleanup(cs.Close)
	client := storagev1connect.NewStorageServiceClient(cs.Client(), cs.URL)
	now := time.Now()
	res := &memResolver{store: st,
		keys: map[string]*Key{
			rwID:    {AccessKeyID: rwID, Secret: rwSecret, Bucket: "photos", Permission: PermReadWrite},
			roID:    {AccessKeyID: roID, Secret: roSecret, Bucket: "photos", Permission: PermRead},
			otherID: {AccessKeyID: otherID, Secret: otherSecret, Bucket: "other", Permission: PermReadWrite},
			awsID:   {AccessKeyID: awsID, Secret: awsSecret, Bucket: "examplebucket", Permission: PermReadWrite},
		},
		buckets: map[string]*Bucket{
			"photos":        {Name: "photos", Backend: "kild-photos", Storage: client, CreatedAt: now},
			"other":         {Name: "other", Backend: "kild-other", Storage: client, CreatedAt: now},
			"public":        {Name: "public", Backend: "kild-public", Storage: client, PublicRead: true, CreatedAt: now},
			"examplebucket": {Name: "examplebucket", Backend: "kild-example", Storage: client, CreatedAt: now},
		}}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	gw := New(Options{Resolver: res, Config: cfg, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	return &env{t: t, store: st, res: res, cfg: cfg, gw: gw, srv: srv}
}

func (e *env) set(key string, v any) {
	e.t.Helper()
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) bucket(name string) *Bucket {
	b, _ := e.res.Bucket(context.Background(), name)
	return b
}

// sign signs r with SigV4 header auth (signed headers: host and every
// x-amz-* and content-* header present) and returns the seed signature,
// signing key and scope for chunk signing.
func sign(r *http.Request, id, secret, region, payload string, now time.Time) (string, []byte, string) {
	amzDate := now.UTC().Format(amzDateFormat)
	r.Header.Set("x-amz-date", amzDate)
	r.Header.Set("x-amz-content-sha256", payload)
	signed := []string{"host"}
	for k := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || strings.HasPrefix(lk, "content-") {
			signed = append(signed, lk)
		}
	}
	if r.ContentLength > 0 && r.Header.Get("Content-Length") == "" {
		signed = append(signed, "content-length")
	}
	slices.Sort(signed)
	signed = slices.Compact(signed)
	cred := credential{accessKey: id, date: amzDate[:8], region: region, service: "s3"}
	hdr := func(n string) []string {
		switch n {
		case "host":
			if r.Host != "" {
				return []string{r.Host}
			}
			return []string{r.URL.Host}
		case "content-length":
			return []string{fmt.Sprint(r.ContentLength)}
		}
		return slices.Clone(r.Header.Values(n))
	}
	creq := canonicalRequest(r.Method, r.URL.Path, canonicalQuery(r.URL.Query(), ""), signed, hdr, payload)
	key := signingKey(secret, cred.date, region, "s3")
	sig := signature(key, stringToSign(amzDate, cred.scope(), creq))
	r.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s", sigAlgorithm, id, cred.scope(), strings.Join(signed, ";"), sig))
	return sig, key, cred.scope()
}

// do sends r and returns status, body and headers.
func do(t *testing.T, r *http.Request) (int, string, http.Header) {
	t.Helper()
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func mustReq(t *testing.T, method, url string, body []byte) *http.Request {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	r, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func wantCode(t *testing.T, status int, body string, wantStatus int, code string) {
	t.Helper()
	if status != wantStatus || code != "" && !strings.Contains(body, "<Code>"+code+"</Code>") {
		t.Fatalf("got %d %s, want %d %s", status, body, wantStatus, code)
	}
}
