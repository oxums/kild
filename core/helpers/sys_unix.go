//go:build unix

package helpers

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

var errDiskFullWindows = errors.New("unused on unix")

func freeSpace(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec,unconvert // Bsize is positive; its type differs per OS
}

// tryLock takes an exclusive advisory lock without blocking. The kernel drops
// it when the process dies, so a crashed download never leaves a stale lock.
func tryLock(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) //nolint:gosec // fds fit in int
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func unlock(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_UN) } //nolint:gosec // fds fit in int
