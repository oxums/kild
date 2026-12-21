package static

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Kept is one deployment a site keeps the files of.
type Kept struct {
	Deployment string    `json:"d"`
	FileSet    string    `json:"fs"`
	Manifest   string    `json:"m"`
	At         time.Time `json:"t"`
}

// history writes are one writer per process (the core); kild static-serve never writes.
var histMu sync.Mutex

func (s *Store) listPath(dir, env, res string) (string, error) {
	if !safeID(env) || !safeID(res) {
		return "", fmt.Errorf("site %q/%q: not a valid id", env, res)
	}
	return filepath.Join(s.Root, dir, env, res), nil
}

// History is a site's kept deployments, oldest first.
func (s *Store) History(env, res string) ([]Kept, error) { return s.readList("history", env, res) }

// Staged is a site's deployments with a manifest made before they went live
// (or without going live: an upload waiting for approval), oldest first:
// their previews (D308).
func (s *Store) Staged(env, res string) ([]Kept, error) { return s.readList("previews", env, res) }

func (s *Store) readList(dir, env, res string) ([]Kept, error) {
	p, err := s.listPath(dir, env, res)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Kept
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		var k Kept
		if json.Unmarshal(sc.Bytes(), &k) == nil && ValidHash(k.FileSet) {
			out = append(out, k)
		}
	}
	return out, nil
}

// Remember records a deployment that went live, keeping the newest keep
// entries (one per deployment).
func (s *Store) Remember(env, res string, k Kept, keep int) error {
	return s.remember("history", env, res, k, keep)
}

// Stage records a deployment's manifest for its preview, keeping the newest
// keep entries (one per deployment).
func (s *Store) Stage(env, res string, k Kept, keep int) error {
	if !ValidHash(k.Manifest) {
		return ErrBadHash
	}
	return s.remember("previews", env, res, k, keep)
}

func (s *Store) remember(dir, env, res string, k Kept, keep int) error {
	histMu.Lock()
	defer histMu.Unlock()
	list, err := s.readList(dir, env, res)
	if err != nil {
		return err
	}
	out := list[:0]
	for _, x := range list {
		if x.Deployment != k.Deployment {
			out = append(out, x)
		}
	}
	out = append(out, k)
	if keep > 0 && len(out) > keep {
		out = out[len(out)-keep:]
	}
	var b bytes.Buffer
	for _, x := range out {
		raw, _ := json.Marshal(x)
		b.Write(raw)
		b.WriteByte('\n')
	}
	p, _ := s.listPath(dir, env, res)
	return writeAtomic(p, b.Bytes())
}

// Previews are the deployments of a site that have a preview: the staged
// ones and the kept ones (deployments made before previews existed are only
// kept), one per deployment, oldest first.
func (s *Store) Previews(env, res string) ([]Kept, error) {
	staged, err := s.Staged(env, res)
	if err != nil {
		return nil, err
	}
	kept, err := s.History(env, res)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(staged))
	out := append([]Kept(nil), staged...)
	for _, k := range staged {
		seen[k.Deployment] = true
	}
	for _, k := range kept {
		if !seen[k.Deployment] {
			out = append(out, k)
		}
	}
	slices.SortStableFunc(out, func(a, b Kept) int { return strings.Compare(a.Deployment, b.Deployment) }) // ids sort by creation time
	return out, nil
}

// Preview is deployment dep's entry; fs.ErrNotExist when it has no preview.
// Read on every preview request: two small files, no cache to go stale.
func (s *Store) Preview(env, res, dep string) (Kept, error) {
	if !safeID(dep) {
		return Kept{}, fs.ErrNotExist
	}
	for _, read := range []func(string, string) ([]Kept, error){s.Staged, s.History} {
		list, err := read(env, res)
		if err != nil {
			return Kept{}, err
		}
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Deployment == dep && ValidHash(list[i].Manifest) {
				return list[i], nil
			}
		}
	}
	return Kept{}, fs.ErrNotExist
}

