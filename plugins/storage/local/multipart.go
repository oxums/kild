package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/plugins/storage/internal/blob"
)

// uploadMeta is uploads/<id>/upload.json.
type uploadMeta struct {
	Key         string  `json:"key"`
	InitiatedMs int64   `json:"initiatedMs"`
	Headers     Headers `json:"headers"`
}

// partMeta is uploads/<id>/<nnnnn>.json; Data names the part's data file.
type partMeta struct {
	Number     uint32 `json:"number"`
	Data       string `json:"data"`
	ETag       string `json:"etag"`
	Size       uint64 `json:"size"`
	ModifiedMs int64  `json:"modifiedMs"`
}

// Upload ids are time-ordered hex, so sorting by id is sorting by initiation.
var uploadIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func newUploadID() string { return fmt.Sprintf("%016x", time.Now().UnixNano()) + randHex(8) }

func (b *bucket) uploadDir(id string) string { return filepath.Join(b.uploadsDir(), id) }

// loadUpload reads an upload; key must match when given.
func (b *bucket) loadUpload(id, key string) (*uploadMeta, error) {
	if !uploadIDPattern.MatchString(id) {
		return nil, blob.NoUpload(id)
	}
	data, err := os.ReadFile(filepath.Join(b.uploadDir(id), "upload.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, blob.NoUpload(id)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	var u uploadMeta
	if err := json.Unmarshal(data, &u); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("upload %s: upload.json is damaged: %w. Abort the upload and start again", id, err))
	}
	if key != "" && u.Key != key {
		return nil, blob.NoUpload(id)
	}
	return &u, nil
}

func (b *bucket) readParts(id string) ([]*partMeta, error) {
	files, err := os.ReadDir(b.uploadDir(id))
	if err != nil {
		return nil, err
	}
	var out []*partMeta
	for _, f := range files {
		n := f.Name()
		if !strings.HasSuffix(n, ".json") || n == "upload.json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(b.uploadDir(id), n))
		if err != nil {
			return nil, err
		}
		var p partMeta
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, fmt.Errorf("upload %s: part sidecar %s is damaged: %w", id, n, err)
		}
		out = append(out, &p)
	}
	sortParts(out)
	return out, nil
}

