// Command chat-slack runs chat/slack as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/chat/slack"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(slack.New) }
