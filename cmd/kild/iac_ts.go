package main

// The project file in TypeScript (D352, docs/24-iac-file.md "TypeScript"):
// .kild/project.ts is run on this machine, by the user's own Node, Bun or
// Deno, and gives the same document as the YAML file, so plan, apply and saved
// plans do not change. The server never runs it. References:
//   - Railway's .railway/railway.ts: a function that gets the environment, and
//     `config pull` that writes the file from the live project.
//   - Pulumi and SST run the file as a normal program; AWS CDK expects the same
//     program to give the same result, which kild plan checks by running it twice.
//   - Node.js "TypeScript modules": types are erased in place, so a .ts file
//     runs without a build and its line numbers stay right.
//
// The types come from the server as data (core/iac/ts.Input) and are written
// here: a server never gets to put code on this machine.

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/iac/ts"
	"github.com/lu2000luk/kild/core/templates"
	"github.com/lu2000luk/kild/sdk/go/require"
)

//go:embed iac_eval.mjs
var evalSnippet string

func init() {
	var tsInit bool
	start := &cobra.Command{
		Use:   "init",
		Short: "Write a first project file",
		Long: "Writes a small .kild/project.yaml to start from, or with --ts a .kild/project.ts with the types of your server. " +
			"A project that already runs something is exported with kild pull instead, so its resources are in the file.",
		Example: "  kild init --ts\n  kild init --project shop",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return runInit(cmd, tsInit) },
	}
	start.Flags().BoolVar(&tsInit, "ts", false, "write it in TypeScript: .kild/project.ts")
	start.Flags().StringVar(&iacf.project, "project", "", "project name; default: the linked project, else this directory's name")
	_ = start.RegisterFlagCompletionFunc("project", completeProjects)

	types := &cobra.Command{
		Use:   "types",
		Short: "Refresh the types of a TypeScript project file",
		Long: "Writes " + ts.GenFile + " beside the project file: every setting of every resource kind on this server, its component instances and database templates, " +
			"so your editor completes them. Also writes tsconfig.json and package.json there when they are missing. Run it after updating the server, and commit the result.",
		Example: "  kild types\n  kild types -f infra/project.ts",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return runTypes(cmd) },
	}
	types.Flags().StringVarP(&iacf.file, "file", "f", "", "the TypeScript project file; default: the nearest .kild/project.ts, else .kild here")
	types.Flags().StringVar(&iacf.project, "project", "", "project name or id whose components are listed; default: the one used last time, else the linked project")
	_ = types.RegisterFlagCompletionFunc("project", completeProjects)

	root.AddCommand(cli(clientFlags(start)), cli(clientFlags(types)))
}

func isTS(path string) bool { return strings.EqualFold(filepath.Ext(path), ".ts") }

// projectRoot is the folder a project file belongs to: the one that holds .kild.
func projectRoot(path string) string {
	dir := filepath.Dir(absPath(path))
	if filepath.Base(dir) == linkDir {
		return filepath.Dir(dir)
	}
	return dir
}

// ---- settings (cli.json, or KILD_IAC_TS_*) ----

func badSetting(key, value, want string) error {
	return &cliError{What: "Invalid value for " + key, Why: fmt.Sprintf("%q is not %s.", value, want),
		Fix: "Fix it in " + cliConfigPath() + " (settings) or in the KILD_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_")) + " variable.", Code: "invalid_setting"}
}

type tsSettings struct {
	runtime   string        // auto, node, bun, deno, or a path to one of them
	timeout   time.Duration // for one run of the file
	maxOutput int64
	twice     bool   // check_determinism
	secrets   bool   // check_secrets
	types     string // types_check: warn, error, off
}

func readTSSettings() (s tsSettings, err error) {
	s.runtime = cliSetting("iac.ts.runtime", "auto")
	v := cliSetting("iac.ts.timeout", "30s")
	if s.timeout, err = time.ParseDuration(v); err != nil || s.timeout <= 0 {
		return s, badSetting("iac.ts.timeout", v, "a duration like 30s or 2m")
	}
	v = cliSetting("iac.ts.max_output", "16MiB")
	size, err := humanize.ParseBytes(v)
	if err != nil || size == 0 || size > 1<<30 {
		return s, badSetting("iac.ts.max_output", v, "a size up to 1GiB, like 16MiB")
	}
	s.maxOutput = int64(size)
	for key, to := range map[string]*bool{"iac.ts.check_determinism": &s.twice, "iac.ts.check_secrets": &s.secrets} {
		v = cliSetting(key, "true")
		if *to, err = strconv.ParseBool(v); err != nil {
			return s, badSetting(key, v, "true or false")
		}
	}
	s.types = cliSetting("iac.ts.types_check", "warn")
	if !slices.Contains([]string{"warn", "error", "off"}, s.types) {
		return s, badSetting("iac.ts.types_check", s.types, "warn, error or off")
	}
	return s, nil
}

