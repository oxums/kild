package main

// CLI modes (D176): one binary, two modes. Instance mode runs on a Linux host
// with a Kild instance installed; host commands (server, agent, update of the
// host) work and the default target is the local instance. User mode is any
// other machine: the CLI manages linked remote instances and updates itself.
//
// Detection is a pure function over facts gathered without network or child
// processes (well under a millisecond): decideMode(gatherModeFacts()).
// Rules, first match wins:
//
//	1 --mode, KILD_MODE, or "mode" in cli.json (kild mode user|instance|auto)  forced
//	2 the slim client-only build (-tags usercli)                                user
//	3 not Linux                                                                 user
//	4 an install marker /etc/kild/instances/<name>.json                         instance
//	5 no marker, but <unit dir>/<name>.service (installs older than the marker) instance
//	6 otherwise                                                                 user
//
// The uid never matters: sudo kild sees the same mode.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

const (
	modeUser     = "user"
	modeInstance = "instance"
	modeAuto     = "auto"

	// defaultInstancePort is install.sh's default --port, for a unit-only install.
	defaultInstancePort = 7680
)

// instanceMarkerDir holds one marker per instance installed on this host.
// KILD_INSTANCE_MARKER_DIR moves it (tests, unusual layouts).
func instanceMarkerDir() string { return envOr("KILD_INSTANCE_MARKER_DIR", "/etc/kild/instances") }

// instanceMarker is /etc/kild/instances/<name>.json, which scripts/install.sh
// writes as the last step of a server install and removes on --uninstall.
type instanceMarker struct {
	Name    string `json:"name"`
	Bin     string `json:"bin"`
	DataDir string `json:"dataDir"`
	Port    int    `json:"port"`
	Version string `json:"version"`
	Node    bool   `json:"node"` // joined another Kild: an agent and no server to talk to
	// Path is the marker file, or the unit file for an install without a marker.
	Path string `json:"path"`
}

// URL is where the local instance listens.
func (m instanceMarker) URL() string {
	p := m.Port
	if p <= 0 {
		p = defaultInstancePort
	}
	return "http://127.0.0.1:" + strconv.Itoa(p)
}

// localInstanceID is the instance ID a local install gets: "local" for the one
// named kild (or the only one), else local_<name> with - turned into _.
func localInstanceID(m instanceMarker, all []instanceMarker) string {
	if m.Name == "kild" || len(all) == 1 {
		return "local"
	}
	return "local_" + strings.ReplaceAll(strings.ToLower(m.Name), "-", "_")
}

// modeFacts is everything mode detection looks at.
type modeFacts struct {
	Flag       string // --mode ("" = not given)
	Env        string // KILD_MODE
	Config     string // "mode" in cli.json
	ConfigPath string
	Slim       bool   // built with -tags usercli
	GOOS       string // runtime.GOOS
	Markers    []instanceMarker
	Unit       string // <unit dir>/<name>.service of an install without a marker, "" if none
	UnitPort   int    // its KILD_PORT, 0 = default
	UnitName   string // its name (KILD_NAME, else kild)
}

// modeResult is the decided mode and why.
type modeResult struct {
	Mode   string `json:"mode"`   // user or instance
	Source string `json:"source"` // flag, env, config, slim, os, marker, unit or none
	Why    string `json:"why"`    // one line for people: kild version, kild mode
	// Local lists the instances installed on this machine (in user mode too, so
	// it can offer them as ready-made instances); sorted by name.
	Local []instanceMarker `json:"local,omitempty"`
	// Node is set where an agent of another Kild runs: host commands work, and
	// there is no server here to talk to.
	Node *instanceMarker `json:"node,omitempty"`
	Hint string          `json:"hint,omitempty"` // an extra line worth showing, e.g. the full binary's path
}

// Instance is the local instance a command targets by default in instance mode:
// the one named kild, else the first. ok is false when none is installed.
func (r modeResult) Instance() (instanceMarker, bool) {
	for _, m := range r.Local {
		if m.Name == "kild" {
			return m, true
		}
	}
	if len(r.Local) > 0 {
		return r.Local[0], true
	}
	return instanceMarker{}, false
}

