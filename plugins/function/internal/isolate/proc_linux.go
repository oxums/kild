package isolate

import (
	"os/exec"
	"syscall"
)

// SetProcAttrs kills the runtime with the server: a crashed kild leaves no orphaned functions.
func SetProcAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
}

// TieToServer is done by Pdeathsig on Linux.
func TieToServer(*exec.Cmd) {}
