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
	"regexp"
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
	Less  bool   `json:"less,omitempty"` // only the newest: the folder is over its limits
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
// links to a path below that are written relative, as uv's are absolute. Of downloads
// over the limits the newest are kept.
func Pack(w io.Writer, dir, at string, f Folder, want []string, lim Limits) (Stats, error) {
	var st Stats
	root, err := os.OpenRoot(dir)
	if err != nil {
		return st, err
	}
	defer func() { _ = root.Close() }()
	all, less, err := f.list(root, want, lim) // before minutes go into packing it
	if err != nil {
		return st, err
	}
	st.Less = less
	zw, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithWindowSize(8<<20))
	if err != nil {
		return st, err
	}
	tw := tar.NewWriter(zw)
	for _, e := range all {
		if err = f.pack(tw, root, e, at, lim, &st); err != nil {
			break
		}
	}
	return st, errors.Join(err, tw.Close(), zw.Close())
}

func (f Folder) pack(tw *tar.Writer, root *os.Root, e listed, at string, lim Limits, st *Stats) error {
	h := &tar.Header{Name: e.name, Mode: int64(e.Mode().Perm()), ModTime: e.ModTime(), Format: tar.FormatPAX}
	if st.Files++; st.Files > lim.Files {
		return ErrTooBig
	}
	switch {
	case e.IsDir():
		h.Typeflag, h.Name = tar.TypeDir, e.name+"/"
		return tw.WriteHeader(h)
	case e.Mode().Type() == fs.ModeSymlink:
		to, err := root.Readlink(e.name)
		if err != nil {
			return err
		}
		to = filepath.ToSlash(to)
		if h.Linkname = inside(e.name, to, at); h.Linkname == "" && f.Link != nil && f.Link(e.name, to) {
			h.Linkname = to
		}
		if h.Linkname == "" {
			st.Files--
			return nil // out of the folder: worth nothing elsewhere
		}
		h.Typeflag = tar.TypeSymlink
		return tw.WriteHeader(h)
	}
	if st.Bytes += uint64(e.Size()); st.Bytes > lim.Bytes { //nolint:gosec // a file's size
		return ErrTooBig
	}
	file, err := root.Open(e.name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if f.checked(e.name) {
		login, err := hasLogin(file, false)
		if err != nil {
			return err
		}
		if login {
			st.Files--
			st.Bytes -= uint64(e.Size()) //nolint:gosec // as above
			return nil
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}
	h.Typeflag, h.Size = tar.TypeReg, e.Size()
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, file, h.Size); err != nil {
		return fmt.Errorf("%s changed while it was read: %w", e.name, err)
	}
	return nil
}

// listed is an entry of a folder that is kept.
type listed struct {
	name string
	fs.FileInfo
}

// list is what is kept of the folder, a directory before what is in it. less: that is
// not all of it, as it is over the limits.
func (f Folder) list(root *os.Root, want []string, lim Limits) (all []listed, less bool, err error) {
	pick := func(string, bool) bool { return true }
	if f.Pick != nil {
		w := wanted{}
		for _, x := range want {
			w[x] = true
		}
		if pick, err = f.Pick(root.FS(), w); err != nil {
			return nil, false, err
		}
	}
	bytes := uint64(0)
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		in, above := f.kept(name)
		if !in && (!above || !d.IsDir()) || strings.HasPrefix(name, restoring) || d.IsDir() && f.Local != nil && f.Local(root.FS(), name) || !pick(name, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if t := d.Type(); t != 0 && t != fs.ModeDir && t != fs.ModeSymlink {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if all = append(all, listed{name, info}); d.Type().IsRegular() {
			bytes += uint64(info.Size()) //nolint:gosec // a file's size
		}
		less = bytes > lim.Bytes || uint64(len(all)) > lim.Files
		if less && f.Own || uint64(len(all)) > 4*lim.Files { // the second: a list of it all would take too much memory
			return ErrTooBig
		}
		return nil
	})
	if err == nil && less {
		all = f.newest(all, lim)
	}
	return all, less, err
}

// newest is what came last of a folder that is over its limits, whole packages, as far
// as they fit: what an archive put there is older than what this project fetched since.
func (f Folder) newest(all []listed, lim Limits) (out []listed) {
	type unit struct {
		name    string
		bytes   uint64
		files   uint64
		changed time.Time
	}
	of := func(e listed) string { // "" for a directory that packages are in
		parts := strings.Split(e.name, "/")
		if f.Unit > 0 && len(parts) >= f.Unit {
			return strings.Join(parts[:f.Unit], "/")
		}
		if n := strings.Count(f.Whole, "/") + 1; f.Whole != "" && len(parts) >= n {
			if u := strings.Join(parts[:n], "/"); glob1(f.Whole, u) {
				return u
			}
		}
		if e.IsDir() {
			return ""
		}
		return e.name
	}
	units := map[string]*unit{}
	var order []*unit
	for _, e := range all {
		name := of(e)
		if name == "" {
			continue
		}
		u := units[name]
		if u == nil {
			u = &unit{name: name}
			units[name] = u
			order = append(order, u)
		}
		if u.files++; e.Mode().IsRegular() {
			u.bytes += uint64(e.Size()) //nolint:gosec // a file's size
		}
		if t := changed(e.FileInfo); t.After(u.changed) {
			u.changed = t
		}
	}
	slices.SortStableFunc(order, func(a, b *unit) int { return b.changed.Compare(a.changed) })
	above := map[string]bool{}
	for _, u := range order {
		var dirs []string
		for p := path.Dir(u.name); p != "." && !above[p]; p = path.Dir(p) {
			dirs = append(dirs, p)
		}
		if files := u.files + uint64(len(dirs)); u.bytes > lim.Bytes || files > lim.Files {
			u.files = 0
			continue
		} else {
			lim.Bytes, lim.Files = lim.Bytes-u.bytes, lim.Files-files
		}
		for _, p := range dirs {
			above[p] = true
		}
	}
	for _, e := range all {
		if name := of(e); name == "" && above[e.name] || name != "" && units[name].files > 0 {
			out = append(out, e)
		}
	}
	return out
}

func glob1(pattern, name string) bool { ok, _ := path.Match(pattern, name); return ok }

// longestLogin is how far a login in an address is looked for. Tokens that are signed
// (a registry's JWT) have some thousand characters.
const longestLogin = 16 << 10

// loginParams are what addresses with a login in the query call it.
var loginParams = []string{"token", "access_token", "private_token", "auth_token", "sig", "x-amz-signature", "x-goog-signature", "api_key", "apikey"}

// hasLogin says whether r has a request's Authorization header in it, as tools store
// one with an answer that varies by it, or an address with a login. names: it has names
// of files in it as well, so the word alone says nothing.
func hasLogin(r io.Reader, names bool) (bool, error) {
	buf := make([]byte, 0, 64<<10)
	for {
		n, err := io.ReadFull(r, buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		low := bytes.ToLower(buf)
		end := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if loginHeader(low, names) || loginURL(low, "://", end) || loginURL(low, `:\/\/`, end) || loginParam(low) {
			return true, nil
		}
		if end {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		buf = buf[:copy(buf, buf[len(buf)-longestLogin-8:])] // one can lie across two parts
	}
}

var headerValue = regexp.MustCompile(`authorization[^a-z]{1,8}(basic|bearer|token|digest|negotiate)[^a-z]`)

func loginHeader(b []byte, names bool) bool {
	if !bytes.Contains(b, []byte("authorization")) {
		return false
	}
	return !names || headerValue.Match(b)
}

// loginURL: one whose end is not there within longestLogin counts as well. whole: nothing
// comes after b.
func loginURL(b []byte, sep string, whole bool) bool {
	for {
		i := bytes.Index(b, []byte(sep))
		if i < 0 {
			return false
		}
		b = b[i+len(sep):]
		part := b[:min(len(b), longestLogin)]
		end := bytes.IndexFunc(part, func(r rune) bool { return r <= ' ' || strings.ContainsRune(`@/?#"'<>\`, r) })
		switch {
		case end < 0:
			if len(part) == longestLogin {
				return true
			}
			if !whole {
				return false // it is read again with what comes after it
			}
		case end > 0 && b[end] == '@' && string(b[:end]) != "git": // ssh://git@host is everybody's
			return true
		}
	}
}

func loginParam(b []byte) bool {
	for _, name := range loginParams {
		for rest := b; ; {
			i := bytes.Index(rest, []byte(name+"="))
			if i < 0 {
				break
			}
			before, after := rest[:i], rest[i+len(name)+1:]
			rest = after
			if !bytes.HasSuffix(before, []byte("?")) && !bytes.HasSuffix(before, []byte("&")) && !bytes.HasSuffix(before, []byte(";")) && !bytes.HasSuffix(before, []byte(`\u0026`)) {
				continue
			}
			if len(after) > 0 && !bytes.ContainsRune([]byte(`&"' \`), rune(after[0])) {
				return true
			}
		}
	}
	return false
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

// Empty says whether dir has nothing in it but what a killed restore left, which it
// removes from a full one too: that can be 2 GiB.
func Empty(root *os.Root) (bool, error) {
	es, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return false, err
	}
	empty := true
	for _, e := range es {
		if !strings.HasPrefix(e.Name(), restoring) {
			empty = false
			continue
		}
		if info, err := e.Info(); err != nil || time.Since(info.ModTime()) < leftover {
			continue
		}
		if err := root.RemoveAll(e.Name()); err != nil {
			return false, err
		}
	}
	return empty, nil
}

// Unpack fills the empty folder dir from an archive, or leaves it empty. Nothing in
// the archive is believed: only paths that f keeps are written, only directories,
// files and links inside the folder, without setuid bits, and no more than lim.
// own gives everything the owner of dir, as if the build had made it, which only root
// can: who packed it, in another image, says nothing here.
func Unpack(r io.Reader, dir string, f Folder, lim Limits, own bool) (st Stats, err error) {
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
	g, err := ownerOf(root, own)
	if err != nil {
		return st, errors.Join(err, to.Close())
	}
	st, err = unpack(r, to, f, lim, g)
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
	mod        time.Time
}

const nameLength = 256 // on average, of all names that are remembered

func unpack(r io.Reader, root *os.Root, f Folder, lim Limits, g giver) (st Stats, err error) {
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
		it := item{name: strings.Clone(name), link: strings.Clone(h.Linkname), mode: fs.FileMode(h.Mode) & fs.ModePerm, mod: h.ModTime} //nolint:gosec // nine bits of it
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
			if inside(name, h.Linkname, "") != h.Linkname && (f.Link == nil || !f.Link(name, h.Linkname)) {
				return st, bad("the link %.100q leads out of the folder", name)
			}
			links[it.name] = it
		case tar.TypeReg:
			if h.Size < 0 || uint64(h.Size) > lim.Bytes-st.Bytes {
				return st, ErrTooBig
			}
			st.Bytes += uint64(h.Size)
			if err := writeFile(root, tr, it, h.Size, g); err != nil {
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
		if g.own {
			_ = root.Lchown(name, g.uid, g.gid)
		}
	}
	slices.SortFunc(dirs, func(a, b item) int { return cmp.Compare(len(b.name), len(a.name)) }) // the deepest first: a mode can close a directory
	for _, d := range dirs {
		if err := g.attrs(root, d); err != nil {
			return st, err
		}
	}
	return st, nil
}

func writeFile(root *os.Root, r io.Reader, it item, size int64, g giver) error {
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
	return g.attrs(root, it)
}

// giver makes what is unpacked the build's own: with the owner of the folder, and open
// to whom the folder is open (mode=0777 for a build that is not root).
type giver struct {
	own      bool
	uid, gid int
	mode     fs.FileMode
}

func ownerOf(root *os.Root, own bool) (giver, error) {
	info, err := root.Stat(".")
	if err != nil || !own {
		return giver{}, err
	}
	g := giver{own: true, mode: info.Mode().Perm()}
	g.uid, g.gid = owner(info)
	return g, nil
}

// bits are mode with what a folder that others may write in gives them: what the owner can.
func (g giver) bits(mode fs.FileMode) fs.FileMode {
	if g.mode&0o020 != 0 {
		mode |= mode >> 3 & 0o070
	}
	if g.mode&0o002 != 0 {
		mode |= mode >> 6 & 0o007
	}
	return mode
}

// attrs sets what a tool may look at: Cargo and Go read the times.
func (g giver) attrs(root *os.Root, it item) error {
	if g.own {
		if err := root.Lchown(it.name, g.uid, g.gid); err != nil {
			return err
		}
	}
	if err := root.Chtimes(it.name, it.mod, it.mod); err != nil {
		return err
	}
	return root.Chmod(it.name, g.bits(it.mode))
}

// Heal gives everything in dir its owner (own), or opens it to whom dir is open, and says
// how much was not so: a build that may not write in its own folder fails again and
// again, whoever filled it.
func Heal(dir string, own bool) (healed uint64, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	g, err := ownerOf(root, true)
	if err != nil {
		return 0, err
	}
	return healed, fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		uid, gid := owner(info)
		mode := info.Mode().Perm()
		other := own && (uid != g.uid || gid != g.gid)
		closed := info.Mode().Type() != fs.ModeSymlink && g.bits(mode) != mode
		if !other && !closed {
			return nil
		}
		healed++
		if other {
			if err := root.Lchown(name, g.uid, g.gid); err != nil {
				return err
			}
		}
		if closed {
			return root.Chmod(name, g.bits(mode))
		}
		return nil
	})
}
