//go:build usercli

package main

// The slim client-only build (go build -tags usercli, D175): no server, agent
// or components, so it always runs in user mode.

import (
	"github.com/lu2000luk/kild/core/component/index"
	"github.com/lu2000luk/kild/core/config"
)

const slimBuild = true

// agentStateDir: the slim CLI has no agent, so the doctor skips its directory.
func agentStateDir(*config.Resolver) string { return "" }

// indexBuiltins: the slim CLI has no components to compare an index with, and says so.
func indexBuiltins() ([]index.Named, error) {
	stderr.step("index", gWarn, "this kild is the CLI alone, so names are not compared with Kild's own components: check again with the kild of a server before publishing")
	return nil, nil
}

// ociRuntime: microVMs run where the agent does (microvm.go).
func ociRuntime([]string) (code int, ok bool) { return 0, false }
