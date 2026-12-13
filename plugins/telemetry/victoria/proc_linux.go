//go:build linux

package victoria

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// detach puts the child in its own process group, so a Ctrl+C meant for kild
// does not kill it before the component stops it in order.
func detach() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// adoptable returns the pid in pidFile when that process is alive and runs
// bin (its /proc cmdline starts with it), else 0 and removes a stale file.
func adoptable(pidFile, bin string) int {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		_ = os.Remove(pidFile)
		return 0
	}
	cmd, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || !bytes.HasPrefix(cmd, append([]byte(bin), 0)) {
		_ = os.Remove(pidFile) // gone, or the pid was reused by something else
		return 0
	}
	return pid
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	// A zombie still answers signal 0: check its state.
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	if i := bytes.LastIndexByte(stat, ')'); i > 0 && i+2 < len(stat) {
		return stat[i+2] != 'Z'
	}
	return true
}

func terminate(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }
func kill(pid int)      { _ = syscall.Kill(pid, syscall.SIGKILL) }

// diskTotal is the size of the filesystem holding dir (0 if unknown).
func diskTotal(dir string) uint64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return st.Blocks * uint64(st.Bsize)
}
