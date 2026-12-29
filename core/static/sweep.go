package static

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// SweepResult is what one sweep did.
type SweepResult struct {
	Kept         int   `json:"kept"`
	Removed      int   `json:"removed"`
	FreedBytes   int64 `json:"freedBytes"`
	SitesRemoved int   `json:"sitesRemoved"`
}

// marks collects the hashes that something uses.
type marks struct {
	s    *Store
	used map[string]bool
}

func (m marks) set(h string) {
	if !ValidHash(h) || m.used[h] {
		return
	}
	m.used[h] = true
	var set FileSet
	if m.s.ReadJSON(h, &set) != nil {
		return
	}
	for _, f := range set.Files {
		m.used[f.Hash], m.used[f.Gzip], m.used[f.Br] = true, true, true
	}
}

func (m marks) manifest(h string) {
	if !ValidHash(h) || m.used[h] {
		return
	}
	m.used[h] = true
	var man Manifest
	if m.s.ReadJSON(h, &man) != nil {
		return
	}
	m.set(man.FileSet)
	for _, f := range man.Files {
		m.used[f.Hash], m.used[f.Gzip], m.used[f.Br] = true, true, true
	}
}

func (m marks) kept(list []Kept) {
	for _, k := range list {
		m.set(k.FileSet)
		m.manifest(k.Manifest)
	}
}

// newest are the last n entries of a list, all of them for 0.
func newest(list []Kept, n int) []Kept {
	if n > 0 && len(list) > n {
		return list[len(list)-n:]
	}
	return list
}

// keeps are the deployments of a site whose files stay when it keeps n: those
// that were live, and those that have a preview (an upload that waits for
// approval keeps its files).
func (s *Store) keeps(env, res string, n int) []Kept {
	history, _ := s.History(env, res)
	staged, _ := s.Staged(env, res)
	return append(slices.Clone(newest(history, n)), newest(staged, n)...)
}

// sites calls each once for every site.
func (s *Store) sites(each func(env, res string)) {
	seen := map[string]bool{}
	for _, dir := range []string{"history", "previews", "live"} {
		envs, _ := os.ReadDir(filepath.Join(s.Root, dir)) // none yet: nothing to do
		for _, e := range envs {
			if !e.IsDir() {
				continue
			}
			ress, _ := os.ReadDir(filepath.Join(s.Root, dir, e.Name()))
			for _, r := range ress {
				if k := e.Name() + "/" + r.Name(); !r.IsDir() && !strings.HasPrefix(r.Name(), ".") && !seen[k] {
					seen[k] = true
					each(e.Name(), r.Name())
				}
			}
		}
	}
}

// inUse are the hashes that a site or an open upload uses.
func (s *Store) inUse(now time.Time, keep func(env, res string) int) map[string]bool {
	m := marks{s, map[string]bool{}}
	s.sites(func(env, res string) {
		m.kept(s.keeps(env, res, keep(env, res)))
		if p, err := s.Live(env, res); err == nil {
			m.manifest(p.Manifest)
		}
	})
	ups, _ := filepath.Glob(filepath.Join(s.Root, "uploads", "*.json"))
	for _, p := range ups {
		raw, err := os.ReadFile(p)
		var u Upload
		if err != nil || json.Unmarshal(raw, &u) != nil || now.After(u.ExpiresAt) {
			continue
		}
		for _, e := range u.Entries {
			m.used[e.Hash] = true
		}
	}
	return m.used
}

// Sweep removes stored files that nothing uses: not a live site's, not one of
// the newest deployments of a site that keep says it keeps (live once, or
// staged with a preview; 0: all), not in an upload still open, not in a file set
// of also. A file
// younger than grace is never removed, so an upload or a build in progress
// (whose files nothing references yet) keeps them. alive reports whether a
// site still exists; a deleted one's history and pointer go first, so its
// files are freed (after the grace period). It is safe to run while
// deployments are made: a deployment checks its files before it goes live.
func (s *Store) Sweep(now time.Time, grace time.Duration, keep func(env, res string) int, alive func(env, res string) bool, also ...string) (SweepResult, error) {
	var out SweepResult
	s.sites(func(env, res string) {
		if alive != nil && !alive(env, res) && s.Forget(env, res) == nil {
			out.SitesRemoved++
		}
	})
	ups, _ := filepath.Glob(filepath.Join(s.Root, "uploads", "*.json"))
	for _, p := range ups {
		raw, err := os.ReadFile(p)
		var u Upload
		if err != nil || json.Unmarshal(raw, &u) != nil || now.After(u.ExpiresAt) {
			_ = os.Remove(p)
			_ = os.RemoveAll(strings.TrimSuffix(p, ".json") + ".d")
		}
	}
	used := s.inUse(now, keep)
	for _, h := range also {
		marks{s, used}.set(h)
	}
	old := now.Add(-grace)
	err := filepath.WalkDir(filepath.Join(s.Root, "blobs"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if used[d.Name()] {
			out.Kept++
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(old) {
			out.Kept++
			return nil //nolint:nilerr // a file that vanished or is young stays
		}
		if os.Remove(p) == nil {
			out.Removed++
			out.FreedBytes += info.Size()
		}
		return nil
	})
	tmps, _ := os.ReadDir(filepath.Join(s.Root, "tmp"))
	for _, t := range tmps {
		if info, err := t.Info(); err == nil && info.ModTime().Before(old) {
			_ = os.Remove(filepath.Join(s.Root, "tmp", t.Name())) // a write cut short long ago
		}
	}
	return out, err
}

// less are the deployments of a site whose files go when it keeps b instead of
// a, and how large they are together. left are the files something still uses
// then; what is counted here is added to it, so another site does not count it again.
func (s *Store) less(env, res string, a, b int, left map[string]bool) (n int, size int64, oldest time.Time) {
	stays := map[string]bool{}
	for _, k := range s.keeps(env, res, b) {
		stays[k.Deployment] = true
	}
	if p, err := s.Live(env, res); err == nil {
		stays[p.Deployment] = true
	}
	m := marks{s, map[string]bool{}}
	for _, k := range s.keeps(env, res, a) {
		if !stays[k.Deployment] {
			stays[k.Deployment] = true // it can be in both lists
			n++
			if oldest.IsZero() || k.At.Before(oldest) {
				oldest = k.At
			}
		}
		m.kept([]Kept{k})
	}
	for h := range m.used {
		if left[h] || !ValidHash(h) {
			continue
		}
		left[h] = true
		if fi, err := os.Stat(s.BlobPath(h)); err == nil {
			size += fi.Size()
		}
	}
	return n, size, oldest
}
