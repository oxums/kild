package tree

import (
	"archive/tar"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"
)

const (
	// headerRoom is how much of the stream may go by before the next entry
	// starts: tar bounds one PAX header at 1 MiB, but not how many come in a row.
	headerRoom = 4 << 20
	// syncAt: files from this size on get an fsync of their own.
	syncAt = 1 << 20
	// askSpace is how much is written before the free space is looked at again.
	askSpace = 1 << 30
)

// ImportOptions bound what an archive from another machine may do.
type ImportOptions struct {
	MaxFiles int64                 // most entries
	Free     func() (int64, error) // bytes that may still be written; nil: not known
	Log      *slog.Logger
}

type importer struct {
	ctx  context.Context
	o    ImportOptions
	in   *bounded
	tr   *tar.Reader
	top  *folder
	open []*level // the folders the current entry is in, the volume's own first
	sum  *summer
	buf  []byte
	xbuf []byte
	last string // path of the entry before
	seen int64
	room int64 // may be written before the free space is asked for again

	extra                  []byte
	kept, written, removed int
}

// level is a folder that is being filled.
type level struct {
	*folder
	want  entry
	names []string // on the disk, sorted, from the current entry on
}

// Import makes dir hold exactly what the stream lists and returns the sum of
// what is on the disk then, and the driver's extra record. Files the stream
// marks as unchanged stay, names it does not list are deleted, everything else
// is written anew. When it returns without an error all of it is on the disk.
//
// r must end with io.EOF only when the sender said that it is done: a stream
// that just stops must give another error, or half a list would pass for a
// whole one.
//
// The archive comes from another machine and is not trusted. Paths are taken
// apart and checked name by name; every name is used only inside its already
// open folder; entries must come in the order of the package comment, so none
// can go through a link made before; new files are created exclusively. What
// this package would not write itself is refused.
func Import(ctx context.Context, r io.Reader, dir string, o ImportOptions) (Sum, []byte, error) {
	top, err := openFolder(dir)
	if err != nil {
		return Sum{}, nil, fmt.Errorf("open the volume's files at %s: %w", dir, err)
	}
	in := &bounded{r: r, left: headerRoom}
	im := &importer{ctx: ctx, o: o, in: in, tr: tar.NewReader(in), top: top, sum: newSummer(), buf: make([]byte, copyBuffer), xbuf: make([]byte, copyBuffer)}
	defer im.close()
	if err := im.run(); err != nil {
		return Sum{}, nil, im.explain(err)
	}
	if err := top.syncAll(); err != nil {
		return Sum{}, nil, im.explain(fmt.Errorf("write the volume's files to the disk: %w", err))
	}
	// What counts is what is there now, not what the archive said.
	walk := &walker{ctx: ctx, still: true, visit: func(_ *folder, _ string, _ fs.FileInfo, e *entry) (bool, error) {
		im.sum.add(e)
		return true, nil
	}}
	if err := walk.run(dir); err != nil {
		return Sum{}, nil, err
	}
	sum := im.sum.sum()
	o.Log.Info("wrote the volume's files", "files", sum.Files, "bytes", sum.Bytes, "written", im.written, "unchanged", im.kept, "deleted", im.removed)
	return sum, im.extra, nil
}

// bounded counts what is read, so that a stream cannot go on without entries.
type bounded struct {
	r     io.Reader
	left  int64
	ended bool // nothing came any more
}

func (b *bounded) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, badArchive("more than %d MiB of headers in a row", headerRoom>>20)
	}
	n, err := b.r.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	b.ended = n == 0 && errors.Is(err, io.EOF)
	return n, err
}

func badArchive(format string, a ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the copy sent by the other machine is damaged or not one of Kild's: "+format+
		". Nothing of it is used. Try again; if it happens again, update Kild on both machines to the same version (kild version)", a...))
}

