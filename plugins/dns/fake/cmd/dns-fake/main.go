// Command dns-fake runs dns/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/dns/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
