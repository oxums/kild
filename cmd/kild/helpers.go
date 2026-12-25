//go:build !usercli

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/helpers"
)

// helpersManager builds a Manager from <data>/instance.yaml and KILD_* env.
// Overrides stored in the server's database are not read: this works offline.
func helpersManager(dataDir, goos, goarch string, progress func(helpers.Progress)) (*helpers.Manager, error) {
	file, err := loadFile(filepath.Join(dataDir, "instance.yaml"))
	if err != nil {
		return nil, &cliError{What: "Can't read instance.yaml", Why: err.Error(), Fix: "Fix the YAML, or point --data at the right data directory.", Code: "config_file", err: err}
	}
	return helpers.New(helpers.Options{Config: config.NewResolver(nil, file), DataDir: dataDir, OS: goos, Arch: goarch, Progress: progress}), nil
}

// helpersCLIError carries a helpers.Error into the CLI's what/why/fix layout.
func helpersCLIError(err error) *cliError {
	var he *helpers.Error
	if errors.As(err, &he) {
		return &cliError{What: he.What, Why: he.Why, Fix: he.Fix, Code: string(he.Code), err: err}
	}
	if errors.Is(err, context.Canceled) {
		return &cliError{What: "Stopped", Why: "interrupted; the partial download is kept", Fix: "Run the same command again to resume.", Code: "canceled", err: err}
	}
	return &cliError{What: "Helper download failed", Why: err.Error(), Code: "error", err: err}
}

