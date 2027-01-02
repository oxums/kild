// Command n-caddy runs n/caddy as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ingress/caddy"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(caddy.New) }
