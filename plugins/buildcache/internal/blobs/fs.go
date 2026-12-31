// Package blobs is the tool cache blob store (D206): the BlobStat, BlobGet,
// BlobPut and BlobDelete calls over a Backend (rpc.go), and the Backend on a
// local disk (Store, here) that bc/local and bc/fake use. Store keeps
// one file per blob: the body, then a JSON trailer
// (key, size, SHA-256, meta, created), its length (4 bytes, big-endian) and
// the magic "KTC1". A blob is written under a temporary name in its own
// directory, synced and renamed over the final name, so a reader sees either
// the old whole blob or the new whole blob, never a part (a crash leaves at
// most a temporary file, swept by Delete). A file whose length disagrees
// with its trailer is treated as missing and removed. The last use is the
// file's modification time, touched on every read, which pruning orders by.
//
// Paths: <root>/<workspace>/<project>/<tool>/<scope>/<h[:2]>/<h>, h being
// the SHA-256 of the key, so no key reaches the file system as a path.
package blobs

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

const (
	magic      = "KTC1"
	tmpPrefix  = ".tmp-"
	maxTrailer = 64 << 10
	// MaxMeta is the most meta a blob keeps, keys and values together.
	MaxMeta = 1024
	// tmpAge is how old a temporary file must be before Delete sweeps it.
	tmpAge = time.Hour
)

// Errors the components map to connect codes.
var (
	ErrNotFound = errors.New("no such blob")
	ErrInvalid  = errors.New("invalid blob request")
	ErrTooLarge = errors.New("blob too large")
)

var keyRe = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

// ValidKey checks a tool's key: [A-Za-z0-9._-] segments joined by '/', no
// "." or ".." segment, at most 512 bytes (as the core's gateway checks it).
func ValidKey(k string) error {
	if k == "" || len(k) > 512 || !keyRe.MatchString(k) {
		return fmt.Errorf("%w: key %.80q must be 1 to 512 characters of A-Z a-z 0-9 . _ - in segments joined by /", ErrInvalid, k)
	}
	for _, s := range strings.Split(k, "/") {
		if s == "." || s == ".." {
			return fmt.Errorf("%w: key %.80q has a %q segment", ErrInvalid, k, s)
		}
	}
	return nil
}

// ValidPrefix checks a key's location fields: a workspace always, tool and
// scope with the key's own characters.
func ValidPrefix(k *buildcachev1.BlobKey) error {
	if k.GetWorkspaceId() == "" {
		return fmt.Errorf("%w: /key/workspaceId is required: blobs are never shared across workspaces", ErrInvalid)
	}
	for _, v := range []string{k.GetProjectId(), k.GetTool(), k.GetScope()} {
		if v != "" && (len(v) > 128 || !plain.MatchString(strings.TrimPrefix(v, "_"))) {
			return fmt.Errorf("%w: %.80q is not a valid project, tool or scope", ErrInvalid, v)
		}
	}
	return nil
}

func validMeta(m map[string]string) error {
	n := 0
	for k, v := range m {
		n += len(k) + len(v)
	}
	if n > MaxMeta {
		return fmt.Errorf("%w: meta is %d bytes, over %d", ErrInvalid, n, MaxMeta)
	}
	return nil
}

var plain = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

// Seg makes an id one path segment; odd values are hashed (as bc/local's scopes).
func Seg(v string) string {
	if plain.MatchString(v) && !strings.HasPrefix(v, "_") {
		return v
	}
	sum := sha256.Sum256([]byte(v))
	return "_h" + hex.EncodeToString(sum[:10])
}

// Store keeps blobs under Root.
type Store struct {
	Root string
	// Fsync syncs each blob before it becomes visible (crash safety); tests turn it off.
	Fsync bool
	now   func() time.Time
}

// New returns a store rooted at dir (created when missing).
func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create the tool cache directory %s: %w. Check its permissions or choose another directory", dir, err)
	}
	return &Store{Root: dir, Fsync: true, now: time.Now}, nil
}

func (s *Store) dir(k *buildcachev1.BlobKey) string {
	return filepath.Join(s.Root, Seg(k.WorkspaceId), Seg(k.ProjectId), Seg(k.Tool), Seg(k.Scope))
}

func (s *Store) path(k *buildcachev1.BlobKey) string {
	x := KeyHash(k.Key)
	return filepath.Join(s.dir(k), x[:2], x)
}

