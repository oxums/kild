// Command e-ts runs e/ts as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/egress/ts"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(ts.New) }
