package main

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/templates"
)

// kild gen-templates-index writes templates/index.json, the hub's bundled
// index (D287). `just gen` runs it; TestTemplateIndexCurrent fails when it is stale.
func init() {
	var dir, out string
	cmd := &cobra.Command{
		Use:    "gen-templates-index",
		Short:  "Write templates/index.json from the bundled templates",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := templates.BuildIndex(os.DirFS(dir))
			if err != nil {
				return err
			}
			return os.WriteFile(out, b, 0o644)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "templates", "the folder of bundled templates")
	cmd.Flags().StringVar(&out, "out", "templates/index.json", "where to write the index")
	root.AddCommand(cmd)
}
