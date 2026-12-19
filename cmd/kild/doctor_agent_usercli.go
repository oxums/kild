//go:build usercli

package main

import "github.com/lu2000luk/kild/core/config"

// agentStateDir: the slim CLI has no agent, so the doctor skips its directory.
func agentStateDir(*config.Resolver) string { return "" }