// decideMode applies the rules above. Its error is a cliError: an unknown forced
// value, or a forced instance mode that this machine cannot run.
func decideMode(f modeFacts) (modeResult, error) {
	r := modeResult{}
	local := slices.DeleteFunc(slices.Clone(f.Markers), func(m instanceMarker) bool {
		if m.Node {
			r.Node = &m
		}
		return m.Node
	})
	if len(f.Markers) == 0 && f.Unit != "" {
		local = []instanceMarker{{Name: f.UnitName, Port: f.UnitPort, Path: f.Unit}}
	}
	sort.Slice(local, func(i, j int) bool { return local[i].Name < local[j].Name })
	r.Local = local
	if f.Slim && len(local) > 0 {
		m, _ := r.Instance()
		bin := m.Bin
		if bin == "" {
			bin = "the kild binary its " + m.Name + ".service runs"
		}
		r.Hint = "This machine runs an instance; its full binary is " + bin
	}

	forced := []struct{ val, source, why string }{
		{f.Flag, "flag", "forced by --mode"},
		{f.Env, "env", "forced by KILD_MODE"},
		{f.Config, "config", "set with kild mode (" + f.ConfigPath + ")"},
	}
	for _, x := range forced {
		v := strings.ToLower(strings.TrimSpace(x.val))
		if v == "" || v == modeAuto {
			continue
		}
		switch v {
		case modeUser:
			r.Mode, r.Source, r.Why = modeUser, x.source, x.why
			return r, nil
		case modeInstance:
			if why := instanceImpossible(f, local); why != "" {
				fix, cmd := "Install an instance here, or let the CLI pick the mode again:", "kild install"
				if f.GOOS != "linux" || f.Slim {
					fix, cmd = "Let the CLI pick the mode again:", "kild mode auto"
				}
				switch x.source { // undo what forced it
				case "flag":
					fix, cmd = "Drop --mode instance from the command.", ""
				case "env":
					fix, cmd = "Unset KILD_MODE (PowerShell: Remove-Item Env:KILD_MODE):", "unset KILD_MODE"
				}
				return r, &cliError{What: "No Kild instance on this machine", Why: "Instance mode is " + x.why + ", but " + why + ".",
					Fix: fix, Cmd: cmd, Code: "mode_unavailable"}
			}
			r.Mode, r.Source, r.Why = modeInstance, x.source, x.why
			return r, nil
		default:
			return r, &cliError{What: "Unknown CLI mode " + strconv.Quote(x.val), Why: "It comes from " + strings.TrimPrefix(x.why, "forced by ") + "; the modes are user, instance and auto.",
				Fix: "Pick one:", Cmd: "kild mode auto", Code: "usage"}
		}
	}

	switch {
	case f.Slim:
		r.Mode, r.Source, r.Why = modeUser, "slim", "this is the client-only kild build"
	case f.GOOS != "linux":
		r.Mode, r.Source, r.Why = modeUser, "os", "Kild instances run on Linux; this is "+osName(f.GOOS)
	case len(f.Markers) > 0:
		r.Mode, r.Source = modeInstance, "marker"
		if m, ok := r.Instance(); ok {
			r.Why = m.Path
		} else {
			r.Why = "a node of another Kild (" + r.Node.Path + ")"
		}
	case f.Unit != "":
		r.Mode, r.Source, r.Why = modeInstance, "unit", f.Unit+" (installed before install markers; rerun the installer to write one)"
	default:
		r.Mode, r.Source, r.Why = modeUser, "none", "no Kild instance is installed on this machine"
	}
	return r, nil
}

// instanceImpossible says why instance mode cannot work here, "" when it can.
func instanceImpossible(f modeFacts, local []instanceMarker) string {
	switch {
	case f.Slim:
		return "this is the client-only kild build, which has no server commands"
	case f.GOOS != "linux":
		return "Kild instances run on Linux and this is " + osName(f.GOOS)
	case len(local) == 0 && len(f.Markers) == 0:
		return "there is no install marker in " + instanceMarkerDir() + " and no kild.service unit"
	}
	return ""
}

func osName(goos string) string {
	switch goos {
	case "windows":
		return "Windows"
	case "darwin":
		return "macOS"
	}
	return goos
}

// gatherModeFacts reads the machine: flags from os.Args (so it works before
// cobra parses them), KILD_MODE, cli.json, the marker directory and the unit.
func gatherModeFacts() modeFacts {
	f := modeFacts{Flag: modeFlagFromArgs(os.Args[1:]), Env: os.Getenv("KILD_MODE"), Slim: slimBuild, GOOS: runtime.GOOS}
	if cfg, err := loadConfig(); err == nil {
		f.Config, f.ConfigPath = cfg.Mode, cfg.path
	} else {
		f.ConfigPath = cliConfigPath()
	}
	if f.GOOS != "linux" {
		return f
	}
	f.Markers = readInstanceMarkers(instanceMarkerDir())
	if len(f.Markers) == 0 {
		f.UnitName = envOr("KILD_NAME", "kild")
		unit := filepath.Join(envOr("KILD_UNIT_DIR", "/etc/systemd/system"), f.UnitName+".service")
		if raw, err := os.ReadFile(unit); err == nil { //nolint:gosec // a fixed system path
			f.Unit = unit
			if m := unitPortRe.FindSubmatch(raw); m != nil {
				f.UnitPort, _ = strconv.Atoi(string(m[1]))
			}
		}
	}
	return f
}

