// Command n-envoy runs n/envoy as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ingress/envoy"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(envoy.New) }
