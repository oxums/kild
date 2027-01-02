// Command chat-discord runs chat/discord as a process-mode component.
package main

import (
	"github.com/oxums/kild/plugins/chat/discord"
	sdk "github.com/oxums/kild/sdk/go"
)

func main() { sdk.Main(discord.New) }
