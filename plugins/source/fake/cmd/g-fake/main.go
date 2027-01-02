// Command g-fake runs g/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/source/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
