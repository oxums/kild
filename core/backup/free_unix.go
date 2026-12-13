//go:build unix

package backup

import "golang.org/x/sys/unix"

// freeBytes is the space left for unprivileged writers on path's filesystem.
func freeBytes(path string) (int64, bool) {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return 0, false
	}
	return int64(st.Bavail * uint64(st.Bsize)), true //nolint:gosec,unconvert // Bsize is positive; its type differs per OS
}
