// Command q-builtin runs q/builtin as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/queue/builtin"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(builtin.New) }
