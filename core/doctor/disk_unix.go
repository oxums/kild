//go:build !windows

package doctor

import (
	"io/fs"

	"golang.org/x/sys/unix"
)

func diskUsage(path string) (total, free uint64, err error) {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return 0, 0, err
	}
	return s.Blocks * uint64(s.Bsize), s.Bavail * uint64(s.Bsize), nil //nolint:gosec,unconvert // Bsize is positive; its type differs per OS
}

func lstatOwner(path string) (fs.FileMode, int, error) {
	var s unix.Stat_t
	if err := unix.Lstat(path, &s); err != nil {
		return 0, 0, &fs.PathError{Op: "lstat", Path: path, Err: err}
	}
	fi := fileMode(uint32(s.Mode)) //nolint:unconvert // Mode's type differs per OS
	return fi, int(s.Uid), nil
}

// fileMode turns a stat mode into an fs.FileMode (type bits and permissions only).
func fileMode(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	switch m & unix.S_IFMT {
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFREG:
	default:
		mode |= fs.ModeIrregular
	}
	return mode
}
