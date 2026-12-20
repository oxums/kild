// Command dns-route53 runs dns/route53 as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/dns/route53"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(route53.New) }
