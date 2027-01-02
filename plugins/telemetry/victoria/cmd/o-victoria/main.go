// Command o-victoria runs o/victoria as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/telemetry/victoria"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(victoria.New) }
