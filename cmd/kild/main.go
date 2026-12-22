// Command kild is one binary with several roles: server, agent, cli, dev, conformance.
// Each role lives in its own file in this package and registers itself with
// root.AddCommand in an init function.
package main

import (
	"os"

	"github.com/spf13/cobra"
)

var root = &cobra.Command{
	Use:           "kild",
	Short:         "Kild: a modular, self-hosted deployment platform",
	SilenceUsage:  true,
	SilenceErrors: false,
}

func main() {
	if code, ok := ociRuntime(os.Args[1:]); ok { // containerd's shim runs this binary as c/microvm's OCI runtime
		os.Exit(code)
	}
	setupCompletion()
	polishRoot() // help groups, styled usage errors (cli_nouns.go)
	// `kild prod service web logs` = `kild --instance=prod service logs --service=web`
	root.SetArgs(nounArgs(instanceArgs(os.Args[1:])))
	if cmd, err := root.ExecuteC(); err != nil {
		os.Exit(finish(cmd, err))
	}
}