// withSetting is a command run with one of these settings, for this system's shell.
func withSetting(key, value, cmd string) string {
	name := "KILD_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
	if runtime.GOOS == "windows" {
		return "$env:" + name + " = '" + value + "'; " + cmd
	}
	return name + "=" + value + " " + cmd
}

// ---- the runtime ----

type tsRuntime struct {
	name, title string
	min         string
	args        []string
	path        string
}

// tsRuntimes run a .ts file as it is, in the order they are tried. The snippet
// comes on standard input, so no quoting is involved, also through the .cmd
// shims version managers install on Windows.
var tsRuntimes = []tsRuntime{
	{name: "node", title: "Node.js", min: "22.18", args: []string{"--disable-warning=ExperimentalWarning", "--input-type=module", "-"}},
	{name: "bun", title: "Bun", min: "1.1", args: []string{"run", "-"}},
	{name: "deno", title: "Deno", min: "2.0", args: []string{"run", "-A", "-"}},
}

// runsTS: Node erases types without a flag from 22.18, and in 23 from 23.6.
func (r tsRuntime) runsTS(version string) bool {
	if r.name == "node" && strings.HasPrefix(version, "23.") {
		return require.Compare(version, "23.6") >= 0
	}
	return require.Compare(version, r.min) >= 0
}

var nodeRecipes = []require.Recipe{
	{ID: "winget", Label: "Windows", GOOS: []string{"windows"}, Command: "winget install OpenJS.NodeJS.LTS"},
	{ID: "brew", Label: "Homebrew", Manager: "brew", Command: "brew install node"},
	{ID: "deb", Label: "Debian / Ubuntu", OS: []string{"debian", "ubuntu"}, GOOS: []string{"linux"}, Manager: "curl",
		Command: "curl -fsSL https://deb.nodesource.com/setup_24.x | sudo -E bash - && sudo apt-get install -y nodejs"},
	{ID: "rpm", Label: "Fedora / RHEL", OS: []string{"fedora", "rhel", "centos"}, GOOS: []string{"linux"}, Manager: "curl",
		Command: "curl -fsSL https://rpm.nodesource.com/setup_24.x | sudo bash - && sudo dnf install -y nodejs"},
	{ID: "bun", Label: "any Linux or macOS (Bun, no root needed)", GOOS: []string{"linux", "darwin"}, Command: "curl -fsSL https://bun.sh/install | bash"},
}

var versionNumber = regexp.MustCompile(`\d+\.\d+(\.\d+)?`)

// findRuntime picks the runtime want names, or the first one that is new enough.
func findRuntime(ctx context.Context, want, dir string, timeout time.Duration) (*tsRuntime, error) {
	try := slices.Clone(tsRuntimes)
	if want != "auto" {
		base := strings.ToLower(strings.TrimSuffix(filepath.Base(want), filepath.Ext(want)))
		try = slices.DeleteFunc(try, func(r tsRuntime) bool { return !strings.HasPrefix(base, r.name) })
		if len(try) == 0 {
			return nil, badSetting("iac.ts.runtime", want, "auto, node, bun, deno, or the path of one of them")
		}
		try[0].path = want
	}
	var found []string
	old := false
	for _, r := range try {
		path, err := exec.LookPath(firstNonEmpty(r.path, r.name)) // never one in the current directory (exec.ErrDot)
		if err != nil {
			found = append(found, "no "+r.title)
			continue
		}
		r.path = absPath(path)
		vctx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(vctx, r.path, "--version")
		cmd.Dir, cmd.Env, cmd.WaitDelay = dir, childEnv(os.Environ()), time.Second // a version manager's shim picks by folder
		out, err := cmd.Output()
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		version := versionNumber.FindString(string(out))
		switch {
		case err != nil || version == "":
			found = append(found, fmt.Sprintf("%s at %s, which does not run (%s)", r.title, r.path, firstNonEmpty(errText(err), "it printed no version")))
		case !r.runsTS(version):
			old = true
			found = append(found, fmt.Sprintf("%s %s at %s, which is too old to run TypeScript", r.title, version, r.path))
		default:
			return &r, nil
		}
	}
	e := &cliError{What: "No JavaScript runtime can run the project file",
		Why:  "A project.ts runs on this machine. kild found " + strings.Join(found, ", ") + ".",
		Code: "runtime_missing"}
	if old {
		e.What, e.Code = "The JavaScript runtime is too old for the project file", "runtime_too_old"
	}
	if want != "auto" {
		r := try[0]
		e.Why += " It looked for nothing else, because iac.ts.runtime is " + want + "."
		e.Fix = "Install " + r.title + " " + r.min + " or newer, or let kild take any runtime that fits (set iac.ts.runtime to auto):"
		e.Cmd = withSetting("iac.ts.runtime", "auto", "kild plan")
		return nil, e
	}
	e.Fix = "Applying a saved plan (kild plan --out) needs no runtime. To run the file, install Node.js 22.18 or newer (Bun 1.1 and Deno 2.0 work too), then open a new terminal"
	if c, id := require.Choose(nodeRecipes, require.LocalFacts()); id != "" {
		e.Fix, e.Cmd = e.Fix+":", c[0].Command
	} else {
		e.Fix += ". Get it from https://nodejs.org/en/download."
	}
	return nil, e
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// childEnv is the user's environment without anything of Kild's: its tokens
// are not the file's business.
func childEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(strings.ToUpper(kv), "KILD_") })
}