func init() {
	var dataDir, goos, goarch string
	cmd := &cobra.Command{
		Use:   "helpers",
		Short: "Download and manage helper binaries (Caddy, BuildKit, VictoriaMetrics, VictoriaLogs)",
		Long: `Components run third-party programs that Kild downloads on first use, pinned
by sha256 in a manifest built into this binary. These commands pre-fetch them
(for example before going offline), check them and clean old versions.

Settings come from <data>/instance.yaml and KILD_HELPERS_* env vars:
helpers.dir, helpers.mirror (air-gapped installs), timeouts, retries, and
per-helper overrides helpers.<name>.version/.url/.sha256.`,
	}
	cmd.PersistentFlags().StringVar(&dataDir, "data", envOr("KILD_DATA_DIR", defaultDataDir()), "data directory; env KILD_DATA_DIR")
	cmd.PersistentFlags().StringVar(&goos, "os", "", "fetch for this OS instead of this host's, e.g. to prepare an air-gapped linux host")
	cmd.PersistentFlags().StringVar(&goarch, "arch", "", "fetch for this architecture (amd64, arm64, riscv64) instead of this host's")

	list := &cobra.Command{
		Use:   "list",
		Short: "Show each helper, its pinned version and whether it is downloaded",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			m, err := helpersManager(dataDir, goos, goarch, nil)
			if err != nil {
				return err
			}
			sts := m.List()
			if flagJSON {
				return json.NewEncoder(os.Stdout).Encode(sts)
			}
			stdout.printf("%s\n", stdout.paint(rDim, "helpers for "+m.Platform()+" in "+m.Dir()))
			rows := make([][]string, 0, len(sts))
			for _, s := range sts {
				state, size, where := "not downloaded", helpers.HumanBytes(s.Size), s.Path
				switch {
				case !s.Supported:
					state, size, where = "no build", "", s.Problem
				case s.Cached:
					state = "downloaded"
				case s.Partial > 0 && s.Size > 0:
					state = fmt.Sprintf("partial %d%%", s.Partial*100/s.Size)
				}
				ver := s.Version
				if s.Overridden {
					ver += " (override)"
				}
				rows = append(rows, []string{s.Name, ver, state, size, where})
			}
			helpersTable(rows)
			return nil
		},
	}

	var all bool
	fetch := &cobra.Command{
		Use:   "fetch <name>... | --all",
		Short: "Download helpers now (resumes an interrupted download)",
		Example: `  kild helpers fetch caddy
  kild helpers fetch --all --os linux --arch arm64 --data ./usb/kild   # prepare an offline host`,
		RunE: func(c *cobra.Command, args []string) error {
			if all == (len(args) > 0) {
				return &cliError{What: "Nothing to fetch", Why: "name the helpers or pass --all (not both).", Fix: "For example:", Cmd: "kild helpers fetch caddy\nkild helpers fetch --all", Code: "usage"}
			}
			r := &helpersRenderer{}
			m, err := helpersManager(dataDir, goos, goarch, r.on)
			if err != nil {
				return err
			}
			if all {
				args = m.Manifest().Names()
			}
			ctx := c.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			failed := 0
			for _, name := range args {
				r.start(name)
				p, err := m.Ensure(ctx, name)
				r.finish(name, p, err)
				if err != nil {
					failed++
					if errors.Is(err, context.Canceled) {
						break
					}
				}
			}
			if failed > 0 {
				return &cliError{What: fmt.Sprintf("%d of %d helpers not fetched", failed, len(args)), Why: "see the errors above", Code: "fetch_failed"}
			}
			return nil
		},
	}
	fetch.Flags().BoolVar(&all, "all", false, "fetch every helper in the manifest")

	verify := &cobra.Command{
		Use:   "verify [name]...",
		Short: "Re-hash downloaded helpers and report corrupted ones",
		RunE: func(c *cobra.Command, args []string) error {
			m, err := helpersManager(dataDir, goos, goarch, nil)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				args = m.Manifest().Names()
			}
			type result struct {
				helpers.Status
				OK    bool      `json:"ok"`
				Error *cliError `json:"error,omitempty"`
			}
			var out []result
			bad := 0
			for _, name := range args {
				sp := stdout.spin("verify", "hashing "+name)
				st, err := m.Verify(name)
				res := result{Status: st, OK: err == nil}
				switch {
				case err != nil && helpers.IsCode(err, helpers.CodeUnsupported):
					res.OK = true // nothing to verify on this platform
					sp.end(gWarn, name+stdout.paint(rDim, stdout.dot()+"no build for "+st.Platform))
				case err != nil:
					bad++
					res.Error = helpersCLIError(err)
					sp.end(gNone, "")
					if !flagJSON {
						stdout.problem("verify", res.Error)
					}
				case !st.Cached:
					sp.end(gInfo, name+" "+st.Version+stdout.paint(rDim, stdout.dot()+"not downloaded"))
				default:
					sp.end(gOK, name+" "+st.Version+stdout.paint(rDim, stdout.dot()+helpers.HumanBytes(st.Size)+stdout.dot()+"sha256 ok"))
				}
				out = append(out, res)
			}
			if flagJSON {
				if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
					return err
				}
			}
			if bad > 0 {
				return &cliError{What: fmt.Sprintf("%d helper(s) failed verification", bad), Fix: "Download them again:", Cmd: "kild helpers fetch " + strings.Join(args, " "), Code: "corrupt_cache"}
			}
			return nil
		},
	}

	prune := &cobra.Command{
		Use:   "prune",
		Short: "Remove helper versions this Kild no longer uses",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			m, err := helpersManager(dataDir, goos, goarch, nil)
			if err != nil {
				return err
			}
			cands, err := m.Prune(true)
			if err != nil {
				return helpersCLIError(err)
			}
			var total int64
			for _, p := range cands {
				total += p.Size
			}
			if len(cands) == 0 {
				if flagJSON {
					return json.NewEncoder(os.Stdout).Encode(map[string]any{"removed": []helpers.Pruned{}})
				}
				stdout.step("prune", gOK, "nothing to remove"+stdout.paint(rDim, stdout.dot()+m.Dir()))
				return nil
			}
			if !flagJSON {
				for _, p := range cands {
					stdout.printf("%s %s %s\n", stdout.label("prune"), stdout.glyph(gInfo), p.Path+stdout.paint(rDim, stdout.dot()+helpers.HumanBytes(p.Size))) // unwrapped: copyable
				}
			}
			ok, err := confirm("prune", fmt.Sprintf("Remove %d director%s (%s)?", len(cands), map[bool]string{true: "y", false: "ies"}[len(cands) == 1], helpers.HumanBytes(total)), false)
			if err != nil {
				return err
			}
			if !ok {
				if flagJSON {
					_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"removed": []helpers.Pruned{}, "wouldRemove": cands})
				}
				return &cliError{What: "Nothing removed", Why: "removing needs confirmation, and prompts are off (no TTY, or --json).", Fix: "Confirm with --yes:", Cmd: "kild helpers prune --yes", Code: "confirmation_required"}
			}
			done, err := m.Prune(false)
			if flagJSON {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"removed": done})
			} else if err == nil {
				stdout.step("prune", gOK, fmt.Sprintf("removed %d, freed %s", len(done), helpers.HumanBytes(total)))
			}
			if err != nil {
				return helpersCLIError(err)
			}
			return nil
		},
	}

	cmd.AddCommand(list, fetch, verify, prune)
	root.AddCommand(cmd)
}

