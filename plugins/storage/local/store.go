package local

import (
	"crypto/md5" //nolint:gosec // S3 ETags are MD5
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/plugins/storage/internal/blob"
)

// bucketMeta is bucket.json.
type bucketMeta struct {
	Bucket    string            `json:"bucket"`
	CreatedMs int64             `json:"createdMs"`
	Labels    map[string]string `json:"labels,omitempty"`
}

func (m *bucketMeta) proto() *storagev1.Bucket {
	return &storagev1.Bucket{Bucket: m.Bucket, CreatedAtMs: m.CreatedMs, Labels: m.Labels}
}

// bucket is a loaded bucket. mu guards everything below it and is held only
// for metadata work, never while object data is copied.
type bucket struct {
	dir string

	mu      sync.Mutex
	meta    bucketMeta
	idx     *index // nil until first use
	deleted bool
	usage   *storagev1.BucketUsageResponse // nil: measure again
}

func (b *bucket) objectsDir() string { return filepath.Join(b.dir, "objects") }
func (b *bucket) uploadsDir() string { return filepath.Join(b.dir, "uploads") }
func (b *bucket) tmpDir() string     { return filepath.Join(b.dir, "tmp") }

func keyHash(key string) string {
	s := sha256.Sum256([]byte(key))
	return hex.EncodeToString(s[:])
}

// sidecarPath is where key's sidecar lives: objects/<hh>/<hash>.json.
func (b *bucket) sidecarPath(h string) string {
	return filepath.Join(b.objectsDir(), h[:2], h+".json")
}

func (b *bucket) dataPath(e *entry) string {
	h := keyHash(e.Key)
	return filepath.Join(b.objectsDir(), h[:2], e.Data)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// bucket returns a loaded bucket, reading bucket.json the first time.
func (d *driver) bucket(name string) (*bucket, Config, error) {
	root, cfg, err := d.state()
	if err != nil {
		return nil, cfg, err
	}
	if err := blob.CheckBucket(name); err != nil {
		return nil, cfg, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if b, ok := d.buckets[name]; ok {
		return b, cfg, nil
	}
	b := &bucket{dir: filepath.Join(root, name)}
	data, err := os.ReadFile(filepath.Join(b.dir, "bucket.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, cfg, blob.NoBucket(name)
	}
	if err == nil {
		err = json.Unmarshal(data, &b.meta)
	}
	if err != nil {
		return nil, cfg, connect.NewError(connect.CodeInternal, fmt.Errorf("bucket %s: bucket.json is unreadable: %w. Restore it from a backup, or recreate it with {\"bucket\":%q}", name, err, name))
	}
	// Clear writes a crash interrupted; nothing can be writing before the bucket is loaded.
	_ = os.RemoveAll(b.tmpDir())
	if err := os.MkdirAll(b.tmpDir(), 0o750); err != nil {
		return nil, cfg, connect.NewError(connect.CodeInternal, err)
	}
	d.buckets[name] = b
	return b, cfg, nil
}

// loadIndex builds the index from the sidecars and removes orphaned data and
// temp files. Callers hold b.mu.
func (b *bucket) loadIndex(workers int) error {
	if b.idx != nil {
		return nil
	}
	dirs, err := os.ReadDir(b.objectsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return connect.NewError(connect.CodeInternal, err)
	}
	var (
		mu      sync.Mutex
		entries []*entry
		wg      sync.WaitGroup
		jobs    = make(chan string)
		firstEr error
	)
	for range max(1, workers) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for dir := range jobs {
				es, err := loadShard(dir)
				mu.Lock()
				entries = append(entries, es...)
				if err != nil && firstEr == nil {
					firstEr = err
				}
				mu.Unlock()
			}
		}()
	}
	for _, sd := range dirs {
		if sd.IsDir() {
			jobs <- filepath.Join(b.objectsDir(), sd.Name())
		}
	}
	close(jobs)
	wg.Wait()
	if firstEr != nil {
		return connect.NewError(connect.CodeInternal, firstEr)
	}
	ix := newIndex()
	ix.keys = make([]string, 0, len(entries))
	for _, e := range entries {
		ix.m[e.Key] = e
		ix.keys = append(ix.keys, e.Key)
		ix.bytes += e.Size
	}
	slices.Sort(ix.keys)
	b.idx = ix
	return nil
}

// loadShard reads one objects/<hh> directory and deletes data files no sidecar names.
func loadShard(dir string) ([]*entry, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []*entry
	used := map[string]bool{}
	for _, f := range files {
		name := f.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		var e entry
		if err := json.Unmarshal(data, &e); err != nil || keyHash(e.Key) != strings.TrimSuffix(name, ".json") {
			return nil, fmt.Errorf("sidecar %s is damaged (%v): move it away to drop that object, then restart the component", filepath.Join(dir, name), err)
		}
		used[e.Data] = true
		out = append(out, &e)
	}
	for _, f := range files {
		if n := f.Name(); strings.HasSuffix(n, ".data") && !used[n] {
			_ = os.Remove(filepath.Join(dir, n)) // orphan of an interrupted write
		}
	}
	return out, nil
}

// open locks b with its index loaded, refusing a deleted bucket.
func (b *bucket) open(cfg Config, name string) error {
	b.mu.Lock()
	if b.deleted {
		b.mu.Unlock()
		return blob.NoBucket(name)
	}
	if err := b.loadIndex(cfg.IndexWorkers); err != nil {
		b.mu.Unlock()
		return err
	}
	return nil
}

// ---- writing ----

// spooled is data written to tmp/, flushed and closed.
type spooled struct {
	path string
	size uint64
	md5  string
}

func (s *spooled) discard() {
	if s != nil && s.path != "" {
		_ = os.Remove(s.path)
	}
}

// floor refuses a write that would take the disk below the free-space floor.
func floor(dir string, cfg Config, size int64) error {
	free, ok := freeBytes(dir)
	if !ok {
		return nil
	}
	need := gib(cfg.MinFreeGiB) + uint64(max(size, 0))
	if free < need {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"not enough disk space: %.2f GiB free on the disk holding %s, and this write would go below the %g GiB floor (minFreeGiB). "+
				"Free up space (delete objects or unused images: kild agent images prune), move root to a larger disk, or lower minFreeGiB in the s/local instance config",
			float64(free)/(1<<30), dir, cfg.MinFreeGiB))
	}
	return nil
}

