package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/helpers"
)

func init() {
	var dataDir, domain, bundle string
	var remote, noRunFixes bool
	var groups []string
	var remoteTimeout time.Duration
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check this computer (and with --remote, the server) for problems",
		Long: `Runs the same checks as the setup wizard: OS and architecture, CPU, memory, disk
space for the data directory, cgroup v2, KVM, the init system, firewall, the ingress ports,
the public address and, with --domain, that the domain's DNS points here. Every check
that isn't ok says why and how to fix it; a fix that is a shell command is printed
alone on the next line, so it can be copied as is (or read from --json: .command).
On a terminal, doctor then offers to run the fixes it knows are safe to run here,
one at a time, and checks again; --yes, --json, --no-run-fixes and a pipe only print.

--remote also asks the server for its own report (instance admins only), including
the health of its components. --bundle writes a redacted plain-text file for support.

In user mode (a computer that runs no instance) doctor checks the CLI instead:
its config, each linked instance (reachable, certificate, signed in, token
expiry, version and clock skew) and duplicate kild binaries on PATH. --data
runs the host checks anyway.

Exit code: 0 when everything is ok, 1 when a check failed, 2 when there are only warnings.`,
		Example: `  kild doctor
  kild doctor --domain apps.example.com
  kild doctor --remote
  kild doctor --bundle kild-diagnostics.txt
  kild doctor --json | jq '.local.checks[] | select(.status != "ok")'`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(cmd, dataDir, domain, bundle, remote, groups, remoteTimeout, noRunFixes)
		},
	}
	f := cmd.Flags()
	f.StringVar(&dataDir, "data", defaultDataDir(), "the server's data directory (disk checks, instance.yaml thresholds); env KILD_DATA_DIR")
	f.StringVar(&domain, "domain", "", "also check that this domain and *.domain resolve to this host")
	f.StringVar(&bundle, "bundle", "", "write a redacted diagnostic bundle to this file (the server's, with --remote)")
	f.BoolVar(&remote, "remote", false, "also run the server's doctor (needs a login as an instance admin)")
	f.BoolVar(&noRunFixes, "no-run-fixes", false, "only print fix commands; never offer to run them; env KILD_NO_RUN_FIXES")
	f.StringSliceVar(&groups, "group", nil, "only these check groups: host, network (and components, remote only)")
	f.DurationVar(&remoteTimeout, "remote-timeout", 2*time.Minute, "how long the server's doctor may take; env KILD_REMOTE_TIMEOUT")
	_ = cmd.RegisterFlagCompletionFunc("group", cobra.FixedCompletions([]string{"host", "network", "components"}, cobra.ShellCompDirectiveNoFileComp))
	root.AddCommand(cli(clientFlags(cmd)))
}

func runDoctor(cmd *cobra.Command, dataDir, domain, bundle string, remote bool, groups []string, remoteTimeout time.Duration, noRunFixes bool) error {
	ctx := cmd.Context()
	if !flagJSON {
		stderr.brand("Doctor")
	}
	if !cmd.Flags().Changed("data") && inUserMode() { // this computer is a client: check the CLI and its instances (D185)
		return runUserDoctor(cmd, remote, remoteTimeout)
	}
	file, err := loadFile(filepath.Join(dataDir, "instance.yaml"))
	if err != nil {
		return &cliError{What: "Can't read instance.yaml", Why: err.Error(), Fix: "Fix the file, or point --data at another data directory.", Code: "config_invalid"}
	}
	var localGroups []string
	for _, g := range groups {
		if g != doctor.GroupComponents {
			localGroups = append(localGroups, g)
		}
	}
	cfg := config.NewResolver(nil, file)
	helpers.SetDefault(helpers.New(helpers.Options{Config: cfg, DataDir: dataDir})) // programs named in instance.yaml count too
	runLocal := func(text string) doctor.Report {
		sp := stderr.spin("check", text)
		defer sp.end(gNone, "")
		return doctor.Default().Run(ctx, doctor.Options{DataDir: dataDir, Groups: localGroups, Domain: domain, Limits: doctor.LimitsFrom(cfg), AgentStateDir: agentStateDir(cfg)})
	}
	local := runLocal("Checking this computer…")
	out := map[string]any{"local": local}
	worst := local.Worst()

	var rem *doctor.Report
	var c *apiClient
	if remote {
		if c, err = newClient(cmd, true); err != nil {
			return err
		}
		c.timeout = max(c.timeout, remoteTimeout)
		q := url.Values{}
		if domain != "" {
			q.Set("domain", domain)
		}
		for _, g := range groups {
			q.Add("group", g)
		}
		sp := stderr.spin("check", "Asking "+c.base.Host+" for its report…")
		rem = &doctor.Report{}
		err := c.do(ctx, http.MethodGet, "/v1/admin/doctor", q, nil, rem)
		sp.end(gNone, "")
		if err != nil {
			var ce *cliError
			if errors.As(err, &ce) && ce.Code == "forbidden" {
				ce.Why, ce.Fix = "The server's doctor is for instance admins.", "Sign in as an admin or the owner (kild login "+c.name+"), or run kild doctor on the server itself."
			}
			return err
		}
		out["remote"] = rem
		if w := rem.Worst(); w == doctor.Fail || (w == doctor.Warn && worst == doctor.OK) {
			worst = w
		}
	}
	out["worst"] = worst

	if bundle != "" {
		if err := writeBundle(ctx, c, bundle, local, domain, groups); err != nil {
			return err
		}
		out["bundle"] = bundle
	}
	if flagJSON {
		if err := printJSON(out); err != nil {
			return err
		}
	} else {
		renderReport(stdout, "This computer", local)
		if rem != nil {
			stdout.blank()
			renderReport(stdout, "Server "+c.base.Host, *rem)
		}
		if bundle != "" {
			stdout.blank()
			stdout.step("bundle", gOK, "Wrote "+shortPath(bundle)+stdout.paint(rDim, stdout.dot()+"secrets are redacted; read it before sharing"))
		}
		// Only this computer's fixes: the server's commands are for the server.
		if runtime.GOOS == "linux" && interactive() && !noRunFixes {
			stderr.blank()
			ran, err := offerFixes(ctx, local.Checks, confirm, runFix)
			if err != nil {
				return err
			}
			if ran > 0 {
				local = runLocal("Checking this computer again…")
				stdout.blank()
				renderReport(stdout, "This computer, after the fixes", local)
				worst = local.Worst()
				if rem != nil {
					if w := rem.Worst(); w == doctor.Fail || (w == doctor.Warn && worst == doctor.OK) {
						worst = w
					}
				}
			}
		}
	}
	switch worst {
	case doctor.Fail:
		return exitCode(1)
	case doctor.Warn:
		return exitCode(2)
	}
	return nil
}

