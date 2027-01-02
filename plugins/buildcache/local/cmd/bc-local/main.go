// Command bc-local runs bc/local as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/buildcache/local"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(local.New) }
