// Command ai-gemini runs ai/gemini as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ai/gemini"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(gemini.New) }
