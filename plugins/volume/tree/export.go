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
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
)

// ExportOptions say what to send.
type ExportOptions struct {
	StartedMs int64 // when this pass started, by this machine's clock; before Export is called
	// SinceMs is StartedMs of an earlier pass: files that did not change since
	// are listed without their content. 0: everything is sent.
	SinceMs int64
	// Index is the file that remembers what a pass sent. It must not be inside
	// the tree.
	Index string
	// Closed: nothing may write to the tree now, and a change is an error. The
	// index is then left as it is.
	Closed bool
	// IDBase is the first owner id of the container's user namespace, when the
	// files on the disk have such ids: they are sent as ids inside the
	// container, because the target machine may have another base. 0: ids are
	// sent as they are.
	IDBase uint32
	Extra  []byte // for the driver at the other end
	Log    *slog.Logger
}

type exporter struct {
	o    ExportOptions
	tw   *tar.Writer
	sum  *summer
	prev *indexReader // nil: send everything
	idx  *indexWriter // nil: not kept
	buf  []byte
	kept int
}

// Export writes the tree at dir to w as described in the package comment. It
// may run while the tree is written to: a file that grows is cut at the size
// it had, one that shrinks is filled up with zeros, one that vanishes is left
// out. All of them have a new change time then, so the next pass sends them.
func Export(ctx context.Context, w io.Writer, dir string, o ExportOptions) (Sum, error) {
	if len(o.Extra) > maxExtra {
		return Sum{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the driver's own notes about the volume are too large (%d bytes, at most %d)", len(o.Extra), maxExtra))
	}
	if err := syncDir(dir); err != nil {
		return Sum{}, connect.NewError(connect.CodeInternal, fmt.Errorf("write the volume's files to the disk before copying them: %w. The disk may be failing: sudo dmesg | grep -i error", err))
	}
	x := &exporter{o: o, tw: tar.NewWriter(w), sum: newSummer(), buf: make([]byte, copyBuffer)}
	if o.SinceMs != 0 {
		if x.prev = openIndex(o.Index, o.SinceMs); x.prev == nil {
			o.Log.Warn("no index of the earlier pass: all files are sent again", "index", o.Index, "sinceMs", o.SinceMs)
		} else {
			defer x.prev.close()
		}
	}
	if !o.Closed {
		var err error
		if x.idx, err = createIndex(o.Index, o.StartedMs); err != nil {
			x.noIndex(err)
		}
	}
	walk := &walker{ctx: ctx, visit: x.visit, still: o.Closed, idBase: o.IDBase}
	err := walk.run(dir)
	if err == nil {
		err = x.tw.Close()
	}
	if err != nil {
		if x.idx != nil {
			x.idx.drop()
		}
		return Sum{}, err
	}
	if x.prev != nil {
		x.prev.close() // before it is replaced
	}
	if x.idx != nil {
		if err := x.idx.finish(); err != nil {
			x.noIndex(err)
		}
	}
	if walk.skipped > 0 {
		o.Log.Info("sockets and device nodes are not copied", "count", walk.skipped, "first", walk.example)
	}
	sum := x.sum.sum()
	o.Log.Info("read the volume's files", "files", sum.Files, "bytes", sum.Bytes, "unchanged", x.kept)
	return sum, nil
}

func (x *exporter) noIndex(err error) {
	x.idx = nil
	x.o.Log.Warn("cannot keep the index of this pass: the next one sends all files again", "err", err)
}

func (x *exporter) visit(d *folder, name string, fi fs.FileInfo, e *entry) (bool, error) {
	if e.kind != kindFile {
		if err := x.header(e, 0, nil); err != nil {
			return false, err
		}
		x.sum.add(e)
		return true, nil
	}
	if x.prev != nil && x.prev.has(e) {
		if err := x.header(e, 0, map[string]string{recKept: "1", recSize: strconv.FormatInt(e.size, 10)}); err != nil {
			return false, err
		}
		x.sum.add(e)
		x.kept++
		x.remember(e)
		return true, nil
	}
	return x.file(d, name, fi, e)
}

// remember notes a file in the index.
func (x *exporter) remember(e *entry) {
	if x.idx == nil {
		return
	}
	if err := x.idx.add(e); err != nil {
		x.idx.drop()
		x.noIndex(err)
	}
}

func (x *exporter) file(d *folder, name string, was fs.FileInfo, e *entry) (bool, error) {
	f, err := d.openFile(name)
	if err != nil {
		return false, readErr(e.path, d.explain(name, was, err))
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return false, readErr(e.path, err)
	}
	now := describe(fi)
	if now.kind != kindFile || !os.SameFile(was, fi) {
		return false, errGone
	}
	// What counts is what the file was when it was opened.
	e.size, e.mtime, e.ctime, e.disk = now.size, now.mtime, now.ctime, now.disk

	pieces, holes := []piece{{0, e.size}}, false
	if e.disk < e.size {
		if pieces, holes, err = findPieces(f, e.size); err != nil {
			return false, readErr(e.path, err)
		}
	}
	if err := x.content(f, e, pieces, holes); err != nil {
		return false, err
	}
	if x.o.Closed {
		fi, err := f.Stat()
		if err != nil {
			return false, readErr(e.path, err)
		}
		if after := describe(fi); after.size != e.size || after.ctime != e.ctime {
			return false, stillWritten(e.path)
		}
	}
	x.sum.add(e)
	x.remember(e)
	return true, nil
}

// content sends a file: its header and the pieces that hold data.
func (x *exporter) content(f *os.File, e *entry, pieces []piece, holes bool) error {
	size, records, list := e.size, map[string]string(nil), []byte(nil)
	if holes {
		for _, p := range pieces {
			list = binary.BigEndian.AppendUint64(list, uint64(p.off))
			list = binary.BigEndian.AppendUint64(list, uint64(p.len))
		}
		size = int64(len(list))
		for _, p := range pieces {
			size += p.len
		}
		records = map[string]string{recSparse: strconv.Itoa(len(pieces)), recSize: strconv.FormatInt(e.size, 10)}
	}
	if err := x.header(e, size, records); err != nil {
		return err
	}
	if _, err := x.tw.Write(list); err != nil {
		return err
	}
	x.sum.file(e, pieces)
	w := io.MultiWriter(x.tw, x.sum.data)
	for _, p := range pieces {
		n, err := io.CopyBuffer(w, io.NewSectionReader(f, p.off, p.len), x.buf)
		var disk *fs.PathError
		if errors.As(err, &disk) {
			return readErr(e.path, err)
		}
		if err != nil {
			return err
		}
		for n < p.len { // it shrank: the header has promised more
			clear(x.buf)
			k, err := w.Write(x.buf[:min(p.len-n, int64(len(x.buf)))])
			if err != nil {
				return err
			}
			n += int64(k)
		}
	}
	return nil
}

var tarTypes = map[kind]byte{
	kindFile: tar.TypeReg, kindFolder: tar.TypeDir, kindSymlink: tar.TypeSymlink,
	kindHardLink: tar.TypeLink, kindFifo: tar.TypeFifo, kindWhiteout: tar.TypeChar,
}

// xattr names may hold "=", which ends the key of a PAX record.
var (
	escapeKey   = strings.NewReplacer("%", "%25", "=", "%3D")
	unescapeKey = strings.NewReplacer("%25", "%", "%3D", "=")
)

func (x *exporter) header(e *entry, size int64, records map[string]string) error {
	h := &tar.Header{Format: tar.FormatPAX, Typeflag: tarTypes[e.kind], Name: e.path, Linkname: e.target, Size: size,
		Mode: int64(e.mode), Uid: int(e.uid), Gid: int(e.gid), ModTime: e.mtime, PAXRecords: map[string]string{}}
	maps.Copy(h.PAXRecords, records)
	for _, a := range e.xattrs {
		h.PAXRecords[xattrPrefix+escapeKey.Replace(a.name)] = a.value
	}
	if e.kind == kindFolder {
		h.Name += "/"
	}
	if e.path == "" {
		h.Name = "./"
		if len(x.o.Extra) > 0 {
			h.PAXRecords[recExtra] = string(x.o.Extra)
		}
	}
	if e.kind == kindHardLink {
		h.ModTime = time.Unix(0, 0)
	}
	if err := x.tw.WriteHeader(h); err != nil {
		if errors.Is(err, tar.ErrFieldTooLong) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
				"%s cannot be sent: %w. Its extended attributes are too large together (over 1 MiB): remove some with setfattr -x, then try again", show(e.path), err))
		}
		return err
	}
	return nil
}
