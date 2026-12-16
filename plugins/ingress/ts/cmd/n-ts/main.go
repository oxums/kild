// Command n-ts runs n/ts as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ingress/ts"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(ts.New) }
