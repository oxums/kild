// Command dns-rfc2136 runs dns/rfc2136 as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/dns/rfc2136"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(rfc2136.New) }
