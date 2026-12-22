// Command c-microvm runs c/microvm as a process-mode component. Started by a
// containerd shim it is the workload's logging driver or its OCI runtime
// instead.
package main

import (
	"os"

	"github.com/lu2000luk/kild/plugins/container/container"
	"github.com/lu2000luk/kild/plugins/container/microvm"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == container.LogDriverArg {
		container.RunLogDriver(os.Args[2])
	}
	if len(os.Args) > 1 && os.Args[1] == microvm.RuntimeArg {
		os.Exit(microvm.RuntimeMain(os.Args[2:]))
	}
	sdk.Main(microvm.New)
}
