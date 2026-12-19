package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// ---- global flags and output streams ----

var (
	flagJSON bool
	flagYes  bool
	stdout   = newTW(os.Stdout)
	stderr   = newTW(os.Stderr)
)

func init() {
	root.PersistentFlags().BoolVar(&flagJSON, "json", false, "print machine-readable JSON on stdout (NDJSON for streams); env KILD_JSON")
	root.PersistentFlags().BoolVarP(&flagYes, "yes", "y", false, "never prompt: take defaults and confirm; env KILD_YES")
}

// interactive: prompts are allowed (a TTY on stdin and stderr, no --yes or --json).
func interactive() bool {
	return !flagYes && !flagJSON && stderr.tty && isTTY(os.Stdin)
}

// ---- the CLI config file: profiles and settings ----

// cliConfig is os.UserConfigDir()/kild/cli.json (0600).
type cliConfig struct {
	Current  string              `json:"current,omitempty"`
	Profiles map[string]*profile `json:"profiles,omitempty"`
	// Settings are flag defaults by flag name, e.g. {"timeout": "1m", "max-size": "200MB"}.
	// Flags win, then KILD_<FLAG> env vars, then these.
	Settings map[string]string `json:"settings,omitempty"`
	// Mode forces user or instance mode for this OS user (kild mode; "" = auto, cli_mode.go).
	Mode string `json:"mode,omitempty"`
	path string
}

type profile struct {
	Server   string    `json:"server"`
	Token    string    `json:"token,omitempty"`
	TokenID  string    `json:"tokenId,omitempty"`
	User     *userInfo `json:"user,omitempty"`
	CAFile   string    `json:"caFile,omitempty"`
	Insecure bool      `json:"insecure,omitempty"`
}

type userInfo struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

func cliConfigPath() string {
	if p := os.Getenv("KILD_CLI_CONFIG"); p != "" {
		return p
	}
	d, err := os.UserConfigDir()
	if err != nil {
		d = "."
	}
	return filepath.Join(d, "kild", "cli.json")
}

var loadedConfig *cliConfig

// loadConfig reads the CLI config once; a missing file is an empty config.
func loadConfig() (*cliConfig, error) {
	if loadedConfig != nil {
		return loadedConfig, nil
	}
	c := &cliConfig{path: cliConfigPath()}
	raw, err := os.ReadFile(c.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, &cliError{What: "Can't read the CLI config", Why: err.Error(), Fix: "Check the file's permissions, or point KILD_CLI_CONFIG at another file.", Code: "config_unreadable"}
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, c); err != nil {
			return nil, &cliError{What: "The CLI config is not valid JSON", Why: c.path + ": " + err.Error(),
				Fix: "Fix the file by hand, or delete it and sign in again:", Cmd: "kild login", Code: "config_invalid"}
		}
	}
	if c.Profiles == nil {
		c.Profiles = map[string]*profile{}
	}
	loadedConfig = c
	return c, nil
}

func (c *cliConfig) save() error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(c, "", "  ")
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return &cliError{What: "Can't save the CLI config", Why: err.Error(), Fix: "Check that " + filepath.Dir(c.path) + " is writable, or set KILD_CLI_CONFIG.", Code: "config_unwritable"}
	}
	return os.Rename(tmp, c.path)
}

// profileName is --profile, KILD_PROFILE, the current profile, or "default".
func (c *cliConfig) profileName(cmd *cobra.Command) string {
	if f := cmd.Flags().Lookup("profile"); f != nil && f.Value.String() != "" {
		return f.Value.String()
	}
	if c.Current != "" {
		return c.Current
	}
	return "default"
}

// ---- the link file ----

const linkDir, linkFile = ".kild", "link.json"

// link ties a directory to a project, environment and service.
type link struct {
	Server          string `json:"server"`
	ProjectID       string `json:"projectId"`
	ProjectName     string `json:"projectName"`
	EnvironmentID   string `json:"environmentId"`
	EnvironmentName string `json:"environmentName"`
	ServiceID       string `json:"serviceId,omitempty"`
	ServiceName     string `json:"serviceName,omitempty"`
	dir             string // the directory holding .kild/
}

// findLink walks up from dir to the nearest .kild/link.json, like git does.
func findLink(dir string) (*link, error) {
	dir, _ = filepath.Abs(dir)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, linkDir, linkFile))
		if err == nil {
			l := &link{dir: dir}
			if err := json.Unmarshal(raw, l); err != nil {
				return nil, &cliError{What: "The link file is not valid JSON", Why: filepath.Join(dir, linkDir, linkFile) + ": " + err.Error(),
					Fix: "Link this directory again:", Cmd: "kild link", Code: "link_invalid"}
			}
			return l, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, nil
		}
		dir = parent
	}
}

var errNotLinked = &cliError{What: "This directory is not linked to a service",
	Why: "No .kild/link.json here or in any parent directory.", Fix: "Link it (or pass the service by name):", Cmd: "kild link", Code: "not_linked"}

// ---- the command wrapper ----

// exitCode ends the process with a code and no message (doctor, run).
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// envName is the variable that sets a flag: KILD_<FLAG>, with a few historic names.
func envName(flag string) string {
	switch flag {
	case "server":
		return "KILD_URL"
	case "data":
		return "KILD_DATA_DIR"
	}
	return "KILD_" + strings.ToUpper(strings.ReplaceAll(flag, "-", "_"))
}

