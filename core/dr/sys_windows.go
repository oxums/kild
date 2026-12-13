//go:build windows

package dr

import (
	"os"

	"golang.org/x/sys/windows"
)

// DiskFree is the bytes available to this user on dir's volume.
func DiskFree(dir string) (int64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return -1, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return -1, err
	}
	return int64(free), nil
}

// dbInUse reports whether another process has the database open: Windows
// refuses to rename a file SQLite holds open.
func dbInUse(dbPath string) (string, bool) {
	tmp := dbPath + ".inuse-probe"
	if err := os.Rename(dbPath, tmp); err != nil {
		_, statErr := os.Stat(dbPath)
		return "unknown", statErr == nil
	}
	_ = os.Rename(tmp, dbPath) // put it straight back
	return "", false
}
