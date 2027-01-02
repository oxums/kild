// Command dns-route53 runs dns/route53 as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/dns/route53"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(route53.New) }
