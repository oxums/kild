// Command o-victoria runs o/victoria as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/telemetry/victoria"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(victoria.New) }
