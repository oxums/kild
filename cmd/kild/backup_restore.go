package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiRestoreStep struct {
	Name       string     `json:"name"`
	State      string     `json:"state"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	Message    string     `json:"message"`
}

type apiRestore struct {
	ID                  string           `json:"id"`
	BackupID            string           `json:"backupId"`
	SourceEnvironmentID string           `json:"sourceEnvironmentId"`
	SourceResourceID    string           `json:"sourceResourceId"`
	TargetEnvironmentID string           `json:"targetEnvironmentId"`
	TargetResourceID    string           `json:"targetResourceId"`
	TargetResourceName  string           `json:"targetResourceName"`
	State               string           `json:"state"`
	Steps               []apiRestoreStep `json:"steps"`
	StagedVolumeID      string           `json:"stagedVolumeId"`
	PreRestoreBackupID  string           `json:"preRestoreBackupId"`
	ChangesetID         string           `json:"changesetId"`
	TargetTime          *time.Time       `json:"targetTime"`
	PreviewUntil        *time.Time       `json:"previewUntil"`
	Error               *apiErr          `json:"error"`
	Resumable           bool             `json:"resumable"`
	CreatedAt           time.Time        `json:"createdAt"`
	UpdatedAt           time.Time        `json:"updatedAt"`
}

func restorePath(id string) string { return "/v1/restores/" + url.PathEscape(id) }

func restoreSettled(state string) bool {
	switch state {
	case "ready", "swapped", "failed", "aborted":
		return true
	}
	return false
}

func stepFinal(state string) bool { return state == "done" || state == "failed" || state == "skipped" }

func stepTook(s apiRestoreStep) string {
	if s.StartedAt == nil || s.FinishedAt == nil {
		return ""
	}
	return dur(s.FinishedAt.Sub(*s.StartedAt).Milliseconds())
}

func stepLine(t *tw, s apiRestoreStep) {
	text := upperFirst(s.Name)
	if d := stepTook(s); d != "" {
		text += t.paint(rDim, t.dot()+d)
	}
	if s.State == "skipped" {
		text += t.paint(rDim, t.dot()+"skipped")
	}
	t.step("step", bglyph(s.State), text)
	if s.Message != "" {
		t.note("", sanitize(s.Message))
	}
}

// followRestore polls a restore until it settles, printing each step as it finishes.
func followRestore(ctx context.Context, c *apiClient, r apiRestore, raw json.RawMessage, poll time.Duration) (apiRestore, json.RawMessage, bool, error) {
	printed := 0
	var sp *spinner
	var spStep string
	stepStart := time.Now()
	render := func() {
		if flagJSON {
			return
		}
		for printed < len(r.Steps) && stepFinal(r.Steps[printed].State) {
			if sp != nil {
				sp.end(gNone, "")
				sp = nil
			}
			stepLine(stderr, r.Steps[printed])
			printed++
		}
		if printed < len(r.Steps) && r.Steps[printed].State == "running" && !restoreSettled(r.State) {
			name := upperFirst(r.Steps[printed].Name)
			if sp == nil || spStep != name {
				if sp != nil {
					sp.end(gNone, "")
				}
				sp, spStep, stepStart = stderr.spin("step", name+"…"), name, time.Now()
			} else {
				sp.set(name + "…" + stderr.dot() + time.Since(stepStart).Round(time.Second).String())
			}
		}
	}
	render()
	for !restoreSettled(r.State) {
		select {
		case <-ctx.Done():
			if sp != nil {
				sp.end(gNone, "")
			}
			stderr.step("step", gInfo, "Stopped following; the restore continues on the server: kild backup restores show "+r.ID)
			return r, raw, true, nil
		case <-time.After(poll):
		}
		var nr apiRestore
		nraw, err := bdo(ctx, c, http.MethodGet, restorePath(r.ID), nil, nil, &nr)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			if sp != nil {
				sp.end(gNone, "")
			}
			return r, raw, false, err
		}
		r, raw = nr, nraw
		render()
	}
	if sp != nil {
		sp.end(gNone, "")
	}
	return r, raw, false, nil
}

// envByID finds an environment (name, project) by id; just the id when it cannot.
func envByID(ctx context.Context, c *apiClient, id string) apiEnv {
	if _, es, err := listProjects(ctx, c); err == nil {
		for _, e := range es {
			if e.ID == id {
				return e
			}
		}
	}
	return apiEnv{ID: id, Name: id}
}

func dashboardURL(c *apiClient, e apiEnv) string {
	if e.ProjectID == "" {
		return c.base.String()
	}
	return c.base.String() + "/p/" + url.PathEscape(e.ProjectID) + "/e/" + url.PathEscape(e.ID)
}

// finishRestore reports a settled restore and swaps it in when asked.
func finishRestore(ctx context.Context, c *apiClient, r apiRestore, raw json.RawMessage, env apiEnv, swap bool) error {
	switch r.State {
	case "failed":
		if flagJSON {
			_ = printRaw(raw)
		}
		if r.Resumable && !flagJSON {
			stderr.step("restore", gInfo, "Fix the cause, then resume where it stopped: kild backup restores resume "+r.ID)
		}
		return r.Error.cli("The restore failed", "See where it stopped:", "kild backup restores show "+r.ID)
	case "aborted":
		if flagJSON {
			_ = printRaw(raw)
		}
		again := "kild backup restore " + r.BackupID + " --to-env " + env.Name
		if r.TargetTime != nil {
			again = "kild backup restore <database> --to " + r.TargetTime.Local().Format(time.RFC3339Nano)
		}
		return &cliError{What: "The restore was aborted", Why: "Someone aborted it, or the server gave up; the staged copy was discarded and live data is untouched.",
			Fix: "Start it again:", Cmd: again, Code: "restore_aborted"}
	case "swapped":
		if flagJSON {
			return printRaw(raw)
		}
		text := "Already swapped in"
		if r.ChangesetID != "" { // none for a high-availability group
			text += stderr.paint(rDim, stderr.dot()+"changeset "+r.ChangesetID)
		}
		stderr.step("restore", gOK, text)
		return nil
	}
	if r.PreviewUntil != nil && !flagJSON {
		stderr.step("copy", gInfo, "The restored copy runs until "+localMoment(*r.PreviewUntil)+", so you can look at it before you swap: "+dashboardURL(c, env))
	}
	if swap {
		return swapRestore(ctx, c, r, env)
	}
	if flagJSON {
		return printRaw(raw)
	}
	stderr.step("restore", gOK, "Ready: "+r.TargetResourceName+" restored into a staged copy"+stderr.paint(rDim, stderr.dot()+"live data untouched"+stderr.dot()+r.ID))
	stderr.blank()
	stderr.panel("Next steps", stderr.cmdRows([][2]string{
		{"kild backup restores swap " + r.ID, "put it live (a changeset you review and deploy; a high-availability group restarts at once)"},
		{"kild backup restores abort " + r.ID, "discard the staged copy"},
	}))
	return nil
}

// swapRestore asks for the target's name (unless --yes) and swaps the staged copy in.
func swapRestore(ctx context.Context, c *apiClient, r apiRestore, env apiEnv) error {
	name := r.TargetResourceName
	if !flagYes {
		v, err := envView(ctx, c, env.ID)
		if err != nil {
			return err
		}
		when := "once you deploy the changeset"
		if slices.ContainsFunc(v.Resources, func(x apiResource) bool {
			return x.ID == r.TargetResourceID && x.HA != nil && x.HA.Part == "database"
		}) {
			when = "at once: it is a high-availability group, which restarts from the copy, and there is no changeset to review"
		}
		if !interactive() {
			return &cliError{What: "Swapping needs confirmation", Why: "It replaces " + name + "'s data in " + env.Name + " " + when + ". Prompts are off (no TTY, or --json).",
				Fix: "Confirm with --yes:", Cmd: "kild backup restores swap " + r.ID + " --yes", Code: "confirmation_required"}
		}
		stderr.step("swap", gWarn, "Swapping makes the restored copy "+name+"'s data in "+env.Name+" "+when+".")
		var typed string
		err = ask("swap", "Type "+name+" to confirm", name, &typed, false, func(s string) error {
			if strings.TrimSpace(s) != name {
				return errors.New("type " + name + " exactly")
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	var out struct {
		Restore     apiRestore `json:"restore"`
		ChangesetID string     `json:"changesetId"`
	}
	raw, err := bdo(ctx, c, http.MethodPost, restorePath(r.ID)+"/swap", nil, map[string]string{"confirm": name}, &out)
	if err != nil {
		return err
	}
	if flagJSON {
		return printRaw(raw)
	}
	if out.ChangesetID == "" {
		stderr.step("swap", gOK, "Swapped. The group of "+name+" restarts from the restored copy now.")
		stderr.note("", "Follow it: kild db ha "+name)
		return nil
	}
	stderr.step("swap", gOK, "Swap staged as changeset "+out.ChangesetID+stderr.paint(rDim, stderr.dot()+"nothing is live until you deploy it"))
	stderr.blank()
	stderr.panel("Next steps", stderr.cmdRows([][2]string{
		{dashboardURL(c, env), "review the changeset and deploy it"},
		{"kild status", "watch the deploy"},
	}))
	return nil
}

func printRestore(t *tw, r *apiRestore) {
	t.step("restore", bglyph(r.State), t.paint(rBold, firstNonEmpty(r.TargetResourceName, r.TargetResourceID))+t.paint(rDim, t.dot()+r.State+t.dot()+r.ID))
	t.step("from", gNone, r.BackupID+t.paint(rDim, t.dot()+"started "+ago(r.CreatedAt)))
	if r.TargetTime != nil {
		t.step("moment", gNone, localMoment(*r.TargetTime)+t.paint(rDim, t.dot()+r.TargetTime.UTC().Format(momentFormat)+" UTC"))
	}
	if r.PreviewUntil != nil {
		t.step("copy", gNone, "runs until "+localMoment(*r.PreviewUntil))
	}
	for _, s := range r.Steps {
		if stepFinal(s.State) || s.State == "running" {
			stepLine(t, s)
		} else {
			t.step("step", gInfo, t.paint(rDim, upperFirst(s.Name)))
		}
	}
	if r.PreRestoreBackupID != "" {
		t.step("safety", gNone, "data before the swap: "+r.PreRestoreBackupID)
	}
	if r.ChangesetID != "" {
		t.step("change", gNone, "changeset "+r.ChangesetID)
	}
	if r.Error != nil {
		t.problem("error", r.Error.cli("The restore failed", "", ""))
		if r.Resumable {
			t.note("", "Resume it: kild backup restores resume "+r.ID)
		}
	}
}

func completeRestores(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	c := completionClient(cmd)
	l, _ := findLink(".")
	if c == nil || l == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	raw, _, err := listPages(cmd.Context(), c, "/v1/restores", url.Values{"environmentId": {l.EnvironmentID}}, false)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	rs, _ := decodeItems[apiRestore](raw)
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.ID+"\t"+r.TargetResourceName+" · "+r.State+" · "+ago(r.CreatedAt))
	}
	return out, cobra.ShellCompDirectiveNoFileComp | cobra.ShellCompDirectiveKeepOrder
}

func restoreCmd() *cobra.Command {
	var toEnv, res string
	var swap bool
	var poll time.Duration
	var pit restoreToOpts // --to (backup_pitr.go)
	cmd := &cobra.Command{
		Use:   "restore <backup id | database --to <moment>> [--to-env <env>] [--resource <r>] [--swap]",
		Short: "Restore a backup, or a database to a moment, into a staged copy, then optionally swap it in",
		Long: `Restores the backup into a new staged copy next to the target resource (by default
the backup's own resource, in --to-env or the backup's environment) and checks it.
Live data is untouched until a swap: --swap (or kild backup restores swap later)
turns the staged copy into a changeset you review and deploy. Swapping asks you to
type the resource's name, unless --yes.

With --to, name the database instead of a backup: it goes back to that moment, when
point-in-time recovery is on (kild backup pitr). Times are in your time zone unless
they have an offset: "2026-12-21 14:02", 14:02, "5m ago", 2026-12-21T14:02:00+01:00.`,
		Example: `  kild backup restore bak_01j… --to-env staging
  kild backup restore db --to "2026-12-21 14:02"
  kild backup restore bak_01j… --to-env production --swap
  kild backup restore bak_01j… --to-env staging --resource db-copy --swap --yes`,
		Args: cobra.ExactArgs(1),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, typed string) ([]string, cobra.ShellCompDirective) {
			if pit.at != "" {
				return completeServices(cmd, args, typed)
			}
			return completeBackups(cmd, args, typed)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("to") {
				pit.toEnv, pit.res, pit.swap, pit.poll = toEnv, res, swap, poll
				return restoreTo(cmd, args[0], pit)
			}
			if pit.chain != "" {
				return &cliError{What: "--archive needs --to", Why: "It says which archive holds the moment.", Fix: "Name the database and the moment:", Cmd: "kild backup restore <database> --to \"5m ago\" --archive " + pit.chain, Code: "usage"}
			}
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var b apiBackup
			if _, err := bdo(ctx, c, http.MethodGet, backupPath(args[0]), nil, nil, &b); err != nil {
				return err
			}
			if b.State != "succeeded" {
				return &cliError{What: "This backup can't be restored", Why: "It is " + b.State + "; only a succeeded backup holds data.", Fix: "Pick a succeeded one:", Cmd: "kild backup list " + b.name() + " --state succeeded", Code: "backup_not_ready"}
			}
			l, _ := findLink(".")
			var env apiEnv
			if toEnv != "" {
				env, err = findEnv(ctx, c, l, toEnv)
			} else {
				env, err = findEnv(ctx, c, nil, b.EnvironmentID)
			}
			if err != nil {
				return err
			}
			v, err := envView(ctx, c, env.ID)
			if err != nil {
				return err
			}
			r, err := match("resource", firstNonEmpty(res, b.ResourceID), v.Resources, func(r apiResource) string { return r.ID }, resName)
			if err != nil {
				var ce *cliError
				if res == "" && errors.As(err, &ce) {
					ce.What = fmt.Sprintf("%s has no %s to restore into", env.Name, b.name())
					ce.Fix, ce.Cmd = "Pick the resource to restore into:", "kild backup restore "+b.ID+" --to-env "+env.Name+" --resource <name>"
				}
				return err
			}
			if !flagJSON {
				stderr.brand("Restore " + b.name())
				stderr.step("from", gInfo, b.ID+stderr.paint(rDim, stderr.dot()+ago(b.CreatedAt)+stderr.dot()+hbytes(b.SizeBytes)))
				stderr.step("into", gInfo, env.Name+" / "+resName(r)+stderr.paint(rDim, stderr.dot()+"a staged copy; live data untouched"))
			}
			var rs apiRestore
			raw, err := bdo(ctx, c, http.MethodPost, "/v1/restores", nil, map[string]string{"backupId": b.ID, "targetEnvironmentId": env.ID, "targetResourceId": r.ID}, &rs)
			if err != nil {
				return err
			}
			rs, raw, stopped, err := followRestore(ctx, c, rs, raw, poll)
			if err != nil || stopped {
				return err
			}
			return finishRestore(ctx, c, rs, raw, env, swap)
		},
	}
	f := cmd.Flags()
	f.StringVar(&pit.at, "to", "", "restore a database to this moment, such as \"2026-12-21 14:02\" or \"5m ago\"")
	f.StringVar(&pit.chain, "archive", "", "with --to: which archive (chainId), when the moment exists in two (default: the newest)")
	f.StringVar(&pit.env, "env", "", "with --to: the database's environment, name or id (default: the linked one); env KILD_ENV")
	_ = cmd.RegisterFlagCompletionFunc("env", completeEnvs)
	f.StringVar(&toEnv, "to-env", "", "environment to restore into, name or id (default: the backup's)")
	f.StringVar(&res, "resource", "", "resource to restore into, name or id (default: the backup's own)")
	f.BoolVar(&swap, "swap", false, "when ready, swap the staged copy in (asks you to type the name unless --yes)")
	f.DurationVar(&poll, "poll", time.Second, "how often progress is checked; env KILD_POLL")
	_ = cmd.RegisterFlagCompletionFunc("to-env", completeEnvs)
	_ = cmd.RegisterFlagCompletionFunc("resource", completeServices)
	return cli(clientFlags(cmd))
}

func restoresCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "restores",
		Short: "List and manage staged restores (show, swap, resume, abort)",
	}
	var env string
	var all bool
	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List restores in the linked environment (or --env)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := backupScope(cmd, env, "", false, false)
			if err != nil {
				return err
			}
			raw, next, err := listPages(cmd.Context(), s.c, "/v1/restores", url.Values{"environmentId": {s.env.ID}}, all)
			if err != nil {
				return err
			}
			if flagJSON {
				return printList(raw, next)
			}
			rs, err := decodeItems[apiRestore](raw)
			if err != nil {
				return err
			}
			if len(rs) == 0 {
				stdout.step("restore", gInfo, "No restores in "+s.env.Name+".")
				return nil
			}
			rows := make([][]string, len(rs))
			gl := make([]glyph, len(rs))
			for i, r := range rs {
				step := ""
				for _, st := range r.Steps {
					if !stepFinal(st.State) {
						step = st.Name
						break
					}
				}
				if r.Resumable {
					step = firstNonEmpty(step, "resumable")
				}
				rows[i], gl[i] = []string{r.ID, firstNonEmpty(r.TargetResourceName, r.TargetResourceID), r.State, r.BackupID, ago(r.CreatedAt), step}, bglyph(r.State)
			}
			btable(stdout, []string{"ID", "INTO", "STATE", "BACKUP", "STARTED", ""}, rows, gl, 2)
			return nil
		},
	}
	list.Flags().StringVar(&env, "env", "", "environment name or id (default: the linked one); env KILD_ENV")
	list.Flags().BoolVar(&all, "all", false, "list every restore (follow every page)")
	_ = list.RegisterFlagCompletionFunc("env", completeEnvs)

	get := func(cmd *cobra.Command, id string) (*apiClient, apiRestore, json.RawMessage, error) {
		c, err := newClient(cmd, true)
		if err != nil {
			return nil, apiRestore{}, nil, err
		}
		var r apiRestore
		raw, err := bdo(cmd.Context(), c, http.MethodGet, restorePath(id), nil, nil, &r)
		return c, r, raw, err
	}

	show := &cobra.Command{
		Use:               "show <id>",
		Short:             "Show a restore and its steps",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRestores,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, r, raw, err := get(cmd, args[0])
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			printRestore(stdout, &r)
			return nil
		},
	}

	var follow bool
	logs := &cobra.Command{
		Use:               "logs <id>",
		Short:             "Print a restore's output, or follow it live",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRestores,
		RunE:              func(cmd *cobra.Command, args []string) error { return printLogs(cmd, restorePath(args[0]), follow) },
	}
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "keep streaming until the restore ends")

	swap := &cobra.Command{
		Use:               "swap <id>",
		Short:             "Swap a ready restore in (asks you to type the resource name unless --yes)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRestores,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, r, raw, err := get(cmd, args[0])
			if err != nil {
				return err
			}
			if r.State != "ready" {
				return finishRestore(cmd.Context(), c, r, raw, envByID(cmd.Context(), c, r.TargetEnvironmentID), false)
			}
			return swapRestore(cmd.Context(), c, r, envByID(cmd.Context(), c, r.TargetEnvironmentID))
		},
	}

	var poll time.Duration
	var rswap bool
	resume := &cobra.Command{
		Use:               "resume <id>",
		Short:             "Resume a failed restore where it stopped",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRestores,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var r apiRestore
			raw, err := bdo(ctx, c, http.MethodPost, restorePath(args[0])+"/resume", nil, nil, &r)
			if err != nil {
				return err
			}
			r, raw, stopped, err := followRestore(ctx, c, r, raw, poll)
			if err != nil || stopped {
				return err
			}
			return finishRestore(ctx, c, r, raw, envByID(ctx, c, r.TargetEnvironmentID), rswap)
		},
	}
	resume.Flags().DurationVar(&poll, "poll", time.Second, "how often progress is checked; env KILD_POLL")
	resume.Flags().BoolVar(&rswap, "swap", false, "when ready, swap the staged copy in")

	abort := &cobra.Command{
		Use:               "abort <id>",
		Short:             "Abort a restore and discard its staged copy (asks first)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRestores,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if ok, err := dangerConfirm("abort", "Abort restore "+args[0]+" and discard its staged copy? Live data stays as it is.", "kild backup restores abort "+args[0]); err != nil || !ok {
				return err
			}
			var r apiRestore
			raw, err := bdo(cmd.Context(), c, http.MethodPost, restorePath(args[0])+"/abort", nil, nil, &r)
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			stderr.step("abort", gOK, "Aborted; the staged copy is discarded"+stderr.paint(rDim, stderr.dot()+r.ID))
			return nil
		},
	}

	for _, c := range []*cobra.Command{list, show, logs, swap, resume, abort} {
		cmd.AddCommand(cli(clientFlags(c)))
	}
	return cmd
}
