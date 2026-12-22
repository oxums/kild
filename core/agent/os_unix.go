//go:build unix

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/initsys"
)

func requireRoot() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("kild agent must run as root (it starts containers and manages the network); it runs as uid %d. "+
			"Start it as a service (%s) or sudo kild agent", os.Geteuid(), initsys.Host().Hint("start", "kild-agent"))
	}
	return nil
}

// shareWithGroup gives group access to path when the group exists.
func shareWithGroup(path, group string, mode os.FileMode) {
	g, err := user.LookupGroup(group)
	if err != nil {
		return // no such group: root only
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return
	}
	if os.Chown(path, 0, gid) == nil {
		_ = os.Chmod(path, mode)
	}
}

// chownRoot makes path owned by root when the agent runs as root.
func chownRoot(path string) error {
	if os.Geteuid() != 0 {
		return nil // development (agent.require_root off)
	}
	if err := os.Chown(path, 0, 0); err != nil {
		return fmt.Errorf("make %s owned by root: %w", path, err)
	}
	return nil
}

// detach lets cmd outlive this process: the updater restarts the agent that started it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// disk is the size and free space of the filesystem holding path.
func disk(path string) (total, free uint64) {
	var s unix.Statfs_t
	if unix.Statfs(path, &s) != nil {
		return 0, 0
	}
	return s.Blocks * uint64(s.Bsize), s.Bavail * uint64(s.Bsize) //nolint:gosec,unconvert // Bsize is positive; its type differs per OS
}
