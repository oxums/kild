//go:build unix

package dir

import (
	"io/fs"
	"syscall"
)

const ownersSupported = true

// ownerOf is the uid and gid of an Lstat result.
func ownerOf(fi fs.FileInfo) (uid, gid uint32, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, st.Gid, true
}
