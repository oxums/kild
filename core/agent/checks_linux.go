package agent

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

func isRoot() bool { return os.Geteuid() == 0 }

// isolateCheck gives a check's program its own process group, which ends with
// it and with this process, and takes root away from a check that needs none.
func isolateCheck(cmd *exec.Cmd, root bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if !root && isRoot() {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: 65534, Gid: 65534} // nobody
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

// lowestPriority lets everything else on the machine go first: its processor
// and its disks, which follow the same number. A program that already ended is fine.
func lowestPriority(pid int) {
	_ = syscall.Setpriority(syscall.PRIO_PGRP, pid, 19)
	// The agent is spared when memory runs out; what it starts here is not.
	_ = os.WriteFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", []byte("500"), 0)
}