// ---- running the file ----

// evalAnswer is what iac_eval.mjs writes.
type evalAnswer struct {
	Document json.RawMessage   `json:"document"`
	Places   map[string]string `json:"places"`
	Env      []struct {        // where an environment variable's value ended up
		Name, Path string
		Exact      bool // the whole text, not a part of it
		Length     int
		Telling    bool // it looks like a secret by itself
		Read       bool // by the file
		FromEnv    bool // named by a fromEnv
	} `json:"env"`
	Error *struct{ Message, Code, Fix, At, Stack string } `json:"error"`
}

// cappedBuffer keeps the first max bytes written to it.
type cappedBuffer struct {
	mu  sync.Mutex
	b   bytes.Buffer
	max int64
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - int64(c.b.Len()); room > 0 {
		c.b.Write(p[:min(int64(len(p)), room)])
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

// runFile runs the project file once. What it prints goes to printed.
func runFile(ctx context.Context, rt *tsRuntime, s tsSettings, path, command string, clock time.Duration, printed io.Writer) (*evalAnswer, error) {
	// A closed terminal or a stopped CI job must end the file too: it is in a process group of its own.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	tmp, err := os.MkdirTemp("", "kild-iac-")
	if err != nil {
		return nil, &cliError{What: "Can't run the project file", Why: err.Error(), Fix: "Check that the temporary folder is writable and has space.", Code: "temp_unwritable"}
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	out := filepath.Join(tmp, "answer.json")
	cmd := exec.Command(rt.path, rt.args...) //nolint:gosec // the user's own runtime
	cmd.Dir = projectRoot(path)
	cmd.Env = append(childEnv(os.Environ()), "KILD_IAC_FILE="+fileURL(absPath(path)), "KILD_IAC_OUT="+out, "KILD_IAC_COMMAND="+command, "KILD_IAC_SECRETS="+secretNames(os.Environ()))
	if clock != 0 {
		cmd.Env = append(cmd.Env, fmt.Sprintf("KILD_IAC_CLOCK=%d", clock.Milliseconds()))
	}
	cmd.Stdout, cmd.Stderr = printed, printed
	cmd.WaitDelay = time.Second // a program the file left behind may hold the pipes
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	component.IsolateTree(cmd)
	if err := cmd.Start(); err != nil {
		return nil, &cliError{What: "Can't start " + rt.title, Why: rt.path + ": " + err.Error(), Fix: "Check that it runs in a terminal, or pick another one with iac.ts.runtime (node, bun, deno):", Cmd: withSetting("iac.ts.runtime", "bun", "kild plan"), Code: "runtime_failed"}
	}
	kill, release := component.KillTree(cmd)
	defer release()
	defer kill() // whatever it left running
	go func() {  // only now: the file cannot start anything before KillTree has it
		_, _ = io.WriteString(stdin, evalSnippet)
		_ = stdin.Close()
	}()
	done := make(chan struct{})
	go func() { err = cmd.Wait(); close(done) }()
	limit := time.NewTimer(s.timeout)
	defer limit.Stop()
	name := filepath.Base(path)
	select {
	case <-done:
	case <-ctx.Done():
		kill()
		<-done
		return nil, ctx.Err()
	case <-limit.C:
		kill()
		<-done
		return nil, &cliError{What: fmt.Sprintf("%s did not finish in %s", name, s.timeout), Why: "It is probably in an endless loop, or waits for something that never answers. kild stopped it and everything it started.",
			Fix: "Look for a loop or a request in the file. If it needs longer, raise iac.ts.timeout:", Cmd: withSetting("iac.ts.timeout", (2 * s.timeout).String(), "kild plan"), Code: "iac_timeout"}
	}
	st, statErr := os.Stat(out)
	if statErr != nil {
		select { // Ctrl+C reaches the program too, and it may be the first to end
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if err == nil {
			err = errors.New("without an error")
		}
		why := fmt.Sprintf("The program ended early (%v), for example with process.exit(), an error in a callback, or an await for something that never comes.", err)
		return nil, &cliError{What: name + " ended before kild had its result", Why: why, Fix: "What it printed is above. Fix that, or remove the call that ends it, then plan again:", Cmd: "kild plan", Code: "iac_no_result"}
	}
	if st.Size() > s.maxOutput {
		return nil, &cliError{What: name + " made a project that is too large", Why: fmt.Sprintf("Its result is %s; the limit is %s (iac.ts.max_output).", humanize.IBytes(uint64(st.Size())), humanize.IBytes(uint64(s.maxOutput))),
			Fix: "Look for a loop that adds too much, or raise the limit:", Cmd: withSetting("iac.ts.max_output", humanize.IBytes(uint64(2*st.Size())), "kild plan"), Code: "iac_too_large"}
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	var a evalAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("the result of %s is not readable: %w", name, err)
	}
	if a.Error != nil {
		return nil, a.problem(path)
	}
	return &a, nil
}

// evaluated is a project file's result.
type evaluated struct {
	doc     []byte // canonical JSON
	parsed  *iac.Parsed
	printed string
}

// anotherDay is how far the second run's clock is moved: every part of a date differs.
const anotherDay = 400*24*time.Hour + 5*time.Hour + 7*time.Minute + 11*time.Second

// evaluateTS runs a project file and checks its result. twice runs it again on
// another day to see that the result stays the same.
func evaluateTS(ctx context.Context, path, command string, s tsSettings, twice bool) (_ *evaluated, err error) {
	rt, err := findRuntime(ctx, s.runtime, projectRoot(path), s.timeout)
	if err != nil {
		return nil, err
	}
	printed := &cappedBuffer{max: s.maxOutput}
	defer func() {
		if err != nil {
			showPrinted(path, printed.String())
		}
	}()
	a, err := runFile(ctx, rt, s, path, command, 0, printed)
	if err != nil {
		return nil, err
	}
	at := map[string]iac.Position{}
	for ptr, place := range a.Places {
		if pos, ok := parsePlace(place); ok {
			at[ptr] = relativeTo(path, pos)
		}
	}
	if s.secrets {
		if err := a.secrets(path, at); err != nil { // before anything that quotes a value
			return nil, err
		}
	}
	if twice {
		b, err := runFile(ctx, rt, s, path, command, anotherDay, io.Discard)
		if err != nil {
			return nil, err
		}
		if ptr, same := firstDifference(decodeAny(a.Document), decodeAny(b.Document), ""); !same {
			pos := iac.Nearest(at, ptr)
			return nil, tsProblem(path, "iac_not_deterministic", "The project file gives a different result every time",
				iac.Problem{Path: ptr, File: pos.File, Line: pos.Line, Column: pos.Column, Message: "This value changed when the file ran a second time, so a plan could never match what is applied. It probably uses the time or a random number.",
					Fix: "Write a fixed value. For a random secret use secret(\"${{ secret(32) }}\"), which is generated once and kept. To skip this check set iac.ts.check_determinism to false."})
		}
	}
	doc := yamlSafe(a.Document)
	parsed, err := iac.ParseEvaluated(doc, at)
	var ie *iac.Error
	if errors.As(err, &ie) {
		return nil, fileProblems(path, ie.Problems)
	} else if err != nil {
		return nil, err
	}
	return &evaluated{doc: doc, parsed: parsed, printed: printed.String()}, nil
}

func tsProblem(path, code, what string, ps ...iac.Problem) error {
	err := fileProblems(path, ps)
	var ce *cliError
	if errors.As(err, &ce) {
		ce.What, ce.Code = what, code
	}
	return err
}

// showPrinted shows what the file printed, on stderr so that --json stays JSON.
func showPrinted(path, s string) {
	if s = strings.TrimRight(s, "\r\n"); s != "" {
		stderr.step("", gInfo, filepath.Base(path)+" printed:")
		stderr.printf("%s\n", s)
	}
}

func secretWords() []string {
	return strings.Split(config.UITemplatesSecretNames.Default.(string), ",")
}

// secretNames lists the variables of env whose name says that they hold a secret.
func secretNames(env []string) string {
	var out []string
	for _, kv := range env {
		if name, _, ok := strings.Cut(kv, "="); ok && !strings.Contains(name, ",") && templates.LooksSecret(name, secretWords()) {
			out = append(out, name)
		}
	}
	return strings.Join(out, ",")
}

// secrets refuses a result that holds the value of a secret from the
// environment: it would be readable in plans and saved plans. A value the file
// read counts when the variable, the field or the value looks like a secret;
// one it did not read may be there by chance, so it must be long as well.
func (a *evalAnswer) secrets(path string, at map[string]iac.Position) error {
	words := secretWords()
	var ps []iac.Problem
	for _, h := range a.Env {
		parts := strings.Split(h.Path, "/")
		key := parts[len(parts)-1]
		if key == "value" && len(parts) > 1 {
			key = parts[len(parts)-2]
		}
		secret := h.Telling || templates.LooksSecret(h.Name, words)
		chance := h.Length < 16
		switch {
		case h.Read && (secret || h.FromEnv && h.Exact && !chance || templates.LooksSecret(key, words) && h.Length >= 8):
		case !h.Read && !chance && (secret || h.FromEnv && h.Exact):
		default:
			continue
		}
		fix := fmt.Sprintf("Let kild read it as a secret variable, and use that one here: variables: { %s: fromEnv(%q) }", h.Name, h.Name)
		if strings.Contains(h.Path, "/variables/") || strings.Contains(h.Path, "/sharedVariables/") {
			fix = fmt.Sprintf("Let kild read it as a secret: %s: fromEnv(%q)", key, h.Name)
			if !h.Exact {
				fix += ", with the whole text in that variable"
			}
		}
		pos := iac.Nearest(at, h.Path)
		ps = append(ps, iac.Problem{Path: h.Path, File: pos.File, Line: pos.Line, Column: pos.Column,
			Message: fmt.Sprintf("The value of $%s is written here, and everybody who sees a plan would see it.", h.Name),
			Fix:     fix})
	}
	if len(ps) == 0 {
		return nil
	}
	ps[len(ps)-1].Fix += ". If it is not a secret, set iac.ts.check_secrets to false."
	return tsProblem(path, "iac_secret_in_file", "The project file would put a secret into the plan", ps...)
}

// problem turns what the runtime said into the file, the line and what to write instead.
func (a *evalAnswer) problem(path string) error {
	e := a.Error
	p := iac.Problem{Message: strings.TrimSpace(ansi.Strip(e.Message)), Fix: e.Fix}
	pos, ok := parsePlace(e.At)
	if !ok {
		pos, ok = placeIn(ansi.Strip(e.Stack))
	}
	if ok {
		pos = relativeTo(path, pos)
		p.File, p.Line, p.Column = pos.File, pos.Line, pos.Column
	}
	switch msg := p.Message; {
	case p.Fix != "":
	case e.Code == "ERR_UNSUPPORTED_TYPESCRIPT_SYNTAX":
		p.Fix = "Node.js only removes types, so write it in plain JavaScript"
		switch {
		case strings.Contains(msg, "enum"):
			p.Fix += `: const Size = { Small: "small", Large: "large" } as const;`
		case strings.Contains(msg, "namespace"), strings.Contains(msg, "module"):
			p.Fix += ": move it to its own file and import that."
		case strings.Contains(msg, "parameter propert"):
			p.Fix += ": declare the field and set it in the constructor (this.name = name)."
		default:
			p.Fix += "."
		}
	case e.Code == "ERR_UNKNOWN_FILE_EXTENSION":
		p.Fix = "This Node.js has TypeScript support turned off. Remove --no-strip-types from NODE_OPTIONS, or use another runtime: " + withSetting("iac.ts.runtime", "bun", "kild plan")
	case strings.Contains(msg, "import statement outside a module"), strings.Contains(msg, "Unexpected token 'export'"), strings.Contains(msg, "require is not defined"):
		p.Fix = "The folder needs a package.json with \"type\": \"module\". kild types writes it when there is none."
	case strings.Contains(msg, "does not provide an export named"), strings.Contains(msg, "No matching export"):
		p.Fix = "Check the spelling. If the name is new in " + ts.GenFile + ", refresh it: kild types"
	case e.Code == "ERR_MODULE_NOT_FOUND", strings.Contains(msg, "Cannot find module"), strings.Contains(msg, "Module not found"):
		p.Fix = "Import your own files by their path with the extension (./services.ts), and install packages first (npm install)."
	}
	return tsProblem(path, "iac_evaluation_failed", "The project file did not run", p)
}

// ---- places in source files ----

// fileURL is path as a file: URL, which import() needs on Windows and for names with spaces.
func fileURL(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/x
	}
	host := ""
	if strings.HasPrefix(p, "//") { // \\server\share
		host, p, _ = strings.Cut(p[2:], "/")
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Host: host, Path: p}).String()
}

func fromFileURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	p := u.Path
	if u.Host != "" {
		p = "//" + u.Host + p
	} else if len(p) > 2 && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p)
}

