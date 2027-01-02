// Command dns-cloudflare runs dns/cloudflare as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/dns/cloudflare"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(cloudflare.New) }
