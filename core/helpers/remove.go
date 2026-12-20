package helpers

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Installed is one version of a helper on disk for this Manager's platform.
type Installed struct {
	Version   string    `json:"version"`
	Path      string    `json:"path"`      // the main binary
	Size      int64     `json:"size"`      // bytes of the version directory
	FetchedAt time.Time `json:"fetchedAt"` // when its download finished
}

// Installed lists the complete installs of helper name for this platform,
// newest download first. A version Kild no longer pins (left by an upgrade)
// is listed too: callers show it as "update available".
func (m *Manager) Installed(name string) []Installed {
	root := filepath.Join(m.Dir(), name)
	vers, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	plat := m.opts.OS + "-" + m.opts.Arch
	var out []Installed
	for _, v := range vers {
		dir := filepath.Join(root, v.Name(), plat)
		s, err := readStamp(dir)
		if !v.IsDir() || err != nil || s.Name != name || len(s.Files) == 0 {
			continue // not downloaded for this platform, or not finished
		}
		out = append(out, Installed{Version: s.Version, Path: filepath.Join(dir, s.Files[0].Name), Size: dirSize(dir), FetchedAt: s.FetchedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FetchedAt.After(out[j].FetchedAt) })
	return out
}

// Remove deletes every version of helper name for this platform, finished or
// half-downloaded. A download in progress (here or in another process) is
// never cut: Remove fails and says to retry once it finished.
func (m *Manager) Remove(name string) ([]Pruned, error) {
	if _, ok := m.opts.Manifest.Get(name); !ok {
		_, _, err := m.resolve(name)
		return nil, err
	}
	root := filepath.Join(m.Dir(), name)
	vers, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fsError(name, m.Dir(), "reading "+root, err)
	}
	plat := m.opts.OS + "-" + m.opts.Arch
	var out []Pruned
	for _, v := range vers {
		dir := filepath.Join(root, v.Name(), plat)
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		mu := m.keyLock(dir) // not while this process downloads it
		if !mu.TryLock() {
			return out, busyError(name, dir)
		}
		busy := m.busy(dir)
		if !busy {
			pr := Pruned{Path: dir, Size: dirSize(dir)}
			err = os.RemoveAll(dir)
			if err == nil {
				out = append(out, pr)
				_ = os.Remove(filepath.Dir(dir)) // the version directory, when no other platform is left
			}
		}
		mu.Unlock()
		if busy {
			return out, busyError(name, dir)
		}
		if err != nil {
			return out, fsError(name, m.Dir(), "removing "+dir, err)
		}
	}
	m.mu.Lock()
	for p := range m.verified {
		if rel, err := filepath.Rel(root, p); err == nil && rel != ".." && !filepath.IsAbs(rel) && rel[0] != '.' {
			delete(m.verified, p)
		}
	}
	m.mu.Unlock()
	return out, nil
}

func busyError(name, dir string) *Error {
	return &Error{Code: CodeIO, Helper: name,
		What: name + " is being downloaded right now",
		Why:  "removing it would cut that download (" + dir + " is locked)",
		Fix:  "wait for the download to finish, then remove it again"}
}

// FreeSpace reports the free bytes on the disk holding path.
func FreeSpace(path string) (uint64, error) { return freeSpace(path) }
