// Command c-kvm runs c/kvm as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/container/kvm"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(kvm.New) }
