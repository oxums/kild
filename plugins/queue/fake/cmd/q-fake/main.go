// Command q-fake runs q/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/queue/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
