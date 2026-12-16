// Command e-gateway runs e/gateway as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/egress/gateway"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(gateway.New) }
