//go:build windows

package static

import (
	"os/exec"
	"syscall"
)

// detach starts the process without the core's console and process group,
// so stopping the core leaves it running.
func detach(cmd *exec.Cmd) {
	const detachedProcess = 0x00000008
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess}
}