// writeBundle writes the server's bundle (with a client) or this computer's.
func writeBundle(ctx context.Context, c *apiClient, file string, local doctor.Report, domain string, groups []string) error {
	var body []byte
	if c == nil {
		body = doctor.Bundle(versionString(), local)
	} else {
		q := url.Values{}
		if domain != "" {
			q.Set("domain", domain)
		}
		for _, g := range groups {
			q.Add("group", g)
		}
		ctx, cancel := context.WithTimeout(ctx, c.timeout)
		defer cancel()
		req, err := c.newRequest(ctx, http.MethodGet, "/v1/admin/doctor/bundle", q, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "text/plain, application/problem+json")
		sp := stderr.spin("bundle", "Downloading the server's bundle…")
		res, err := c.hc.Do(req)
		sp.end(gNone, "")
		if err != nil {
			return c.transportErr(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode >= 400 {
			return c.problemErr(res)
		}
		if body, err = io.ReadAll(res.Body); err != nil {
			return c.transportErr(err)
		}
	}
	if err := os.WriteFile(file, body, 0o600); err != nil {
		return &cliError{What: "Can't write the bundle", Why: err.Error(), Fix: "Pick a writable path:", Cmd: "kild doctor --bundle ~/kild-diagnostics.txt", Code: "bundle_unwritable"}
	}
	return nil
}

// offerFixes asks, one check at a time, to run the fix commands the checks
// mark as runnable here (doctor.Offer), showing each command first; a failed
// one says its exit code and the run goes on. It returns how many succeeded.
func offerFixes(ctx context.Context, checks []doctor.Check, ask func(label, title string, def bool) (bool, error), run func(context.Context, string) (int, error)) (int, error) {
	ran := 0
	for _, c := range checks {
		if c.Offer == doctor.OfferNone || c.Command == "" || (c.Status != doctor.Warn && c.Status != doctor.Fail) {
			continue
		}
		stderr.printf("%s   %s\n", stderr.label(""), stderr.paint(rAccent, c.Command))
		yes, err := ask("fix", "Run the fix for "+c.Title+" now?", c.Offer == doctor.OfferYes)
		if err != nil {
			return ran, err
		}
		if !yes {
			continue
		}
		code, err := run(ctx, c.Command)
		switch {
		case err != nil:
			stderr.step("fix", gWarn, "Couldn't start it: "+err.Error()+". Run it yourself (the command is above).")
		case code != 0:
			stderr.step("fix", gWarn, fmt.Sprintf("It failed (exit %d). Fix what it printed, then run it yourself (the command is above).", code))
		default:
			stderr.step("fix", gOK, "Done (exit 0)")
			ran++
		}
	}
	return ran, nil
}

// runFix runs a fix command on the terminal, so sudo can ask for a password.
// As root there may be no sudo, so "sudo" then just runs the command.
func runFix(ctx context.Context, command string) (int, error) {
	if os.Geteuid() == 0 {
		command = `sudo() { command "$@"; }; ` + command
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", command) //nolint:gosec // a doctor check's own fix, shown and confirmed first
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 0, err
}

var statusGlyph = map[doctor.Status]glyph{doctor.OK: gOK, doctor.Warn: gWarn, doctor.Fail: gFail, doctor.Skip: gInfo}

var groupLabel = map[string]string{doctor.GroupHost: "host", doctor.GroupNetwork: "net", doctor.GroupComponents: "comp"}

// renderReport prints one check per row (glyph, title, value) and why/fix for the rest.
func renderReport(t *tw, title string, r doctor.Report) {
	t.printf("%s\n", t.paint(rBold, title))
	w := 0
	for _, c := range r.Checks {
		w = max(w, ansi.StringWidth(c.Title))
	}
	w = min(w, t.width/2)
	n := map[doctor.Status]int{}
	for _, c := range r.Checks {
		n[c.Status]++
		val := c.Value
		if c.Status == doctor.Skip {
			val = firstNonEmpty(val, "skipped")
		}
		pad := max(w-ansi.StringWidth(c.Title), 0) + 2
		t.step(groupLabel[c.Group], statusGlyph[c.Status], c.Title+strings.Repeat(" ", pad)+t.paint(rDim, val))
		for _, p := range c.Parts {
			g := gOK
			if !p.Works {
				g = statusGlyph[doctor.Skip]
			}
			t.step("", g, p.Title)
			if p.Detail != "" {
				t.note("", p.Detail)
			}
		}
		if c.Status == doctor.Warn || c.Status == doctor.Fail {
			if c.Detail != "" {
				t.step("why", gNone, c.Detail)
			}
			lbl := "fix"
			if c.Fix != "" {
				t.step(lbl, gNone, c.Fix)
				lbl = ""
			}
			if c.Command != "" {
				t.printf("%s   %s\n", t.label(lbl), t.paint(rAccent, c.Command)) // its own line, never wrapped: copyable as is
			}
		}
	}
	summary := fmt.Sprintf("%d ok", n[doctor.OK])
	if n[doctor.Warn] > 0 {
		summary += t.dot() + plural(n[doctor.Warn], "warning")
	}
	if n[doctor.Fail] > 0 {
		summary += t.dot() + fmt.Sprintf("%d failed", n[doctor.Fail])
	}
	if n[doctor.Skip] > 0 {
		summary += t.dot() + fmt.Sprintf("%d skipped", n[doctor.Skip])
	}
	g := map[doctor.Status]glyph{doctor.OK: gOK, doctor.Warn: gWarn, doctor.Fail: gFail}[r.Worst()]
	t.step("", g, t.paint(rBold, summary))
}

// runUserDoctor prints the user-mode report (cli_doctor_user.go) and, with
// --remote, the target instance's own.
func runUserDoctor(cmd *cobra.Command, remote bool, remoteTimeout time.Duration) error {
	ctx := cmd.Context()
	sp := stderr.spin("check", "Checking this CLI and its instances…")
	local := userDoctor(ctx)
	sp.end(gNone, "")
	out := map[string]any{"cli": local}
	worst := local.Worst()
	var rem *doctor.Report
	var c *apiClient
	if remote {
		var err error
		if c, err = newClient(cmd, true); err != nil {
			return err
		}
		c.timeout = max(c.timeout, remoteTimeout)
		sp := stderr.spin("check", "Asking "+c.base.Host+" for its report…")
		rem = &doctor.Report{}
		err = c.do(ctx, http.MethodGet, "/v1/admin/doctor", nil, nil, rem)
		sp.end(gNone, "")
		if err != nil {
			return err
		}
		out["remote"] = rem
		if w := rem.Worst(); w == doctor.Fail || (w == doctor.Warn && worst == doctor.OK) {
			worst = w
		}
	}
	out["worst"] = worst
	if flagJSON {
		if err := printJSON(out); err != nil {
			return err
		}
	} else {
		renderReport(stdout, "This CLI", local)
		if rem != nil {
			stdout.blank()
			renderReport(stdout, "Instance "+firstNonEmpty(c.name, c.base.Host), *rem)
		}
		if runtime.GOOS != "windows" && interactive() {
			if ran, err := offerFixes(ctx, local.Checks, confirm, runFix); err != nil {
				return err
			} else if ran > 0 {
				local = userDoctor(ctx)
				stdout.blank()
				renderReport(stdout, "This CLI, after the fixes", local)
				worst = local.Worst()
			}
		}
	}
	switch worst {
	case doctor.Fail:
		return exitCode(1)
	case doctor.Warn:
		return exitCode(2)
	}
	return nil
}
