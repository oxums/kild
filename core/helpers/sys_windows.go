package helpers

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

var errDiskFullWindows error = windows.ERROR_DISK_FULL

func freeSpace(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free, total uint64
	err = windows.GetDiskFreeSpaceEx(p, &free, &total, nil)
	return free, err
}

// tryLock takes an exclusive lock without blocking. Windows drops it when the
// handle closes or the process dies, so a crash never leaves a stale lock.
func tryLock(f *os.File) (bool, error) {
	ol := new(windows.Overlapped)
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	return err == nil, err
}

func unlock(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, new(windows.Overlapped))
}
