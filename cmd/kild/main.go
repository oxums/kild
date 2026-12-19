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
	setupCompletion()
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
