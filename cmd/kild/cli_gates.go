package main

// kild approvals|approve|reject, kild freeze, kild schedule, kild break-glass
// and kild start-order: the CLI side of deploy gates (core/api ops_gates.go,
// change requests in ops_envs_protection.go).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
)

type apiRequest struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind,omitempty"`
	State         string   `json:"state"`
	Message       string   `json:"message,omitempty"`
	Changes       int      `json:"changes"`
	Trigger       string   `json:"trigger,omitempty"`
	Required      int      `json:"required,omitempty"`
	DeploymentIDs []string `json:"deploymentIds,omitempty"`
	Approvals     []any    `json:"approvals,omitempty"`
	CanDecide     bool     `json:"canDecide"`
	ApprovalOff   bool     `json:"approvalOff,omitempty"`
	Deploy        bool     `json:"deploy,omitempty"`
	Version       string   `json:"version,omitempty"`
	Services      []string `json:"services,omitempty"`
	CommitSha     string   `json:"commitSha,omitempty"`
	Repository    string   `json:"repository,omitempty"`
	Diff          *struct {
		Resources []domain.ResourceDiff `json:"resources"`
		Fields    []domain.FieldChange  `json:"fields,omitempty"`
	} `json:"diff,omitempty"`
	Author *struct {
		Name string `json:"name"`
	} `json:"author,omitempty"`
}

type apiWindow struct {
	ID        string     `json:"id,omitempty"`
	Name      string     `json:"name"`
	Kind      string     `json:"kind"`
	Schedule  string     `json:"schedule,omitempty"`
	Minutes   int        `json:"minutes,omitempty"`
	From      *time.Time `json:"from,omitempty"`
	Until     *time.Time `json:"until,omitempty"`
	TimeZone  string     `json:"timeZone,omitempty"`
	Exempt    []string   `json:"exempt,omitempty"`
	Disabled  bool       `json:"disabled,omitempty"`
	Workspace bool       `json:"workspace,omitempty"`
}

type apiGates struct {
	Policy           map[string]any `json:"policy"`
	WorkspaceWindows []apiWindow    `json:"workspaceWindows"`
	Now              struct {
		Blocked bool   `json:"blocked"`
		Reason  string `json:"reason"`
	} `json:"now"`
	Waiting []struct {
		ID         string `json:"id"`
		ResourceID string `json:"resourceId"`
		Message    string `json:"message"`
	} `json:"waiting"`
	Schedules []struct {
		ID       string    `json:"id"`
		ApplyAt  time.Time `json:"applyAt"`
		TimeZone string    `json:"timeZone"`
		Changes  int       `json:"changes"`
	} `json:"schedules"`
}

func requestWhat(r apiRequest) string {
	if r.Kind == "deploy" {
		return fmt.Sprintf("deploy of %s (%s)", plural(len(r.DeploymentIDs), "service"), r.Trigger)
	}
	return plural(r.Changes, "change")
}

// showRequest prints what approving r does, and returns how many resources that deletes.
func showRequest(w *tw, r apiRequest) (gone int) {
	who := "someone"
	if r.Author != nil {
		who = oneLine(r.Author.Name, 60)
	}
	w.printf("%s\n", w.paint(rBold, upperFirst(requestWhat(r))+" by "+who))
	if r.Message != "" {
		w.printf("  %s\n", oneLine(r.Message, 300))
	}
	if len(r.Services) > 0 {
		w.printf("  Starts %s\n", oneLine(strings.Join(r.Services, ", "), 300))
	}
	if r.CommitSha != "" || r.Repository != "" {
		w.printf("  %s\n", w.paint(rDim, oneLine("From "+strings.TrimSpace(r.Repository+" "+r.CommitSha), 200)))
	}
	if r.Diff != nil {
		list := make([]iac.ResourceChange, len(r.Diff.Resources))
		for i, d := range r.Diff.Resources {
			list[i] = iac.ResourceChange{Key: oneLine(d.Name, 60), Kind: d.Kind, Change: d.Change, Fields: d.Fields}
			if d.Change == domain.ResourceRemoved {
				gone++
			}
		}
		renderChanges(w, list, r.Diff.Fields, 200) // long: an end that is cut off is not looked at
	}
	if r.Kind != "deploy" {
		after := "Nothing is deployed."
		if r.Deploy {
			after = "What changed is deployed right after."
		}
		w.printf("  %s\n", w.paint(rDim, after))
	}
	if r.ApprovalOff {
		w.step("", gInfo, "This environment needs no approval any more: approving applies it.")
	}
	w.blank()
	return gone
}

