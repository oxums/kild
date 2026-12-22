//go:build unix

package image

import (
	"os"
	"syscall"
)

// allocated is the space a file takes on its disk; st_blocks counts 512 byte
// units whatever the filesystem's block size is (stat(2)).
func allocated(fi os.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(max(0, st.Blocks)) * 512, true
}
