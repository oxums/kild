// Command dns-hetzner runs dns/hetzner as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/dns/hetzner"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(hetzner.New) }
