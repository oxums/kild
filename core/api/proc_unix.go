//go:build unix

package api

import (
	"os/exec"
	"syscall"
)

// isolateGroup runs cmd in its own process group and makes cancelling it kill the whole group,
// so an installer's children (curl | sh) stop with it.
func isolateGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