// explain gives errors without a code one.
func (im *importer) explain(err error) error {
	var coded *connect.Error
	switch {
	case errors.As(err, &coded), im.ctx.Err() != nil:
		return err
	case errors.Is(err, tar.ErrHeader), errors.Is(err, tar.ErrFieldTooLong), errors.Is(err, tar.ErrInsecurePath):
		return badArchive("after %s: %v", show(im.last), err)
	case full(err):
		return noSpace(im.last, "")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return connect.NewError(connect.CodeAborted, fmt.Errorf("the copy stopped after %s: the other machine or the connection to it went away. The volume stays closed here and nothing is lost at the source; start the move again", show(im.last)))
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("write the volume's files (at %s): %w", show(im.last), err))
}

func noSpace(path, detail string) error {
	return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
		"no space left on this machine for the volume, at %s%s: the disk or the volume's size limit is full. Free up space (kild agent images prune removes unused images), "+
			"give the volume a larger size, or move it to another machine. The volume is unharmed at the source", show(path), detail))
}

func (im *importer) close() {
	for _, l := range slices.Backward(im.open) {
		if l.folder != im.top {
			l.close()
		}
	}
	im.top.close()
}

func (im *importer) run() error {
	for {
		if err := im.ctx.Err(); err != nil {
			return err
		}
		h, err := im.tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if h.Size < 0 || h.Size > math.MaxInt64-2*headerRoom {
			return badArchive("%q has the size %d", h.Name, h.Size)
		}
		im.in.left = h.Size + headerRoom
		if im.seen++; im.seen > im.o.MaxFiles {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
				"the volume has more than %d files, the most this machine takes. Raise importMaxFiles in the settings of its volume driver, then move the volume again", im.o.MaxFiles))
		}
		if err := im.entry(h); err != nil {
			return err
		}
	}
	// tar ends at its trailer. When the stream ended first, it was cut at the
	// edge of an entry, which archive/tar takes for an end as well.
	if im.in.ended || len(im.open) == 0 {
		return io.ErrUnexpectedEOF
	}
	if n, err := io.ReadFull(im.in, im.buf[:1]); n != 0 {
		return badArchive("data after its end")
	} else if !errors.Is(err, io.EOF) {
		return err
	}
	return im.leave("", true)
}

// entry handles one entry of the archive.
func (im *importer) entry(h *tar.Header) error {
	in, err := parse(h)
	if err != nil {
		return err
	}
	e := &in.entry
	if im.seen == 1 {
		if e.kind != kindFolder || e.path != "" {
			return badArchive("it does not start with the volume's folder")
		}
		im.extra = in.extra
		return im.enter(im.top, e)
	}
	if comparePaths(im.last, e.path) >= 0 {
		return badArchive("%s comes after %s", show(e.path), show(im.last))
	}
	im.last = e.path
	parent, name := "", e.path
	if i := strings.LastIndexByte(e.path, '/'); i >= 0 {
		parent, name = e.path[:i], e.path[i+1:]
	}
	if err := im.leave(parent, false); err != nil {
		return err
	}
	d := im.open[len(im.open)-1]

	// Delete what is on the disk before name, and find name itself.
	i, found := slices.BinarySearch(d.names, name)
	if err := im.remove(d, d.names[:i]); err != nil {
		return err
	}
	d.names = d.names[i:]
	var have *entry
	if found {
		d.names = d.names[1:]
		if have, err = im.look(d.folder, name, e.path); err != nil {
			return err
		}
	}
	return im.place(d.folder, name, in, have)
}

// look describes what is on the disk at name.
func (im *importer) look(d *folder, name, path string) (*entry, error) {
	fi, err := d.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	w := &walker{buf: im.xbuf}
	e, err := w.describe(d, name, path, fi)
	return &e, err
}

func (im *importer) remove(d *level, names []string) error {
	for _, n := range names {
		if err := d.root.RemoveAll(n); err != nil {
			return fmt.Errorf("delete %s, which the source does not have: %w", show(join(d.want.path, n)), err)
		}
		im.removed++
	}
	return nil
}

