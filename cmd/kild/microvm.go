//go:build !usercli

package main

import (
	"github.com/oxums/kild/core/agent"
	"github.com/oxums/kild/plugins/container/microvm"
	"github.com/oxums/kild/plugins/volume/image"
)

// The agent runs microVMs and their disks (D357): both need root.
func init() { agent.HostSide = append(agent.HostSide, microvm.ID, image.ID) }

// ociRuntime runs this binary as c/microvm's OCI runtime when that is how it was called.
func ociRuntime(args []string) (code int, ok bool) {
	if len(args) == 0 || args[0] != microvm.RuntimeArg {
		return 0, false
	}
	return microvm.RuntimeMain(args[1:]), true
}
