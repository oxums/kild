// Command bc-registry runs bc/registry as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/buildcache/registry"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(registry.New) }