// helpersTable prints rows with aligned columns; the state column gets a glyph and colour.
func helpersTable(rows [][]string) {
	w := make([]int, 4)
	for _, r := range rows {
		for i := range w {
			w[i] = max(w[i], len(r[i]))
		}
	}
	for _, r := range rows {
		g := gInfo
		switch r[2] {
		case "downloaded":
			g = gOK
		case "no build":
			g = gWarn
		}
		pad := func(i int) string { return r[i] + strings.Repeat(" ", w[i]-len(r[i])) }
		stdout.printf("  %s  %s  %s %s  %s  %s\n", stdout.paint(rBold, pad(0)), pad(1), stdout.glyph(g), pad(2),
			stdout.paint(rDim, strings.Repeat(" ", w[3]-len(r[3]))+r[3]), stdout.paint(rDim, r[4]))
	}
}

// helpersRenderer shows fetch progress: an animated bar on a TTY, one line per
// milestone elsewhere, NDJSON events with --json (docs/22-terminal-ui.md).
type helpersRenderer struct {
	sp        *spinner
	start0    time.Time
	dlStart   time.Time
	dlFrom    int64
	lastPct   int64
	version   string
	sawFetch  bool
	announced bool
	lastTotal int64
}

func (r *helpersRenderer) start(name string) {
	r.start0, r.dlStart, r.lastPct, r.sawFetch, r.announced, r.version, r.lastTotal = time.Now(), time.Time{}, -1, false, false, "", 0
	if !flagJSON {
		r.sp = stdout.spin("fetch", name)
	}
}

func (r *helpersRenderer) emitJSON(v any) { _ = json.NewEncoder(os.Stdout).Encode(v) }