// applyDefaults fills unset flags from KILD_<FLAG> env vars, then cli.json settings.
func applyDefaults(cmd *cobra.Command) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	var bad error
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Changed || f.Name == "help" || bad != nil {
			return
		}
		src, v := envName(f.Name), os.Getenv(envName(f.Name))
		if v == "" {
			src, v = cfg.path+" settings."+f.Name, cfg.Settings[f.Name]
		}
		if v == "" {
			return
		}
		if err := f.Value.Set(v); err != nil {
			bad = &cliError{What: "Invalid value in " + src, Why: fmt.Sprintf("%q: %v", v, err),
				Fix: "Fix or remove it. --" + f.Name + ": " + f.Usage, Code: "invalid_setting"}
		}
	})
	return bad
}

// cli wraps a command: env and config defaults, signal handling, and errors in
// the what/why/fix layout (as JSON on stderr with --json).
func cli(c *cobra.Command) *cobra.Command {
	c.SilenceErrors = true
	if run := c.RunE; run != nil {
		c.RunE = func(cmd *cobra.Command, args []string) error {
			if err := applyDefaults(cmd); err != nil {
				return report(err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			cmd.SetContext(ctx)
			return report(run(cmd, args))
		}
	}
	if args := c.Args; args != nil {
		c.Args = func(cmd *cobra.Command, a []string) error {
			if err := args(cmd, a); err != nil {
				return report(&cliError{What: "Wrong arguments", Why: err.Error(), Fix: "Usage: " + cmd.UseLine(), Cmd: cmd.CommandPath() + " --help", Code: "usage"})
			}
			return nil
		}
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return report(flagProblem(cmd, err)) // nearest flag names (cli_nouns.go)
	})
	return c
}

// lastReported is the error report printed last, so main (finish) and nested
// runs (runFlat) never print one twice.
var lastReported error

// report prints err and returns it (main exits 1), or exits with an exitCode.
func report(err error) error {
	if err == nil {
		return nil
	}
	if lastReported != nil && errors.Is(err, lastReported) {
		return err
	}
	defer func() { lastReported = err }()
	var code exitCode
	if errors.As(err, &code) {
		os.Exit(int(code))
	}
	var ce *cliError
	switch {
	case errors.As(err, &ce):
	case errors.Is(err, huh.ErrUserAborted), errors.Is(err, context.Canceled):
		stderr.step("", gCancel, "Cancelled")
		os.Exit(130)
	default:
		ce = &cliError{What: upperFirst(err.Error()), Code: "error"}
	}
	if flagJSON {
		problemJSON(os.Stderr, ce)
	} else {
		stderr.problem("", ce)
	}
	return err
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ---- prompts ----

// needInput is the error for a prompt that cannot be shown.
func needInput(what, flag string) error {
	why := "There is no terminal to ask in (stdin or stderr is not a TTY)."
	if flagYes || flagJSON {
		why = "Prompts are off (--yes or --json)."
	}
	return &cliError{What: what + " is needed", Why: why, Fix: "Pass it as a flag:", Cmd: flag, Code: "input_required"}
}

func runForm(f huh.Field) error {
	form := huh.NewForm(huh.NewGroup(f)).WithOutput(os.Stderr).WithTheme(stderr.huhTheme()).WithShowHelp(true)
	if v := os.Getenv("KILD_ACCESSIBLE"); v != "" && v != "0" {
		form = form.WithAccessible(true) // plain line prompts for screen readers
	}
	return form.Run()
}

// ask prompts for text; the answer is echoed as an answered (◇) line.
func ask(label, title, placeholder string, value *string, secret bool, validate func(string) error) error {
	in := huh.NewInput().Title(title).Placeholder(placeholder).Value(value)
	if validate != nil {
		in = in.Validate(validate)
	}
	if secret {
		in = in.EchoMode(huh.EchoModePassword)
	}
	if err := runForm(in); err != nil {
		return err
	}
	shown := *value
	if secret {
		shown = strings.Repeat("•", min(len(*value), 8))
		if !stderr.uni {
			shown = strings.Repeat("*", min(len(*value), 8))
		}
	}
	stderr.step(label, gDone, title+stderr.paint(rDim, stderr.dot()+shown))
	return nil
}

type choice struct{ key, label, hint string }

// pick asks the user to choose one of choices (filterable when long).
func pick(label, title string, choices []choice) (choice, error) {
	opts := make([]huh.Option[string], len(choices))
	for i, c := range choices {
		k := c.label
		if c.hint != "" {
			k += "  " + stderr.paint(rDim, c.hint)
		}
		opts[i] = huh.NewOption(k, c.key)
	}
	var v string
	sel := huh.NewSelect[string]().Title(title).Options(opts...).Value(&v).Height(min(len(choices)+2, 12))
	if err := runForm(sel); err != nil {
		return choice{}, err
	}
	for _, c := range choices {
		if c.key == v {
			stderr.step(label, gDone, title+stderr.paint(rDim, stderr.dot()+c.label))
			return c, nil
		}
	}
	return choice{}, huh.ErrUserAborted
}

// confirm asks yes/no; without prompts it takes def (--yes: true).
func confirm(label, title string, def bool) (bool, error) {
	if flagYes {
		return true, nil
	}
	if !interactive() {
		return def, nil
	}
	v := def
	if err := runForm(huh.NewConfirm().Title(title).Value(&v).Affirmative("Yes").Negative("No")); err != nil {
		return false, err
	}
	ans := "No"
	if v {
		ans = "Yes"
	}
	stderr.step(label, gDone, title+stderr.paint(rDim, stderr.dot()+ans))
	return v, nil
}

// shortPath shows p relative to the working directory when it is inside it,
// else with the home directory as ~.
func shortPath(p string) string {
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(wd, p); err == nil && !strings.HasPrefix(rel, "..") {
			if rel == "." {
				return "this directory"
			}
			return rel
		}
	}
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + p[len(home):]
	}
	return p
}
