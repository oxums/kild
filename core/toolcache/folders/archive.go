package folders

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Limits of one folder, unpacked.
type Limits struct {
	Bytes uint64
	Files uint64
}

// Stats of a pack or an unpack.
type Stats struct {
	Files uint64 `json:"files"`
	Bytes uint64 `json:"bytes"`
}

var (
	// ErrTooBig: the folder is over its limits.
	ErrTooBig = errors.New("the folder is over the limit (toolcache.folders.max_bytes, toolcache.folders.max_files)")
	// ErrNotEmpty: there is something in the folder already.
	ErrNotEmpty = errors.New("the folder is not empty")
	errBad      = errors.New("the archive is damaged or was not made by Kild")
)

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errBad}, a...)...)
}

// Pack writes what is kept of the folder dir to w. at is where the build has it:
// links to a path below that are written relative, as uv's are absolute.
func Pack(w io.Writer, dir, at string, f Folder, lim Limits) (Stats, error) {
	var st Stats
	root, err := os.OpenRoot(dir)
	if err != nil {
		return st, err
	}
	defer func() { _ = root.Close() }()
	if err := f.fits(root, lim); err != nil { // before minutes go into packing it
		return st, err
	}
	zw, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithWindowSize(8<<20))
	if err != nil {
		return st, err
	}
	tw := tar.NewWriter(zw)
	err = f.walk(root, func(name string, d fs.DirEntry) error {
		info, err := d.Info()
		if err != nil {
			return err
		}
		h := &tar.Header{Name: name, Mode: int64(info.Mode().Perm()), ModTime: info.ModTime(), Format: tar.FormatPAX}
		h.Uid, h.Gid = owner(info)
		if st.Files++; st.Files > lim.Files {
			return ErrTooBig
		}
		switch {
		case d.IsDir():
			h.Typeflag, h.Name = tar.TypeDir, name+"/"
			return tw.WriteHeader(h)
		case d.Type() == fs.ModeSymlink:
			to, err := root.Readlink(name)
			if err != nil {
				return err
			}
			if h.Linkname = inside(name, filepath.ToSlash(to), at); h.Linkname == "" {
				st.Files--
				return nil // out of the folder: worth nothing elsewhere
			}
			h.Typeflag = tar.TypeSymlink
			return tw.WriteHeader(h)
		case !d.Type().IsRegular():
			st.Files--
			return nil
		}
		if st.Bytes += uint64(info.Size()); st.Bytes > lim.Bytes { //nolint:gosec // a file's size
			return ErrTooBig
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		if f.checked(name) {
			login, err := hasLogin(file)
			if err != nil {
				return err
			}
			if login {
				st.Files--
				st.Bytes -= uint64(info.Size()) //nolint:gosec // as above
				return nil
			}
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return err
			}
		}
		h.Typeflag, h.Size = tar.TypeReg, info.Size()
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.CopyN(tw, file, h.Size); err != nil {
			return fmt.Errorf("%s changed while it was read: %w", name, err)
		}
		return nil
	})
	return st, errors.Join(err, tw.Close(), zw.Close())
}

// walk calls do for everything in the folder that is kept, a directory before what is
// in it.
func (f Folder) walk(root *os.Root, do func(name string, d fs.DirEntry) error) error {
	return fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		in, above := f.kept(name)
		if !in && (!above || !d.IsDir()) || strings.HasPrefix(name, restoring) || d.IsDir() && f.Local != nil && f.Local(root.FS(), name) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		return do(name, d)
	})
}

func (f Folder) fits(root *os.Root, lim Limits) error {
	var st Stats
	return f.walk(root, func(_ string, d fs.DirEntry) error {
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			st.Bytes += uint64(info.Size()) //nolint:gosec // a file's size
		}
		if st.Files++; st.Files > lim.Files || st.Bytes > lim.Bytes {
			return ErrTooBig
		}
		return nil
	})
}

const longestLogin = 512

