// Package static is Kild's static sites (D208): files stored once under their
// SHA-256 (content addressing), a deployment's file list and site settings as
// a manifest that is itself such a blob, and a pointer file per site that
// names the live manifest. Going live and rolling back are one atomic rename
// of the pointer; kild static-serve, a process of its own, reads the pointer
// once per request, so a request never sees two versions, and keeps serving
// while the core restarts.
//
// Layout under <data>/static:
//
//	blobs/<aa>/<sha256>          file contents, file sets and manifests
//	live/<env>/<resource>        the pointer: {"manifest": "<sha256>", ...}
//	history/<env>/<resource>     the site's recent file sets, newest last (one JSON line each)
//	previews/<env>/<resource>    deployments' manifests made before going live, for their previews (same format)
//	uploads/<id>.json            uploads started and not committed yet
//	tmp/                         files being written (renamed into blobs/)
//	serve.json, serve.token      kild static-serve's settings and its stop token
package static

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Store is the content-addressed file store of static sites.
type Store struct {
	Root string // <data>/static
}

// Errors the store wraps.
var (
	ErrBadHash  = errors.New("not a sha256 hash")
	ErrMismatch = errors.New("the content does not match its hash")
	ErrTooLarge = errors.New("over the limit")
)

// ValidHash reports a lower-case hex SHA-256.
func ValidHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// BlobPath is where blob h lives.
func (s *Store) BlobPath(h string) string {
	return filepath.Join(s.Root, "blobs", h[:2], h)
}

// Has reports whether blob h is stored.
func (s *Store) Has(h string) bool {
	if !ValidHash(h) {
		return false
	}
	_, err := os.Stat(s.BlobPath(h))
	return err == nil
}

// Touch marks blob h as used now, so the sweep's grace period protects it
// (an upload that found it present will reference it at commit).
func (s *Store) Touch(h string) {
	if ValidHash(h) {
		now := time.Now()
		_ = os.Chtimes(s.BlobPath(h), now, now) // a missing blob is reported at commit
	}
}

// Open opens blob h.
func (s *Store) Open(h string) (*os.File, error) {
	if !ValidHash(h) {
		return nil, ErrBadHash
	}
	return os.Open(s.BlobPath(h))
}

// tempFile is a new file under tmp/ (same filesystem as blobs/, so rename is atomic).
func (s *Store) tempFile() (*os.File, error) {
	dir := filepath.Join(s.Root, "tmp")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, "w-*")
}

// Put stores r's content. want, when set, is the hash the content must have
// (an upload): a mismatch stores nothing. max bounds the size (0: none).
// Putting a blob that exists already, or the same blob from two callers at
// once, is safe: each writes its own temporary file and the rename into place
// is atomic, so a reader sees nothing or the whole blob.
func (s *Store) Put(r io.Reader, want string, max int64) (hash string, size int64, err error) {
	if want != "" && !ValidHash(want) {
		return "", 0, ErrBadHash
	}
	f, err := s.tempFile()
	if err != nil {
		return "", 0, err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp) // best effort: the sweep removes leftovers too
		}
	}()
	h := sha256.New()
	src := r
	if max > 0 {
		src = io.LimitReader(r, max+1)
	}
	size, err = io.Copy(io.MultiWriter(f, h), src)
	if err == nil && max > 0 && size > max {
		err = fmt.Errorf("%w: more than %d bytes", ErrTooLarge, max)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	hash = hex.EncodeToString(h.Sum(nil))
	if want != "" && hash != want {
		return "", 0, fmt.Errorf("%w: it hashes to %s, not %s", ErrMismatch, hash, want)
	}
	dst := s.BlobPath(hash)
	if _, serr := os.Stat(dst); serr == nil {
		_ = os.Remove(tmp) // stored already: keep the existing file (readers may have it open)
		s.Touch(hash)
		return hash, size, nil
	}
	if err = os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return "", 0, err
	}
	if err = os.Rename(tmp, dst); err != nil {
		if _, serr := os.Stat(dst); serr == nil { // another writer won the race (Windows refuses to replace an open file)
			_ = os.Remove(tmp)
			return hash, size, nil
		}
		return "", 0, err
	}
	return hash, size, nil
}

// PutJSON stores v as a blob.
func (s *Store) PutJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	h, _, err := s.Put(strings.NewReader(string(raw)), "", 0)
	return h, err
}

// ReadJSON reads blob h into v.
func (s *Store) ReadJSON(h string, v any) error {
	f, err := s.Open(h)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read-only
	return json.NewDecoder(f).Decode(v)
}

// writeAtomic replaces path with data: a temporary file in the same folder,
// synced, then renamed over it, so a reader sees the old or the new content.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".w-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = retry(func() error { return os.Rename(tmp, path) })
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// retry runs f a few times over about 50 ms while it fails with anything but
// "does not exist": Windows refuses to rename over a file a reader has open,
// and a read during the rename, for a moment (POSIX renames never do).
func retry(f func() error) error {
	err := f()
	for i := 0; err != nil && !errors.Is(err, fs.ErrNotExist) && i < 10; i++ {
		time.Sleep(time.Duration(i+1) * time.Millisecond)
		err = f()
	}
	return err
}

// ---- pointers ----

// Pointer is a site's live deployment.
type Pointer struct {
	Manifest   string    `json:"manifest"`
	Deployment string    `json:"deployment"`
	At         time.Time `json:"at"`
}

func safeID(s string) bool {
	return s != "" && !strings.ContainsAny(s, `/\.:*?[] `+"\x00") && len(s) <= 128 // no glob characters either (Known)
}

func (s *Store) pointerPath(env, res string) (string, error) {
	if !safeID(env) || !safeID(res) {
		return "", fmt.Errorf("site %q/%q: not a valid id", env, res)
	}
	return filepath.Join(s.Root, "live", env, res), nil
}

// Live reads a site's pointer; fs.ErrNotExist when nothing is live.
func (s *Store) Live(env, res string) (Pointer, error) {
	var p Pointer
	path, err := s.pointerPath(env, res)
	if err != nil {
		return p, err
	}
	var raw []byte
	if err := retry(func() (err error) { raw, err = os.ReadFile(path); return err }); err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil || !ValidHash(p.Manifest) {
		return p, fmt.Errorf("the live pointer of %s/%s is damaged (redeploy the site to write it again)", env, res)
	}
	return p, nil
}

// SetLive makes manifest the live one of a site: one atomic rename.
func (s *Store) SetLive(env, res string, p Pointer) error {
	if !ValidHash(p.Manifest) {
		return ErrBadHash
	}
	path, err := s.pointerPath(env, res)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(p)
	return writeAtomic(path, raw)
}

// Unlive removes a site's pointer (the site is deleted).
func (s *Store) Unlive(env, res string) error {
	path, err := s.pointerPath(env, res)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
