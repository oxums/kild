// Command s-local runs s/local as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/storage/local"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(local.New) }
