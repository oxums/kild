package registry

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Spec "Pulling manifests": repository name and tag grammars.
var (
	nameRe   = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRe    = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	hexRe    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	uploadRe = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

func validName(n string) bool { return len(n) <= 255 && nameRe.MatchString(n) }

// parseDigest returns the hex of a sha256 digest.
func parseDigest(d string) (string, error) {
	if digestRe.MatchString(d) {
		return d[len("sha256:"):], nil
	}
	if alg, _, ok := strings.Cut(d, ":"); ok && alg != "sha256" && alg != "" {
		return "", errf(400, "DIGEST_INVALID", "digest %q uses %s; this registry stores sha256 digests only", d, alg)
	}
	return "", errf(400, "DIGEST_INVALID", "%q is not a valid digest (want sha256:<64 lowercase hex>)", d)
}

func (r *Registry) blobPath(hx string) string { return filepath.Join(r.dir, "blobs", "sha256", hx) }
func (r *Registry) repoDir(name string) string {
	return filepath.Join(r.dir, "repos", filepath.FromSlash(name))
}
func (r *Registry) linkPath(name, kind, hx string) string {
	return filepath.Join(r.repoDir(name), kind, "sha256", hx)
}

const (
	kBlobs     = "_blobs"
	kManifests = "_manifests"
	kReferrers = "_referrers"
)

// writeAtomic writes data to path through a synced temp file and a rename, so a
// crash leaves either the old or the new file, never a torn one.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name()) // the write error is the one to report
	}
	return err
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func touch(p string) {
	now := time.Now()
	_ = os.Chtimes(p, now, now) // best effort: only GC grace and retention order depend on it
}

// diskErr wraps a storage failure in a message that says what to do.
func (r *Registry) diskErr(what string, err error) error {
	fix := "check the server log and the permissions of " + r.dir
	if errors.Is(err, syscall.ENOSPC) {
		fix = "the disk is full: free space under " + r.dir + ", lower registry.retention.keep, or move storage with registry.dir"
	} else if errors.Is(err, fs.ErrPermission) {
		fix = "the Kild user may not write to " + r.dir + ": fix its ownership or set registry.dir"
	}
	return fmt.Errorf("registry: %s: %w (%s)", what, err, fix)
}

// hasBlob reports whether blob hx is visible in repo (pushed, mounted, or a manifest there).
func (r *Registry) hasBlob(repo, hx string) bool {
	return (exists(r.linkPath(repo, kBlobs, hx)) || exists(r.linkPath(repo, kManifests, hx))) && exists(r.blobPath(hx))
}

// writeOnce stores immutable content-addressed data at path; an existing file
// is only touched (GC grace, retention order). Concurrent writers of the same
// path all succeed.
func writeOnce(p string, data []byte) error {
	if exists(p) {
		touch(p)
		return nil
	}
	if err := writeAtomic(p, data); err != nil && !exists(p) {
		return err
	}
	return nil
}

// linkBlob makes blob hx visible in repo. Caller holds content (read).
func (r *Registry) linkBlob(repo, hx string) error {
	return writeOnce(r.linkPath(repo, kBlobs, hx), nil)
}

// listHex lists the content-addressed entries of dir (temp files ignored).
func listHex(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() && hexRe.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, err
}

func (r *Registry) repoExists(name string) bool {
	for _, k := range []string{kManifests, kBlobs, "_tags.json"} {
		if exists(filepath.Join(r.repoDir(name), k)) {
			return true
		}
	}
	return false
}

// repositories lists every repository, sorted.
func (r *Registry) repositories() ([]string, error) {
	root := filepath.Join(r.dir, "repos")
	set := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), "_") && p != root {
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			set[filepath.ToSlash(rel)] = true
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, err
}

// ---- tags ----

func (r *Registry) tagsPath(repo string) string { return filepath.Join(r.repoDir(repo), "_tags.json") }

func (r *Registry) readTags(repo string) (map[string]string, error) {
	r.tagMu.Lock()
	defer r.tagMu.Unlock()
	return r.readTagsLocked(repo)
}

func (r *Registry) readTagsLocked(repo string) (map[string]string, error) {
	raw, err := os.ReadFile(r.tagsPath(repo))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("registry: %s is corrupt (%w); restore it from a backup or delete it to drop this repository's tags", r.tagsPath(repo), err)
	}
	return m, nil
}

// updateTags applies f to repo's tag map and writes it back if f reports a change.
func (r *Registry) updateTags(repo string, f func(map[string]string) bool) error {
	r.tagMu.Lock()
	defer r.tagMu.Unlock()
	m, err := r.readTagsLocked(repo)
	if err != nil {
		return err
	}
	if !f(m) {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeAtomic(r.tagsPath(repo), raw)
}

// ---- upload sessions ----

// upload is one blob upload session. Its data lives on disk; the running
// sha256 state lives here and is rebuilt from the file after a restart.
type upload struct {
	mu   sync.Mutex
	id   string
	repo string
	h    hash.Hash // nil: rebuild from the file
	size int64
	gone bool
}

func (r *Registry) uploadPath(id string) string { return filepath.Join(r.dir, "uploads", id) }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
	return hex.EncodeToString(b)
}