var unitPortRe = regexp.MustCompile(`(?m)^Environment=.*\bKILD_PORT=(\d+)`)

// readInstanceMarkers parses every <dir>/*.json. A marker that cannot be parsed
// still counts (the install exists), named after its file.
func readInstanceMarkers(dir string) []instanceMarker {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	var out []instanceMarker
	for _, p := range paths {
		m := instanceMarker{}
		if raw, err := os.ReadFile(p); err == nil { //nolint:gosec // root-owned marker directory
			_ = json.Unmarshal(raw, &m)
		}
		if m.Name == "" {
			m.Name = strings.TrimSuffix(filepath.Base(p), ".json")
		}
		m.Path = p
		out = append(out, m)
	}
	return out
}

// modeFlagFromArgs finds --mode in raw arguments (before "--").
func modeFlagFromArgs(args []string) string {
	for i, a := range args {
		switch {
		case a == "--":
			return ""
		case a == "--mode" && i+1 < len(args):
			return args[i+1]
		case strings.HasPrefix(a, "--mode="):
			return strings.TrimPrefix(a, "--mode=")
		}
	}
	return ""
}

// detectMode is the mode of this run. Cheap: call it where needed.
func detectMode() (modeResult, error) { return decideMode(gatherModeFacts()) }

// inUserMode is detectMode for callers that only branch on it; an error (a bad
// forced value) counts as user mode, and the command that cares reports it.
func inUserMode() bool {
	r, err := detectMode()
	return err != nil || r.Mode == modeUser
}

func init() {
	var flagMode string
	root.PersistentFlags().StringVar(&flagMode, "mode", "", "user or instance: run this command in that CLI mode (default: detected; see kild mode); env KILD_MODE")
	_ = root.RegisterFlagCompletionFunc("mode", cobra.FixedCompletions([]string{modeUser, modeInstance}, cobra.ShellCompDirectiveNoFileComp))

	root.AddCommand(cli(&cobra.Command{
		Use:   "mode [user|instance|auto]",
		Short: "Show or set the CLI mode: user (remote instances) or instance (this host's)",
		Long: `The CLI runs in one of two modes:

  instance  this Linux machine runs a Kild instance. Host commands (server,
            agent, sudo kild update) work and commands target the local instance.
  user      any other machine. The CLI manages linked instances and kild update
            updates the CLI itself.

The mode is detected (install marker /etc/kild/instances/<name>.json, written by
install.sh), so most people never set it. Set it for your OS user with
kild mode user|instance, back to detection with kild mode auto; for one command
use --mode or KILD_MODE.`,
		Example: `  kild mode
  kild mode user      # manage remote instances from a host that runs one
  kild mode auto`,
		Args:      cobra.MaximumNArgs(1),
		ValidArgs: []string{modeUser, modeInstance, modeAuto},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				return setMode(args[0])
			}
			return showMode()
		},
	}))
}

func setMode(want string) error {
	want = strings.ToLower(strings.TrimSpace(want))
	if want != modeUser && want != modeInstance && want != modeAuto {
		return &cliError{What: "Unknown CLI mode " + strconv.Quote(want), Why: "The modes are user, instance and auto.", Fix: "For example:", Cmd: "kild mode user", Code: "usage"}
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	f := gatherModeFacts()
	f.Flag, f.Env, f.Config = "", "", want
	if _, err := decideMode(f); err != nil {
		return err // refuse instance mode where it cannot work, before saving
	}
	if want == modeAuto {
		want = ""
	}
	cfg.Mode = want
	if err := cfg.save(); err != nil {
		return err
	}
	return showMode()
}

func showMode() error {
	r, err := detectMode()
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(r)
	}
	stdout.step("mode", gOK, stdout.paint(rBold, r.Mode+" mode")+stdout.paint(rDim, stdout.dot()+r.Why))
	for _, m := range r.Local {
		facts := []string{m.URL()}
		if m.Version != "" {
			facts = append(facts, m.Version)
		}
		stdout.step(localInstanceID(m, r.Local), gInfo, m.Name+stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot())))
	}
	if r.Hint != "" {
		stdout.step("", gInfo, stdout.paint(rDim, r.Hint))
	}
	return nil
}
