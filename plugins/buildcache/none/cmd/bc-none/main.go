// Command bc-none runs bc/none as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/buildcache/none"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(none.New) }