// enter opens a folder as the current one.
func (im *importer) enter(d *folder, e *entry) error {
	l := &level{folder: d, want: *e}
	im.open = append(im.open, l)
	if len(im.open) > maxDepth {
		return badArchive("folders more than %d deep", maxDepth)
	}
	var err error
	l.names, err = d.names()
	return err
}

// leave finishes the folders the next entry, in parent, is not in. all: there
// is no next entry.
func (im *importer) leave(parent string, all bool) error {
	for len(im.open) > 0 {
		l := im.open[len(im.open)-1]
		if !all {
			if l.want.path == parent {
				return nil
			}
			if !strings.HasPrefix(l.want.path, join(parent, "")) { // parent is not one of the open folders
				return badArchive("the folder %s is missing", show(parent))
			}
		}
		if err := im.remove(l, l.names); err != nil {
			return err
		}
		// Now that nothing is added or removed in it any more, its own time stays.
		have, err := im.look(l.folder, ".", l.want.path)
		if err != nil {
			return err
		}
		if err := im.apply(l.folder, ".", &l.want, have); err != nil {
			return err
		}
		if l.folder != im.top {
			l.close()
		}
		im.open = im.open[:len(im.open)-1]
	}
	return nil
}

// apply gives name what want says, unless it has it already.
func (im *importer) apply(d *folder, name string, want, have *entry) error {
	if have != nil && string(have.appendTo(nil)) == string(want.appendTo(nil)) {
		return nil
	}
	return d.apply(name, want, im.xbuf)
}

// place makes name in d what the archive says. have is what is there, or nil.
func (im *importer) place(d *folder, name string, in *incoming, have *entry) error {
	e := &in.entry
	if have != nil && !im.usable(d, name, in, have) {
		if err := d.root.RemoveAll(name); err != nil {
			return fmt.Errorf("replace %s: %w", show(e.path), err)
		}
		have = nil
	}
	switch e.kind {
	case kindFolder:
		if have == nil {
			if err := d.root.Mkdir(name, 0o700); err != nil {
				return err
			}
		} else if have.mode&0o700 != 0o700 { // only matters without root
			if err := d.root.Chmod(name, 0o700); err != nil {
				return err
			}
		}
		fi, err := d.root.Lstat(name)
		if err != nil {
			return err
		}
		sub, err := d.sub(name, fi)
		if err != nil {
			return err
		}
		return im.enter(sub, e) // its owner, permissions and time follow in leave
	case kindFile:
		if in.kept {
			if have == nil || have.size != e.size || !have.mtime.Equal(e.mtime) {
				return connect.NewError(connect.CodeDataLoss, fmt.Errorf(
					"%s should be here from an earlier pass, but it is missing or different on this machine. The volume stays closed here; copy it again in full", show(e.path)))
			}
			im.kept++
			break
		}
		if err := im.write(d, name, in); err != nil {
			return err
		}
		im.written++
	case kindHardLink:
		if have == nil {
			if err := im.top.root.Link(e.target, e.path); err != nil {
				return fmt.Errorf("make %s another name of %s: %w", show(e.path), show(e.target), err)
			}
		}
		return nil // everything about it was set on the first name
	case kindSymlink:
		if have == nil {
			if err := d.root.Symlink(e.target, name); err != nil {
				return err
			}
		}
	case kindFifo:
		if have == nil {
			if err := d.makeFifo(name); err != nil {
				return err
			}
		}
	case kindWhiteout:
		if have == nil {
			if err := d.makeWhiteout(name); err != nil {
				return err
			}
		}
	}
	return im.apply(d, name, e, have)
}

// usable says whether what is on the disk can stay and only gets its owner,
// permissions and time.
func (im *importer) usable(d *folder, name string, in *incoming, have *entry) bool {
	e := &in.entry
	if e.kind == kindHardLink {
		a, err := im.top.root.Lstat(e.target)
		if err != nil {
			return false
		}
		b, err := d.root.Lstat(name)
		return err == nil && os.SameFile(a, b)
	}
	if have.kind != e.kind {
		return false
	}
	switch e.kind {
	case kindFolder:
		return true
	case kindFile:
		return in.kept
	}
	// A name that shares its file with another may not do so at the source.
	return have.target == e.target && have.nlink == 1
}

