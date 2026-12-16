// Command ai-anthropic runs ai/anthropic as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/ai/anthropic"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(anthropic.New) }