var placeEnd = regexp.MustCompile(`^(.+?):(\d+)(?::(\d+))?$`)

// parsePlace reads "file:///x/project.ts:12:15" or "C:\x\project.ts:12".
func parsePlace(s string) (iac.Position, bool) {
	m := placeEnd.FindStringSubmatch(s)
	if m == nil {
		return iac.Position{}, false
	}
	p := iac.Position{File: m[1]}
	if strings.HasPrefix(p.File, "file:") {
		p.File = fromFileURL(p.File)
	}
	p.Line, _ = strconv.Atoi(m[2])
	p.Column, _ = strconv.Atoi(m[3])
	return p, p.File != "" && p.Line > 0
}

var (
	placeStart = regexp.MustCompile(`file://|[A-Za-z]:[\\/]|/`)
	placeWhole = regexp.MustCompile(`^.+?\.[cm]?[jt]sx?:\d+(:\d+)?`)
)

// placeIn finds the first line of the user's code in a stack trace: a file
// that exists and is neither the generated one nor a package's.
func placeIn(stack string) (iac.Position, bool) {
	for _, line := range strings.Split(stack, "\n") {
		for _, i := range placeStart.FindAllStringIndex(line, -1) {
			pos, ok := parsePlace(placeWhole.FindString(line[i[0]:]))
			if !ok || filepath.Base(pos.File) == ts.GenFile || strings.Contains(filepath.ToSlash(pos.File), "/node_modules/") {
				continue
			}
			if st, err := os.Stat(pos.File); err == nil && !st.IsDir() {
				return pos, true
			}
		}
	}
	return iac.Position{}, false
}

