// Command dns-digitalocean runs dns/digitalocean as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/dns/digitalocean"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(digitalocean.New) }
