// Command e-ts runs e/ts as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/egress/ts"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(ts.New) }
