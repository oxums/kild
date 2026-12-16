// Command ai-openai-compat runs ai/openai-compat as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ai/openaicompat"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(openaicompat.New) }