// write makes a file with the content that follows in the archive.
func (im *importer) write(d *folder, name string, in *incoming) error {
	e := &in.entry
	pieces, err := im.pieces(in)
	if err != nil {
		return err
	}
	var n int64
	for _, p := range pieces {
		n += p.len
	}
	if err := im.space(e.path, n); err != nil {
		return err
	}
	f, err := d.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	im.sum.file(e, pieces)
	w := io.MultiWriter(f, im.sum.data)
	for _, p := range pieces {
		if _, err := f.Seek(p.off, io.SeekStart); err != nil {
			return err
		}
		// Not io.CopyN: it takes no buffer. The archive cannot be short: tar
		// gives io.ErrUnexpectedEOF then.
		if n, err := io.CopyBuffer(w, io.LimitReader(im.tr, p.len), im.buf); err != nil {
			return err
		} else if n != p.len {
			return io.ErrUnexpectedEOF
		}
	}
	if in.pieces >= 0 { // a hole at the end
		if err := f.Truncate(e.size); err != nil {
			return err
		}
	}
	if !syncsAll || n >= syncAt {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	return f.Close()
}

// pieces reads which parts of the file follow.
func (im *importer) pieces(in *incoming) ([]piece, error) {
	if in.pieces < 0 {
		return []piece{{0, in.size}}, nil
	}
	list := make([]byte, 16*in.pieces)
	if int64(len(list)) > in.data {
		return nil, badArchive("the list of pieces of %s is cut", show(in.path))
	}
	if _, err := io.ReadFull(im.tr, list); err != nil {
		return nil, err
	}
	pieces, end, left := make([]piece, in.pieces), int64(0), in.data-int64(len(list))
	for i := range pieces {
		off, n := binary.BigEndian.Uint64(list[16*i:]), binary.BigEndian.Uint64(list[16*i+8:])
		if off < uint64(end) || off > uint64(in.size) || n > uint64(in.size)-off || n > uint64(left) {
			return nil, badArchive("the pieces of %s do not fit its size", show(in.path))
		}
		pieces[i] = piece{int64(off), int64(n)}
		end, left = int64(off+n), left-int64(n)
	}
	if left != 0 {
		return nil, badArchive("%s has more data than its pieces", show(in.path))
	}
	return pieces, nil
}

// space makes sure n more bytes fit.
func (im *importer) space(path string, n int64) error {
	if im.o.Free == nil || n == 0 {
		return nil
	}
	if n > im.room {
		free, err := im.o.Free()
		if err != nil {
			return err
		}
		if n > free {
			return noSpace(path, fmt.Sprintf(" (it needs %.1f MiB, %.1f MiB may still be used)", float64(n)/(1<<20), float64(max(0, free))/(1<<20)))
		}
		im.room = min(free, max(n, askSpace))
	}
	im.room -= n
	return nil
}

// ---- reading headers ----

// incoming is an entry of the archive.
type incoming struct {
	entry
	kept   bool  // the content is not in the archive
	pieces int   // how many follow; -1: the whole file does
	data   int64 // bytes in the archive
	extra  []byte
}

// parse checks everything about a header that can be checked without the disk.
func parse(h *tar.Header) (*incoming, error) {
	in := &incoming{pieces: -1, data: h.Size}
	switch h.Typeflag {
	case tar.TypeReg:
		in.kind, in.size = kindFile, h.Size
	case tar.TypeDir:
		in.kind = kindFolder
	case tar.TypeSymlink:
		in.kind, in.target = kindSymlink, h.Linkname
	case tar.TypeLink:
		in.kind = kindHardLink
	case tar.TypeFifo:
		in.kind = kindFifo
	case tar.TypeChar:
		in.kind = kindWhiteout
	default:
		return nil, badArchive("%q has the type %q", h.Name, h.Typeflag)
	}
	if h.Devmajor != 0 || h.Devminor != 0 {
		return nil, badArchive("%q is a device node", h.Name)
	}
	if in.kind != kindFile && h.Size != 0 {
		return nil, badArchive("%q has content, but is no file", h.Name)
	}
	name := h.Name
	if in.kind == kindFolder {
		name = strings.TrimSuffix(name, "/")
	}
	if in.kind != kindFolder || name != "." {
		if err := checkPath(name); err != nil {
			return nil, err
		}
		in.path = name
	}
	if in.kind == kindHardLink {
		if err := checkPath(h.Linkname); err != nil {
			return nil, err
		}
		if comparePaths(h.Linkname, in.path) >= 0 {
			return nil, badArchive("%s is said to be the same file as %s, which comes after it", show(in.path), show(h.Linkname))
		}
		in.target = h.Linkname
		return in, nil
	}
	if in.kind == kindSymlink && in.target == "" {
		return nil, badArchive("the link %s leads nowhere", show(in.path))
	}
	if h.Mode < 0 || h.Mode > 0o7777 || h.Uid < 0 || h.Gid < 0 || int64(h.Uid) >= math.MaxUint32 || int64(h.Gid) >= math.MaxUint32 {
		return nil, badArchive("%s has the owner %d:%d and the permissions %o", show(in.path), h.Uid, h.Gid, h.Mode)
	}
	in.mode, in.uid, in.gid, in.mtime = uint32(h.Mode), uint32(h.Uid), uint32(h.Gid), h.ModTime
	return in, in.records(h.PAXRecords)
}

// records reads the PAX records of our own and the extended attributes.
func (in *incoming) records(recs map[string]string) error {
	size := int64(-1)
	for k, v := range recs {
		var err error
		switch {
		case k == recKept:
			in.kept = true
		case k == recSize:
			if size, err = strconv.ParseInt(v, 10, 64); err != nil || size < 0 {
				return badArchive("%s has the size %q", show(in.path), v)
			}
		case k == recSparse:
			if in.pieces, err = strconv.Atoi(v); err != nil || in.pieces < 0 || in.pieces > maxPieces {
				return badArchive("%s has %q pieces", show(in.path), v)
			}
		case k == recExtra:
			if in.path != "" || len(v) > maxExtra {
				return badArchive("notes of the driver where none can be")
			}
			in.extra = []byte(v)
		case strings.HasPrefix(k, "GNU.sparse."):
			// archive/tar would write out the holes: a small archive could fill the disk.
			return badArchive("%s is stored as a GNU sparse file", show(in.path))
		case strings.HasPrefix(k, xattrPrefix):
			name := unescapeKey.Replace(strings.TrimPrefix(k, xattrPrefix))
			if !copied(name) {
				return badArchive("%s has the extended attribute %q, which is not copied", show(in.path), name)
			}
			in.xattrs = append(in.xattrs, xattr{name, v})
		}
	}
	slices.SortFunc(in.xattrs, func(a, b xattr) int { return strings.Compare(a.name, b.name) })
	short := in.kept || in.pieces >= 0
	if short != (size >= 0) || short && in.kind != kindFile || in.kept && (in.pieces >= 0 || in.data != 0) {
		return badArchive("the records of %s contradict each other", show(in.path))
	}
	if short {
		in.size = size
	}
	return nil
}

func checkPath(p string) error {
	for part := range strings.SplitSeq(p, "/") {
		// IsLocal refuses "", ".." and, on Windows, drives and device names.
		if part == "." || !filepath.IsLocal(part) || strings.IndexByte(part, 0) >= 0 || runtime.GOOS == "windows" && strings.ContainsAny(part, `\:`) {
			return badArchive("the name %q is not allowed", p)
		}
	}
	return nil
}
