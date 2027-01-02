// Command chat-fake runs chat/fake as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/chat/fake"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(fake.New) }
