package tree

import (
	"bufio"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"time"
)

// The index of a pass: what the source sent, so that the next pass knows what
// changed since. Rows are in the order of the stream, so reading it needs no
// memory however many files there are.

const indexMagic = "kild tree index 1\n"

// settled is how old a file's change time must be, when a pass starts, for
// its row to be trusted. The kernel's clock for file times moves in steps of a
// few milliseconds: a file written twice within one step keeps its time (git
// calls such an entry "racily clean"). Ten seconds is generous, and costs only
// that files written just before the first pass are sent twice.
const settled = 10 * time.Second

type indexWriter struct {
	f    *os.File
	w    *bufio.Writer
	path string
	old  int64 // ns; newer files get no row
	buf  []byte
}

// createIndex starts the index that replaces path when it is done.
func createIndex(path string, startedMs int64) (*indexWriter, error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return nil, err
	}
	x := &indexWriter{f: f, w: bufio.NewWriterSize(f, copyBuffer), path: path, old: time.UnixMilli(startedMs).Add(-settled).UnixNano()}
	_, err = x.w.Write(binary.AppendVarint([]byte(indexMagic), startedMs))
	if err != nil {
		x.drop()
		return nil, err
	}
	return x, nil
}

func (x *indexWriter) add(e *entry) error {
	if e.ctime >= x.old {
		return nil
	}
	b := appendString(x.buf[:0], e.path)
	b = binary.AppendUvarint(b, e.inode.ino)
	b = binary.AppendVarint(b, e.size)
	b = binary.AppendVarint(b, e.ctime)
	x.buf = b
	_, err := x.w.Write(b)
	return err
}

// finish puts the index in its place. No fsync: an index that a crash cut
// short only makes the next pass send more.
func (x *indexWriter) finish() error {
	err := x.w.Flush()
	if cerr := x.f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(x.f.Name(), x.path)
	}
	if err != nil {
		_ = os.Remove(x.f.Name())
	}
	return err
}

func (x *indexWriter) drop() {
	_ = x.f.Close()
	_ = os.Remove(x.f.Name())
}

type indexReader struct {
	f    *os.File
	r    *bufio.Reader
	row  entry
	done bool
}

// openIndex opens the index of the pass that started at sinceMs; nil when
// there is none, or it is of another pass.
func openIndex(path string, sinceMs int64) *indexReader {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	x := &indexReader{f: f, r: bufio.NewReaderSize(f, copyBuffer)}
	magic := make([]byte, len(indexMagic))
	if _, err := io.ReadFull(x.r, magic); err == nil && string(magic) == indexMagic {
		if at, err := binary.ReadVarint(x.r); err == nil && at == sinceMs {
			x.next()
			return x
		}
	}
	x.close()
	return nil
}

func (x *indexReader) close() { _ = x.f.Close() }

// next reads a row. A damaged one ends the index: the files after it are sent.
func (x *indexReader) next() {
	x.done = true
	n, err := binary.ReadUvarint(x.r)
	if err != nil || n == 0 || n > 1<<20 {
		return
	}
	path := make([]byte, n)
	if _, err := io.ReadFull(x.r, path); err != nil {
		return
	}
	ino, err1 := binary.ReadUvarint(x.r)
	size, err2 := binary.ReadVarint(x.r)
	ctime, err3 := binary.ReadVarint(x.r)
	if err1 != nil || err2 != nil || err3 != nil {
		return
	}
	x.row = entry{path: string(path), inode: inode{ino: ino}, size: size, ctime: ctime}
	x.done = false
}

// has says whether e is the file it was in that pass. Calls must come in the
// order of the stream.
func (x *indexReader) has(e *entry) bool {
	for !x.done && comparePaths(x.row.path, e.path) < 0 {
		x.next()
	}
	return !x.done && x.row.path == e.path && x.row.inode.ino == e.inode.ino && x.row.size == e.size && x.row.ctime == e.ctime
}
