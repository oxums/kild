//go:build !linux

package tree

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// Volumes live on Linux; this is enough to develop and test elsewhere. There
// are no owners, extended attributes, hard links, holes, fifos or whiteouts,
// and the times of folders and links are not looked at.

const syncsAll = false

type inode struct{ ino uint64 }

var noTime = time.Unix(0, 0)

func describe(fi fs.FileInfo) entry {
	e := entry{mode: uint32(fi.Mode().Perm()), mtime: noTime, nlink: 1}
	switch fi.Mode().Type() {
	case 0:
		e.kind, e.size, e.mtime = kindFile, fi.Size(), fi.ModTime()
		e.ctime, e.disk = fi.ModTime().UnixNano(), fi.Size()
	case fs.ModeDir:
		e.kind = kindFolder
	case fs.ModeSymlink:
		e.kind, e.mode = kindSymlink, 0o777
	}
	return e
}

func (d *folder) openFile(name string) (*os.File, error) { return d.root.Open(name) }

func syncDir(string) error { return nil }

func (d *folder) syncAll() error { return nil }

func (d *folder) readXattrs(string, []byte) ([]xattr, error) { return nil, nil }

func findPieces(_ *os.File, size int64) ([]piece, bool, error) {
	return []piece{{0, size}}, false, nil
}

func (d *folder) makeFifo(string) error {
	return errors.New("fifos can only be made on Linux")
}

func (d *folder) makeWhiteout(string) error {
	return errors.New("device nodes can only be made on Linux")
}

func (d *folder) apply(name string, e *entry, _ []byte) error {
	if e.kind == kindSymlink {
		return nil
	}
	if e.kind == kindFile {
		if err := d.root.Chtimes(name, time.Time{}, e.mtime); err != nil {
			return fmt.Errorf("set the time of %s: %w", show(e.path), err)
		}
	}
	if err := d.root.Chmod(name, fs.FileMode(e.mode)); err != nil {
		return fmt.Errorf("set the permissions of %s: %w", show(e.path), err)
	}
	return nil
}
