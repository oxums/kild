//go:build unix

package agent

import (
	"fmt"
	"os"
	"os/user"
	"strconv"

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
