//go:build !unix && !windows

package component

import "os/exec"

func isolateTree(*exec.Cmd) {}

func treeKill(cmd *exec.Cmd) (kill, release func()) {
	return func() { _ = cmd.Process.Kill() }, func() {}
}
