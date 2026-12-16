package isolate

import (
	"os/exec"
	"syscall"
)

// setProcAttrs kills the runtime with the server: a crashed kild leaves no orphaned functions.
func setProcAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
}

// tieToServer is done by Pdeathsig on Linux.
func tieToServer(*exec.Cmd) {}
