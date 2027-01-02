// Command net-fake runs net/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/network/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