// KeyHash is the name a key is stored under: its SHA-256 in hex.
func KeyHash(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

type trailer struct {
	Key     string            `json:"key"`
	Size    uint64            `json:"size"`
	SHA256  string            `json:"sha256"`
	Meta    map[string]string `json:"meta,omitempty"`
	Created int64             `json:"created"`
}

// open opens a blob and reads its trailer; a damaged file is removed and missing.
func open(p string) (*os.File, trailer, time.Time, error) {
	var t trailer
	f, err := os.Open(p) //nolint:gosec // p is built from hashes under Root
	for i := 0; err != nil && !errors.Is(err, fs.ErrNotExist) && runtime.GOOS == "windows" && i < 5; i++ {
		time.Sleep(time.Duration(i+1) * 10 * time.Millisecond) // a rename over p is in progress (a sharing violation)
		f, err = os.Open(p)                                    //nolint:gosec // as above
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, t, time.Time{}, ErrNotFound
	}
	if err != nil {
		return nil, t, time.Time{}, err
	}
	fi, err := f.Stat()
	if err == nil {
		t, err = readTrailer(f, fi.Size())
	}
	if err != nil {
		_ = f.Close()
		if !errors.Is(err, ErrNotFound) {
			return nil, t, time.Time{}, err
		}
		_ = os.Remove(p) // damaged (a crash before the sync, a manual edit): gone, a miss
		return nil, t, time.Time{}, ErrNotFound
	}
	return f, t, fi.ModTime(), nil
}

func readTrailer(f *os.File, size int64) (trailer, error) {
	var t trailer
	if size < 8 {
		return t, ErrNotFound
	}
	var end [8]byte
	if _, err := f.ReadAt(end[:], size-8); err != nil {
		return t, err
	}
	n := int64(binary.BigEndian.Uint32(end[:4]))
	if string(end[4:]) != magic || n <= 0 || n > maxTrailer || n+8 > size {
		return t, ErrNotFound
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, size-8-n); err != nil {
		return t, err
	}
	if err := json.Unmarshal(buf, &t); err != nil || t.Size != uint64(size-8-n) { //nolint:gosec // checked non-negative above
		return t, ErrNotFound
	}
	return t, nil
}

func info(t trailer, used time.Time) *buildcachev1.BlobInfo {
	return &buildcachev1.BlobInfo{Size: t.Size, Sha256: t.SHA256, Meta: t.Meta, CreatedMs: t.Created, LastUsedMs: used.UnixMilli()}
}

// Sum adds up the blobs under a prefix, in all and per tool.
type Sum struct {
	all   buildcachev1.BlobStatResponse
	tools map[string]*buildcachev1.ToolUsage
}

// Add counts one blob of a tool.
func (s *Sum) Add(tool string, size uint64, used int64) {
	t := s.tools[tool]
	if t == nil {
		if s.tools == nil {
			s.tools = map[string]*buildcachev1.ToolUsage{}
		}
		t = &buildcachev1.ToolUsage{Tool: tool}
		s.tools[tool] = t
	}
	t.Bytes, t.Entries, t.LastUsedMs = t.Bytes+size, t.Entries+1, max(t.LastUsedMs, used)
	s.all.Bytes, s.all.Entries, s.all.LastUsedMs = s.all.Bytes+size, s.all.Entries+1, max(s.all.LastUsedMs, used)
}

// Response answers BlobStat for the prefix k.
func (s *Sum) Response(k *buildcachev1.BlobKey) *buildcachev1.BlobStatResponse {
	out := &buildcachev1.BlobStatResponse{Found: s.all.Entries > 0, Bytes: s.all.Bytes, Entries: s.all.Entries, LastUsedMs: s.all.LastUsedMs}
	if k.GetTool() == "" {
		for _, id := range slices.Sorted(maps.Keys(s.tools)) {
			out.Tools = append(out.Tools, s.tools[id])
		}
	}
	return out
}

// Stat is BlobStat: one blob, or the total under a prefix when the key is empty.
func (s *Store) Stat(k *buildcachev1.BlobKey) (*buildcachev1.BlobStatResponse, error) {
	if err := ValidPrefix(k); err != nil {
		return nil, err
	}
	if k.Key == "" {
		files, err := s.list(k)
		if err != nil {
			return nil, err
		}
		var sum Sum
		for _, f := range files {
			rel, _ := filepath.Rel(s.Root, f.path)
			sum.Add(strings.Split(filepath.ToSlash(rel), "/")[2], f.size, f.used.UnixMilli())
		}
		return sum.Response(k), nil
	}
	if err := ValidKey(k.Key); err != nil {
		return nil, err
	}
	f, t, used, err := open(s.path(k))
	if errors.Is(err, ErrNotFound) {
		return &buildcachev1.BlobStatResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	in := info(t, used)
	return &buildcachev1.BlobStatResponse{Found: true, Info: in, Bytes: t.Size, Entries: 1, LastUsedMs: in.LastUsedMs}, nil
}

// Reader is an open blob: Info, then the body through Read. Read fails at
// the end when the body does not hash to the recorded SHA-256 (and the blob
// is removed), so a caller never passes on a damaged blob as whole.
type Reader struct {
	Info *buildcachev1.BlobInfo
	f    *os.File
	r    io.Reader
	h    hash.Hash
	path string
}

func (r *Reader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.h.Write(p[:n])
	if errors.Is(err, io.EOF) && r.Info.Sha256 != "" && hex.EncodeToString(r.h.Sum(nil)) != r.Info.Sha256 {
		_ = os.Remove(r.path)
		return n, fmt.Errorf("blob %s is damaged (its SHA-256 does not match): removed, the next read is a miss", filepath.Base(r.path))
	}
	return n, err
}

// Close releases the file.
func (r *Reader) Close() error { return r.f.Close() }

// Get opens a blob for reading and marks it used. The open file keeps the
// blob whole for this reader even if it is replaced or pruned meanwhile.
func (s *Store) Get(k *buildcachev1.BlobKey) (*Reader, error) {
	if err := ValidPrefix(k); err != nil {
		return nil, err
	}
	if err := ValidKey(k.Key); err != nil {
		return nil, err
	}
	p := s.path(k)
	f, t, _, err := open(p)
	if err != nil {
		return nil, err
	}
	now := s.now()
	_ = os.Chtimes(p, now, now)                                                                                          // the last use, for pruning; a failure only ages it
	return &Reader{Info: info(t, now), f: f, r: io.NewSectionReader(f, 0, int64(t.Size)), h: sha256.New(), path: p}, nil //nolint:gosec // sizes come from a stat
}

// Put stores body under h.Key: size bytes (-1: until EOF), checked against
// h.Sha256 when set. limit (0: none) refuses a larger blob before anything
// is written when the size is known, and as soon as it is passed otherwise.
func (s *Store) Put(h *buildcachev1.BlobPutHeader, body io.Reader, limit uint64) (*buildcachev1.BlobInfo, error) {
	k := h.GetKey()
	if err := ValidPrefix(k); err != nil {
		return nil, err
	}
	if err := ValidKey(k.GetKey()); err != nil {
		return nil, err
	}
	if err := validMeta(h.Meta); err != nil {
		return nil, err
	}
	if h.Size < -1 {
		return nil, fmt.Errorf("%w: size %d", ErrInvalid, h.Size)
	}
	if limit > 0 && h.Size > 0 && uint64(h.Size) > limit {
		return nil, fmt.Errorf("%w: %d bytes, over the %d-byte limit", ErrTooLarge, h.Size, limit)
	}
	want := strings.ToLower(h.Sha256)
	if want != "" && (len(want) != 64 || strings.Trim(want, "0123456789abcdef") != "") {
		return nil, fmt.Errorf("%w: sha256 %.80q is not 64 hex digits", ErrInvalid, h.Sha256)
	}
	p := s.path(k)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return nil, fmt.Errorf("create %s: %w. Check the disk and the cache directory's permissions", filepath.Dir(p), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), tmpPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("create a temporary blob in %s: %w. Check the disk and the cache directory's permissions", filepath.Dir(p), err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	sum := sha256.New()
	src := body
	if limit > 0 {
		src = io.LimitReader(body, int64(min(limit, 1<<62))+1) //nolint:gosec // capped
	}
	n, err := io.Copy(io.MultiWriter(tmp, sum), src)
	if err != nil {
		return nil, fmt.Errorf("the upload ended early: %w", err)
	}
	switch {
	case limit > 0 && uint64(n) > limit:
		return nil, fmt.Errorf("%w: over the %d-byte limit", ErrTooLarge, limit)
	case h.Size >= 0 && n != h.Size:
		return nil, fmt.Errorf("%w: got %d bytes, the header said %d (the upload was cut)", ErrInvalid, n, h.Size)
	}
	got := hex.EncodeToString(sum.Sum(nil))
	if want != "" && got != want {
		return nil, fmt.Errorf("%w: the body's SHA-256 is %s, the header said %s", ErrInvalid, got, want)
	}
	t := trailer{Key: k.Key, Size: uint64(n), SHA256: got, Meta: h.Meta, Created: s.now().UnixMilli()} //nolint:gosec // n >= 0
	raw, _ := json.Marshal(t)
	var end [8]byte
	binary.BigEndian.PutUint32(end[:4], uint32(len(raw))) //nolint:gosec // bounded by MaxMeta and the key's length
	copy(end[4:], magic)
	if _, err := tmp.Write(append(raw, end[:]...)); err != nil {
		return nil, fmt.Errorf("write the blob: %w. Check the free disk space", err)
	}
	if s.Fsync {
		if err := tmp.Sync(); err != nil {
			return nil, fmt.Errorf("sync the blob: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("write the blob: %w. Check the free disk space", err)
	}
	if err := rename(tmp.Name(), p); err != nil {
		if _, _, _, oerr := open(p); oerr == nil {
			// Windows: a reader holds the old blob open, so it cannot be
			// replaced now. A whole blob is there either way: keep it.
			_ = os.Remove(tmp.Name())
			ok = true
			return info(t, s.now()), nil
		}
		return nil, fmt.Errorf("store the blob: %w", err)
	}
	ok = true
	return info(t, s.now()), nil
}

// rename retries briefly: on Windows a rename over a file another writer is
// renaming fails with access denied.
func rename(from, to string) error {
	var err error
	for i := range 5 {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(time.Duration(i+1) * 10 * time.Millisecond)
	}
	return err
}

type file struct {
	path string
	size uint64
	used time.Time
}

// list returns the blobs under k's prefix (empty fields widen), oldest use first.
func (s *Store) list(k *buildcachev1.BlobKey) ([]file, error) {
	parts := []string{s.Root}
	for _, v := range []string{k.WorkspaceId, k.ProjectId, k.Tool, k.Scope} {
		if v == "" {
			parts = append(parts, "*")
		} else {
			parts = append(parts, Seg(v))
		}
	}
	dirs, err := filepath.Glob(filepath.Join(parts...))
	if err != nil {
		return nil, err
	}
	var out []file
	for _, d := range dirs {
		err := filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil // pruned meanwhile
				}
				return err
			}
			if e.IsDir() {
				return nil
			}
			fi, err := e.Info()
			if err != nil {
				return nil //nolint:nilerr // removed meanwhile
			}
			if strings.HasPrefix(e.Name(), tmpPrefix) {
				if s.now().Sub(fi.ModTime()) > tmpAge {
					_ = os.Remove(p) // left by a crash or a cut upload
				}
				return nil
			}
			out = append(out, file{path: p, size: uint64(max(fi.Size(), 0)), used: fi.ModTime()})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("read the tool cache under %s: %w", d, err)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].used.Before(out[j].used) || out[i].used.Equal(out[j].used) && out[i].path < out[j].path
	})
	return out, nil
}

// Delete is BlobDelete: one blob, every blob under a prefix, or (maxBytes
// or maxAge set) the least recently used ones beyond those limits. A blob
// that cannot be removed (Windows: a reader has it open) is left and not
// counted; the next prune takes it.
func (s *Store) Delete(k *buildcachev1.BlobKey, maxBytes uint64, maxAge time.Duration) (*buildcachev1.BlobDeleteResponse, error) {
	if err := ValidPrefix(k); err != nil {
		return nil, err
	}
	res := &buildcachev1.BlobDeleteResponse{}
	if k.Key != "" {
		if err := ValidKey(k.Key); err != nil {
			return nil, err
		}
		p := s.path(k)
		fi, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return res, nil
		}
		if err == nil {
			err = os.Remove(p)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("remove the blob: %w", err)
		}
		res.FreedBytes, res.Removed = uint64(max(fi.Size(), 0)), 1
		return res, nil
	}
	files, err := s.list(k)
	if err != nil {
		return nil, err
	}
	var total uint64
	for _, f := range files {
		total += f.size
	}
	now := s.now()
	for _, f := range files { // oldest use first, so once one may stay, every later one may
		if maxBytes > 0 || maxAge > 0 {
			old := maxAge > 0 && now.Sub(f.used) > maxAge
			over := maxBytes > 0 && total > maxBytes
			if !old && !over {
				break
			}
		}
		if err := os.Remove(f.path); err != nil {
			continue
		}
		total -= f.size
		res.FreedBytes += f.size
		res.Removed++
	}
	return res, nil
}
