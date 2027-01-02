// Command o-fake runs o/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/telemetry/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