// relativeTo leaves the file out when it is the project file itself.
func relativeTo(path string, pos iac.Position) iac.Position {
	a, err1 := os.Stat(path)
	b, err2 := os.Stat(pos.File)
	if err1 == nil && err2 == nil && os.SameFile(a, b) {
		pos.File = ""
	}
	return pos
}

// ---- documents ----

func decodeAny(raw []byte) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	_ = dec.Decode(&v)
	return v
}

// yamlSafe is a document with sorted keys, escaped where JSON allows a
// character that YAML, which the server reads it as, does not.
func yamlSafe(doc []byte) []byte {
	raw, _ := json.Marshal(decodeAny(doc))
	var b bytes.Buffer
	for _, r := range string(raw) {
		if r >= 0x7f && r <= 0x9f || r == 0xfeff || r == 0xfffe || r == 0xffff {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.Bytes()
}

// firstDifference is the JSON Pointer of the first place a and b differ, by key order.
func firstDifference(a, b any, ptr string) (string, bool) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return ptr, false
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		slices.Sort(names)
		for _, k := range names {
			at := ptr + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(k)
			v, inX := x[k]
			w, inY := y[k]
			if inX != inY {
				return at, false
			}
			if p, same := firstDifference(v, w, at); !same {
				return p, false
			}
		}
		return "", true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return ptr, false
		}
		for i := range x {
			if p, same := firstDifference(x[i], y[i], fmt.Sprintf("%s/%d", ptr, i)); !same {
				return p, false
			}
		}
		return "", true
	}
	return ptr, reflect.DeepEqual(a, b)
}

func sourceHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ---- a TypeScript target ----

// loadTS evaluates t.path. The types file is written first when it is missing, since the project file imports it.
func (t *iacTarget) loadTS(cmd *cobra.Command) error {
	s, err := readTSSettings()
	if err != nil {
		return err
	}
	src, err := os.ReadFile(t.path)
	if err != nil {
		return &cliError{What: "Can't read the project file", Why: err.Error(), Fix: "Check the path (or omit -f to use .kild/project.ts).", Code: "file_unreadable"}
	}
	dir := filepath.Dir(t.path)
	gen, err := os.ReadFile(filepath.Join(dir, ts.GenFile))
	missing := errors.Is(err, fs.ErrNotExist)
	if missing {
		if t.c, err = newClient(cmd, true); err != nil {
			return err
		}
		project, err := typesProject(cmd, t.c, dir)
		if err != nil {
			return err
		}
		if _, err := writeTypes(cmd.Context(), t.c, dir, project); err != nil {
			return err
		}
		stderr.step("", gInfo, "Wrote "+shortPath(filepath.Join(dir, ts.GenFile))+", which was missing. Commit it with the project file.")
	}
	sp := stderr.spin("", "Running "+filepath.Base(t.path)+"…")
	e, err := evaluateTS(cmd.Context(), t.path, firstNonEmpty(iacf.command, "plan"), s, s.twice && iacf.command != "pull")
	sp.end(gNone, "")
	if err != nil {
		return err
	}
	t.content, t.parsed, t.printed, t.source = e.doc, e.parsed, e.printed, sourceHash(src)
	if missing || s.types == "off" || iacf.command == "pull" {
		return nil
	}
	if t.c == nil {
		if t.c, err = newClient(cmd, true); err != nil {
			return err
		}
	}
	return checkTypes(cmd.Context(), t.c, filepath.Join(dir, ts.GenFile), gen, s.types == "error")
}

