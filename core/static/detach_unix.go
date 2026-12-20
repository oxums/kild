//go:build unix

package static

import (
	"os/exec"
	"syscall"
)

// detach starts the process in a session of its own, so stopping the core
// (and its process group) leaves it running.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
