// Command bc-none runs bc/none as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/buildcache/none"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(none.New) }
