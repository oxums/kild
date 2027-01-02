// Command s-local runs s/local as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/storage/local"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(local.New) }
