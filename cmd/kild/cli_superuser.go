package main

// `kild superuser [service]` (D77): the service's superuser setup link or
// login, from GET /v1/resources/{id}/superuser?reveal=true (audited, needs
// edit on the environment); --run runs its command source.

import (
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
)

type apiSuperuser struct {
	Configured bool     `json:"configured"`
	Title      string   `json:"title"`
	Kind       string   `json:"kind"`
	Hint       string   `json:"hint"`
	Found      bool     `json:"found"`
	Has        []string `json:"has"`
	URL        string   `json:"url"`
	User       string   `json:"user"`
	Password   string   `json:"password"`
	Note       string   `json:"note"`
	Reason     string   `json:"reason"`
	Source     *struct {
		Label string `json:"label"`
	} `json:"source"`
	Sources []struct {
		Index  int    `json:"index"`
		Type   string `json:"type"`
		Label  string `json:"label"`
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"sources"`
}

func init() {
	var run bool
	var index int
	cmd := &cobra.Command{
		Use:   "superuser [service]",
		Short: "Show how to get into a service's app the first time: its setup link or admin login",
		Long: "Reads the service's superuser setup (Settings › Superuser setup; templates add it): its variables, the first matching line of the current deployment's logs, " +
			"or, with --run, a command run in a replica. Needs edit access to the environment; every use is in the audit log.",
		Example: `  kild superuser
  kild superuser pocketbase
  kild superuser pocketbase --run`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, first(args))
			if err != nil {
				return err
			}
			var v apiSuperuser
			if run {
				body := map[string]any{}
				if cmd.Flags().Changed("index") {
					body["index"] = index
				}
				err = s.c.do(cmd.Context(), http.MethodPost, resPath(s, "/superuser/run"), nil, body, &v)
			} else {
				err = s.c.do(cmd.Context(), http.MethodGet, resPath(s, "/superuser"), map[string][]string{"reveal": {"true"}}, nil, &v)
			}
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSONValue(v)
			}
			if !v.Configured {
				return &cliError{What: s.name + " has no superuser setup", Why: v.Reason, Fix: "Add one in the dashboard: the service's Settings › Superuser setup.", Code: "no_superuser_setup"}
			}
			title := v.Title
			if title == "" {
				title = s.name + " superuser"
			}
			if !v.Found {
				stdout.step("superuser", gWarn, title+": nothing yet. "+v.Reason)
				for _, src := range v.Sources {
					if src.Status == "manual" {
						stdout.step("superuser", gInfo, fmt.Sprintf("Run %q with: kild superuser %s --run --index %d", src.Label, s.name, src.Index))
					}
				}
				return nil
			}
			from := ""
			if v.Source != nil {
				from = " (" + v.Source.Label + ")"
			}
			stdout.step("superuser", gOK, title+from)
			for _, f := range []struct{ name, val string }{{"URL", v.URL}, {"User", v.User}, {"Password", v.Password}} {
				if f.val != "" {
					fmt.Printf("  %-9s %s\n", f.name, f.val)
				}
			}
			for _, line := range []string{v.Note, v.Hint} {
				if line != "" {
					stdout.step("superuser", gInfo, line)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&run, "run", false, "Run its command source in a replica and read the value from the output")
	cmd.Flags().IntVar(&index, "index", 0, "With --run: which source to run (its number in the setup's from list); default the first command")
	root.AddCommand(cli(clientFlags(cmd)))
}
