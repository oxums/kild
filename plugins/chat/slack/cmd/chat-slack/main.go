// Command chat-slack runs chat/slack as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/chat/slack"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(slack.New) }
