// Command f-deno runs f/deno as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/function/deno"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(deno.New) }
