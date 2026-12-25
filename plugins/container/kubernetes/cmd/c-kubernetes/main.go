// Command c-kubernetes runs c/kubernetes, and with the argument "csi" v/csi, as a process-mode component.
package main

import (
	"os"

	"github.com/lu2000luk/kild/plugins/container/kubernetes"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "csi" {
		os.Args = append(os.Args[:1], os.Args[2:]...)
		sdk.Main(kubernetes.NewCSI)
		return
	}
	sdk.Main(kubernetes.New)
}
