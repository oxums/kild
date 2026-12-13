//go:build unix

package fsroot

import (
	"io/fs"
	"os"
	"syscall"
)

func owner(fi fs.FileInfo) (uint32, uint32) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Uid, st.Gid
	}
	return 0, 0
}

func canChown() bool { return os.Geteuid() == 0 }
