//go:build unix

package component

import (
	"os/exec"
	"syscall"
)

// isolateTree starts a process component in its own process group, so a kill
// reaches what it started too: a launcher script's node or python would
// otherwise keep the stdout/stderr pipes open and the host would wait on them forever.
func isolateTree(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// treeKill kills the started process's group; release frees what treeKill holds.
func treeKill(cmd *exec.Cmd) (kill, release func()) {
	pid := cmd.Process.Pid
	return func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
	}, func() {}
}
