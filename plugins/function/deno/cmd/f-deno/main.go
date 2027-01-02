// Command f-deno runs f/deno as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/function/deno"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(deno.New) }
