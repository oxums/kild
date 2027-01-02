// Command f-source runs f/source as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/function/source"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(source.New) }
