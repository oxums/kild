//go:build unix

package dr

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

// dbInUse finds a process with the database open. Linux: scans /proc/*/fd
// (needs root to see other users' processes). Elsewhere it cannot tell.
func dbInUse(dbPath string) (string, bool) {
	if runtime.GOOS != "linux" {
		return "", false
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", false
	}
	pids, _ := filepath.Glob("/proc/[0-9]*")
	me := os.Getpid()
	for _, d := range pids {
		pid := filepath.Base(d)
		if pid == strconv.Itoa(me) {
			continue
		}
		fds, _ := os.ReadDir(filepath.Join(d, "fd"))
		for _, fd := range fds {
			if t, err := os.Readlink(filepath.Join(d, "fd", fd.Name())); err == nil && t == abs {
				return pid, true
			}
		}
	}
	return "", false
}