// checkTypes says when the types file is not what this server and kild would
// write. It never stops a plan unless types_check is error: the server checks every value anyway.
func checkTypes(ctx context.Context, c *apiClient, path string, gen []byte, strict bool) error {
	h, ok := ts.ReadHeader(gen)
	what, why := "", ""
	switch {
	case !ok || h.Edited:
		what, why = shortPath(path)+" was edited by hand", "kild types writes the whole file again, so edits to it are lost. Keep your own helpers in another file and import that."
	default:
		in, err := fetchTypes(ctx, c, h.Project)
		if hasCode(err, "not_found") { // written on another server, or the project is gone
			in, err = fetchTypes(ctx, c, "")
		}
		if err != nil {
			if strict {
				return err
			}
			return nil // the plan says what is wrong with the server
		}
		if in.Hash() == h.Types {
			return nil
		}
		what = shortPath(path) + " is from another version"
		why = fmt.Sprintf("It was written for server %s; this one is %s, and its settings or database templates differ.", firstNonEmpty(h.Server, "(unknown)"), firstNonEmpty(in.Version, "(unknown)"))
	}
	if strict {
		return &cliError{What: what, Why: why, Fix: "Write it again and commit it (iac.ts.types_check is error):", Cmd: "kild types", Code: "types_outdated"}
	}
	stderr.step("", gWarn, what+". "+why+" Refresh it with: kild types")
	return nil
}

