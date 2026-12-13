//go:build unix

package image

import "golang.org/x/sys/unix"

func freeBytes(path string) (uint64, bool) {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true //nolint:gosec,unconvert // Bsize is positive; its type differs per OS
}
