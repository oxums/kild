package main

// kild components add-missing: create the components this build ships that an
// older install lacks (core/api/ops_setup_components.go, D76).

import (
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
)

func init() {
	comps := &cobra.Command{
		Use:   "components",
		Short: "Component instances: add the ones this build ships that are missing",
		Long: `Components are what Kild runs apps on: builders, sources, build caches, the
container backend and more. Settings › Components lists and configures them.`,
		Args: cobra.NoArgs,
	}
	add := &cobra.Command{
		Use:   "add-missing",
		Short: "Create every component that works with its default settings and doesn't exist yet (safe to rerun)",
		Long: `Installs set up before Kild offered every component have only one per kind. This
creates the rest that work out of the box (for example the Dockerfile and GitHub
Actions builders, uploads, the registry build cache), so projects and services can
pick them. Components that need credentials (S3, R2, Docker) are left out: add them
in Settings › Components. Running it again creates nothing.`,
		Example: "  kild components add-missing\n  kild components add-missing --json",
		Args:    cobra.NoArgs,
		RunE:    runComponentsAddMissing,
	}
	comps.AddCommand(cli(clientFlags(add)))
	root.AddCommand(cli(clientFlags(comps)))
}

func runComponentsAddMissing(cmd *cobra.Command, _ []string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var out []struct{ Component, ID, Status, Error string }
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/components/add-missing", nil, nil, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	if len(out) == 0 {
		stdout.step("components", gOK, "Nothing missing: every component that works with its defaults is set up")
		return nil
	}
	failed := 0
	for _, r := range out {
		switch {
		case r.Status == "failed":
			failed++
			stdout.step(r.Component, gFail, r.Error)
		case r.Error != "": // created, with a warning
			stdout.step(r.Component, gWarn, r.ID+stdout.dot()+r.Error)
		default:
			stdout.step(r.Component, gOK, r.Status+stdout.paint(rDim, stdout.dot()+r.ID))
		}
	}
	if failed > 0 {
		return &cliError{What: fmt.Sprintf("%d of %d components couldn't be created", failed, len(out)), Why: "Each line above says why.",
			Fix: "Fix what it names, then run it again (it only adds what is still missing):", Cmd: "kild components add-missing", Code: "components_failed"}
	}
	return nil
}