// hasLogin says whether r has a request's Authorization header in it, as tools store
// one with an answer that varies by it, or an address with a login.
func hasLogin(r io.Reader) (bool, error) {
	buf := make([]byte, 0, 64<<10)
	for {
		n, err := io.ReadFull(r, buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		low := bytes.ToLower(buf)
		if bytes.Contains(low, []byte("authorization")) || loginURL(low, "://") || loginURL(low, `:\/\/`) {
			return true, nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		buf = buf[:copy(buf, buf[len(buf)-longestLogin-8:])] // one can lie across two parts
	}
}

func loginURL(b []byte, sep string) bool {
	for {
		i := bytes.Index(b, []byte(sep))
		if i < 0 {
			return false
		}
		b = b[i+len(sep):]
		end := bytes.IndexFunc(b[:min(len(b), longestLogin)], func(r rune) bool { return r <= ' ' || strings.ContainsRune(`@/?#"'<>\`, r) })
		if end > 0 && b[end] == '@' && string(b[:end]) != "git" { // ssh://git@host is everybody's
			return true
		}
	}
}

// inside is where the link name leads, as a relative path, "" when that is not in
// the folder. Only a link that starts with its ".." and has no other can be
// followed without leaving the folder, whatever links lie on the way.
func inside(name, to, at string) string {
	if path.IsAbs(to) {
		rest, ok := strings.CutPrefix(path.Clean(to), strings.TrimRight(path.Clean(at), "/")+"/")
		if !ok || !path.IsAbs(at) || at == "/" {
			return ""
		}
		to = strings.Repeat("../", strings.Count(name, "/")) + rest
	}
	depth := strings.Count(name, "/")
	for strings.HasPrefix(to, "../") {
		depth--
		to = to[3:]
	}
	up := strings.Count(name, "/") - depth
	if depth < 0 || !fs.ValidPath(to) || to == "." {
		return ""
	}
	return strings.Repeat("../", up) + to
}

// restoring begins the name of the folder an archive is unpacked in first.
const restoring = ".kild-restore-"

// leftover is how old what a killed restore left has to be. A younger one can belong
// to another build that fills the same folder now.
const leftover = time.Hour

// Empty says whether dir has nothing in it but what a killed restore left, which
// it removes.
func Empty(root *os.Root) (bool, error) {
	es, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return false, err
	}
	for _, e := range es {
		if !strings.HasPrefix(e.Name(), restoring) {
			return false, nil
		}
	}
	for _, e := range es {
		if info, err := e.Info(); err != nil || time.Since(info.ModTime()) < leftover {
			continue
		}
		if err := root.RemoveAll(e.Name()); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Unpack fills the empty folder dir from an archive, or leaves it empty. Nothing in
// the archive is believed: only paths that f keeps are written, only directories,
// files and links inside the folder, without setuid bits, and no more than lim.
// chown gives everything the owner it had, which only root can.
func Unpack(r io.Reader, dir string, f Folder, lim Limits, chown bool) (st Stats, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return st, err
	}
	defer func() { _ = root.Close() }()
	switch empty, err := Empty(root); {
	case err != nil:
		return st, err
	case !empty:
		return st, ErrNotEmpty
	}
	tmp := restoring + rand.Text()
	if err := root.Mkdir(tmp, 0o700); err != nil {
		return st, err
	}
	moved := []string{}
	defer func() {
		_ = root.RemoveAll(tmp)
		if err != nil {
			for _, m := range moved {
				_ = root.RemoveAll(m)
			}
		}
	}()
	to, err := root.OpenRoot(tmp)
	if err != nil {
		return st, err
	}
	st, err = unpack(r, to, f, lim, chown)
	var es []fs.DirEntry
	if err == nil {
		es, err = fs.ReadDir(to.FS(), ".")
	}
	if err = errors.Join(err, to.Close()); err != nil {
		return st, err
	}
	for _, e := range es {
		if err := root.Rename(path.Join(tmp, e.Name()), e.Name()); err != nil {
			return st, err
		}
		moved = append(moved, e.Name())
	}
	return st, nil
}

// item is what is remembered of a header. A whole one can be a megabyte.
type item struct {
	name, link string
	mode       fs.FileMode
	uid, gid   int
	mod        time.Time
}

const nameLength = 256 // on average, of all names that are remembered

func unpack(r io.Reader, root *os.Root, f Folder, lim Limits, chown bool) (st Stats, err error) {
	zr, err := zstd.NewReader(r, zstd.WithDecoderMaxWindow(32<<20), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return st, bad("%v", err)
	}
	defer zr.Close()
	// Headers count as well: a name can be long, and there can be many.
	tr := tar.NewReader(io.LimitReader(zr, int64(min(lim.Bytes+lim.Files*4096+1<<20, 1<<62)))) //nolint:gosec // capped
	links := map[string]item{}
	var dirs []item
	names := uint64(0)
	// parents makes the directories above name that no header has made: they count too.
	last := ""
	parents := func(name string) error {
		if path.Dir(name) == last {
			return nil
		}
		last = path.Dir(name)
		for i, c := range name {
			if c != '/' {
				continue
			}
			switch err := root.Mkdir(name[:i], 0o755); {
			case errors.Is(err, fs.ErrExist):
			case err != nil:
				return err
			default:
				if st.Files++; st.Files > lim.Files {
					return ErrTooBig
				}
			}
		}
		return nil
	}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return st, bad("%v", err)
		}
		if st.Files++; st.Files > lim.Files {
			return st, ErrTooBig
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !fs.ValidPath(name) || name == "." || strings.HasPrefix(name, restoring) || filepath.Separator != '/' && strings.ContainsAny(name, `\:`) {
			return st, bad("the path %.100q", h.Name)
		}
		if in, above := f.kept(name); !in && (!above || h.Typeflag != tar.TypeDir) {
			return st, bad("%.100q is not a part of this cache", name)
		}
		it := item{name: strings.Clone(name), link: strings.Clone(h.Linkname), mode: fs.FileMode(h.Mode) & fs.ModePerm, uid: h.Uid, gid: h.Gid, mod: h.ModTime} //nolint:gosec // nine bits of it
		if h.Typeflag != tar.TypeReg {
			if names += uint64(len(it.name) + len(it.link)); names > lim.Files*nameLength+1<<20 {
				return st, ErrTooBig
			}
		}
		if err := parents(name); err != nil {
			return st, err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return st, err
			}
			dirs = append(dirs, it)
		case tar.TypeSymlink:
			if inside(name, h.Linkname, "") != h.Linkname {
				return st, bad("the link %.100q leads out of the folder", name)
			}
			links[it.name] = it
		case tar.TypeReg:
			if h.Size < 0 || uint64(h.Size) > lim.Bytes-st.Bytes {
				return st, ErrTooBig
			}
			st.Bytes += uint64(h.Size)
			if err := writeFile(root, tr, it, h.Size, chown); err != nil {
				return st, err
			}
		default:
			return st, bad("%.100q is no file, directory or link", name)
		}
	}
	for name := range links {
		for p := path.Dir(name); p != "."; p = path.Dir(p) {
			if _, ok := links[p]; ok {
				return st, bad("%.100q is below a link", name)
			}
		}
	}
	for name, l := range links { // last: nothing was written through one
		for p := path.Dir(name); p != "."; p = path.Dir(p) { // again, for disks that take a and A for one name
			if info, err := root.Lstat(p); err != nil || !info.IsDir() {
				return st, bad("%.100q is below a link", name)
			}
		}
		if err := root.Symlink(l.link, name); err != nil {
			return st, err
		}
		if chown {
			_ = root.Lchown(name, l.uid, l.gid)
		}
	}
	slices.SortFunc(dirs, func(a, b item) int { return cmp.Compare(len(b.name), len(a.name)) }) // the deepest first: a mode can close a directory
	for _, d := range dirs {
		if err := attrs(root, d, chown); err != nil {
			return st, err
		}
	}
	return st, nil
}

func writeFile(root *os.Root, r io.Reader, it item, size int64, chown bool) error {
	file, err := root.OpenFile(it.name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(file, r, size); err != nil {
		_ = file.Close()
		return bad("%.100q is cut short: %v", it.name, err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	return attrs(root, it, chown)
}

// attrs sets what a tool may look at: Cargo and Go read the times.
func attrs(root *os.Root, it item, chown bool) error {
	if chown {
		if err := root.Lchown(it.name, it.uid, it.gid); err != nil {
			return err
		}
	}
	if err := root.Chtimes(it.name, it.mod, it.mod); err != nil {
		return err
	}
	return root.Chmod(it.name, it.mode)
}