func init() {
	var envName string
	envFlag := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&envName, "env", "", "environment (name or id; default: the linked one)")
		return c
	}

	approvals := &cobra.Command{
		Use:   "approvals",
		Short: "What waits for approval in the linked environment",
		Long:  "Open change requests: drafts waiting to be applied and deploys waiting to start. Approve with kild approve <id>.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, envName)
			if err != nil {
				return err
			}
			var list []apiRequest
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(e.ID)+"/change-requests", url.Values{"state": {"open"}}, nil, &list); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(list)
			}
			if len(list) == 0 {
				stdout.step("approvals", gOK, "nothing waits in "+e.Name)
			}
			for _, r := range list {
				who := "someone"
				if r.Author != nil {
					who = oneLine(r.Author.Name, 60)
				}
				g, hint := gActive, ""
				if r.CanDecide {
					g, hint = gWarn, stdout.dot()+"kild approve "+r.ID
				}
				state := fmt.Sprintf("%d of %d approved", len(r.Approvals), max(r.Required, 1))
				if r.ApprovalOff {
					state = "needs no approval any more, but nobody applied it"
				}
				stdout.step(r.ID, g, fmt.Sprintf("%s by %s%s%s%s", requestWhat(r), who, stdout.dot(), state, hint))
			}
			return nil
		},
	}
	root.AddCommand(cli(clientFlags(envFlag(approvals))))

	var destructive bool
	approve := &cobra.Command{
		Use:   "approve <request id>",
		Short: "Approve a change request or a waiting deploy",
		Long: "Shows what the request changes and asks first; --yes, or no terminal, skips the question. Your approval is for what was shown: when its author, or Terraform, adds something meanwhile, nothing is approved. " +
			"When yours is the last one needed, drafts are applied and waiting deploys start. If the environment needs no approval any more, this applies the changes.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Request  apiRequest `json:"request"`
				Revision int64      `json:"revision"`
			}
			at := "/v1/change-requests/" + url.PathEscape(args[0])
			var r apiRequest
			if err := c.do(cmd.Context(), http.MethodGet, at, nil, nil, &r); err != nil {
				return err
			}
			if r.State == "open" {
				w := stdout
				if flagJSON {
					w = stderr
				}
				gone := showRequest(w, r)
				if interactive() {
					q := "Approve this?"
					if r.ApprovalOff {
						q = "Apply this?"
					}
					if gone > 0 && !destructive {
						q = fmt.Sprintf("Approve this, and delete %s for good?", plural(gone, "resource"))
					}
					if ok, err := confirm("approve", q, false); err != nil {
						return err
					} else if !ok {
						return &cliError{What: "Not approved", Why: "You answered no; nothing changed.", Code: "cancelled"}
					}
					destructive = destructive || gone > 0 // that was the question
				}
			}
			err = c.do(cmd.Context(), http.MethodPost, at+"/approve", nil, map[string]any{"confirmDestructive": destructive, "version": r.Version}, &out)
			var ce *cliError
			if errors.As(err, &ce) && ce.Code == "request_changed" {
				ce.Fix, ce.Cmd = "Look at what it changes now:", "kild approve "+args[0]
			}
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			switch r := out.Request; {
			case r.State == "open":
				stdout.step("approved", gOK, fmt.Sprintf("%d of %d: it needs more approvals", len(r.Approvals), max(r.Required, 1)))
			case r.Kind == "deploy":
				stdout.step("approved", gOK, requestWhat(r)+" starting")
			case out.Revision > 0:
				stdout.step("approved", gOK, fmt.Sprintf("applied as revision %d", out.Revision))
			default:
				stdout.step("approved", gOK, "it applies at its scheduled time")
			}
			return nil
		},
	}
	approve.Flags().BoolVar(&destructive, "confirm-destructive", false, "confirm changes that delete resources")
	root.AddCommand(cli(clientFlags(approve)))

	var reason string
	reject := &cobra.Command{
		Use:   "reject <request id> [--reason text]",
		Short: "Reject a change request or a waiting deploy",
		Long:  "Drafts stay with their author; waiting deploys are cancelled with your reason.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var r apiRequest
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/change-requests/"+url.PathEscape(args[0])+"/reject", nil, map[string]string{"reason": reason}, &r); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(r)
			}
			stdout.step("rejected", gOK, requestWhat(r))
			return nil
		},
	}
	reject.Flags().StringVar(&reason, "reason", "", "tell the author what to change")
	root.AddCommand(cli(clientFlags(reject)))

	gatesCmd := &cobra.Command{
		Use:   "gates",
		Short: "The linked environment's deploy gates right now",
		Long:  "Approvals, freeze and deploy windows, waiting deploys and scheduled changes. Change them in the dashboard (Deploy gates), with kild freeze, or PUT /v1/environments/{id}/gates.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, envName)
			if err != nil {
				return err
			}
			var g apiGates
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(e.ID)+"/gates", nil, nil, &g); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(g)
			}
			if g.Now.Blocked {
				stdout.step("now", gWarn, g.Now.Reason)
			} else {
				stdout.step("now", gOK, "deploys go through")
			}
			for _, d := range g.Waiting {
				stdout.step(d.ID, gActive, d.Message)
			}
			for _, sc := range g.Schedules {
				stdout.step(sc.ID, gInfo, fmt.Sprintf("%s at %s", plural(sc.Changes, "change"), sc.ApplyAt.Local().Format("Mon 2 Jan 15:04")))
			}
			return nil
		},
	}
	root.AddCommand(cli(clientFlags(envFlag(gatesCmd))))

	// ---- freeze ----
	freeze := &cobra.Command{Use: "freeze", Short: "Freeze and deploy windows of the linked environment"}
	editWindows := func(cmd *cobra.Command, confirm bool, f func([]apiWindow) ([]apiWindow, error)) error {
		c, e, _, err := linkedEnv(cmd, envName)
		if err != nil {
			return err
		}
		var g apiGates
		if err := c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(e.ID)+"/gates", nil, nil, &g); err != nil {
			return err
		}
		pol := g.Policy
		if pol == nil {
			pol = map[string]any{}
		}
		var ws []apiWindow
		if raw, ok := pol["windows"].([]any); ok {
			for _, x := range raw {
				var w apiWindow
				if err := remarshal(x, &w); err != nil {
					return err
				}
				ws = append(ws, w)
			}
		}
		if ws, err = f(ws); err != nil {
			return err
		}
		pol["windows"], pol["confirmWeaken"] = ws, confirm
		return c.do(cmd.Context(), http.MethodPut, "/v1/environments/"+url.PathEscape(e.ID)+"/gates", nil, pol, nil)
	}
	freezeList := &cobra.Command{
		Use: "list", Short: "List windows", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return editWindows(cmd, false, func(ws []apiWindow) ([]apiWindow, error) {
				if flagJSON {
					return ws, printJSON(ws)
				}
				if len(ws) == 0 {
					stdout.step("windows", gInfo, "none: deploys go through at any time")
				}
				for _, w := range ws {
					when := fmt.Sprintf("%s for %d min", w.Schedule, w.Minutes)
					if w.From != nil && w.Until != nil {
						when = w.From.Local().Format("2 Jan 15:04") + " → " + w.Until.Local().Format("2 Jan 15:04")
					}
					stdout.step(w.Kind, gInfo, fmt.Sprintf("%s%s%s %s", w.Name, stdout.dot(), when, w.TimeZone))
				}
				return ws, nil
			})
		},
	}
	var wName, wSchedule, wTZ, wFrom, wUntil string
	var wMinutes int
	var wAllow bool
	var wExempt []string
	freezeAdd := &cobra.Command{
		Use:   "add <name>",
		Short: "Add a freeze (or, with --allow, a deploy window)",
		Example: `  kild freeze add "Weekend" --schedule "0 16 * * 5" --minutes 3840 --tz Europe/Rome --exempt rollback
  kild freeze add "Black Friday" --from 2026-11-27T00:00:00Z --until 2026-11-30T23:59:00Z
  kild freeze add "Office hours" --allow --schedule "0 9 * * 1-5" --minutes 480 --tz Europe/Rome`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			w := apiWindow{Name: args[0], Kind: "deny", Schedule: wSchedule, Minutes: wMinutes, TimeZone: wTZ, Exempt: wExempt}
			if wAllow {
				w.Kind = "allow"
			}
			for _, p := range []struct {
				in  string
				out **time.Time
			}{{wFrom, &w.From}, {wUntil, &w.Until}} {
				if p.in == "" {
					continue
				}
				t, err := time.Parse(time.RFC3339, p.in)
				if err != nil {
					return &cliError{What: "Cannot read the time " + p.in, Why: err.Error(), Fix: "Use RFC 3339, e.g.", Cmd: "2026-12-24T18:00:00+01:00", Code: "bad_time"}
				}
				*p.out = &t
			}
			if err := editWindows(cmd, false, func(ws []apiWindow) ([]apiWindow, error) { return append(ws, w), nil }); err != nil {
				return err
			}
			stdout.step("added", gOK, w.Kind+" window "+w.Name)
			return nil
		},
	}
	freezeAdd.Flags().StringVar(&wSchedule, "schedule", "", "recurring: when it opens (cron, five fields)")
	freezeAdd.Flags().IntVar(&wMinutes, "minutes", 0, "recurring: how long it stays open")
	freezeAdd.Flags().StringVar(&wFrom, "from", "", "one-off: opens at (RFC 3339)")
	freezeAdd.Flags().StringVar(&wUntil, "until", "", "one-off: closes at (RFC 3339)")
	freezeAdd.Flags().StringVar(&wTZ, "tz", "", "IANA time zone, e.g. Europe/Rome (default UTC)")
	freezeAdd.Flags().BoolVar(&wAllow, "allow", false, "a deploy window (deploys only inside it) instead of a freeze")
	freezeAdd.Flags().StringSliceVar(&wExempt, "exempt", nil, "triggers it does not hold back: manual, push, update, iac, assistant, schedule, rollback")
	var rmConfirm bool
	freezeRm := &cobra.Command{
		Use:   "remove <name|id> --confirm",
		Short: "Remove a window",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			wName = args[0]
			err := editWindows(cmd, rmConfirm, func(ws []apiWindow) ([]apiWindow, error) {
				out := ws[:0]
				for _, w := range ws {
					if w.ID != wName && !strings.EqualFold(w.Name, wName) {
						out = append(out, w)
					}
				}
				if len(out) == len(ws) {
					return nil, &cliError{What: "No window " + wName, Why: "It is not one of this environment's windows (workspace windows are changed on the workspace).", Fix: "List them:", Cmd: "kild freeze list", Code: "not_found"}
				}
				return out, nil
			})
			if err != nil {
				return err
			}
			stdout.step("removed", gOK, wName)
			return nil
		},
	}
	freezeRm.Flags().BoolVar(&rmConfirm, "confirm", false, "confirm removing a freeze (deploys it held back go through)")
	for _, c := range []*cobra.Command{freezeList, freezeAdd, freezeRm} {
		freeze.AddCommand(cli(clientFlags(envFlag(c))))
	}
	root.AddCommand(freeze)

	// ---- schedule ----
	var sTZ, sConflict, sMessage string
	var sDeploy, sDestructive bool
	schedule := &cobra.Command{
		Use:   "schedule <when>",
		Short: "Apply your staged changes later",
		Long: `Schedules your draft of the linked environment. <when> is RFC 3339 (2026-12-19T22:00:00+01:00)
or "2026-12-19 22:00" in --tz (default: this machine's zone). Scheduling again reschedules.
If the environment needs approval, ask for it before the time.`,
		Example: `  kild schedule "2026-12-19 22:00" --tz Europe/Rome --deploy
  kild schedule list
  kild schedule cancel sch_…`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			loc := time.Local
			if sTZ != "" {
				l, err := time.LoadLocation(sTZ)
				if err != nil {
					return &cliError{What: "Unknown time zone " + sTZ, Why: err.Error(), Fix: "Use an IANA name such as", Cmd: "Europe/Rome", Code: "bad_zone"}
				}
				loc = l
			}
			at, err := time.Parse(time.RFC3339, args[0])
			if err != nil {
				if at, err = time.ParseInLocation("2006-01-02 15:04", args[0], loc); err != nil {
					return &cliError{What: "Cannot read the time " + args[0], Why: "It is neither RFC 3339 nor YYYY-MM-DD HH:MM.", Fix: "For example:", Cmd: `kild schedule "2026-12-19 22:00" --tz Europe/Rome`, Code: "bad_time"}
				}
			}
			c, e, _, err := linkedEnv(cmd, envName)
			if err != nil {
				return err
			}
			var out struct {
				ID      string    `json:"id"`
				ApplyAt time.Time `json:"applyAt"`
				Changes int       `json:"changes"`
			}
			body := map[string]any{"applyAt": at, "timeZone": sTZ, "onConflict": sConflict, "deploy": sDeploy, "message": sMessage, "confirmDestructive": sDestructive}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(e.ID)+"/schedules", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("scheduled", gOK, fmt.Sprintf("%s to %s at %s (%s)", plural(out.Changes, "change"), e.Name, out.ApplyAt.In(loc).Format("Mon 2 Jan 15:04"), out.ID))
			return nil
		},
	}
	schedule.Flags().StringVar(&sTZ, "tz", "", "IANA time zone of <when> (default: this machine's)")
	schedule.Flags().StringVar(&sConflict, "on-conflict", "", "rebase | fail when the environment changed meanwhile (default: the environment's policy)")
	schedule.Flags().BoolVar(&sDeploy, "deploy", false, "deploy what changed once applied")
	schedule.Flags().StringVarP(&sMessage, "message", "m", "", "what the changes do")
	schedule.Flags().BoolVar(&sDestructive, "confirm-destructive", false, "confirm changes that delete resources")
	schedList := &cobra.Command{
		Use: "list", Short: "Scheduled changes of the linked environment", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, envName)
			if err != nil {
				return err
			}
			var list []struct {
				ID      string    `json:"id"`
				ApplyAt time.Time `json:"applyAt"`
				Changes int       `json:"changes"`
				State   string    `json:"state"`
				Note    string    `json:"note"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(e.ID)+"/schedules", nil, nil, &list); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(list)
			}
			if len(list) == 0 {
				stdout.step("schedules", gInfo, "none")
			}
			for _, s := range list {
				g, ok := map[string]glyph{"scheduled": gActive, "applied": gOK, "failed": gWarn}[s.State]
				if !ok {
					g = gDone
				}
				stdout.step(s.ID, g, fmt.Sprintf("%s at %s%s%s %s", plural(s.Changes, "change"), s.ApplyAt.Local().Format("Mon 2 Jan 15:04"), stdout.dot(), s.State, s.Note))
			}
			return nil
		},
	}
	schedCancel := &cobra.Command{
		Use: "cancel <schedule id>", Short: "Cancel scheduled changes (the draft stays)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/schedules/"+url.PathEscape(args[0]), nil, nil, nil); err != nil {
				return err
			}
			stdout.step("cancelled", gOK, args[0]+" (your draft is unchanged)")
			return nil
		},
	}
	schedule.AddCommand(cli(clientFlags(envFlag(schedList))), cli(clientFlags(schedCancel)))
	root.AddCommand(cli(clientFlags(envFlag(schedule))))

	// ---- break glass ----
	var bgReason string
	var bgConfirm bool
	breakGlass := &cobra.Command{
		Use:   "break-glass <deployment id> --reason text --confirm",
		Short: "Let a waiting deploy past approvals and freeze windows",
		Long:  "For people listed under the environment's Break glass. Audited and sent to everyone watching the project. Dependencies still apply.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !bgConfirm {
				return &cliError{What: "Confirm breaking glass", Why: "It overrides approvals and freezes, and is audited and announced.", Fix: "Run it again with --confirm:",
					Cmd: fmt.Sprintf("kild break-glass %s --reason %q --confirm", args[0], bgReason), Code: "confirmation_required"}
			}
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/break-glass", nil, map[string]any{"reason": bgReason, "confirm": true}, nil); err != nil {
				return err
			}
			stdout.step("overridden", gOK, args[0]+" is starting; the project was told why")
			return nil
		},
	}
	breakGlass.Flags().StringVar(&bgReason, "reason", "", "why it cannot wait (required)")
	breakGlass.Flags().BoolVar(&bgConfirm, "confirm", false, "confirm the override")
	root.AddCommand(cli(clientFlags(breakGlass)))

	startOrder := &cobra.Command{
		Use: "start-order", Short: "The order the linked environment's services start in (dependsOn)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, envName)
			if err != nil {
				return err
			}
			var out struct {
				Start [][]string `json:"start"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(e.ID)+"/start-order", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			for i, wave := range out.Start {
				stdout.step(fmt.Sprintf("wave %d", i+1), gInfo, strings.Join(wave, ", "))
			}
			return nil
		},
	}
	root.AddCommand(cli(clientFlags(envFlag(startOrder))))
}

// remarshal converts a decoded JSON value into a typed one.
func remarshal(in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
