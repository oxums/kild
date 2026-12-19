//go:build !usercli

package main

import (
	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/config"
)

// agentStateDir is agent.state.dir for the local doctor checks.
func agentStateDir(cfg *config.Resolver) string { return agent.StateDir(cfg) }
