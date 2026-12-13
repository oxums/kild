package main

// kild environment duplicate|sync and kild preview list|approve|remove: the
// CLI side of environment copies and PR environments (core/api ops_envs_copy.go,
// ops_previews.go). "env" is taken (an alias of `kild variables`).

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

type apiNote struct {
	Resource string `json:"resource,omitempty"`
	Kind     string `json:"kind"`
	Detail   string `json:"detail"`
}

type apiResourceDiff struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Change string `json:"change"`
}

type apiPreview struct {
	EnvironmentID string `json:"environmentId"`
	Name          string `json:"name"`
	Repository    string `json:"repository"`
	Number        int    `json:"number"`
	Title         string `json:"title,omitempty"`
	Author        string `json:"author,omitempty"`
	HeadRef       string `json:"headRef,omitempty"`
	HeadSHA       string `json:"headSha,omitempty"`
	Fork          bool   `json:"fork"`
	State         string `json:"state"`
	URLs          []struct {
		URL string `json:"url"`
	} `json:"urls"`
}

// linkedEnv resolves --env (a name or env_ id in the linked project), else the linked environment.
func linkedEnv(cmd *cobra.Command, want string) (*apiClient, apiEnv, []apiEnv, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, apiEnv{}, nil, err
	}
	l, err := findLink(".")
	if err != nil {
		return nil, apiEnv{}, nil, err
	}
	if l == nil {
		return nil, apiEnv{}, nil, &cliError{What: "No environment to work on", Why: "Environments are looked up in the linked project, and this directory is not linked.", Fix: "Link it first:", Cmd: "kild link", Code: "not_linked"}
	}
	_, envs, err := listProjects(cmd.Context(), c)
	if err != nil {
		return nil, apiEnv{}, nil, err
	}
	var mine []apiEnv
	for _, e := range envs {
		if e.ProjectID == l.ProjectID {
			mine = append(mine, e)
		}
	}
	if want == "" {
		want = l.EnvironmentID
	}
	e, err := match("environment", want, mine, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name })
	return c, e, mine, err
}

func printNotes(notes []apiNote) {
	for _, n := range notes {
		who := n.Resource
		if who == "" {
			who = "shared"
		}
		stdout.step(who, gWarn, n.Detail)
	}
}

