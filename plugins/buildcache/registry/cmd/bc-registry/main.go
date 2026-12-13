// Command bc-registry runs bc/registry as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/buildcache/registry"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(registry.New) }
