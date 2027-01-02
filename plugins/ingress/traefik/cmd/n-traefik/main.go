// Command n-traefik runs n/traefik as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ingress/traefik"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(traefik.New) }