func init() {
	envCmd := &cobra.Command{Use: "environment", Aliases: []string{"environments"}, Short: "Duplicate and sync environments"}

	var from, mode string
	dup := &cobra.Command{
		Use:   "duplicate <new name>",
		Short: "Copy an environment into a new one",
		Long: `Copies the linked environment (or --from) into a new environment: services, settings,
variables and wiring. Sealed values, custom domains, TCP proxies and data are not copied;
kild lists each one so you can set it in the copy. Generated domains get the new name.

--mode staged (default) puts the copy in your draft of the new environment for review;
apply applies it as revision 1; deploy also starts every service.`,
		Example: `  kild environment duplicate staging
  kild environment duplicate qa --from production --mode deploy`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, src, _, err := linkedEnv(cmd, from)
			if err != nil {
				return err
			}
			var out struct {
				Environment apiEnv    `json:"environment"`
				Revision    int64     `json:"revision"`
				Deployments []any     `json:"deployments"`
				Notes       []apiNote `json:"notes"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(src.ID)+"/duplicate", nil, map[string]string{"name": args[0], "mode": mode}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("created", gOK, fmt.Sprintf("%s, a copy of %s", out.Environment.Name, src.Name))
			switch mode {
			case "deploy":
				stdout.step("deploy", gActive, plural(len(out.Deployments), "service")+" building")
			case "apply":
				stdout.step("revision", gOK, strconv.FormatInt(out.Revision, 10))
			default:
				stdout.step("staged", gInfo, "Review and apply it in the dashboard, or: kild link --env "+out.Environment.Name)
			}
			printNotes(out.Notes)
			return nil
		},
	}
	dup.Flags().StringVar(&from, "from", "", "environment to copy (name or id; default: the linked one)")
	dup.Flags().StringVar(&mode, "mode", "staged", "staged | apply | deploy")
	envCmd.AddCommand(cli(clientFlags(dup)))

	var syncFrom, into, confirmName string
	var dry bool
	syncCmd := &cobra.Command{
		Use:   "sync --from <environment>",
		Short: "Stage another environment's differences into this one",
		Long: `Compares another environment with the linked one (or --into) and stages every difference
into your draft there: services pair up by name, and this environment keeps its own sealed
values, domains, branches and data. Nothing applies until you review and apply the draft.
Removing services, or syncing into a protected environment, needs --confirm <its name>.`,
		Example: `  kild environment sync --from staging --dry-run
  kild environment sync --from staging --into production --confirm production`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, to, envs, err := linkedEnv(cmd, into)
			if err != nil {
				return err
			}
			src, err := match("environment", syncFrom, envs, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name })
			if err != nil {
				return err
			}
			base := "/v1/environments/" + url.PathEscape(to.ID) + "/sync"
			var prev struct {
				Diff struct {
					Resources []apiResourceDiff `json:"resources"`
				} `json:"diff"`
				Notes   []apiNote `json:"notes"`
				Removes []string  `json:"removes"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, base, url.Values{"from": {src.ID}}, nil, &prev); err != nil {
				return err
			}
			if flagJSON && dry {
				return printJSON(prev)
			}
			if !flagJSON {
				if len(prev.Diff.Resources) == 0 {
					stdout.step("sync", gOK, fmt.Sprintf("%s already matches %s (resources; shared variables may still differ)", to.Name, src.Name))
				}
				for _, d := range prev.Diff.Resources {
					g := map[string]glyph{"added": gOK, "removed": gFail}[d.Change]
					if d.Change == "changed" {
						g = gActive
					}
					stdout.step(d.Change, g, d.Name)
				}
				printNotes(prev.Notes)
			}
			if dry {
				return nil
			}
			if (len(prev.Removes) > 0 || to.Protected) && confirmName != to.Name {
				what := "syncs into protected " + to.Name
				if len(prev.Removes) > 0 {
					what = "removes " + strings.Join(prev.Removes, ", ") + " from " + to.Name
				}
				return &cliError{What: "Confirm the sync", Why: "It " + what + ".", Fix: "Run it again with the environment's name:", Cmd: fmt.Sprintf("kild environment sync --from %s --into %s --confirm %s", src.Name, to.Name, to.Name), Code: "confirmation_required"}
			}
			if err := c.do(cmd.Context(), http.MethodPost, base, nil, map[string]any{"from": src.ID, "resources": []string{}, "shared": true, "confirm": confirmName}, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]any{"staged": len(prev.Diff.Resources), "into": to.Name, "from": src.Name})
			}
			stdout.step("staged", gOK, fmt.Sprintf("into your draft of %s: review and apply it in the dashboard", to.Name))
			return nil
		},
	}
	syncCmd.Flags().StringVar(&syncFrom, "from", "", "environment to bring changes from (name or id)")
	syncCmd.Flags().StringVar(&into, "into", "", "environment to stage them in (default: the linked one)")
	syncCmd.Flags().StringVar(&confirmName, "confirm", "", "the target environment's name, when the sync removes services or the target is protected")
	syncCmd.Flags().BoolVar(&dry, "dry-run", false, "only show the differences")
	_ = syncCmd.MarkFlagRequired("from")
	envCmd.AddCommand(cli(clientFlags(syncCmd)))
	root.AddCommand(envCmd)

	prev := &cobra.Command{Use: "preview", Aliases: []string{"previews"}, Short: "PR environments: list, approve fork PRs, remove"}
	list := &cobra.Command{
		Use:   "list",
		Short: "List the linked project's PR environments",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, "")
			if err != nil {
				return err
			}
			ps, enabled, err := fetchPreviews(cmd.Context(), c, e.ProjectID)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ps)
			}
			if !enabled {
				stdout.step("previews", gInfo, "off for this project: kild preview enable")
			}
			if len(ps) == 0 {
				stdout.step("previews", gInfo, "no open pull requests have an environment")
			}
			for _, p := range ps {
				g, state := gOK, "live"
				switch p.State {
				case "awaiting_approval":
					g, state = gWarn, "needs approval: kild preview approve "+strconv.Itoa(p.Number)
				case "closing":
					g, state = gDone, "removing"
				}
				line := fmt.Sprintf("%s %s%s%s", p.Title, stdout.dot(), state, stdout.dot()+p.Name)
				if len(p.URLs) > 0 && p.State == "active" {
					line += stdout.dot() + p.URLs[0].URL
				}
				stdout.step("#"+strconv.Itoa(p.Number), g, line)
			}
			return nil
		},
	}
	approve := &cobra.Command{
		Use:   "approve <pr number|environment>",
		Short: "Build a fork PR's current commit (without secrets or build cache)",
		Long:  "Fork pull requests wait for a maintainer. Read the change first: it builds and runs, without the environment's secrets or build cache. Each later push needs a new approval.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, p, err := findPreview(cmd, args[0])
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(p.EnvironmentID)+"/preview/approve", nil, map[string]string{"commit": p.HeadSHA}, nil); err != nil {
				return err
			}
			stdout.step("approved", gOK, fmt.Sprintf("PR #%d at %s is building", p.Number, shortSHA(p.HeadSHA)))
			return nil
		},
	}
	var rmConfirm string
	remove := &cobra.Command{
		Use:   "remove <pr number|environment> --confirm <environment name>",
		Short: "Stop a PR environment now and delete it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, p, err := findPreview(cmd, args[0])
			if err != nil {
				return err
			}
			if rmConfirm != p.Name {
				return &cliError{What: "Confirm removing " + p.Name, Why: "Its services stop and the environment and its data are deleted.", Fix: "Run it again with its name:", Cmd: fmt.Sprintf("kild preview remove %d --confirm %s", p.Number, p.Name), Code: "confirmation_required"}
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/environments/"+url.PathEscape(p.EnvironmentID)+"/preview", url.Values{"confirm": {p.Name}}, nil, nil); err != nil {
				return err
			}
			stdout.step("removing", gOK, p.Name+" (a later push to the PR creates it again)")
			return nil
		},
	}
	remove.Flags().StringVar(&rmConfirm, "confirm", "", "the preview environment's name")
	var off bool
	enable := &cobra.Command{
		Use:   "enable [--off]",
		Short: "Create PR environments for the linked project's new pull requests",
		Long:  "Sets the project's config entry previews.enabled. Existing PR environments stay until their pull request closes.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, "")
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodPut, "/v1/config/project/previews.enabled", url.Values{"id": {e.ProjectID}}, map[string]bool{"value": !off}, nil); err != nil {
				return err
			}
			if off {
				stdout.step("previews", gOK, "off: new pull requests get no environment")
			} else {
				stdout.step("previews", gOK, "on: each new pull request gets an environment and a URL")
			}
			return nil
		},
	}
	enable.Flags().BoolVar(&off, "off", false, "turn PR environments off instead")
	for _, c := range []*cobra.Command{list, approve, remove, enable} {
		prev.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(prev)
}

func fetchPreviews(ctx context.Context, c *apiClient, projectID string) ([]apiPreview, bool, error) {
	var out struct {
		Previews []apiPreview `json:"previews"`
		Settings struct {
			Enabled bool `json:"enabled"`
		} `json:"settings"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(projectID)+"/previews", nil, nil, &out)
	return out.Previews, out.Settings.Enabled, err
}

// findPreview takes a PR number or an environment name/id in the linked project.
func findPreview(cmd *cobra.Command, arg string) (*apiClient, apiPreview, error) {
	c, e, _, err := linkedEnv(cmd, "")
	if err != nil {
		return nil, apiPreview{}, err
	}
	ps, _, err := fetchPreviews(cmd.Context(), c, e.ProjectID)
	if err != nil {
		return nil, apiPreview{}, err
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(arg, "#"))
	for _, p := range ps {
		if p.Number == n || p.EnvironmentID == arg || strings.EqualFold(p.Name, arg) {
			return c, p, nil
		}
	}
	return nil, apiPreview{}, &cliError{What: "No PR environment " + arg, Why: "It matches no open pull request's environment in this project.", Fix: "List them:", Cmd: "kild preview list", Code: "not_found"}
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}
