// Command s-r2 runs s/r2 as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/storage/r2"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(r2.New) }
