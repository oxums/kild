package main

import (
	"fmt"
	"net/http"
	"time"

	"github.com/spf13/cobra"
)

// kild volumes fix-permissions (D71): the CLI side of the volume menu's
// "Fix volume permissions…".
func init() {
	v := &cobra.Command{
		Use:     "volumes",
		Aliases: []string{"volume", "vol"},
		Short:   "Volume tools: move to another node, fix permissions (snapshots: kild snapshots)",
	}
	var owner string
	fix := &cobra.Command{
		Use:   "fix-permissions <volume>",
		Short: "Give every file of a volume to the user its service runs as (asks first)",
		Long: `Changes the owner of every file and directory in the volume, recursively, never following
symbolic links. Use it when a service that runs as a non-root user (n8n, Odoo, LibreChat…)
crashes with "permission denied" on its volume: volumes made before Kild copied the image's
files into new volumes are owned by root. The owner defaults to the service's volumeOwner,
a numeric runAsUser, or the user its workload runs as. Restart the service afterwards.`,
		Example: `  kild volumes fix-permissions n8n-data
  kild volumes fix-permissions n8n-data --owner 1000:1000 --yes`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "volume", firstArg(args))
			if err != nil {
				return err
			}
			var sug struct {
				Owner, Source, Service, Reason string
				Supported                      bool
			}
			if err := r.c.do(cmd.Context(), http.MethodGet, r.path("volumes", "/permissions"), nil, nil, &sug); err != nil {
				return err
			}
			if !sug.Supported {
				return &cliError{What: "This volume's driver can't change owners", Why: sug.Reason, Code: "set_owner_unsupported"}
			}
			if owner == "" {
				owner = sug.Owner
			}
			if owner == "" {
				return &cliError{What: "Which user should own the files?", Why: "Kild doesn't know which user " + cmpOr(sug.Service, "the service") + " runs as yet.",
					Fix: "Name it (the image's documentation says, or run id in its shell):", Cmd: "kild volumes fix-permissions " + quoteArg(r.name) + " --owner 1000:1000", Code: "owner_unknown"}
			}
			from := map[string]string{"volumeOwner": " (its volumeOwner setting)", "runAsUser": " (its runAsUser setting)", "workload": " (the user it runs as)"}[sug.Source]
			if owner != sug.Owner {
				from = ""
			}
			title := fmt.Sprintf("Give every file of %s to %s%s? This walks the whole volume and can take a while on big ones.", r.name, owner, from)
			if ok, err := mustConfirm("fix", title, "kild volumes fix-permissions "+quoteArg(r.name)+" --owner "+owner); !ok {
				return err
			}
			stderr.step("fix", gActive, "Changing owners (progress in the service's logs: kild logs)…")
			var out struct {
				Owner                   string
				Files, Changed, Skipped int64
				DurationMs              int64
			}
			if err := r.c.do(cmd.Context(), http.MethodPost, r.path("volumes", "/fix-permissions"), nil, map[string]any{"owner": owner, "confirm": true}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stderr.step("fix", gOK, fmt.Sprintf("%s: %d of %d files now belong to %s (%s)", r.name, out.Changed, out.Files, out.Owner, (time.Duration(out.DurationMs)*time.Millisecond).Round(time.Millisecond)))
			if out.Skipped > 0 {
				stderr.step("fix", gWarn, fmt.Sprintf("%d files vanished or couldn't be read mid-walk; run it again to catch them", out.Skipped))
			}
			stderr.step("next", gInfo, "Restart "+cmpOr(sug.Service, "the service")+" so it picks the change up")
			return nil
		},
	}
	fix.Flags().StringVar(&owner, "owner", "", "uid or uid:gid (default: the user the service runs as)")
	v.AddCommand(verb(fix), verb(volumeMoveCommand()), verb(volumeDeleteCopyCommand()))
	root.AddCommand(cli(clientFlags(v)))
}
