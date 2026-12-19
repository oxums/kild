//go:build !usercli

package main

// The full build: server, agent, components and the CLI (D175). build_slim.go
// is its client-only twin, built with -tags usercli.

import (
	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/config"
)

// slimBuild: this binary has no server code (mode detection rule 2, cli_mode.go).
const slimBuild = false

// agentStateDir is agent.state.dir for the local doctor checks.
func agentStateDir(cfg *config.Resolver) string { return agent.StateDir(cfg) }
