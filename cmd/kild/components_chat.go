//go:build !usercli

package main

// Chat platforms (D209): chat/discord and chat/slack. Each registers itself
// in init. chat/fake is in conformance_builtin.go with the other fakes.
import (
	_ "github.com/lu2000luk/kild/plugins/chat/discord"
	_ "github.com/lu2000luk/kild/plugins/chat/slack"
)
