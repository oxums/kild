//go:build usercli

package main

// The slim client-only build (go build -tags usercli, D175): no server, agent
// or components, so it always runs in user mode.

import "github.com/lu2000luk/kild/core/config"

const slimBuild = true

// agentStateDir: the slim CLI has no agent, so the doctor skips its directory.
func agentStateDir(*config.Resolver) string { return "" }

// ociRuntime: microVMs run where the agent does (microvm.go).
func ociRuntime([]string) (code int, ok bool) { return 0, false }
