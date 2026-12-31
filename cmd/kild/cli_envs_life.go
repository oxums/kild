package main

// kild environment sleep|wake|lifetime|extend|history|restore|branch: the CLI
// side of environment life (core/api ops_envs_sleep.go, ops_envs_lifetime.go,
// ops_envs_history.go, ops_envs_branch.go). Runs after cli_envs.go's init
// (file order), which registers the "environment" command.

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func init() {
	var envCmd *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "environment" {
			envCmd = c
		}
	}
	if envCmd == nil {
		panic("cli_envs_life.go: the environment command is not registered (cli_envs.go)")
	}
	envCmd.Short = "Duplicate, sync, branch, schedule and expire environments"
	envPath := func(id, rest string) string { return "/v1/environments/" + url.PathEscape(id) + rest }
	add := func(c *cobra.Command, env *string) {
		c.Flags().StringVar(env, "env", "", "environment (name or id; default: the linked one)")
		envCmd.AddCommand(cli(clientFlags(c)))
	}

	var sleepEnv string
	sleepCmd := &cobra.Command{
		Use:   "sleep",
		Short: "Put every service and database of an environment to sleep now",
		Long:  "Volumes and data stay. With a sleep schedule it stays asleep until the next awake window or kild environment wake.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, sleepEnv)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/sleep"), nil, map[string]any{}, nil); err != nil {
				return err
			}
			stdout.step("sleeping", gOK, e.Name)
			return nil
		},
	}
	add(sleepCmd, &sleepEnv)

	var wakeEnv string
	var hours int
	wakeCmd := &cobra.Command{
		Use:     "wake",
		Short:   "Wake an environment now",
		Long:    "With a sleep schedule it stays awake for --hours (default: the envs.sleep.wake_hours setting), then follows the schedule again.",
		Example: "  kild environment wake --env staging --hours 4",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, wakeEnv)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/wake"), nil, map[string]any{"hours": hours}, nil); err != nil {
				return err
			}
			stdout.step("waking", gOK, e.Name)
			return nil
		},
	}
	wakeCmd.Flags().IntVar(&hours, "hours", 0, "stay awake this long despite the schedule (0 = the default)")
	add(wakeCmd, &wakeEnv)

	type lifetimeOut struct {
		Lifetime *struct {
			Mode   string `json:"mode"`
			Days   int    `json:"days"`
			Action string `json:"action"`
			State  string `json:"state"`
			Note   string `json:"note"`
		} `json:"lifetime"`
		Deadline *time.Time `json:"deadline"`
	}
	printLifetime := func(name string, v lifetimeOut) error {
		if flagJSON {
			return printJSON(v)
		}
		if v.Lifetime == nil {
			stdout.step("lifetime", gInfo, name+" never expires")
			return nil
		}
		l := v.Lifetime
		what := fmt.Sprintf("%s, %d days, then %s", l.Mode, l.Days, l.Action)
		stdout.step("lifetime", gInfo, what)
		if v.Deadline != nil {
			stdout.step("expires", gInfo, v.Deadline.Local().Format("Mon 2 Jan 15:04")+" ("+time.Until(*v.Deadline).Round(time.Minute).String()+")")
		}
		if l.State != "" {
			stdout.step(l.State, gWarn, l.Note)
		}
		return nil
	}
	var lifeEnv string
	lifeCmd := &cobra.Command{
		Use:   "lifetime",
		Short: "Show when an environment expires",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, lifeEnv)
			if err != nil {
				return err
			}
			var v lifetimeOut
			if err := c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/lifetime"), nil, nil, &v); err != nil {
				return err
			}
			return printLifetime(e.Name, v)
		},
	}
	add(lifeCmd, &lifeEnv)

	var extEnv string
	var days int
	extCmd := &cobra.Command{
		Use:     "extend",
		Short:   "Push an environment's expiry back",
		Long:    "Adds --days (default: the envs.lifetime.extend_days setting) and clears a pending warning. An environment that expired by sleeping wakes up.",
		Example: "  kild environment extend --env pr-42 --days 14",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, extEnv)
			if err != nil {
				return err
			}
			var v lifetimeOut
			if err := c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/lifetime/extend"), nil, map[string]any{"days": days}, &v); err != nil {
				return err
			}
			return printLifetime(e.Name, v)
		},
	}
	extCmd.Flags().IntVar(&days, "days", 0, "days to add (0 = the default)")
	add(extCmd, &extEnv)

	var histEnv string
	histCmd := &cobra.Command{
		Use:   "history",
		Short: "List an environment's past configurations (revisions)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, histEnv)
			if err != nil {
				return err
			}
			var page struct {
				Items []struct {
					Number    int64     `json:"number"`
					Message   string    `json:"message"`
					Author    string    `json:"author"`
					CreatedAt time.Time `json:"createdAt"`
					Head      bool      `json:"head"`
				} `json:"items"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/history"), nil, nil, &page); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(page)
			}
			for _, it := range page.Items {
				g := gInfo
				if it.Head {
					g = gOK
				}
				who := firstNonEmpty(it.Author, "system")
				stdout.step("#"+strconv.FormatInt(it.Number, 10), g, fmt.Sprintf("%s · %s · %s", it.CreatedAt.Local().Format("2 Jan 15:04"), who, firstNonEmpty(it.Message, "(no message)")))
			}
			return nil
		},
	}
	add(histCmd, &histEnv)

	var restEnv, restConfirm string
	restCmd := &cobra.Command{
		Use:   "restore <revision>",
		Short: "Stage an environment's configuration as it was at a revision",
		Long: `Stages the difference into your draft: review it, then apply and deploy as usual.
Nothing changes until then. Data is not rolled back, but a volume that somebody
exchanged since comes back, with what is in it: it says who gets one. When the
restore removes something, repeat with --confirm <environment name>.`,
		Example: "  kild environment restore 41",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := strconv.ParseInt(strings.TrimPrefix(args[0], "#"), 10, 64)
			if err != nil || n < 1 {
				return &cliError{What: "Not a revision number: " + args[0], Why: "Revisions are numbered from 1.", Fix: "List them with:", Cmd: "kild environment history", Code: "bad_revision"}
			}
			c, e, _, err := linkedEnv(cmd, restEnv)
			if err != nil {
				return err
			}
			path := envPath(e.ID, "/history/"+strconv.FormatInt(n, 10)+"/restore")
			var plan struct {
				Swapped []string `json:"swapped"`
				Empty   []string `json:"empty"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, path, nil, nil, &plan); err != nil {
				return err
			}
			if len(plan.Swapped) > 0 {
				stdout.step("volume", gWarn, "Get another one, with its data: "+sanitize(strings.Join(plan.Swapped, ", ")))
			}
			if len(plan.Empty) > 0 {
				stdout.step("data", gWarn, "Back, maybe without their old data: "+sanitize(strings.Join(plan.Empty, ", ")))
			}
			if err := c.do(cmd.Context(), http.MethodPost, path, nil, map[string]any{"confirm": restConfirm}, nil); err != nil {
				return err
			}
			stdout.step("staged", gOK, fmt.Sprintf("revision %d of %s is in your draft: review and apply it in the dashboard", n, e.Name))
			return nil
		},
	}
	restCmd.Flags().StringVar(&restConfirm, "confirm", "", "the environment's name, when restoring removes something")
	add(restCmd, &restEnv)

	var brEnv, brFrom, brConfirm string
	var brDBs []string
	brCmd := &cobra.Command{
		Use:   "branch --from <environment> --confirm <this environment's name>",
		Short: "Copy databases from another environment into this one",
		Long: `Snapshot clones are staged in your draft (deploy to use them); dump copies start a
staged restore you swap in. Copies get new passwords unless the project's branching
policy says otherwise. The target's database data is replaced.`,
		Example: "  kild environment branch --from production --env staging --confirm staging",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, to, mine, err := linkedEnv(cmd, brEnv)
			if err != nil {
				return err
			}
			from, err := match("environment", brFrom, mine, func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name })
			if err != nil {
				return err
			}
			if brConfirm != to.Name {
				return &cliError{What: "Confirm branching into " + to.Name, Why: "The data of its databases is replaced by " + from.Name + "'s once deployed or swapped in.", Fix: "Run it again with its name:",
					Cmd: fmt.Sprintf("kild environment branch --from %s --env %s --confirm %s", from.Name, to.Name, to.Name), Code: "confirmation_required"}
			}
			var plan struct {
				Databases []struct {
					Name   string `json:"name"`
					Method string `json:"method"`
					Reason string `json:"reason"`
				} `json:"databases"`
			}
			body := map[string]any{"from": from.ID, "databases": brDBs, "confirm": to.Name}
			if err := c.do(cmd.Context(), http.MethodPost, envPath(to.ID, "/branch"), nil, body, &plan); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(plan)
			}
			if len(plan.Databases) == 0 {
				stdout.step("nothing", gWarn, "no database with data exists, by name, in both environments")
			}
			for _, d := range plan.Databases {
				g := gOK
				if d.Method == "unavailable" {
					g = gWarn
				}
				stdout.step(d.Name, g, d.Method+": "+d.Reason)
			}
			return nil
		},
	}
	brCmd.Flags().StringVar(&brFrom, "from", "", "environment to copy from (name or id)")
	brCmd.Flags().StringVar(&brConfirm, "confirm", "", "this environment's name")
	brCmd.Flags().StringSliceVar(&brDBs, "database", nil, "only these databases (repeatable; default: every one both have)")
	_ = brCmd.MarkFlagRequired("from")
	add(brCmd, &brEnv)
}
