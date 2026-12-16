// Command ai-openrouter runs ai/openrouter as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ai/openrouter"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(openrouter.New) }
