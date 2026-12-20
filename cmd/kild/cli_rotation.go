package main

// kild rotation: secret rotation, the ages of sealed variables and their
// schedules (core/api ops_rotation.go, D205).

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cliRotationRun struct {
	ID         string     `json:"id"`
	Owner      string     `json:"owner"`
	OwnerName  string     `json:"ownerName"`
	Name       string     `json:"name"`
	Rotator    string     `json:"rotator"`
	Trigger    string     `json:"trigger"`
	State      string     `json:"state"`
	Step       string     `json:"step"`
	Waiting    string     `json:"waiting"`
	Error      string     `json:"error"`
	Warnings   []string   `json:"warnings"`
	Strategy   string     `json:"strategy"`
	Login      string     `json:"login"`
	NewLogin   string     `json:"newLogin"`
	Waves      [][]string `json:"waves"`
	Wave       int        `json:"wave"`
	GraceUntil time.Time  `json:"graceUntil"`
	OldUsers   []string   `json:"oldUsers"`
	Steps      []struct {
		Step    string    `json:"step"`
		State   string    `json:"state"`
		Message string    `json:"message"`
		At      time.Time `json:"at"`
	} `json:"steps"`
	CreatedAt  time.Time  `json:"createdAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

type cliSecret struct {
	Owner     string `json:"owner"`
	OwnerName string `json:"ownerName"`
	Name      string `json:"name"`
	AgeDays   int    `json:"ageDays"`
	AtLeast   bool   `json:"atLeast"`
	Warn      bool   `json:"warn"`
	Rotation  *struct {
		Rotator   string `json:"rotator"`
		EveryDays int    `json:"everyDays"`
	} `json:"rotation"`
	NextDue  *time.Time      `json:"nextDue"`
	Deferred string          `json:"deferred"`
	Active   *cliRotationRun `json:"active"`
	Last     *cliRotationRun `json:"last"`
}

func runGlyph(state string) glyph {
	switch state {
	case "succeeded":
		return gOK
	case "running", "waiting":
		return gActive
	case "cancelled":
		return gCancel
	}
	return gFail
}

func printRun(r cliRotationRun) {
	what := r.State + " at " + r.Step
	if r.FinishedAt != nil {
		what = r.State + " " + ago(*r.FinishedAt)
	}
	stdout.step(r.OwnerName+" "+r.Name, runGlyph(r.State), what+stdout.dot()+r.Rotator+stdout.dot()+r.ID)
	if r.Waiting != "" {
		stdout.step("", gWarn, r.Waiting)
	}
	if r.Error != "" {
		stdout.step("", gFail, r.Error)
	}
	for _, w := range r.Warnings {
		stdout.step("", gWarn, w)
	}
}

// rotationVar resolves the variable's owner: --service, or the environment's shared variables.
func rotationVar(cmd *cobra.Command, service string, tail string) (*scope, string, url.Values, error) {
	s, err := newScope(cmd)
	if err != nil {
		return nil, "", nil, err
	}
	q := url.Values{}
	var e apiEnv
	if service != "" {
		var r treeRes
		if _, e, r, err = s.service(service); err != nil {
			return nil, "", nil, err
		}
		q.Set("resource", r.ID)
	} else if _, e, err = s.env(""); err != nil {
		return nil, "", nil, err
	}
	return s, envPath(e.ID, tail), q, nil
}

func init() {
	rotCmd := &cobra.Command{
		Use:   "rotation [service]",
		Short: "Sealed variables: their age, rotation schedule and last rotation",
		Long: "Lists the sealed variables of the environment (or of one service) with how long each has had its value, " +
			"its rotation schedule and the last rotation. Variables older than secrets.age.warn without a schedule are flagged.",
		Example: `  kild rotation
  kild rotation now POSTGRES_PASSWORD --service postgres
  kild rotation set API_TOKEN --service api --rotator hook --hook https://vault.example.com/rotate --every 90
  kild rotation history POSTGRES_PASSWORD --service postgres
  kild rotation cancel rot_01J…`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env("")
			if err != nil {
				return err
			}
			var out []cliSecret
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/secrets"), nil, nil, &out); err != nil {
				return err
			}
			if len(args) == 1 {
				kept := out[:0]
				for _, x := range out {
					if strings.EqualFold(x.OwnerName, args[0]) || x.Owner == args[0] {
						kept = append(kept, x)
					}
				}
				out = kept
			}
			if flagJSON {
				return printJSON(out)
			}
			if len(out) == 0 {
				stdout.step("rotation", gInfo, "No sealed variables here. Seal one in its service's Variables tab.")
			}
			for _, x := range out {
				age := plural(x.AgeDays, "day") + " old"
				if x.AtLeast {
					age = "at least " + age
				}
				g, line := gOK, age
				if x.Warn {
					g = gWarn
				}
				switch {
				case x.Rotation != nil && x.Rotation.EveryDays > 0:
					line += stdout.dot() + x.Rotation.Rotator + " every " + plural(x.Rotation.EveryDays, "day")
					if x.NextDue != nil {
						line += ", next " + x.NextDue.Local().Format("Jan 2")
					}
				case x.Warn:
					line += stdout.dot() + "no schedule: kild rotation set " + x.Name + " --every 90"
				}
				if x.Deferred != "" {
					line += stdout.dot() + "deferred: " + x.Deferred
				}
				if x.Active != nil {
					g, line = gInfo, line+stdout.dot()+"rotating ("+x.Active.Step+", "+x.Active.ID+")"
				}
				stdout.step(x.OwnerName+" "+x.Name, g, line)
			}
			return nil
		}}
	envRefFlags(rotCmd)

	var service, rotator string
	now := &cobra.Command{Use: "now <VARIABLE>", Short: "Rotate a sealed variable now (asks first; --yes for scripts)",
		Long: "Makes a new value, switches it, redeploys every service using it in dependency order, and retires the old value after rotation.grace. " +
			"A failure before the switch changes nothing; after it, the old value is put back. Needs edit and deploy rights.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, path, q, err := rotationVar(cmd, service, "/variables/"+url.PathEscape(args[0])+"/rotate")
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Rotate "+args[0]+"?", "Every service using it is redeployed; the old value stops working after the grace period.", "kild rotation now "+args[0])
			if err != nil || !ok {
				return err
			}
			var r cliRotationRun
			if err := s.c.do(cmd.Context(), http.MethodPost, path, q, map[string]any{"confirm": true, "rotator": rotator}, &r); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(r)
			}
			printRun(r)
			stdout.note("", "Follow it: kild rotation show "+r.ID+stdout.dot()+"Cancel: kild rotation cancel "+r.ID)
			return nil
		}}
	now.Flags().StringVar(&rotator, "rotator", "", "random, database or hook, when the variable has no settings yet (default random)")

	var limit int
	history := &cobra.Command{Use: "history <VARIABLE>", Short: "A variable's rotations, newest first", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, path, q, err := rotationVar(cmd, service, "/variables/"+url.PathEscape(args[0])+"/rotations")
			if err != nil {
				return err
			}
			q.Set("limit", strconv.Itoa(limit))
			var out []cliRotationRun
			if err := s.c.do(cmd.Context(), http.MethodGet, path, q, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if len(out) == 0 {
				stdout.step(args[0], gInfo, "Never rotated. Rotate it: kild rotation now "+args[0])
			}
			for _, r := range out {
				printRun(r)
			}
			return nil
		}}
	history.Flags().IntVar(&limit, "limit", 20, "how many")

	var every, length int
	var database, userVar, hook string
	var newSecret bool
	set := &cobra.Command{Use: "set <VARIABLE>", Short: "Stage how a sealed variable rotates and how often (apply the changeset to take effect)",
		Example: `  kild rotation set POSTGRES_PASSWORD --service postgres --rotator database --every 90
  kild rotation set API_TOKEN --service api --rotator hook --hook fn:fn_01J… --new-secret`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rotator == "" {
				return &cliError{What: "How is a new value made?", Why: "--rotator is required.", Fix: "Pick random, database or hook, for example:", Cmd: "kild rotation set " + args[0] + " --rotator random --every 90", Code: "usage"}
			}
			s, path, q, err := rotationVar(cmd, service, "/variables/"+url.PathEscape(args[0])+"/rotation")
			if err != nil {
				return err
			}
			body := map[string]any{"rotator": rotator, "everyDays": every, "length": length, "database": database, "userVar": userVar, "hook": hook, "regenerateSecret": newSecret}
			var out struct {
				ChangesetID string `json:"changesetId"`
				HookSecret  string `json:"hookSecret"`
			}
			if err := s.c.do(cmd.Context(), http.MethodPut, path, q, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step(args[0], gOK, "staged"+stdout.dot()+"apply it: kild apply")
			if out.HookSecret != "" {
				stdout.step("", gWarn, "The hook's signing secret, shown this once: verify requests with it (Standard Webhooks)")
				bigLine(out.HookSecret)
			}
			return nil
		}}
	sf := set.Flags()
	sf.StringVar(&rotator, "rotator", "", "random, database or hook")
	sf.IntVar(&every, "every", 0, "rotate every this many days (0: only when asked)")
	sf.IntVar(&length, "length", 0, "password length, 16 to 256 (default: rotation.password.length)")
	sf.StringVar(&database, "database", "", "database: the database resource id (default: the variable's own)")
	sf.StringVar(&userVar, "user-var", "", "database: the variable holding the login (default: the name with PASSWORD changed to USER)")
	sf.StringVar(&hook, "hook", "", "hook: an https URL, or fn:<function id>")
	sf.BoolVar(&newSecret, "new-secret", false, "hook: make a new signing secret")

	unset := &cobra.Command{Use: "unset <VARIABLE>", Short: "Stage removing a variable's rotation settings (asks first)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, path, q, err := rotationVar(cmd, service, "/variables/"+url.PathEscape(args[0])+"/rotation")
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Remove "+args[0]+"'s rotation settings?", "Its schedule stops and a hook's signing secret is dropped once applied.", "kild rotation unset "+args[0])
			if err != nil || !ok {
				return err
			}
			q.Set("confirm", "true")
			if err := s.c.do(cmd.Context(), http.MethodDelete, path, q, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "removal staged"+stdout.dot()+"apply it: kild apply")
			return nil
		}}

	for _, c := range []*cobra.Command{now, history, set, unset} {
		c.Flags().StringVarP(&service, "service", "s", "", "the service or database it belongs to (default: a shared variable)")
		_ = c.RegisterFlagCompletionFunc("service", completeServices)
	}

	show := &cobra.Command{Use: "show <rotation id>", Short: "One rotation and its steps", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var r cliRotationRun
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/rotations/"+url.PathEscape(args[0]), nil, nil, &r); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(r)
			}
			printRun(r)
			for _, st := range r.Steps {
				stdout.step("  "+st.Step, runGlyph(map[string]string{"done": "succeeded", "info": "running", "waiting": "running"}[st.State]), st.Message+stdout.dot()+st.At.Local().Format("15:04:05"))
			}
			if r.Strategy != "" {
				stdout.note("", fmt.Sprintf("Database login: %s → %s (%s)", r.Login, r.NewLogin, r.Strategy))
			}
			return nil
		}}

	cancel := &cobra.Command{Use: "cancel <rotation id>", Short: "Cancel a running rotation (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Cancel "+args[0]+"?", "Before the switch nothing changes; during the redeploy the old value is put back; after it, the old value just stays valid.", "kild rotation cancel "+args[0])
			if err != nil || !ok {
				return err
			}
			var r cliRotationRun
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/rotations/"+url.PathEscape(args[0])+"/cancel", nil, map[string]any{"confirm": true}, &r); err != nil {
				return err
			}
			printRun(r)
			return nil
		}}

	for _, c := range []*cobra.Command{now, history, set, unset, show, cancel} {
		rotCmd.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(rotCmd)))
}
