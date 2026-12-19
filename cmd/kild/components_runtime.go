//go:build !usercli

package main

// P3 runtime components (D90, D92): c/gvisor (gVisor sandboxes with
// checkpoint and restore) and v/nfs (volumes on an NFS export). Both run
// under the root agent (agent.HostSide); compiled in so `kild agent
// component <id>` and `kild conformance` can start them.
import (
	_ "github.com/lu2000luk/kild/plugins/container/gvisor"
	_ "github.com/lu2000luk/kild/plugins/volume/nfs"
)
