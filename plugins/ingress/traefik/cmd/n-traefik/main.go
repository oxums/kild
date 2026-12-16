// Command n-traefik runs n/traefik as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ingress/traefik"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(traefik.New) }
