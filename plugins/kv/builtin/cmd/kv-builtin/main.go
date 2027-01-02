// Command kv-builtin runs kv/builtin as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/kv/builtin"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(builtin.New) }
