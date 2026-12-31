package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
)

type apiVariable struct {
	Name     string `json:"name"`
	Value    string `json:"value,omitempty"`
	Sealed   bool   `json:"sealed"`
	Shared   bool   `json:"shared,omitempty"`
	Platform bool   `json:"platform,omitempty"`
	Scope    string `json:"scope"`
}

// resolvedVars is GET /v1/resources/{id}/variables/resolved: every reference expanded,
// shared and platform values included, sealed ones (and values built from them) masked.
type resolvedVars struct {
	Variables []struct {
		Name   string `json:"name"`
		Value  string `json:"value,omitempty"`
		Secret bool   `json:"secret,omitempty"`
	} `json:"variables"`
	Warnings []string `json:"warnings"`
}

func fetchResolved(ctx context.Context, s *service) (*resolvedVars, error) {
	var rv resolvedVars
	if err := s.c.do(ctx, http.MethodGet, "/v1/resources/"+url.PathEscape(s.id)+"/variables/resolved", nil, nil, &rv); err != nil {
		return nil, err
	}
	return &rv, nil
}

func fetchVariables(cmd *cobra.Command, arg string) (*service, []apiVariable, error) {
	s, err := resolveService(cmd, arg)
	if err != nil {
		return nil, nil, err
	}
	var vs []apiVariable
	if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(s.id)+"/variables", nil, nil, &vs); err != nil {
		return nil, nil, err
	}
	sort.SliceStable(vs, func(i, j int) bool { return vs[i].Name < vs[j].Name })
	return s, vs, nil
}

// dotenvQuote formats one KEY=value line that dotenv parsers, docker --env-file
// readers and `set -a; . file` shells all read back unchanged.
func dotenvQuote(name, v string) string {
	if v != "" && !strings.ContainsAny(v, " \t\r\n\"'\\$`#=") {
		return name + "=" + v
	}
	if !strings.ContainsAny(v, "'\r\n") {
		return name + "='" + v + "'" // single quotes: nothing inside is expanded
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`", "\n", `\n`, "\r", `\r`)
	return name + `="` + r.Replace(v) + `"`
}

func init() {
	var reveal, envFile bool
	vars := &cobra.Command{
		Use:     "variables [service]",
		Aliases: []string{"vars", "env"},
		Short:   "List a service's variables",
		Long: `Lists the linked service's variables, including the ones Kild provides (KILD_*).
Values are masked unless you pass --reveal. Sealed variables never leave the server,
so they are listed without a value.

--env-file prints KEY=value lines (with real values, quoted so dotenv, docker
--env-file and shells read them back unchanged): redirect it to a file you don't commit.`,
		Example: `  kild variables
  kild variables api --reveal
  kild variables --env-file > .env.local
  kild variables --json | jq -r '.[] | select(.sealed) | .name'`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, vs, err := fetchVariables(cmd, firstArg(args))
			if err != nil {
				return err
			}
			switch {
			case envFile:
				fmt.Printf("# %s · kild variables --env-file\n", s.name)
				for _, v := range vs {
					if v.Sealed {
						fmt.Printf("# %s is sealed: its value never leaves the server\n", v.Name)
						continue
					}
					fmt.Println(dotenvQuote(v.Name, v.Value))
				}
				return nil
			case flagJSON:
				if !reveal {
					for i := range vs {
						if vs[i].Value != "" && !vs[i].Platform {
							vs[i].Value = mask
						}
					}
				}
				return printJSON(vs)
			}
			printVariables(stdout, s.name, vs, reveal)
			return nil
		},
	}
	vars.Flags().BoolVar(&reveal, "reveal", false, "show values instead of masking them")
	vars.Flags().BoolVar(&envFile, "env-file", false, "print KEY=value lines (real values) for a .env file")
	root.AddCommand(cli(clientFlags(vars)))

	var keepLocal bool
	run := &cobra.Command{
		Use:   "run -- <command> [args…]",
		Short: "Run a local command with the service's variables",
		Long: `Runs a command on this computer with the linked service's variables in its
environment, so local code talks to the same databases and APIs. Values are the ones a
deploy would get now: ${{ … }} references expanded, shared and KILD_* values included.
The service's values win over your shell's; with --keep-local your shell's win. Sealed
variables, and values built from them, never leave the server and are left out (kild
says which).

kild exits with the command's exit code, and Ctrl+C reaches the command.`,
		Example: `  kild run -- npm run dev
  kild run -- go test ./...
  kild run --service api -- python manage.py migrate
  kild run --keep-local -- env`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _ := cmd.Flags().GetString("service")
			s, err := resolveService(cmd, svc)
			if err != nil {
				return err
			}
			rv, err := fetchResolved(cmd.Context(), s)
			if err != nil {
				return err
			}
			return runWithVariables(s, rv, args, keepLocal)
		},
	}
	run.Flags().SetInterspersed(false) // everything after the command is the command's
	run.Flags().BoolVar(&keepLocal, "keep-local", false, "variables already set in your shell win over the service's")
	run.Flags().String("service", "", "service name or id (default: the linked one)")
	_ = run.RegisterFlagCompletionFunc("service", completeServices)
	root.AddCommand(cli(clientFlags(run)))
}

