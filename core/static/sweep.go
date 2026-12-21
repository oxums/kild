package static

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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

// Sweep removes stored files that nothing uses: not a live site's, not one of
// the newest keep deployments of a site (live once, or staged with a
// preview), not in an upload still open. A file
// younger than grace is never removed, so an upload or a build in progress
// (whose files nothing references yet) keeps them. alive reports whether a
// site still exists; a deleted one's history and pointer go first, so its
// files are freed (after the grace period). It is safe to run while
// deployments are made: a deployment checks its files before it goes live.
func (s *Store) Sweep(now time.Time, grace time.Duration, keep int, alive func(env, res string) bool) (SweepResult, error) {
	var out SweepResult
	used := map[string]bool{}
	useSet := func(h string) {
		if !ValidHash(h) || used[h] {
			return
		}
		used[h] = true
		var set FileSet
		if s.ReadJSON(h, &set) != nil {
			return
		}
		for _, f := range set.Files {
			used[f.Hash], used[f.Gzip], used[f.Br] = true, true, true
		}
	}
	useManifest := func(h string) {
		if !ValidHash(h) || used[h] {
			return
		}
		used[h] = true
		var m Manifest
		if s.ReadJSON(h, &m) != nil {
			return
		}
		useSet(m.FileSet)
		for _, f := range m.Files {
			used[f.Hash], used[f.Gzip], used[f.Br] = true, true, true
		}
	}
	sites := func(dir string, each func(env, res string)) {
		envs, _ := os.ReadDir(filepath.Join(s.Root, dir)) // none yet: nothing to do
		for _, e := range envs {
			if !e.IsDir() {
				continue
			}
			ress, _ := os.ReadDir(filepath.Join(s.Root, dir, e.Name()))
			for _, r := range ress {
				if !r.IsDir() && !strings.HasPrefix(r.Name(), ".") {
					each(e.Name(), r.Name())
				}
			}
		}
	}
	gone := map[string]bool{}
	isAlive := func(env, res string) bool {
		k := env + "/" + res
		if gone[k] {
			return false
		}
		if alive != nil && !alive(env, res) {
			gone[k] = true
			return false
		}
		return true
	}
	sites("history", func(env, res string) {
		if !isAlive(env, res) {
			if s.Forget(env, res) == nil {
				out.SitesRemoved++
			}
			return
		}
		list, _ := s.History(env, res)
		if keep > 0 && len(list) > keep {
			list = list[len(list)-keep:]
		}
		for _, k := range list {
			useSet(k.FileSet)
			useManifest(k.Manifest)
		}
	})
	sites("previews", func(env, res string) { // deployments' previews (D308): an upload waiting for approval keeps its files
		if !isAlive(env, res) {
			if s.Forget(env, res) == nil {
				out.SitesRemoved++
			}
			return
		}
		list, _ := s.Staged(env, res)
		if keep > 0 && len(list) > keep {
			list = list[len(list)-keep:]
		}
		for _, k := range list {
			useSet(k.FileSet)
			useManifest(k.Manifest)
		}
	})
	sites("live", func(env, res string) {
		if !isAlive(env, res) {
			_ = s.Unlive(env, res) // its history went above
			return
		}
		if p, err := s.Live(env, res); err == nil {
			useManifest(p.Manifest)
		}
	})
	ups, _ := filepath.Glob(filepath.Join(s.Root, "uploads", "*.json"))
	for _, p := range ups {
		raw, err := os.ReadFile(p)
		var u Upload
		if err != nil || json.Unmarshal(raw, &u) != nil || now.After(u.ExpiresAt) {
			_ = os.Remove(p)
			_ = os.RemoveAll(strings.TrimSuffix(p, ".json") + ".d")
			continue
		}
		for _, e := range u.Entries {
			used[e.Hash] = true
		}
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
