//go:build unix

package cow

import "golang.org/x/sys/unix"

// StatfsFree is the space left for unprivileged writers on path's filesystem.
func StatfsFree(path string) (uint64, bool) {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true //nolint:gosec,unconvert // Bsize is positive; its type differs per OS
}

// StatfsTotal is the size of path's filesystem; 0 when unknown.
func StatfsTotal(path string) uint64 {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return 0
	}
	return st.Blocks * uint64(st.Bsize) //nolint:gosec,unconvert // Bsize is positive; its type differs per OS
}
