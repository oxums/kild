// Command net-bridge runs net/bridge as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/network/bridge"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(bridge.New) }
