package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// LocalDir is the default directory of the built-in local destination when
// its config names none: <dataDir>/backups (backup.local.dir overrides it).
var LocalDir = func(dataDir string) string { return filepath.Join(dataDir, "backups") }

type localConfig struct {
	Path string `json:"path"`
}

// localDest keeps objects as files under a directory. Writes go to a temp
// file that is synced and renamed, so a crash never leaves a half object
// under its final name.
type localDest struct{ root string }

func init() {
	RegisterKind(KindLocal, func(_ context.Context, env OpenEnv, raw json.RawMessage) (Destination, error) {
		var c localConfig
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, problemf("bad_config", "The local destination's settings are not valid", err.Error(), `Set "path" to an absolute directory, e.g. {"path": "/var/backups/kild"}.`, err)
			}
		}
		root := c.Path
		if root == "" {
			root = firstOf(env.LocalDir, LocalDir(env.DataDir))
		}
		if !filepath.IsAbs(root) {
			return nil, problemf("bad_config", "The local destination's path must be absolute", fmt.Sprintf("%q is relative, so it would depend on where kild was started.", root),
				`Set "path" to an absolute directory, e.g. /var/backups/kild.`, nil)
		}
		return &localDest{root: filepath.Clean(root)}, nil
	})
}

func (d *localDest) path(key string) (string, error) {
	k, err := cleanKey(key)
	if err != nil {
		return "", err
	}
	return filepath.Join(d.root, filepath.FromSlash(k)), nil
}

func (d *localDest) Put(ctx context.Context, key string, r io.Reader, _ int64) (err error) {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return d.fsErr("create the directory "+filepath.Dir(p), err)
	}
	f, err := os.CreateTemp(filepath.Dir(p), uploadPrefix+"*")
	if err != nil {
		return d.fsErr("create a file in "+filepath.Dir(p), err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp) // a failed upload leaves nothing behind
		}
	}()
	if _, err = io.Copy(f, ctxReader{ctx, r}); err != nil {
		return d.fsErr("write "+p, err)
	}
	if err = f.Sync(); err != nil {
		return d.fsErr("sync "+p, err)
	}
	if err = f.Close(); err != nil {
		return d.fsErr("close "+p, err)
	}
	if err = os.Rename(tmp, p); err != nil {
		return d.fsErr("rename into "+p, err)
	}
	return nil
}

func (d *localDest) Get(_ context.Context, key string, off, length int64) (io.ReadCloser, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrObjectNotFound, key)
	}
	if err != nil {
		return nil, d.fsErr("open "+p, err)
	}
	if off > 0 {
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if length < 0 {
		return f, nil
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, length), f}, nil
}

func (d *localDest) Stat(_ context.Context, key string) (ObjectInfo, error) {
	p, err := d.path(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	st, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return ObjectInfo{}, fmt.Errorf("%w: %s", ErrObjectNotFound, key)
	}
	if err != nil {
		return ObjectInfo{}, d.fsErr("stat "+p, err)
	}
	return ObjectInfo{Key: key, Size: st.Size(), ModTime: st.ModTime().UTC()}, nil
}

func (d *localDest) List(_ context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	err := filepath.WalkDir(d.root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.IsDir() || strings.HasPrefix(e.Name(), uploadPrefix) {
			return nil
		}
		rel, _ := filepath.Rel(d.root, p)
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return nil // removed while listing
		}
		out = append(out, ObjectInfo{Key: key, Size: info.Size(), ModTime: info.ModTime().UTC()})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if err != nil {
		return out, d.fsErr("list "+d.root, err)
	}
	return out, nil
}

func (d *localDest) Delete(_ context.Context, key string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return d.fsErr("delete "+p, err)
	}
	return nil
}

// sweep removes files that an upload left when the server crashed: nothing was
// written to them for longer than any upload may take.
func (d *localDest) sweep(ctx context.Context, age time.Duration) error {
	err := filepath.WalkDir(d.root, func(p string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if e.IsDir() || !strings.HasPrefix(e.Name(), uploadPrefix) {
			return nil
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > age {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return d.fsErr("remove unfinished uploads from "+d.root, err)
	}
	return nil
}

const uploadPrefix = ".upload-"

// empty: the folder is not there or holds nothing, not even a folder. The one
// that testing a destination leaves does not count.
func (d *localDest) empty() bool {
	es, err := os.ReadDir(d.root)
	es = slices.DeleteFunc(es, func(e fs.DirEntry) bool { return e.Name() == probeDir })
	return len(es) == 0 && (err == nil || errors.Is(err, fs.ErrNotExist))
}

func (d *localDest) Free(_ context.Context) (int64, error) {
	dir := d.root
	for { // the root may not exist yet: measure its nearest existing parent
		if _, err := os.Stat(dir); err == nil || filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	if n, ok := freeBytes(dir); ok {
		return n, nil
	}
	return -1, nil
}

// fsErr explains a filesystem failure: disk full, read-only, permissions.
func (d *localDest) fsErr(op string, err error) error {
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return problemf("disk_full", "The backup disk is full", fmt.Sprintf("Could not %s: no space left on the device holding %s.", op, d.root),
			"Free space there (old backups: lower the retention or `kild backup delete`), or point the destination at a bigger disk (backup.local.dir, or the destination's path).", err)
	case errors.Is(err, syscall.EROFS):
		return problemf("read_only", "The backup directory is read-only", fmt.Sprintf("Could not %s: the filesystem holding %s is mounted read-only.", op, d.root),
			"Remount it read-write, or set the destination's path to a writable directory.", err)
	case errors.Is(err, fs.ErrPermission):
		return problemf("permission_denied", "Kild may not write the backup directory", fmt.Sprintf("Could not %s: permission denied.", op),
			fmt.Sprintf("Give the user kild runs as write access: sudo mkdir -p %s && sudo chown -R $(id -un) %s (or the kild service user).", d.root, d.root), err)
	}
	return fmt.Errorf("could not %s: %w", op, err)
}

// ctxReader stops a copy when the context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
