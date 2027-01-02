// Command s-fake runs s/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/storage/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
