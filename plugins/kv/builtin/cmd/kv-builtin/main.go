// Command kv-builtin runs kv/builtin as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/kv/builtin"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(builtin.New) }
