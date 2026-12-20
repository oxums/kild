package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/initsys"
	upd "github.com/lu2000luk/kild/core/update"
)

// `kild update`: self-update with rollback (core/update). Researched designs,
// cited in core/update/apply.go and the commit: Tailscale `tailscale update`
// (tracks, --yes, --version), Caddy `caddy upgrade` (download, verify it runs,
// keep a backup of the old binary), k3s (channels served from a URL, servers
// before agents), Sparkle and Chrome (channels, a less stable channel also
// gets newer stable builds, never downgrade on a channel switch), Coolify
// (dashboard button plus a background check interval).

func init() {
	var (
		name    string
		plan    upd.Plan
		request bool
		watch   bool
		pick    = map[string]*bool{"stable": new(bool), "beta": new(bool), "nightly": new(bool)}
	)
	addPlanFlags := func(c *cobra.Command) {
		f := c.Flags()
		f.StringVar(&plan.Version, "version", "", "install this version instead of the newest on the channel")
		f.StringVar(&plan.Channel, "channel", "", "stable, beta or nightly (default: the server's update.channel, else stable)")
		f.StringVar(&plan.File, "file", "", "install from a local kild_<version>_linux_<arch>.tar.gz or binary (offline hosts); SHA256SUMS next to it is checked")
		f.StringVar(&plan.SHA256, "sha256", "", "expected sha256 of --file when no SHA256SUMS sits next to it")
		f.BoolVar(&plan.AllowDowngrade, "allow-downgrade", false, "allow installing an older version (a database copy is taken first)")
		f.BoolVar(&plan.Force, "force", false, "reinstall the same version, or replace a development build")
		f.BoolVar(&plan.DryRun, "dry-run", false, "download and verify, change nothing")
		for _, ch := range []string{"stable", "beta", "nightly"} {
			f.BoolVar(pick[ch], ch, false, "same as --channel "+ch)
		}
		c.MarkFlagsMutuallyExclusive("channel", "stable", "beta", "nightly")
		_ = c.RegisterFlagCompletionFunc("channel", cobra.FixedCompletions([]string{"stable", "beta", "nightly"}, cobra.ShellCompDirectiveNoFileComp))
	}
	runApply := func(cmd *cobra.Command, _ []string) error {
		for ch, on := range pick {
			if *on {
				plan.Channel = ch
			}
		}
		if watch {
			return runUpdateWatch(cmd.Context(), name)
		}
		if inUserMode() && !request { // user mode: the CLI updates itself (cli_selfupdate.go)
			if plan.File != "" {
				return &cliError{What: "--file is for host updates", Why: "In user mode kild update replaces this CLI from the release site.", Fix: "Install a version on purpose:", Cmd: "kild update --version <version>", Code: "usage"}
			}
			return runSelfUpdate(cmd.Context(), selfPlan{Version: plan.Version, Channel: plan.Channel, Force: plan.Force, AllowDowngrade: plan.AllowDowngrade, DryRun: plan.DryRun})
		}
		return runUpdate(cmd.Context(), name, plan, request)
	}

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update kild to the newest release, with automatic rollback",
		Long: `In user mode (see kild mode) this updates the kild CLI itself: it downloads
the newest release for this computer, checks SHA256SUMS (and its cosign
signature when cosign is installed), checks the new binary runs, then swaps it
in and keeps the old one for kild update rollback. Installs made by a package
manager (winget, scoop, Homebrew, apt, dnf) are updated with that manager.
The channel is --channel, else the CLI setting update.channel, else stable.

In instance mode it updates this host's kild (installed by install.sh) in place, as root:

  1. find the newest release on the channel (update.channel: stable, beta, nightly)
  2. download SHA256SUMS, verify its cosign signature (update.signature), then
     download the archive and check its sha256
  3. run the new binary once, then stop the server and copy the database
     (<data>/backups/kild-<version>-<time>.db): the backup point
  4. swap the binary, keeping the old one as kild.previous
  5. start the server and wait for /v1/health to report the new version, then
     restart the agent and watch it stay up (server first, agent second)
  6. any failure after the swap rolls back automatically: the old binary (and, if
     the new server never became healthy, the database copy) is put back

Workloads keep running throughout. Releases come from update.base_url (empty:
GitHub), which root reads only from the environment and the service files
(install.sh --base-url writes it there), never from the dashboard.

An interrupted run (killed, reboot) is finished or undone the next time any
update command runs as root. Settings › Updates in the dashboard does the same
through the <name>-update.service unit.`,
		Example: `  sudo kild update
  sudo kild update --version 0.3.0
  sudo kild update --nightly
  sudo kild update --channel beta --dry-run
  sudo kild update --file ./kild_0.3.0_linux_amd64.tar.gz
  kild update check
  sudo kild update rollback`,
		Args: cobra.NoArgs,
		RunE: runApply,
	}
	cmd.PersistentFlags().StringVar(&name, "name", envOr("KILD_NAME", "kild"), "the install's unit name (install.sh --name); env KILD_NAME")
	addPlanFlags(cmd)

	apply := &cobra.Command{Use: "apply", Short: "Same as kild update (used by the <name>-update.service unit)", Args: cobra.NoArgs, RunE: runApply}
	addPlanFlags(apply)
	apply.Flags().BoolVar(&request, "request", false, "apply the dashboard's request in <data>/update/request.json, if any")
	_ = apply.Flags().MarkHidden("request")
	apply.Flags().BoolVar(&watch, "watch", false, "keep running and apply each dashboard request as it arrives (the <name>-update service under OpenRC, runit and SysVinit)")
	_ = apply.Flags().MarkHidden("watch")

	var channel string
	check := &cobra.Command{Use: "check", Short: "Show whether a newer release is available (no root needed)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if inUserMode() {
				return runSelfCheck(cmd.Context(), channel)
			}
			return runUpdateCheck(cmd.Context(), name, channel)
		}}
	check.Flags().StringVar(&channel, "channel", "", "stable, beta or nightly (default: the server's update.channel, else stable)")

	status := &cobra.Command{Use: "status", Short: "Show the current or last update run and the history", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runUpdateStatus(cmd.Context(), name) }}

	var restoreDB bool
	rollback := &cobra.Command{Use: "rollback", Short: "Go back to the version before the last update (swaps with kild.previous)",
		Long: `Swaps the installed binary with kild.previous, restarts the server and the agent
and checks their health; a second rollback rolls forward again. --restore-db also
puts back the database copy taken before the last update, after copying the
current database aside: changes made since that update are lost.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if inUserMode() {
				return runSelfRollback(cmd.Context())
			}
			return runUpdateRollback(cmd.Context(), name, restoreDB)
		}}
	rollback.Flags().BoolVar(&restoreDB, "restore-db", false, "also restore the database copy taken before the last update (loses later changes)")

	prune := &cobra.Command{Use: "prune", Short: "Delete cached downloads and all but the newest update.backups.keep database copies", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runUpdatePrune(cmd.Context(), name) }}

	for _, c := range []*cobra.Command{apply, check, status, rollback, prune} {
		cmd.AddCommand(cli(c))
	}
	root.AddCommand(cli(cmd))
}

// runUpdateWatch is the <name>-update service under OpenRC, runit and SysVinit
// (D194), where no systemd path unit starts the updater: it waits for the
// dashboard's request and runs `kild update apply --request` for each. The
// run is a child started from the installed path, so after an update the next
// one uses the new binary even though this loop still runs the old one, and
// stopping this service does not kill an update halfway.
func runUpdateWatch(ctx context.Context, name string) error {
	m, err := initsys.ReadMarker(name)
	if err != nil || m.Bin == "" || m.DataDir == "" {
		return &cliError{What: "No install marker for " + name, Why: "The update watcher finds the data directory and the binary in " + filepath.Join(initsys.MarkerDir(), name+".json") + ", which is missing or incomplete.",
			Fix: "Rerun the installer, which writes it:", Cmd: "sh install.sh --name " + name, Code: "not_installed"}
	}
	err = upd.Watch(ctx, m.DataDir, func() {
		c := exec.Command(m.Bin, "update", "apply", "--request", "--name", name) //nolint:gosec // the installed kild, named by the root-owned marker
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if err := c.Run(); err != nil {
			stderr.step("update", gWarn, "The update run ended with an error (it is also shown in the dashboard): "+err.Error())
		}
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// updErr turns an update error into the CLI's what/why/fix layout.
func updErr(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	e := upd.AsError(err)
	return &cliError{What: upperFirst(e.What), Why: upperFirst(e.Why), Fix: upperFirst(e.Fix), Code: string(e.Code), err: err}
}

// openUpdater opens the install and wires progress lines to the terminal.
func openUpdater(ctx context.Context, name string, req *upd.Request) (*upd.Updater, error) {
	u, err := upd.Open(ctx, upd.Host{}, name, req)
	if err != nil {
		return nil, updErr(err)
	}
	seen := 0
	sp := (*spinner)(nil)
	u.OnState = func(st *upd.State) {
		for ; seen < len(st.Log); seen++ {
			l := st.Log[seen]
			if sp != nil {
				sp.end(gNone, "")
				sp = nil
			}
			if flagJSON {
				continue
			}
			g := gOK
			if l.Warn {
				g = gWarn
			}
			stderr.step(string(l.Step), g, l.Msg)
		}
		if st.Progress != nil && st.Progress.Total > 0 && !flagJSON {
			if sp == nil {
				sp = stderr.spin("download", "")
			}
			sp.set(fmt.Sprintf("%.0f%% of %.1f MB", 100*float64(st.Progress.Done)/float64(st.Progress.Total), float64(st.Progress.Total)/(1<<20)))
		}
		if st.Phase != upd.PhaseRunning && sp != nil {
			sp.end(gNone, "")
			sp = nil
		}
	}
	return u, nil
}

func runUpdate(ctx context.Context, name string, plan upd.Plan, fromRequest bool) error {
	if !flagJSON {
		stderr.brand("Update")
	}
	u, err := openUpdater(ctx, name, nil)
	if err != nil {
		return err
	}
	defer u.Close()
	if fromRequest {
		req, err := u.TakeRequest()
		if err != nil {
			return updErr(err)
		}
		if req == nil {
			u.Recover(ctx) // started by the path unit with nothing to do: still finish an interrupted run
			stderr.step("update", gInfo, "No dashboard request is waiting: nothing to do")
			return nil
		}
		plan = upd.Plan{Version: req.Version, RequestedBy: req.RequestedBy, Request: req}
		if req.Action == "rollback" {
			return finishRun(u.Rollback(ctx, req.RestoreDB, req.RequestedBy))
		}
	}
	if plan.Channel == "" {
		plan.Channel = serverChannel(u.In.DataDir)
	}
	if plan.Version == "" && plan.File == "" && !fromRequest && !flagYes && interactive() {
		rel, err := u.Source.Latest(ctx, plan.Channel)
		if err != nil {
			return updErr(err)
		}
		plan.Version = rel.Version
		cur, _ := u.Sys.Version(ctx, u.In.Bin)
		stderr.step("plan", gInfo, fmt.Sprintf("Update kild %s → %s (%s channel) %s database copy first, automatic rollback", strings.SplitN(cur, "+", 2)[0], rel.Version, plan.Channel, stderr.dot()))
		if rel.Notes != "" {
			stderr.panel("What's new in "+rel.Version, notesLines(rel.Notes, 12))
		}
		ok, err := confirm("plan", "Install it now? The dashboard is down for a few seconds; workloads keep running.", true)
		if err != nil || !ok {
			if err == nil {
				stderr.step("plan", gInfo, "Cancelled; nothing was changed")
			}
			return err
		}
	}
	st, err := u.Apply(ctx, plan)
	if upd.IsCode(err, upd.CodeUpToDate) {
		if flagJSON {
			return printJSON(map[string]any{"upToDate": true, "error": upd.AsError(err)})
		}
		stderr.step("done", gOK, upd.AsError(err).What+" (newest on this channel)")
		return nil
	}
	return finishRun(st, err)
}

func finishRun(st *upd.State, err error) error {
	if flagJSON && st != nil {
		_ = printJSON(st)
	}
	if err != nil {
		return updErr(err)
	}
	if !flagJSON && st != nil {
		stderr.blank()
		lines := []string{fmt.Sprintf("kild %s is running.", st.To)}
		if st.Action == "update" {
			lines = append(lines, "Go back if something is off:", stderr.paint(rAccent, "sudo kild update rollback"))
		}
		stderr.panel("Done", lines)
	}
	return nil
}

// serverChannel is the channel the server last checked (its update.channel
// setting lives in the database; the server mirrors it to update/check.json).
func serverChannel(dataDir string) string {
	if ch := os.Getenv(upd.SetChannel.EnvName()); ch != "" {
		return ch
	}
	var c struct{ Channel string }
	if b, err := os.ReadFile(filepath.Join(dataDir, "update", "check.json")); err == nil { //nolint:gosec // advisory file
		_ = json.Unmarshal(b, &c)
	}
	switch c.Channel {
	case "beta", "nightly":
		return c.Channel
	}
	return "stable"
}

func notesLines(md string, maxLines int) []string {
	var out []string
	for l := range strings.SplitSeq(strings.TrimSpace(md), "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(l, "#")); l != "" {
			out = append(out, l)
		}
		if len(out) == maxLines {
			out = append(out, stderr.paint(rDim, "…"))
			break
		}
	}
	return out
}

func runUpdateCheck(ctx context.Context, name, channel string) error {
	if !flagJSON {
		stderr.brand("Update check")
	}
	cur := strings.SplitN(versionString(), "+", 2)[0]
	dataDir := ""
	if runtime.GOOS == "linux" {
		if in, err := upd.Discover(ctx, upd.Host{}, name); err == nil {
			if v, err := (upd.Host{}).Version(ctx, in.Bin); err == nil {
				cur = strings.SplitN(v, "+", 2)[0]
			}
			dataDir = in.DataDir
		}
	}
	if channel == "" {
		channel = serverChannel(dataDir)
	}
	src := upd.NewSource()
	sp := stderr.spin("check", "Asking "+src.DownloadBase()+" for the newest "+channel+" release…")
	rel, err := src.Latest(ctx, channel)
	sp.end(gNone, "")
	if err != nil {
		return updErr(err)
	}
	tv, _ := upd.ParseVersion(rel.Version)
	cv, cok := upd.ParseVersion(cur)
	newer := cok && tv.Compare(cv) > 0
	if flagJSON {
		return printJSON(map[string]any{"current": cur, "channel": channel, "latest": rel, "available": newer})
	}
	switch {
	case !cok:
		stderr.step("check", gWarn, fmt.Sprintf("This is a development build (%s); the newest %s release is %s", cur, channel, rel.Version))
	case newer:
		stderr.step("check", gActive, fmt.Sprintf("kild %s is available (you run %s, %s channel)", rel.Version, cur, channel))
		if rel.Notes != "" {
			stderr.panel("What's new in "+rel.Version, notesLines(rel.Notes, 12))
		}
		stderr.step("next", gNone, stderr.paint(rAccent, "sudo kild update")+stderr.paint(rDim, "   or Settings › Updates in the dashboard"))
	default:
		stderr.step("check", gOK, fmt.Sprintf("kild %s is the newest %s release", cur, channel))
	}
	return nil
}

func runUpdateStatus(ctx context.Context, name string) error {
	var rec upd.Record
	in, err := upd.Discover(ctx, upd.Host{}, name)
	if err != nil {
		return updErr(err)
	}
	b, err := os.ReadFile(filepath.Join(in.WorkDir, "state.json"))
	if err != nil {
		b, err = os.ReadFile(filepath.Join(in.DataDir, "update", "status.json"))
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if flagJSON {
				return printJSON(rec)
			}
			stderr.step("status", gInfo, "No update has run on this host yet")
			return nil
		}
		return &cliError{What: "Can't read the update status", Why: err.Error(), Fix: "Run it as root:", Cmd: "sudo kild update status", Code: "permission_denied"}
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return &cliError{What: "The update status file is damaged", Why: err.Error(), Fix: "It is rewritten by the next update.", Code: "io"}
	}
	if flagJSON {
		return printJSON(rec)
	}
	stderr.brand("Update status")
	if r := rec.Run; r != nil {
		g := map[upd.Phase]glyph{upd.PhaseRunning: gActive, upd.PhaseDone: gOK, upd.PhaseFailed: gFail, upd.PhaseRolledBack: gWarn}[r.Phase]
		stderr.step(r.Action, g, fmt.Sprintf("%s → %s %s %s %s started %s", r.From, r.To, stderr.dot(), r.Phase, stderr.dot(), r.StartedAt.Local().Format(time.DateTime)))
		for _, l := range r.Log {
			lg := gNone
			if l.Warn {
				lg = gWarn
			}
			stderr.step(string(l.Step), lg, stderr.paint(rDim, l.At.Local().Format(time.TimeOnly)+"  ")+l.Msg)
		}
		if r.Error != nil {
			stderr.blank()
			_ = report(updErr(r.Error))
		}
	}
	if len(rec.History) > 1 {
		stderr.blank()
		for _, h := range rec.History[1:min(len(rec.History), 10)] {
			stderr.step("history", gNone, fmt.Sprintf("%s  %s %s → %s  %s", h.StartedAt.Local().Format(time.DateTime), h.Action, h.From, h.To, h.Phase))
		}
	}
	return nil
}

func runUpdateRollback(ctx context.Context, name string, restoreDB bool) error {
	if !flagJSON {
		stderr.brand("Rollback")
	}
	u, err := openUpdater(ctx, name, nil)
	if err != nil {
		return err
	}
	defer u.Close()
	title := "Swap back to the version before the last update?"
	if restoreDB {
		title = "Swap back AND restore the database copy from before the last update? Changes made since are lost (the current database is copied aside first)."
	}
	if ok, err := confirm("plan", title, !restoreDB); err != nil || !ok {
		if err == nil && !flagYes && !interactive() && restoreDB {
			return needInput("Confirmation", "sudo kild update rollback --restore-db --yes")
		}
		return err
	}
	return finishRun(u.Rollback(ctx, restoreDB, ""))
}

func runUpdatePrune(ctx context.Context, name string) error {
	u, err := openUpdater(ctx, name, nil)
	if err != nil {
		return err
	}
	defer u.Close()
	cur, _ := u.Sys.Version(ctx, u.In.Bin)
	prev, _ := u.Sys.Version(ctx, u.In.Previous())
	removed := u.Prune(config.NewResolver(nil, nil), strings.SplitN(cur, "+", 2)[0], strings.SplitN(prev, "+", 2)[0])
	if flagJSON {
		return printJSON(map[string]any{"removed": removed})
	}
	for _, r := range removed {
		stderr.step("prune", gOK, "Removed "+r)
	}
	if len(removed) == 0 {
		stderr.step("prune", gInfo, "Nothing to remove")
	}
	return nil
}
