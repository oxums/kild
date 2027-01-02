// Command ai-anthropic runs ai/anthropic as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ai/anthropic"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(anthropic.New) }
