package main

// kild scan: image vulnerability scans, ignores, bills of materials and the
// scanner tools (core/api ops_scan.go, D203).

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cliProblem struct {
	What string `json:"what"`
	Why  string `json:"why"`
	Fix  string `json:"fix"`
}

type cliCounts struct {
	Critical, High, Medium, Low, Negligible, Unknown, Fixable, Total int
}

func (c cliCounts) String() string {
	var parts []string
	for _, p := range []struct {
		n int
		s string
	}{{c.Critical, "critical"}, {c.High, "high"}, {c.Medium, "medium"}, {c.Low, "low"}, {c.Negligible, "negligible"}, {c.Unknown, "unknown"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.s))
		}
	}
	if len(parts) == 0 {
		return "no findings"
	}
	return strings.Join(parts, ", ") + fmt.Sprintf(" (%d fixable)", c.Fixable)
}

type cliScan struct {
	Enabled   bool        `json:"enabled"`
	Policy    string      `json:"policy"`
	Severity  string      `json:"severity"`
	State     string      `json:"state"`
	Problem   *cliProblem `json:"problem"`
	Effective cliCounts   `json:"effective"`
	Flagged   int         `json:"flagged"`
	DBStale   bool        `json:"dbStale"`
	Report    *struct {
		Digest    string `json:"digest"`
		Platform  string `json:"platform"`
		Truncated bool   `json:"truncated"`
		Findings  []struct {
			ID       string   `json:"id"`
			Severity string   `json:"severity"`
			Package  string   `json:"package"`
			Version  string   `json:"version"`
			FixedIn  []string `json:"fixedIn"`
		} `json:"findings"`
	} `json:"report"`
	Ignored map[string]any `json:"ignored"`
}

type cliTool struct {
	Name     string      `json:"name"`
	Title    string      `json:"title"`
	State    string      `json:"state"`
	Version  string      `json:"version"`
	Latest   string      `json:"latest"`
	Size     int64       `json:"size"`
	Date     time.Time   `json:"date"`
	Path     string      `json:"path"`
	Problem  *cliProblem `json:"problem"`
	Progress *struct {
		Phase       string `json:"phase"`
		Done, Total int64
	} `json:"progress"`
}

func printScan(s cliScan) {
	g, what := gInfo, s.State
	switch s.State {
	case "done":
		g, what = gOK, s.Effective.String()
		if s.Flagged > 0 {
			g, what = gWarn, fmt.Sprintf("%s%s%d at or above %s (policy %s)", what, stdout.dot(), s.Flagged, s.Severity, s.Policy)
		}
	case "queued", "scanning":
		g = gActive
	case "none", "unavailable", "skipped", "failed", "empty":
		g = gWarn
	}
	stdout.step("scan", g, what)
	if s.Problem != nil {
		stdout.step("", gNone, s.Problem.What+": "+s.Problem.Why)
		if s.Problem.Fix != "" {
			stdout.step("", gNone, "Fix: "+s.Problem.Fix)
		}
	}
	if s.DBStale {
		stdout.step("", gWarn, "The vulnerability database is older than scan.db.max_age_warn")
	}
	if s.Report == nil {
		return
	}
	for _, f := range s.Report.Findings {
		if _, ok := s.Ignored[f.ID]; ok {
			continue
		}
		fix := "no fix"
		if len(f.FixedIn) > 0 {
			fix = "fixed in " + strings.Join(f.FixedIn, ", ")
		}
		stdout.step(f.ID, gNone, fmt.Sprintf("%s%s%s %s%s%s", f.Severity, stdout.dot(), f.Package, f.Version, stdout.dot(), fix))
	}
	if s.Report.Truncated {
		stdout.step("", gInfo, "More findings than scan.report.max_findings: the counts cover them all")
	}
}

