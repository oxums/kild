// Command dns-rfc2136 runs dns/rfc2136 as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/dns/rfc2136"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(rfc2136.New) }
