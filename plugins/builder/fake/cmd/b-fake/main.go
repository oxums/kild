// Command b-fake runs b/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/builder/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
