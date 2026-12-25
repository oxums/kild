// Command c-kvm runs c/kvm as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/container/kvm"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(kvm.New) }
