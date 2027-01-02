// Command ai-openrouter runs ai/openrouter as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ai/openrouter"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(openrouter.New) }
