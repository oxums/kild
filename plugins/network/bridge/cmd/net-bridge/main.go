// Command net-bridge runs net/bridge as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/network/bridge"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(bridge.New) }
