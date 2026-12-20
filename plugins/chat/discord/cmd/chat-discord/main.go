// Command chat-discord runs chat/discord as a process-mode component.
package main

import (
	"github.com/lu2000luk/kild/plugins/chat/discord"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(discord.New) }
