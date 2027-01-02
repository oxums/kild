// Command bc-fake runs bc/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/buildcache/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