func firstArg(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

const mask = "••••••••"

func printVariables(t *tw, name string, vs []apiVariable, reveal bool) {
	if len(vs) == 0 {
		t.step("vars", gInfo, name+" has no variables.")
		return
	}
	w := 0
	for _, v := range vs {
		w = max(w, len(v.Name))
	}
	m := mask
	if !t.uni {
		m = "********"
	}
	for _, v := range vs {
		val, g := m, gInfo
		switch {
		case v.Sealed:
			val, g = t.paint(rDim, "sealed"), gDone
		case reveal || v.Platform: // KILD_* are ids and names, not secrets
			val = sanitize(v.Value)
		case v.Value == "":
			val = t.paint(rDim, "(empty)")
		}
		var tags []string
		if v.Platform {
			tags = append(tags, "kild")
		}
		if v.Shared {
			tags = append(tags, "shared")
		}
		if v.Scope != "" && v.Scope != "both" {
			tags = append(tags, v.Scope+" only")
		}
		suffix := ""
		if len(tags) > 0 {
			suffix = t.paint(rDim, "  "+strings.Join(tags, ", "))
		}
		line := v.Name + strings.Repeat(" ", w-len(v.Name)+2) + val + suffix
		t.printf("%s\n", ansi.Truncate(fmt.Sprintf("%s %s %s", t.label(""), t.glyph(g), line), max(t.width, 60), "…"))
	}
	if !reveal {
		t.note("", "Values are masked: --reveal shows them.")
	}
}

// runWithVariables runs args with rv added to the environment and exits with its code.
func runWithVariables(s *service, rv *resolvedVars, args []string, keepLocal bool) error {
	env := os.Environ()
	have := map[string]bool{}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		have[strings.ToUpper(k)] = true
	}
	var sealed []string
	n := 0
	for _, v := range rv.Variables {
		if v.Secret {
			sealed = append(sealed, v.Name)
			continue
		}
		if keepLocal && have[strings.ToUpper(v.Name)] {
			continue
		}
		env = append(env, v.Name+"="+v.Value) // later entries win in exec
		n++
	}
	if !flagJSON {
		stderr.step("run", gInfo, fmt.Sprintf("%s with %s from %s", strings.Join(args, " "), plural(n, "variable"), s.name))
		if len(sealed) > 0 {
			stderr.step("run", gWarn, "Left out (sealed, or built from a sealed value; never sent to this computer): "+strings.Join(sealed, ", ")+". Set them in your shell if the command needs them.")
		}
		for _, w := range rv.Warnings {
			stderr.step("run", gWarn, w)
		}
	}
	return runCommand(args, env)
}

// runCommand runs args and exits with its code.
func runCommand(args, env []string) error {
	c := exec.Command(args[0], args[1:]...) //nolint:gosec // running the user's command is the point
	c.Env, c.Stdin, c.Stdout, c.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	if err := c.Start(); err != nil {
		e := &cliError{What: "Can't run " + args[0], Why: err.Error(), Code: "run_failed"}
		if errors.Is(err, exec.ErrNotFound) {
			e.Why = args[0] + " is not on your PATH."
			e.Fix = "Check the spelling, install it, or give its full path."
		}
		return e
	}
	// Ctrl+C reaches the child on its own (same process group / console); forward
	// SIGTERM where signals exist, and don't die before the child does.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		for s := range sig {
			if runtime.GOOS != "windows" && s != os.Interrupt {
				_ = c.Process.Signal(s)
			}
		}
	}()
	err := c.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := ee.ExitCode()
		if code < 0 {
			code = 1 // killed by a signal
		}
		return exitCode(code)
	}
	if err != nil {
		return err
	}
	return nil
}
