// Command q-builtin runs q/builtin as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/queue/builtin"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(builtin.New) }