// Forget removes a deleted site's history, previews and pointer, so the sweep frees its files.
func (s *Store) Forget(env, res string) error {
	histMu.Lock()
	defer histMu.Unlock()
	for _, dir := range []string{"history", "previews"} {
		p, err := s.listPath(dir, env, res)
		if err != nil {
			return err
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return s.Unlive(env, res)
}

// ---- uploads ----

// Upload is an upload started and not committed: the file list it offered.
// Its blobs are sent one by one (any order, any number of times), so an
// interrupted upload resumes by asking again what is missing.
type Upload struct {
	ID          string    `json:"id"`
	Environment string    `json:"environment"`
	Resource    string    `json:"resource"`
	Entries     []Entry   `json:"entries"`
	Message     string    `json:"message,omitempty"`
	By          string    `json:"by,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

// Wants reports whether the upload lists hash h.
func (u *Upload) Wants(h string) (int64, bool) {
	for _, e := range u.Entries {
		if e.Hash == h {
			return e.Size, true
		}
	}
	return 0, false
}

func (s *Store) uploadPath(id string) (string, error) {
	if !strings.HasPrefix(id, "upl_") || !safeID(id) {
		return "", fmt.Errorf("%q is not an upload id", id)
	}
	return filepath.Join(s.Root, "uploads", id+".json"), nil
}

// NewUploadID is a fresh upload id.
func NewUploadID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
	return "upl_" + hex.EncodeToString(b)
}

// SaveUpload stores an upload.
func (s *Store) SaveUpload(u *Upload) error {
	p, err := s.uploadPath(u.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return writeAtomic(p, raw)
}

// GetUpload reads an upload; fs.ErrNotExist when unknown or expired.
func (s *Store) GetUpload(id string, now time.Time) (*Upload, error) {
	p, err := s.uploadPath(id)
	if err != nil {
		return nil, fs.ErrNotExist
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var u Upload
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil, fs.ErrNotExist
	}
	if now.After(u.ExpiresAt) {
		s.DeleteUpload(id) // expired, with its received marks (the sweep lists only the .json files)
		return nil, fs.ErrNotExist
	}
	return &u, nil
}

// DeleteUpload removes a committed upload.
func (s *Store) DeleteUpload(id string) {
	if p, err := s.uploadPath(id); err == nil {
		_ = os.Remove(p)                                        // committed: a leftover expires
		_ = os.RemoveAll(strings.TrimSuffix(p, ".json") + ".d") // its received marks
	}
}

// Received marks blob h as sent for upload id, so asking again what is
// missing (a resumed upload) does not ask for it twice.
func (s *Store) Received(id, h string) {
	p, err := s.uploadPath(id)
	if err != nil || !ValidHash(h) {
		return
	}
	dir := strings.TrimSuffix(p, ".json") + ".d"
	if os.MkdirAll(dir, 0o750) == nil {
		_ = os.WriteFile(filepath.Join(dir, h), nil, 0o600) // a lost mark only means sending the file again
	}
}

func (s *Store) received(id, h string) bool {
	p, err := s.uploadPath(id)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(strings.TrimSuffix(p, ".json")+".d", h))
	return err == nil
}

// Known are the file hashes the site's kept deployments use, in every
// environment (a PR preview shares its site's): an upload skips only those,
// so it learns nothing about files other sites store.
func (s *Store) Known(res string) map[string]bool {
	out := map[string]bool{}
	if !safeID(res) {
		return out
	}
	dirs, _ := filepath.Glob(filepath.Join(s.Root, "history", "*", res)) // no history yet: nothing known
	for _, p := range dirs {
		env := filepath.Base(filepath.Dir(p))
		list, _ := s.History(env, res)
		for _, k := range list {
			var set FileSet
			if s.ReadJSON(k.FileSet, &set) != nil {
				continue
			}
			for _, f := range set.Files {
				out[f.Hash] = true
			}
		}
	}
	return out
}

// Missing lists the hashes of u to send, once each: those not stored, and
// those stored that known (Known) does not list. The present ones are
// touched so the sweep keeps them until the commit.
func (s *Store) Missing(u *Upload, known map[string]bool) (missing []string, bytes int64) {
	seen := map[string]bool{}
	for _, e := range u.Entries {
		if seen[e.Hash] {
			continue
		}
		seen[e.Hash] = true
		if (known == nil || known[e.Hash] || s.received(u.ID, e.Hash)) && s.Has(e.Hash) {
			s.Touch(e.Hash)
			continue
		}
		missing = append(missing, e.Hash)
		bytes += e.Size
	}
	return missing, bytes
}