func (r *helpersRenderer) on(p helpers.Progress) {
	r.version = p.Version
	name := p.Helper + " " + p.Version
	switch p.Phase {
	case helpers.PhaseDownload:
		if r.dlStart.IsZero() {
			r.dlStart, r.dlFrom = time.Now(), p.Done
		}
		r.sawFetch, r.lastTotal = true, p.Total
		pct := int64(-1)
		if p.Total > 0 {
			pct = p.Done * 100 / p.Total
		}
		if flagJSON {
			if pct != r.lastPct {
				r.emitJSON(p)
			}
			r.lastPct = pct
			return
		}
		if stdout.tty {
			r.sp.set(name + "  " + r.bar(p) + "  " + stdout.paint(rDim, r.rate(p)))
			return
		}
		if !r.announced { // first byte of this attempt
			r.announced, r.lastPct = true, max(pct, 0)/25*25
			text := name + " downloading " + helpers.HumanBytes(p.Total)
			if p.Resumed > 0 {
				text = fmt.Sprintf("%s resuming at %s of %s", name, helpers.HumanBytes(p.Resumed), helpers.HumanBytes(p.Total))
			}
			stdout.step("fetch", gInfo, text)
			return
		}
		if m := pct / 25 * 25; pct >= 0 && m > r.lastPct && m < 100 {
			r.lastPct = m
			stdout.step("fetch", gInfo, fmt.Sprintf("%s %d%%", name, m))
		}
	case helpers.PhaseRetry:
		msg := fmt.Sprintf("%s retry %d in %s", name, p.Attempt, p.Wait.Round(100*time.Millisecond))
		if p.Err != nil {
			msg += ": " + p.Err.Error()
		}
		r.dlStart, r.announced = time.Time{}, false
		r.jsonOr(p, func() { stdout.step("fetch", gWarn, msg) }, msg)
	case helpers.PhaseWaiting:
		r.jsonOr(p, func() { stdout.step("fetch", gInfo, name+" waiting for another kild process downloading it") }, name+" waiting for another kild process…")
	case helpers.PhaseVerify:
		r.jsonOr(p, func() { stdout.step("verify", gInfo, name+" checking sha256") }, name+" checking sha256")
	case helpers.PhaseExtract:
		r.jsonOr(p, func() { stdout.step("unpack", gInfo, name+" extracting") }, name+" extracting")
	case helpers.PhaseCached, helpers.PhaseDone:
		if flagJSON {
			r.emitJSON(p)
		}
	}
}

// jsonOr emits p as JSON, or the plain line when not a TTY, or updates the spinner.
func (r *helpersRenderer) jsonOr(p helpers.Progress, plain func(), spinText string) {
	switch {
	case flagJSON:
		v := map[string]any{"helper": p.Helper, "version": p.Version, "phase": p.Phase}
		if p.Phase == helpers.PhaseRetry {
			v["attempt"], v["waitMs"] = p.Attempt, p.Wait.Milliseconds()
			if p.Err != nil {
				v["error"] = helpersCLIError(p.Err)
			}
		}
		r.emitJSON(v)
	case stdout.tty:
		r.sp.set(spinText)
	default:
		plain()
	}
}

func (r *helpersRenderer) finish(name, path string, err error) {
	if flagJSON {
		if err != nil {
			r.emitJSON(map[string]any{"helper": name, "phase": "failed", "error": helpersCLIError(err)})
		}
		return
	}
	if err != nil {
		r.sp.end(gNone, "")
		stdout.problem("fetch", helpersCLIError(err))
		return
	}
	facts := stdout.dot() + "already downloaded"
	if r.sawFetch {
		facts = stdout.dot() + helpers.HumanBytes(r.lastTotal) + stdout.dot() + time.Since(r.start0).Round(100*time.Millisecond).String()
	}
	r.sp.end(gOK, name+" "+r.version+stdout.paint(rDim, facts))
	stdout.printf("%s   %s\n", stdout.label(""), stdout.paint(rDim, path)) // never wrapped: stays copyable
}

func (r *helpersRenderer) bar(p helpers.Progress) string {
	const width = 24
	full, empty := "█", "░"
	if !stdout.uni {
		full, empty = "#", "-"
	}
	if p.Total <= 0 {
		return helpers.HumanBytes(p.Done)
	}
	n := int(min(p.Done*width/p.Total, width))
	return stdout.paint(rAccent, strings.Repeat(full, n)) + stdout.paint(rDim, strings.Repeat(empty, width-n)) +
		fmt.Sprintf(" %3d%%  %s / %s", p.Done*100/p.Total, helpers.HumanBytes(p.Done), helpers.HumanBytes(p.Total))
}

func (r *helpersRenderer) rate(p helpers.Progress) string {
	el := time.Since(r.dlStart).Seconds()
	if el < 0.5 {
		return ""
	}
	bps := float64(p.Done-r.dlFrom) / el
	s := helpers.HumanBytes(int64(bps)) + "/s"
	if p.Total > 0 && bps > 0 {
		s += stdout.dot() + (time.Duration(float64(p.Total-p.Done)/bps) * time.Second).Round(time.Second).String() + " left"
	}
	return s
}
