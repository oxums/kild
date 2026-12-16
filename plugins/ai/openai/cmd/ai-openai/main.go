// Command ai-openai runs ai/openai as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ai/openai"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(openai.New) }