// newUpload creates a session for repo and returns it locked.
func (r *Registry) newUpload(repo string) (*upload, error) {
	id := newID()
	p := r.uploadPath(id)
	if err := os.WriteFile(p+".repo", []byte(repo), 0o640); err != nil {
		return nil, r.diskErr("start upload", err)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		_ = os.Remove(p + ".repo") // the create error is the one to report
		return nil, r.diskErr("start upload", err)
	}
	_ = f.Close() // empty file, nothing to flush
	u := &upload{id: id, repo: repo, h: sha256.New()}
	u.mu.Lock()
	r.upMu.Lock()
	r.uploads[id] = u
	r.upMu.Unlock()
	return u, nil
}

// getUpload returns session id of repo, locked, with its hash state ready.
func (r *Registry) getUpload(repo, id string) (*upload, error) {
	unknown := errf(404, "BLOB_UPLOAD_UNKNOWN", "upload %s is unknown in %s: it finished, was cancelled, or expired after registry.upload.expiry; start a new upload", id, repo)
	if !uploadRe.MatchString(id) {
		return nil, unknown
	}
	r.upMu.Lock()
	u := r.uploads[id]
	if u == nil { // after a restart: adopt the session from disk
		owner, err := os.ReadFile(r.uploadPath(id) + ".repo")
		st, serr := os.Stat(r.uploadPath(id))
		if err != nil || serr != nil {
			r.upMu.Unlock()
			return nil, unknown
		}
		u = &upload{id: id, repo: string(owner), size: st.Size()}
		r.uploads[id] = u
	}
	r.upMu.Unlock()
	u.mu.Lock()
	if u.gone || u.repo != repo {
		u.mu.Unlock()
		return nil, unknown
	}
	if u.h == nil {
		f, err := os.Open(r.uploadPath(id))
		if err != nil {
			u.mu.Unlock()
			return nil, r.diskErr("read upload "+id, err)
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		_ = f.Close() // read-only
		if err != nil {
			u.mu.Unlock()
			return nil, r.diskErr("read upload "+id, err)
		}
		u.h, u.size = h, n
	}
	return u, nil
}

// appendChunk streams body onto the session (caller holds u.mu). On any failure
// the file is cut back to its previous size so the session stays consistent.
func (r *Registry) appendChunk(u *upload, body io.Reader, want int64) error {
	f, err := os.OpenFile(r.uploadPath(u.id), os.O_WRONLY, 0)
	if err != nil {
		return r.diskErr("open upload "+u.id, err)
	}
	defer func() { _ = f.Close() }() // synced before commit, see commit
	start := u.size
	state, _ := u.h.(encoding.BinaryMarshaler).MarshalBinary()
	if _, err = f.Seek(start, io.SeekStart); err == nil {
		var n int64
		n, err = io.Copy(io.MultiWriter(f, u.h), body)
		u.size += n
		if err == nil && want >= 0 && n != want {
			err = errf(400, "SIZE_INVALID", "the chunk had %d bytes but Content-Range/Content-Length announced %d", n, want)
		}
	}
	if err == nil {
		return nil
	}
	if terr := f.Truncate(start); terr != nil {
		r.log.Error("could not roll back a failed upload chunk; the session is dropped", "upload", u.id, "err", terr)
		r.dropUpload(u)
		return r.diskErr("write upload", err)
	}
	u.size = start
	if uerr := u.h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); uerr != nil {
		u.h = nil
	}
	var re *regErr
	if errors.As(err, &re) {
		return err
	}
	re = errf(400, "BLOB_UPLOAD_INVALID", "the chunk did not arrive completely (%v); check the session with GET and resend from its Range end", err)
	re.cause = err
	return re
}

// dropUpload deletes a session's files (caller holds u.mu).
func (r *Registry) dropUpload(u *upload) {
	u.gone = true
	r.upMu.Lock()
	delete(r.uploads, u.id)
	r.upMu.Unlock()
	for _, p := range []string{r.uploadPath(u.id), r.uploadPath(u.id) + ".repo"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.log.Warn("could not delete an upload file; upload cleanup will retry", "file", p, "err", err)
		}
	}
}

// commit verifies the session against digest hx and moves it into the blob
// store (caller holds u.mu). On mismatch the session is discarded.
func (r *Registry) commit(u *upload, hx string) error {
	if got := hex.EncodeToString(u.h.Sum(nil)); got != hx {
		r.dropUpload(u)
		return errf(400, "DIGEST_INVALID", "the uploaded content has digest sha256:%s, not sha256:%s; the upload was discarded, push it again", got, hx)
	}
	p := r.uploadPath(u.id)
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err == nil {
		err = f.Sync()
		_ = f.Close() // synced above
	}
	if err != nil {
		return r.diskErr("flush upload", err)
	}
	r.content.RLock()
	defer r.content.RUnlock()
	dst := r.blobPath(hx)
	if exists(dst) { // concurrent or repeated push of the same content
		touch(dst)
		r.dropUpload(u)
	} else if err := os.Rename(p, dst); err != nil {
		if !exists(dst) {
			return r.diskErr("store blob", err)
		}
		r.dropUpload(u)
	} else {
		r.dropUpload(u)
	}
	if err := r.linkBlob(u.repo, hx); err != nil {
		return r.diskErr("link blob", err)
	}
	return nil
}