func printTool(t cliTool) {
	g, what := gInfo, t.State
	switch t.State {
	case "installed":
		g, what = gOK, t.Version+stdout.dot()+humanBytes(t.Size)
		if !t.Date.IsZero() {
			what += stdout.dot() + t.Date.Local().Format(time.DateOnly)
		}
	case "update":
		g, what = gWarn, "update available: "+t.Version+" → "+t.Latest
	case "downloading":
		g, what = gActive, "downloading"
		if p := t.Progress; p != nil {
			what += " (" + p.Phase
			if p.Total > 0 {
				what += fmt.Sprintf(" %d%%", p.Done*100/p.Total)
			}
			what += ")"
		}
	case "failed":
		g = gFail
		if t.Problem != nil {
			what = "failed: " + t.Problem.What + ": " + t.Problem.Why + ". Fix: " + t.Problem.Fix
		}
	case "missing":
		what = "not installed (kild scan tools download " + t.Name + ")"
	}
	stdout.step(t.Name, g, what)
}

func init() {
	scanCmd := &cobra.Command{Use: "scan", Short: "Image vulnerability scans, ignores, bills of materials and the scanner tools"}

	show := &cobra.Command{Use: "show <deployment>", Short: "A deployment's image scan, findings most severe first", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var s cliScan
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/deployments/"+url.PathEscape(args[0])+"/scan", nil, nil, &s); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(s)
			}
			printScan(s)
			return nil
		}}
	scanCmd.AddCommand(cli(clientFlags(show)))

	run := &cobra.Command{Use: "run <deployment>", Short: "Scan a deployment's image again (a new bill of materials)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var s cliScan
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/scan", nil, nil, &s); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(s)
			}
			stdout.step("scan", gActive, "queued: see it with kild scan show "+args[0])
			return nil
		}}
	scanCmd.AddCommand(cli(clientFlags(run)))

	var format, platform, outFile string
	sbom := &cobra.Command{Use: "sbom <digest>", Short: "Export an image's bill of materials (SPDX, CycloneDX or Syft JSON)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			q := url.Values{"format": {format}}
			if platform != "" {
				q.Set("platform", platform)
			}
			res, err := c.stream(cmd.Context(), "/v1/images/"+url.PathEscape(args[0])+"/sbom", q, "application/json")
			if err != nil {
				return err
			}
			defer func() { _ = res.Body.Close() }()
			var w io.Writer = os.Stdout
			if outFile != "" && outFile != "-" {
				f, err := os.Create(outFile) //nolint:gosec // the user's own path
				if err != nil {
					return err
				}
				defer func() { _ = f.Close() }()
				w = f
			}
			if _, err := io.Copy(w, res.Body); err != nil {
				return err
			}
			if outFile != "" && outFile != "-" {
				stderr.step("sbom", gOK, "wrote "+outFile)
			}
			return nil
		}}
	sbom.Flags().StringVar(&format, "format", "spdx", "spdx, cyclonedx or syft")
	sbom.Flags().StringVar(&platform, "platform", "", "os/arch scanned (default: the first one)")
	sbom.Flags().StringVarP(&outFile, "output", "o", "", "file to write (default: stdout)")
	scanCmd.AddCommand(cli(clientFlags(sbom)))

	var envName string
	project := func(cmd *cobra.Command) (*apiClient, string, error) {
		c, e, _, err := linkedEnv(cmd, envName)
		return c, e.ProjectID, err
	}
	ignores := &cobra.Command{Use: "ignores", Short: "The linked project's ignored vulnerabilities"}
	ignores.PersistentFlags().StringVar(&envName, "env", "", "environment whose project to use (default: the linked one)")
	list := &cobra.Command{Use: "list", Short: "List ignores, expired ones too", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, pid, err := project(cmd)
			if err != nil {
				return err
			}
			var out struct {
				Ignores []struct {
					ID, Vuln, Reason, Note, ByName string
					Expires                        time.Time
				} `json:"ignores"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(pid)+"/scan/ignores", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if len(out.Ignores) == 0 {
				stdout.step("ignores", gOK, "nothing is ignored")
			}
			for _, ig := range out.Ignores {
				g, until := gInfo, "until "+ig.Expires.Local().Format(time.DateOnly)
				if !time.Now().Before(ig.Expires) {
					g, until = gDone, "expired "+ig.Expires.Local().Format(time.DateOnly)
				}
				stdout.step(ig.Vuln, g, strings.ReplaceAll(ig.Reason, "_", " ")+stdout.dot()+until+stdout.dot()+ig.ByName+stdout.dot()+ig.ID)
			}
			return nil
		}}
	var reason, note, expires string
	add := &cobra.Command{Use: "add <vulnerability id>", Short: "Ignore a vulnerability in the project until a date", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, pid, err := project(cmd)
			if err != nil {
				return err
			}
			exp, err := parseExpiry(expires)
			if err != nil {
				return err
			}
			body := map[string]any{"vuln": args[0], "reason": reason, "note": note, "expires": exp}
			var out map[string]any
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(pid)+"/scan/ignores", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step(args[0], gOK, "ignored until "+exp.Local().Format(time.DateOnly))
			return nil
		}}
	add.Flags().StringVar(&reason, "reason", "", "not_used, tolerable_risk, inaccurate, fix_started or no_bandwidth (required)")
	add.Flags().StringVar(&note, "note", "", "why, in at most 280 characters")
	add.Flags().StringVar(&expires, "expires", "90d", "a date (2027-03-01) or a duration in days (90d); at most a year")
	rm := &cobra.Command{Use: "rm <ignore id>", Short: "Stop ignoring (the id from kild scan ignores list)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, pid, err := project(cmd)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/projects/"+url.PathEscape(pid)+"/scan/ignores/"+url.PathEscape(args[0]), nil, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "no longer ignored")
			return nil
		}}
	for _, c := range []*cobra.Command{list, add, rm} {
		ignores.AddCommand(cli(clientFlags(c)))
	}
	scanCmd.AddCommand(ignores)

	tools := &cobra.Command{Use: "tools", Short: "Syft, Grype and the vulnerability database: state, download, remove"}
	toolsList := &cobra.Command{Use: "list", Short: "Each tool's state", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var out struct {
				Enabled bool      `json:"enabled"`
				Tools   []cliTool `json:"tools"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/scan/tools", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			for _, t := range out.Tools {
				printTool(t)
			}
			if !out.Enabled {
				stdout.step("", gInfo, "Scanning is off: kild config set scan.enabled true")
			}
			return nil
		}}
	var all bool
	download := &cobra.Command{Use: "download [syft|grype|db]", Short: "Download or update a tool (--all: every missing or outdated one)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			path := "/v1/scan/tools/download-all"
			if !all {
				if len(args) == 0 {
					return &cliError{What: "Which tool?", Why: "Name one, or download them all.", Fix: "For example:", Cmd: "kild scan tools download --all", Code: "missing_argument"}
				}
				path = "/v1/scan/tools/" + url.PathEscape(args[0]) + "/download"
			}
			if err := c.do(cmd.Context(), http.MethodPost, path, nil, nil, nil); err != nil {
				return err
			}
			stdout.step("tools", gActive, "downloading in the background: follow it with kild scan tools list")
			return nil
		}}
	download.Flags().BoolVar(&all, "all", false, "every missing, failed or outdated tool")
	remove := &cobra.Command{Use: "remove <syft|grype|db>", Short: "Delete a tool's files (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Remove "+args[0]+"?", "Scans show as unavailable until it is downloaded again.", "kild scan tools remove "+args[0])
			if err != nil || !ok {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/scan/tools/"+url.PathEscape(args[0]), nil, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "removed")
			return nil
		}}
	check := &cobra.Command{Use: "check <syft|grype|db>", Short: "Check a tool for updates", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var t cliTool
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/scan/tools/"+url.PathEscape(args[0])+"/check", nil, nil, &t); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(t)
			}
			printTool(t)
			return nil
		}}
	for _, c := range []*cobra.Command{toolsList, download, remove, check} {
		tools.AddCommand(cli(clientFlags(c)))
	}
	scanCmd.AddCommand(tools)
	root.AddCommand(cli(scanCmd))
}

// parseExpiry reads a date (2006-01-02) or a number of days (90d).
func parseExpiry(s string) (time.Time, error) {
	if d, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		if _, err := fmt.Sscanf(d, "%d", &n); err == nil && n > 0 {
			return time.Now().AddDate(0, 0, n), nil
		}
	}
	if t, err := time.ParseInLocation(time.DateOnly, s, time.Local); err == nil {
		return t, nil
	}
	return time.Time{}, &cliError{What: "Not an expiry", Why: fmt.Sprintf("%q is neither a date nor a number of days.", s), Fix: "For example:", Cmd: "--expires 2027-03-01  or  --expires 90d", Code: "bad_expiry"}
}
