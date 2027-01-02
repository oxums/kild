// Command e-gateway runs e/gateway as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/egress/gateway"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(gateway.New) }
