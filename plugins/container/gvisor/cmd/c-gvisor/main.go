// Command c-gvisor runs c/gvisor as a process-mode component. Started by a
// containerd shim with "log-driver <dir>", it is the workload's logging
// driver instead.
package main

import (
	"os"

	"github.com/lu2000luk/kild/plugins/container/container"
	"github.com/lu2000luk/kild/plugins/container/gvisor"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == container.LogDriverArg {
		container.RunLogDriver(os.Args[2])
	}
	sdk.Main(gvisor.New)
}
