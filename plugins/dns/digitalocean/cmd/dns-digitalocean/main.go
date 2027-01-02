// Command dns-digitalocean runs dns/digitalocean as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/dns/digitalocean"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(digitalocean.New) }
