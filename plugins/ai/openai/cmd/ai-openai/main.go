// Command ai-openai runs ai/openai as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ai/openai"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(openai.New) }
