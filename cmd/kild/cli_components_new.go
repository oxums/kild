package main

// kild components new (D366): a component project in Rust or Python that runs, passes the conformance
// suite and packs. The projects are the SDKs' hello components themselves, so what is written here is what CI tests.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	pythonsdk "github.com/lu2000luk/kild/sdk/python"
	rustsdk "github.com/lu2000luk/kild/sdk/rust"
)

const (
	sdkRepo   = "https://github.com/lu2000luk/kild"
	helloName = "hello-egress" // the name to replace in the projects
)

type componentLang struct {
	files      fs.FS  // the project, under template/
	dependency string // how it names the SDK inside this repository
	source     func(tag string) string
	try        []string    // runs it under the conformance suite
	needs      [][2]string // the programs that takes, and where to get them
}

var componentLangs = map[string]componentLang{
	"rust": {rustsdk.Template, `path = ".."`, func(tag string) string {
		if tag != "" {
			return fmt.Sprintf("git = %q, tag = %q", sdkRepo, tag)
		}
		return fmt.Sprintf("git = %q", sdkRepo)
	}, []string{"cargo build", "kild conformance target/debug/" + helloName}, [][2]string{{"cargo", "https://rustup.rs"}}},
	"python": {pythonsdk.Template, `"kild-component"`, func(tag string) string {
		if tag != "" {
			tag = "@" + tag
		}
		return fmt.Sprintf("%q", "kild-component @ git+"+sdkRepo+tag+"#subdirectory=sdk/python")
	}, []string{"uv sync", "kild conformance uv run main.py"}, [][2]string{{"uv", "https://docs.astral.sh/uv/"}, {"git", "https://git-scm.com/downloads"}}}, // uv fetches the SDK with git
}

var componentName = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

func init() {
	var comps *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "components" {
			comps = c
		}
	}
	if comps == nil {
		panic("cli_components_new: the components command is missing")
	}
	var lang string
	cmd := &cobra.Command{
		Use:   "new <name>",
		Short: "Start a component of your own in Rust or Python",
		Long: `Writes a folder with a small egress component that already works: it passes the
conformance suite, and its pack.sh makes the .kpkg a server installs. Change it
from there. Components in Go and TypeScript start from the examples in the docs.`,
		Example: "  kild components new my-proxy --lang rust\n  kild components new my-proxy --lang python",
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			tag := ""
			if version != "dev" && !strings.Contains(version, "+") { // a snapshot (0.2.0-snapshot+abc) has no tag
				tag = "v" + strings.TrimPrefix(version, "v")
			}
			if err := newComponent(args[0], lang, tag); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "written. Run it under the conformance suite, then pack it with sh pack.sh:")
			dir := args[0]
			if strings.Contains(dir, " ") {
				dir = `"` + dir + `"`
			}
			for _, c := range append([]string{"cd " + dir}, componentLangs[lang].try...) { // one by one: Windows PowerShell has no &&
				stdout.step("next", gInfo, strings.ReplaceAll(c, helloName, filepath.Base(args[0])))
			}
			for _, n := range componentLangs[lang].needs {
				if _, err := exec.LookPath(n[0]); err != nil {
					stdout.step(n[0], gWarn, "is not installed, and these commands need it. Get it from "+n[1]+" and open a new terminal")
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&lang, "lang", "", "rust or python")
	_ = cmd.RegisterFlagCompletionFunc("lang", cobra.FixedCompletions([]string{"rust", "python"}, cobra.ShellCompDirectiveNoFileComp))
	comps.AddCommand(cli(cmd))
}

// newComponent writes the project into dir; its last element is the component's name.
func newComponent(dir, lang, tag string) error {
	name := filepath.Base(filepath.Clean(dir))
	l, ok := componentLangs[lang]
	if !ok {
		e := &cliError{What: "No project for --lang " + lang, Why: "this command writes components in rust and python", Code: "unknown_language",
			Fix: "Go and TypeScript components start from an example: " + sdkRepo + "/tree/master/sdk"}
		if lang == "" {
			e.What, e.Fix, e.Cmd = "Which language?", "Name one:", "kild components new "+dir+" --lang rust"
		}
		return e
	}
	if !componentName.MatchString(name) || len(name) > 40 {
		return &cliError{What: fmt.Sprintf("%q cannot be a component's name", name), Why: "the name becomes its id (e/<name>), its program and its package file",
			Fix: "Use lower-case letters, digits and single dashes, up to 40, starting with a letter: my-proxy", Code: "bad_name"}
	}
	if lang == "rust" && slices.Contains([]string{"build", "deps", "examples", "incremental", "kild-component"}, name) {
		return &cliError{What: fmt.Sprintf("%q cannot be a Rust component's name", name), Why: "cargo or the SDK uses that name for something of its own",
			Fix: "Choose another one: my-" + name, Code: "bad_name"}
	}
	if have, err := os.ReadDir(dir); err == nil && len(have) > 0 {
		return &cliError{What: dir + " already exists and is not empty", Why: "a new project would mix with the files in it", Fix: "Choose another name, or remove the folder first.", Code: "exists"}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return &cliError{What: "Cannot write to " + dir, Why: err.Error(), Fix: "Choose a folder that you can write to.", Code: "not_writable"}
	}
	title := strings.ToUpper(name[:1]) + strings.ReplaceAll(name[1:], "-", " ")
	change := strings.NewReplacer(l.dependency, l.source(tag), helloName, name, "Hello egress", title)
	err := fs.WalkDir(l.files, "template", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("template", filepath.FromSlash(p))
		to := filepath.Join(dir, change.Replace(rel))
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		b, err := fs.ReadFile(l.files, p)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(to, ".sh") {
			mode = 0o755
		}
		return os.WriteFile(to, []byte(change.Replace(string(b))), mode)
	})
	if err != nil {
		return &cliError{What: "The project in " + dir + " could not be written", Why: err.Error(),
			Fix: "Check that the disk has room and that you may write there, or choose another folder. If " + dir + " is there now, remove it first: it is not complete.", Code: "not_writable"}
	}
	return nil
}
