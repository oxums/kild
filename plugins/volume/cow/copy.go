package cow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Copy is a Backend that copies directories: no copy-on-write, no quota,
// works on every OS. v/fake uses it for snapshots in dev mode; tests use it
// to exercise the driver. Snapshot data lives in <root>/.snapshots/<id>/.
type Copy struct{ Root string }

func (b Copy) snapPath(snapID, ref string) string {
	if ref != "" {
		return ref
	}
	return filepath.Join(SnapshotsDir(b.Root), snapID)
}

func (Copy) Check(context.Context) error { return nil }
func (Copy) Quota() bool                 { return false }
func (b Copy) Free(context.Context) (uint64, bool) {
	return StatfsFree(b.Root)
}
func (b Copy) Total(context.Context) uint64 { return StatfsTotal(b.Root) }
func (Copy) CreateData(_ context.Context, _, path string, _ uint64) error {
	return os.Mkdir(path, 0o755)
}
func (Copy) DeleteData(_ context.Context, _, path string, _ bool) error  { return os.RemoveAll(path) }
func (Copy) SetSize(context.Context, string, string, uint64) error       { return nil }
func (Copy) Usage(context.Context, string, string) (uint64, bool, error) { return 0, false, nil }

func (b Copy) Snapshot(_ context.Context, _, path, snapID string) (string, error) {
	dst := b.snapPath(snapID, "")
	if err := copyAtomic(path, dst); err != nil {
		return "", err
	}
	return dst, nil
}

func (b Copy) DeleteSnapshot(_ context.Context, snapID, ref string) error {
	return os.RemoveAll(b.snapPath(snapID, ref))
}

func (b Copy) Live(_ context.Context, recs []*Record) (map[string]Sizes, error) {
	out := map[string]Sizes{}
	for _, r := range recs {
		if st, err := os.Stat(b.snapPath(r.SnapshotID, r.Ref)); err == nil && st.IsDir() {
			out[r.SnapshotID] = Sizes{}
		}
	}
	return out, nil
}

func (b Copy) Clone(_ context.Context, rec *Record, _, path string, _ uint64, _ bool) error {
	return copyAtomic(b.snapPath(rec.SnapshotID, rec.Ref), path)
}

// copyAtomic copies the tree src to dst through a temp sibling and a rename,
// so dst never exists half-copied.
func copyAtomic(src, dst string) error {
	tmp := filepath.Join(filepath.Dir(dst), ".copying-"+filepath.Base(dst))
	_ = os.RemoveAll(tmp) // a crashed earlier copy
	if err := CopyTree(src, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// CopyTree copies directories, regular files and symlinks (as links, never
// followed) with their permissions. Other file types are skipped.
func CopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		info, err := e.Info()
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			return os.MkdirAll(to, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, to)
		case info.Mode().IsRegular():
			return copyFile(p, to, info.Mode().Perm())
		}
		return nil
	})
}

func copyFile(src, dst string, perm fs.FileMode) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("copy %s: %w", src, err)
	}
	return errors.Join(err, out.Close())
}
