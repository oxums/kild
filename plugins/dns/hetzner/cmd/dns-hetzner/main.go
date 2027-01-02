// Command dns-hetzner runs dns/hetzner as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/dns/hetzner"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(hetzner.New) }