func fetchTypes(ctx context.Context, c *apiClient, projectID string) (*ts.Input, error) {
	q := url.Values{"format": {"json"}}
	if projectID != "" {
		q.Set("project", projectID)
	}
	var in ts.Input
	if err := c.do(ctx, http.MethodGet, ts.TypesPath, q, nil, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

func hasCode(err error, codes ...string) bool {
	var ce *cliError
	return errors.As(err, &ce) && slices.Contains(codes, ce.Code)
}

// typesProject is the project whose components the types list: --project, the
// one the file was written for, the linked one, or none.
func typesProject(cmd *cobra.Command, c *apiClient, dir string) (string, error) {
	if iacf.project != "" {
		p, err := findProject(cmd.Context(), c, iacf.project, "")
		if err != nil {
			return "", err
		}
		if p.ID == "" {
			return "", (&iacTarget{project: p}).notFound()
		}
		return p.ID, nil
	}
	if gen, err := os.ReadFile(filepath.Join(dir, ts.GenFile)); err == nil {
		if h, ok := ts.ReadHeader(gen); ok && h.Project != "" {
			return h.Project, nil
		}
	}
	l, err := findLink(projectRoot(filepath.Join(dir, ts.GenFile)))
	if err != nil || l == nil || l.Server != "" && !sameServer(l.Server, c.base.String()) {
		return "", err
	}
	return l.ProjectID, nil
}

// writeTypes writes kild.gen.ts into dir, and tsconfig.json and package.json when they are missing.
func writeTypes(ctx context.Context, c *apiClient, dir, projectID string) (*ts.Input, error) {
	in, err := fetchTypes(ctx, c, projectID)
	if hasCode(err, "not_found") && iacf.project == "" { // the project the old file names is not on this server
		l, lerr := findLink(projectRoot(filepath.Join(dir, ts.GenFile)))
		if err = lerr; err == nil && l != nil && l.ProjectID != projectID && (l.Server == "" || sameServer(l.Server, c.base.String())) {
			in, err = fetchTypes(ctx, c, l.ProjectID)
		} else if err == nil {
			in, err = fetchTypes(ctx, c, "")
		}
	}
	if err != nil {
		return nil, err
	}
	content, _ := ts.Generate(*in)
	if err := writeFileAtomic(filepath.Join(dir, ts.GenFile), content); err != nil {
		return nil, err
	}
	for name, text := range map[string]string{"tsconfig.json": ts.TSConfig, "package.json": ts.PackageJSON} {
		p := filepath.Join(dir, name)
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			if err := writeFileAtomic(p, []byte(text)); err != nil {
				return nil, err
			}
		}
	}
	return in, nil
}

// ---- kild types ----

func runTypes(cmd *cobra.Command) error {
	path := iacf.file
	if path == "" {
		found, err := findProjectFile(".")
		if err != nil {
			return err
		}
		if path = found; path == "" {
			path = filepath.Join(startDir(), linkDir, "project.ts")
		}
	} else if !isTS(path) {
		return &cliError{What: shortPath(path) + " is not a TypeScript file", Why: "The types are only used by a project.ts. Editors read the schema of a YAML file from the comment in its first line.",
			Fix: "Pass the .ts file, or start one:", Cmd: "kild pull --ts", Code: "usage"}
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	project, err := typesProject(cmd, c, dir)
	if err != nil {
		return err
	}
	in, err := writeTypes(cmd.Context(), c, dir, project)
	if err != nil {
		return err
	}
	gen := filepath.Join(dir, ts.GenFile)
	if flagJSON {
		return printJSON(map[string]any{"path": gen, "server": in.Version, "project": in.Project, "types": in.Hash()})
	}
	stdout.step("types", gOK, fmt.Sprintf("Wrote %s (%s, %s, %s)", shortPath(gen), plural(len(in.Kinds), "kind"), plural(len(in.Components), "component"), plural(len(in.Templates), "template")))
	warnIgnored(gen)
	return nil
}

func warnIgnored(path string) {
	if ignored(path) {
		stderr.step("git", gWarn, shortPath(path)+" is ignored by git, so it won't be committed. Ignore only the link file instead: replace .kild/ in .gitignore with .kild/link.json")
	}
}

// startDir is where .kild goes: the linked directory, else this one.
func startDir() string {
	if l, _ := findLink("."); l != nil {
		return l.dir
	}
	return "."
}

// ---- kild init ----

// blank reports whether v is an object with nothing in it, however deep. A null removes something, so it counts.
func blank(v any) bool {
	m, ok := v.(map[string]any)
	for _, x := range m {
		ok = ok && blank(x)
	}
	return ok
}

func runInit(cmd *cobra.Command, asTS bool) error {
	dir := filepath.Join(startDir(), linkDir)
	if have := projectFilesIn(dir); len(have) > 0 {
		return &cliError{What: shortPath(have[0]) + " already exists", Why: "kild init only writes a first project file.",
			Fix: "See what the one you have would change:", Cmd: "kild plan", Code: "file_exists"}
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	want := iacf.project
	if want == "" {
		if l, err := findLink("."); err != nil {
			return err
		} else if l != nil && (l.Server == "" || sameServer(l.Server, c.base.String())) {
			want = l.ProjectID
		} else {
			want = filepath.Base(absPath(startDir()))
		}
	}
	project, err := findProject(ctx, c, want, "")
	if err != nil {
		return err
	}
	envs := []string{"production"}
	if project.ID != "" {
		var live struct {
			File         *iac.File `json:"file"`
			Environments []string  `json:"environments"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(project.ID)+"/iac/pull", nil, nil, &live); err != nil {
			return err
		}
		if len(live.Environments) > 0 {
			envs = live.Environments
		}
		empty := true
		if live.File != nil {
			project.Name = live.File.Project
			raw, _ := json.Marshal(live.File.Body) // shared variables, bindings and files count too
			empty = blank(decodeAny(raw)) && blank(live.File.Environments)
		}
		if !empty {
			pull := "kild pull --project " + project.ID
			if asTS {
				pull += " --ts"
			}
			return &cliError{What: project.Name + " is not empty", Why: "It has resources or shared settings, and a new file without them would plan to remove them.", Fix: "Export the live project instead:", Cmd: pull, Code: "project_not_empty"}
		}
	}
	path := filepath.Join(dir, "project.yaml")
	var content []byte
	if asTS {
		path = filepath.Join(dir, "project.ts")
		content = ts.Starter(project.Name, envs)
		if _, err := writeTypes(ctx, c, dir, project.ID); err != nil {
			return err
		}
	} else {
		f := &iac.File{Version: iac.Version, Project: project.Name, Environments: map[string]any{}, Body: iac.Body{Resources: map[string]*iac.Resource{
			"web": {Kind: domain.KindService, Name: "Web", Spec: map[string]any{"source": map[string]any{"image": "nginx:1.29-alpine"},
				"config": map[string]any{"domains": []any{map[string]any{"kind": "generated", "port": 80}}}}}}}}
		for _, e := range envs {
			f.Environments[e] = map[string]any{}
		}
		content = iac.Render(f, c.base.JoinPath(iac.SchemaPath).String(), false)
	}
	if err := writeFileAtomic(path, content); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"path": path, "project": project.Name, "environments": envs})
	}
	stdout.step("init", gOK, "Wrote "+shortPath(path)+" for "+project.Name)
	apply := "kild apply"
	if project.ID == "" {
		apply += " --create-project"
	}
	stdout.note("next", "Edit it, then: "+apply)
	warnIgnored(path)
	return nil
}
