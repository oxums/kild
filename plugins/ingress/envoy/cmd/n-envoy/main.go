// Command n-envoy runs n/envoy as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ingress/envoy"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(envoy.New) }
