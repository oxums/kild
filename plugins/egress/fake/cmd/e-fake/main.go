// Command e-fake runs e/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/egress/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