// spool writes r to a temp file in b's tmp/, checking size, limit and MD5.
func (b *bucket) spool(r io.Reader, cfg Config, size int64, wantMD5 string) (*spooled, error) {
	if err := floor(b.dir, cfg, size); err != nil {
		return nil, err
	}
	limit := gib(cfg.MaxObjectGiB)
	if limit > 0 && size > 0 && uint64(size) > limit {
		return nil, tooBig(uint64(size), cfg)
	}
	if err := os.MkdirAll(b.tmpDir(), 0o750); err != nil {
		return nil, notFoundIfGone(err, b)
	}
	f, err := os.CreateTemp(b.tmpDir(), "put-*")
	if err != nil {
		return nil, notFoundIfGone(err, b)
	}
	s := &spooled{path: f.Name()}
	h := md5.New() //nolint:gosec // S3 ETag
	src := r
	if limit > 0 {
		src = io.LimitReader(r, int64(limit)+1) //nolint:gosec // limit is at most 1 EiB
	}
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if err == nil && cfg.Fsync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	s.size, s.md5 = uint64(n), hexSum(h) //nolint:gosec // n >= 0
	switch {
	case err != nil:
		s.discard()
		var ce *connect.Error
		if errors.As(err, &ce) {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("write object data: %w", err))
	case limit > 0 && s.size > limit:
		s.discard()
		return nil, tooBig(s.size, cfg)
	case size >= 0 && s.size != uint64(size):
		s.discard()
		return nil, blob.Invalid("incomplete body: the header announced %d bytes but %d arrived; the upload was discarded, resend it", size, s.size)
	case wantMD5 != "" && blob.NormETag(wantMD5) != s.md5:
		s.discard()
		return nil, blob.BadDigest(blob.NormETag(wantMD5), s.md5)
	}
	return s, nil
}

func hexSum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

func tooBig(size uint64, cfg Config) error {
	return blob.Invalid("object too large: %d bytes is over this store's %g GiB limit (maxObjectGiB). Raise maxObjectGiB in the s/local instance config, or split the data", size, cfg.MaxObjectGiB)
}

