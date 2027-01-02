// Command n-ts runs n/ts as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ingress/ts"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(ts.New) }
