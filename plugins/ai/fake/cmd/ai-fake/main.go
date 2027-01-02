// Command ai-fake runs ai/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/ai/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
