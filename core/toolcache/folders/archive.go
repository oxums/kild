package folders

import (
	"archive/tar"
	"bytes"
	"cmp"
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

const markedPart = 64 << 10 // where Folder.Marked is looked for: the headers come first

// Pack writes what is kept of the folder dir to w. at is where the build has it:
// links to a path below that are written relative, as uv's are absolute.
func Pack(w io.Writer, dir, at string, f Folder, lim Limits) (Stats, error) {
	var st Stats
	root, err := os.OpenRoot(dir)
	if err != nil {
		return st, err
	}
	defer func() { _ = root.Close() }()
	zw, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithWindowSize(8<<20))
	if err != nil {
		return st, err
	}
	tw := tar.NewWriter(zw)
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		in, above := f.kept(name)
		if !in && (!above || !d.IsDir()) || strings.HasPrefix(name, restoring) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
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
		var body io.Reader = file
		if f.Marked != "" {
			head, err := io.ReadAll(io.LimitReader(file, markedPart))
			if err != nil {
				return err
			}
			if bytes.Contains(bytes.ToLower(head), []byte(f.Marked)) {
				st.Files--
				st.Bytes -= uint64(info.Size()) //nolint:gosec // as above
				return nil
			}
			body = io.MultiReader(bytes.NewReader(head), file)
		}
		h.Typeflag, h.Size = tar.TypeReg, info.Size()
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.CopyN(tw, body, h.Size); err != nil {
			return fmt.Errorf("%s changed while it was read: %w", name, err)
		}
		return nil
	})
	return st, errors.Join(err, tw.Close(), zw.Close())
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
	tmp := restoring + short(time.Now().String())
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

func unpack(r io.Reader, root *os.Root, f Folder, lim Limits, chown bool) (st Stats, err error) {
	zr, err := zstd.NewReader(r, zstd.WithDecoderMaxWindow(32<<20), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return st, bad("%v", err)
	}
	defer zr.Close()
	// Headers count as well: a name can be long, and there can be many.
	tr := tar.NewReader(io.LimitReader(zr, int64(min(lim.Bytes+lim.Files*4096+1<<20, 1<<62)))) //nolint:gosec // capped
	links := map[string]*tar.Header{}
	var dirs []*tar.Header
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
		h.Name = name
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o700); err != nil {
				return st, err
			}
			dirs = append(dirs, h)
		case tar.TypeSymlink:
			if inside(name, h.Linkname, "") != h.Linkname {
				return st, bad("the link %.100q leads out of the folder", name)
			}
			links[name] = h
		case tar.TypeReg:
			if h.Size < 0 || uint64(h.Size) > lim.Bytes-st.Bytes {
				return st, ErrTooBig
			}
			st.Bytes += uint64(h.Size)
			if err := writeFile(root, tr, h, chown); err != nil {
				return st, err
			}
		default:
			return st, bad("%.100q is no file, directory or link", name)
		}
	}
	for name := range links {
		for p := path.Dir(name); p != "."; p = path.Dir(p) {
			if links[p] != nil {
				return st, bad("%.100q is below a link", name)
			}
		}
	}
	for name, h := range links { // last: nothing was written through one
		if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return st, err
		}
		if err := root.Symlink(h.Linkname, name); err != nil {
			return st, err
		}
		if chown {
			_ = root.Lchown(name, h.Uid, h.Gid)
		}
	}
	slices.SortFunc(dirs, func(a, b *tar.Header) int { return cmp.Compare(len(b.Name), len(a.Name)) }) // the deepest first: a mode can close a directory
	for _, h := range dirs {
		if err := attrs(root, h, chown); err != nil {
			return st, err
		}
	}
	return st, nil
}

func writeFile(root *os.Root, r io.Reader, h *tar.Header, chown bool) error {
	if err := root.MkdirAll(path.Dir(h.Name), 0o755); err != nil {
		return err
	}
	file, err := root.OpenFile(h.Name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(file, r, h.Size); err != nil {
		_ = file.Close()
		return bad("%.100q is cut short: %v", h.Name, err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	return attrs(root, h, chown)
}

// attrs sets what a tool may look at: Cargo and Go read the times.
func attrs(root *os.Root, h *tar.Header, chown bool) error {
	if chown {
		if err := root.Lchown(h.Name, h.Uid, h.Gid); err != nil {
			return err
		}
	}
	if err := root.Chtimes(h.Name, h.ModTime, h.ModTime); err != nil {
		return err
	}
	return root.Chmod(h.Name, fs.FileMode(h.Mode)&fs.ModePerm) //nolint:gosec // nine bits of it
}
