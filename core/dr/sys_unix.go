//go:build unix

package dr

import "golang.org/x/sys/unix"

// DiskFree is the bytes available to this user on dir's filesystem.
func DiskFree(dir string) (int64, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(dir, &s); err != nil {
		return -1, err
	}
	return int64(s.Bavail) * int64(s.Bsize), nil //nolint:unconvert // field types differ per OS
}
