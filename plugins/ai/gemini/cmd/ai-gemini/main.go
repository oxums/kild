// Command ai-gemini runs ai/gemini as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ai/gemini"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(gemini.New) }
