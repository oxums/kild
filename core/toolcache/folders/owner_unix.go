//go:build linux || darwin

package folders

import (
	"io/fs"
	"syscall"
	"time"
)

func owner(i fs.FileInfo) (uid, gid int) {
	if st, ok := i.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return 0, 0
}

// changed is when a file came here: unpacking and some tools set back its own time.
func changed(i fs.FileInfo) time.Time {
	if st, ok := i.Sys().(*syscall.Stat_t); ok {
		return ctime(st)
	}
	return i.ModTime()
}
