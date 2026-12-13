package update

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
)

// dataDir is file access inside the instance's data directory. The data
// directory belongs to the unprivileged service user while the updater runs
// as root, so every path goes through os.Root: a symlink planted there (say
// kild.db → /etc/shadow, or backups → /etc) cannot make root read or write
// outside it. Files root creates are handed to the service user.
type dataDir struct {
	dir      string
	root     *os.Root
	uid, gid int // -1: leave ownership alone (not root, or Windows)
}

func openDataDir(dir string, uid, gid int) (*dataDir, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fsErr("opening the data directory", dir, err)
	}
	return &dataDir{dir: dir, root: r, uid: uid, gid: gid}, nil
}

func (d *dataDir) Close() error { return d.root.Close() }

func (d *dataDir) own(name string) {
	if d.uid >= 0 {
		_ = d.root.Lchown(name, d.uid, d.gid)
	}
}

// mkdir creates name (one level, under the root) when it is missing.
func (d *dataDir) mkdir(name string, perm fs.FileMode) error {
	if err := d.root.Mkdir(name, perm); err != nil && !errors.Is(err, fs.ErrExist) {
		return fsErr("creating "+name, path.Join(d.dir, name), err)
	}
	d.own(name)
	return nil
}

// write replaces name atomically: a fresh temp file, then a rename (which
// replaces a planted symlink instead of following it).
func (d *dataDir) write(name string, data []byte, perm fs.FileMode) error {
	tmp := name + "." + randHex(6) + ".tmp"
	f, err := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fsErr("writing "+name, path.Join(d.dir, name), err)
	}
	_, werr := f.Write(data)
	serr := f.Sync()
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = serr
	}
	if werr == nil {
		_ = d.root.Chmod(tmp, perm) // the umask may have narrowed it
		d.own(tmp)
		werr = d.root.Rename(tmp, name)
	}
	if werr != nil {
		_ = d.root.Remove(tmp)
		return fsErr("writing "+name, path.Join(d.dir, name), werr)
	}
	return nil
}

func (d *dataDir) writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return d.write(name, append(b, '\n'), 0o644)
}

// read returns name's content, at most maxBytes.
func (d *dataDir) read(name string, maxBytes int64) ([]byte, error) {
	f, err := d.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err == nil && int64(len(b)) > maxBytes {
		err = errors.New(name + " is too large")
	}
	return b, err
}

func (d *dataDir) readJSON(name string, v any) error {
	b, err := d.read(name, 4<<20)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// size is name's size, 0 when it is missing.
func (d *dataDir) size(name string) int64 {
	fi, err := d.root.Lstat(name)
	if err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	return fi.Size()
}

func (d *dataDir) exists(name string) bool {
	_, err := d.root.Lstat(name)
	return err == nil
}

func (d *dataDir) remove(name string) error {
	if err := d.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// copyFile copies src to a new file dst (both under the root); dst must not
// exist. Only regular files are copied.
func (d *dataDir) copyFile(src, dst string, perm fs.FileMode) error {
	fi, err := d.root.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New(src + " is not a regular file (a link or device): refusing to copy it")
	}
	in, err := d.root.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp := dst + "." + randHex(6) + ".tmp"
	out, err := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if serr := out.Sync(); err == nil {
		err = serr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		d.own(tmp)
		err = d.root.Rename(tmp, dst)
	}
	if err != nil {
		_ = d.root.Remove(tmp)
	}
	return err
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