func notFoundIfGone(err error, b *bucket) error {
	if errors.Is(err, fs.ErrNotExist) {
		return blob.NoBucket(b.meta.Bucket)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// writeJSON writes v to path through a temp file in tmp, flushed and renamed.
func writeJSON(tmpDir, path string, v any, sync bool) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(tmpDir, "meta-*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && sync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// syncDir makes a rename durable (Unix; Windows has no directory fsync).
func syncDir(dir string, on bool) {
	if !on || runtime.GOOS == "windows" {
		return
	}
	if f, err := os.Open(dir); err == nil { //nolint:gosec // our own directory
		_ = f.Sync()
		_ = f.Close()
	}
}

// commit makes data the object e.Key: data file renamed into place, then the
// sidecar (the commit point), then the old data file removed. Callers hold b.mu.
func (b *bucket) commit(data string, e *entry, cfg Config) error {
	h := keyHash(e.Key)
	shard := filepath.Join(b.objectsDir(), h[:2])
	if err := os.MkdirAll(shard, 0o750); err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	e.Data = h + "-" + randHex(6) + ".data"
	if err := os.Rename(data, filepath.Join(shard, e.Data)); err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("store object data: %w", err))
	}
	if err := writeJSON(b.tmpDir(), b.sidecarPath(h), e, cfg.Fsync); err != nil {
		_ = os.Remove(filepath.Join(shard, e.Data))
		return connect.NewError(connect.CodeInternal, fmt.Errorf("store object metadata: %w", err))
	}
	syncDir(shard, cfg.Fsync)
	old := b.idx.m[e.Key]
	b.idx.put(e)
	b.usage = nil
	if old != nil && old.Data != e.Data {
		// On Windows a reader may still hold it open; the next index load removes it then.
		_ = os.Remove(filepath.Join(shard, old.Data))
	}
	return nil
}

// remove deletes key: the sidecar first (the commit point), then its data.
// Callers hold b.mu.
func (b *bucket) remove(key string) error {
	e := b.idx.m[key]
	if e == nil {
		return nil
	}
	if err := os.Remove(b.sidecarPath(keyHash(key))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("delete %s: %w", key, err))
	}
	_ = os.Remove(b.dataPath(e))
	b.idx.del(key)
	b.usage = nil
	return nil
}

// lookup copies key's entry under the lock.
func (d *driver) lookup(bucketName, key string) (*bucket, entry, Config, error) {
	b, cfg, err := d.bucket(bucketName)
	if err != nil {
		return nil, entry{}, cfg, err
	}
	if err := blob.CheckKey(key); err != nil {
		return nil, entry{}, cfg, err
	}
	if err := b.open(cfg, bucketName); err != nil {
		return nil, entry{}, cfg, err
	}
	defer b.mu.Unlock()
	e := b.idx.m[key]
	if e == nil {
		return nil, entry{}, cfg, blob.NoObject(key)
	}
	return b, *e, cfg, nil
}

// openData opens key's data, retrying when a concurrent overwrite replaced
// the file between the lookup and the open.
func (d *driver) openData(bucketName, key string) (*os.File, entry, Config, error) {
	for range 5 {
		b, e, cfg, err := d.lookup(bucketName, key)
		if err != nil {
			return nil, e, cfg, err
		}
		f, err := os.Open(b.dataPath(&e))
		if err == nil {
			return f, e, cfg, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, e, cfg, connect.NewError(connect.CodeInternal, err)
		}
		time.Sleep(time.Millisecond)
	}
	return nil, entry{}, Config{}, connect.NewError(connect.CodeAborted, fmt.Errorf("object %s kept changing while it was being read: retry", key))
}

func (e *entry) info(withMeta bool) *storagev1.ObjectInfo {
	o := &storagev1.ObjectInfo{Key: e.Key, Size: e.Size, Etag: e.ETag, LastModifiedMs: e.ModifiedMs, Parts: e.Parts,
		ContentType: e.Headers.ContentType, CacheControl: e.Headers.CacheControl, ContentDisposition: e.Headers.ContentDisposition,
		ContentEncoding: e.Headers.ContentEncoding, ContentLanguage: e.Headers.ContentLanguage}
	if withMeta {
		o.Metadata = e.Headers.Metadata
	}
	return o
}

func headersFrom(h *storagev1.ObjectHeaders) Headers {
	if h == nil {
		return Headers{}
	}
	var md map[string]string
	if len(h.Metadata) > 0 {
		md = make(map[string]string, len(h.Metadata))
		for k, v := range h.Metadata {
			md[strings.ToLower(k)] = v
		}
	}
	return Headers{ContentType: h.ContentType, CacheControl: h.CacheControl, ContentDisposition: h.ContentDisposition,
		ContentEncoding: h.ContentEncoding, ContentLanguage: h.ContentLanguage, Metadata: md}
}

// linkOrCopy makes dst a copy of src: a hard link when the filesystem allows
// (data files are never modified in place), else a byte copy.
func linkOrCopy(src, dst string, sync bool) error {
	if os.Link(src, dst) == nil {
		return nil
	}
	in, err := os.Open(src) //nolint:gosec // our own data file
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst) //nolint:gosec // our own temp path
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil && sync {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