func (d *driver) CreateMultipartUpload(_ context.Context, req *connect.Request[storagev1.CreateMultipartUploadRequest]) (*connect.Response[storagev1.CreateMultipartUploadResponse], error) {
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
	id := newUploadID()
	if err := os.MkdirAll(b.uploadDir(id), 0o750); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	u := uploadMeta{Key: req.Msg.Key, InitiatedMs: nowMs(), Headers: headersFrom(req.Msg.Headers)}
	if err := writeJSON(b.tmpDir(), filepath.Join(b.uploadDir(id), "upload.json"), u, cfg.Fsync); err != nil {
		_ = os.RemoveAll(b.uploadDir(id))
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.usage = nil
	return connect.NewResponse(&storagev1.CreateMultipartUploadResponse{UploadId: id}), nil
}

func (d *driver) UploadPart(_ context.Context, s *connect.ClientStream[storagev1.UploadPartRequest]) (*connect.Response[storagev1.UploadPartResponse], error) {
	h, r, err := blob.PartStream(s)
	if err != nil {
		return nil, err
	}
	if h.PartNumber < 1 || h.PartNumber > blob.MaxPartNumber {
		return nil, blob.Invalid("part number %d is outside 1–%d", h.PartNumber, blob.MaxPartNumber)
	}
	b, cfg, err := d.bucket(h.Bucket)
	if err != nil {
		return nil, err
	}
	if _, err := b.loadUpload(h.UploadId, h.Key); err != nil {
		return nil, err
	}
	sp, err := b.spool(r, cfg, h.Size, h.ContentMd5)
	if err != nil {
		return nil, err
	}
	if err := b.open(cfg, h.Bucket); err != nil {
		sp.discard()
		return nil, err
	}
	defer b.mu.Unlock()
	if _, err := b.loadUpload(h.UploadId, h.Key); err != nil { // aborted meanwhile
		sp.discard()
		return nil, err
	}
	dir := b.uploadDir(h.UploadId)
	name := fmt.Sprintf("%05d", h.PartNumber)
	metaPath := filepath.Join(dir, name+".json")
	var old partMeta
	if data, err := os.ReadFile(metaPath); err == nil {
		_ = json.Unmarshal(data, &old)
	}
	p := partMeta{Number: h.PartNumber, Data: name + "-" + randHex(6) + ".part", ETag: sp.md5, Size: sp.size, ModifiedMs: nowMs()}
	if err := os.Rename(sp.path, filepath.Join(dir, p.Data)); err != nil {
		sp.discard()
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if err := writeJSON(b.tmpDir(), metaPath, p, cfg.Fsync); err != nil {
		_ = os.Remove(filepath.Join(dir, p.Data))
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if old.Data != "" && old.Data != p.Data { // a re-uploaded part replaces the old one
		_ = os.Remove(filepath.Join(dir, old.Data))
	}
	b.usage = nil
	return connect.NewResponse(&storagev1.UploadPartResponse{Etag: p.ETag}), nil
}

func (d *driver) CompleteMultipartUpload(_ context.Context, req *connect.Request[storagev1.CompleteMultipartUploadRequest]) (*connect.Response[storagev1.CompleteMultipartUploadResponse], error) {
	m := req.Msg
	b, cfg, err := d.bucket(m.Bucket)
	if err != nil {
		return nil, err
	}
	if err := b.open(cfg, m.Bucket); err != nil {
		return nil, err
	}
	u, err := b.loadUpload(m.UploadId, m.Key)
	var have []*partMeta
	if err == nil {
		have, err = b.readParts(m.UploadId)
	}
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	files, etags, size, err := checkParts(m.Parts, have, uint64(cfg.MinPartKiB*1024))
	if err != nil {
		return nil, err
	}
	if err := floor(b.dir, cfg, int64(size)); err != nil { //nolint:gosec // sizes fit in int64
		return nil, err
	}
	etag, err := blob.MultipartETag(etags)
	if err != nil {
		return nil, blob.Invalid("%v", err)
	}
	tmp, err := b.concat(m.UploadId, files, cfg)
	if err != nil {
		return nil, err
	}
	e := &entry{Key: m.Key, Size: size, ETag: etag, Parts: uint32(len(files)), ModifiedMs: nowMs(), Headers: u.Headers} //nolint:gosec // at most 10000
	if err := b.open(cfg, m.Bucket); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	defer b.mu.Unlock()
	if _, err := b.loadUpload(m.UploadId, m.Key); err != nil { // aborted or completed meanwhile
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := b.commit(tmp, e, cfg); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	b.dropUpload(m.UploadId)
	return connect.NewResponse(&storagev1.CompleteMultipartUploadResponse{Object: e.info(true)}), nil
}

// checkParts applies S3's CompleteMultipartUpload rules and returns the part
// data files in order, their ETags and the total size.
func checkParts(want []*storagev1.CompletedPart, have []*partMeta, minPart uint64) (files, etags []string, size uint64, err error) {
	if len(want) == 0 {
		return nil, nil, 0, blob.Invalid("CompleteMultipartUpload needs at least one part (MalformedXML)")
	}
	byNum := make(map[uint32]*partMeta, len(have))
	for _, p := range have {
		byNum[p.Number] = p
	}
	for i, w := range want {
		if i > 0 && w.PartNumber <= want[i-1].PartNumber {
			return nil, nil, 0, blob.Invalid("parts out of order: part %d follows part %d; list parts in ascending order (InvalidPartOrder)", w.PartNumber, want[i-1].PartNumber)
		}
		p := byNum[w.PartNumber]
		if p == nil {
			return nil, nil, 0, blob.Invalid("part %d was never uploaded (InvalidPart): upload it, or leave it out of the list", w.PartNumber)
		}
		if blob.NormETag(w.Etag) != p.ETag {
			return nil, nil, 0, blob.Invalid("part %d has ETag %s, not %s (InvalidPart): the part was re-uploaded since; use the ETag UploadPart returned last", w.PartNumber, p.ETag, blob.NormETag(w.Etag))
		}
		if i < len(want)-1 && p.Size < minPart {
			return nil, nil, 0, blob.Invalid("part %d is %d bytes, below the %d-byte minimum for every part but the last (EntityTooSmall): use larger parts", w.PartNumber, p.Size, minPart)
		}
		files = append(files, p.Data)
		etags = append(etags, p.ETag)
		size += p.Size
	}
	return files, etags, size, nil
}

// concat joins the part files into one temp file in tmp/.
func (b *bucket) concat(id string, files []string, cfg Config) (string, error) {
	out, err := os.CreateTemp(b.tmpDir(), "complete-*")
	if err != nil {
		return "", notFoundIfGone(err, b)
	}
	for _, f := range files {
		if err != nil {
			break
		}
		var in *os.File
		if in, err = os.Open(filepath.Join(b.uploadDir(id), f)); err != nil { //nolint:gosec // our own part file
			if errors.Is(err, fs.ErrNotExist) {
				err = blob.NoUpload(id)
			}
			break
		}
		_, err = io.Copy(out, in)
		_ = in.Close()
	}
	if err == nil && cfg.Fsync {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(out.Name())
		var ce *connect.Error
		if errors.As(err, &ce) {
			return "", err
		}
		return "", connect.NewError(connect.CodeInternal, fmt.Errorf("assemble upload %s: %w", id, err))
	}
	return out.Name(), nil
}

// dropUpload removes an upload's directory: renamed away first so it vanishes
// at once. Callers hold b.mu.
func (b *bucket) dropUpload(id string) {
	trash := filepath.Join(b.tmpDir(), "abort-"+id)
	if os.Rename(b.uploadDir(id), trash) == nil {
		go func() { _ = os.RemoveAll(trash) }()
	}
	b.usage = nil
}

func (d *driver) AbortMultipartUpload(_ context.Context, req *connect.Request[storagev1.AbortMultipartUploadRequest]) (*connect.Response[storagev1.AbortMultipartUploadResponse], error) {
	b, cfg, err := d.bucket(req.Msg.Bucket)
	if err != nil {
		return nil, err
	}
	if err := b.open(cfg, req.Msg.Bucket); err != nil {
		return nil, err
	}
	defer b.mu.Unlock()
	if _, err := b.loadUpload(req.Msg.UploadId, req.Msg.Key); err == nil {
		b.dropUpload(req.Msg.UploadId)
	} // idempotent: an unknown or finished upload is already gone
	return connect.NewResponse(&storagev1.AbortMultipartUploadResponse{}), nil
}

func (d *driver) ListParts(_ context.Context, req *connect.Request[storagev1.ListPartsRequest]) (*connect.Response[storagev1.ListPartsResponse], error) {
	m := req.Msg
	b, cfg, err := d.bucket(m.Bucket)
	if err != nil {
		return nil, err
	}
	if err := b.open(cfg, m.Bucket); err != nil {
		return nil, err
	}
	defer b.mu.Unlock()
	if _, err := b.loadUpload(m.UploadId, m.Key); err != nil {
		return nil, err
	}
	parts, err := b.readParts(m.UploadId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	limit := blob.ListLimit(m.MaxParts, blob.MaxListKeys)
	out := &storagev1.ListPartsResponse{}
	for _, p := range parts {
		if p.Number <= m.PartNumberMarker {
			continue
		}
		if len(out.Parts) == limit {
			out.Truncated = true
			break
		}
		out.Parts = append(out.Parts, &storagev1.Part{PartNumber: p.Number, Etag: p.ETag, Size: p.Size, LastModifiedMs: p.ModifiedMs})
	}
	if out.Truncated {
		out.NextPartNumberMarker = out.Parts[len(out.Parts)-1].PartNumber
	}
	return connect.NewResponse(out), nil
}

func (d *driver) ListMultipartUploads(_ context.Context, req *connect.Request[storagev1.ListMultipartUploadsRequest]) (*connect.Response[storagev1.ListMultipartUploadsResponse], error) {
	m := req.Msg
	b, cfg, err := d.bucket(m.Bucket)
	if err != nil {
		return nil, err
	}
	if err := b.open(cfg, m.Bucket); err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(b.uploadsDir())
	var all []*storagev1.Upload
	for _, e := range dirs {
		if u, lerr := b.loadUpload(e.Name(), ""); lerr == nil && strings.HasPrefix(u.Key, m.Prefix) {
			all = append(all, &storagev1.Upload{Key: u.Key, UploadId: e.Name(), InitiatedMs: u.InitiatedMs})
		}
	}
	b.mu.Unlock()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Key != all[j].Key {
			return all[i].Key < all[j].Key
		}
		return all[i].UploadId < all[j].UploadId
	})
	limit := blob.ListLimit(m.MaxUploads, blob.MaxListKeys)
	out := &storagev1.ListMultipartUploadsResponse{}
	for _, u := range all {
		// S3: with an upload id marker, uploads of key_marker after that id; then later keys.
		if m.KeyMarker != "" && (u.Key < m.KeyMarker || u.Key == m.KeyMarker && (m.UploadIdMarker == "" || u.UploadId <= m.UploadIdMarker)) {
			continue
		}
		if len(out.Uploads) == limit {
			out.Truncated = true
			break
		}
		out.Uploads = append(out.Uploads, u)
	}
	if out.Truncated {
		last := out.Uploads[len(out.Uploads)-1]
		out.NextKeyMarker, out.NextUploadIdMarker = last.Key, last.UploadId
	}
	return connect.NewResponse(out), nil
}
