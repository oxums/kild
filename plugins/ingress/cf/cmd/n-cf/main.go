// Command n-cf runs n/cf as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ingress/cf"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(cf.New) }
