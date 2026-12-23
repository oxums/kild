//go:build !usercli

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"

	// Built-in fakes: registered with sdk.Register, so `kild conformance c/fake`
	// and dev mode (same package) can run them in-process.
	_ "github.com/lu2000luk/kild/plugins/ai/fake"
	_ "github.com/lu2000luk/kild/plugins/buildcache/fake"
	_ "github.com/lu2000luk/kild/plugins/builder/fake"
	_ "github.com/lu2000luk/kild/plugins/chat/fake"
	_ "github.com/lu2000luk/kild/plugins/container/fake"
	_ "github.com/lu2000luk/kild/plugins/dns/fake"
	_ "github.com/lu2000luk/kild/plugins/egress/fake"
	_ "github.com/lu2000luk/kild/plugins/function/fake"
	_ "github.com/lu2000luk/kild/plugins/ingress/fake"
	_ "github.com/lu2000luk/kild/plugins/kv/fake"
	_ "github.com/lu2000luk/kild/plugins/network/fake"
	_ "github.com/lu2000luk/kild/plugins/queue/fake"
	_ "github.com/lu2000luk/kild/plugins/source/fake"
	_ "github.com/lu2000luk/kild/plugins/storage/fake"
	_ "github.com/lu2000luk/kild/plugins/telemetry/fake"
	_ "github.com/lu2000luk/kild/plugins/volume/fake"
	// Copy-on-write volume drivers: real filesystems, but resolvable by id so
	// `kild conformance v/btrfs` runs them in-process on a Linux host.
	_ "github.com/lu2000luk/kild/plugins/volume/btrfs"
	_ "github.com/lu2000luk/kild/plugins/volume/image"
	_ "github.com/lu2000luk/kild/plugins/volume/zfs"
)

func init() {
	var (
		kind, cfgArg, filter string
		asJSON, list, wasm   bool
		timeout              time.Duration
	)
	cmd := &cobra.Command{
		Use:   "conformance [--kind <kind>] <component> [arguments…]",
		Short: "Run a component's conformance suite",
		Long: `Runs the golden scenarios for a component kind against a component.

<component> is a component binary (run in process mode, through the real
handshake) or the id of a built-in component such as c/fake (run in-process).
For a component in a script, give the command that runs it; put -- before a
command with flags of its own. --kind defaults to the component's own kind.
--wasm runs a component written as WebAssembly the way a server does: behind
f-wasm, with its limits (KILD_COMPONENT_WASM_MEMORY and so on) and its sandbox.
It may reach any public host here; installed, only the ones its package declares.

Examples:
  kild conformance c/fake
  kild conformance --kind container ./bin/c-mybackend
  kild conformance node hello.ts
  kild conformance -- python3 -m hello
  kild conformance --kind egress --wasm target/wasm32-wasip2/release/hello.wasm
  kild conformance --config '{"pullSeconds":0.1}' --run 'restart' c/fake
  kild conformance --list`,
		Args: func(cmd *cobra.Command, args []string) error {
			if list {
				return nil
			}
			return cobra.MinimumNArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if list {
				return listSuites(out, kind)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()

			def, err := resolveComponent(ctx, args, wasm)
			if err != nil {
				return err
			}
			cfg, err := readConfig(cfgArg)
			if err != nil {
				return err
			}
			p := newPrinter(out, asJSON)
			start := time.Now()
			var settings *config.Resolver // nil: defaults and KILD_* env
			if timeout > 0 {
				settings = config.NewResolver(nil, map[string]any{"conformance.scenario.timeout": timeout.Milliseconds(), "conformance.scenario.builder_timeout": timeout.Milliseconds()})
			}
			results, err := conformance.Run(ctx, conformance.Options{Kind: kind, Definition: def, Config: cfg, Filter: filter, Report: p.result, Settings: settings})
			if err != nil {
				return err
			}
			passed, failed, skipped := conformance.Summary(results)
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				_ = enc.Encode(map[string]any{"component": def.ID, "results": results, "passed": passed, "failed": failed, "skipped": skipped})
			} else {
				// The exit status carries the result; the summary line is cosmetic.
				_, _ = fmt.Fprintf(out, "\n%s  %d passed, %d failed, %d skipped in %s\n",
					p.paint(failed == 0, "PASS", "FAIL"), passed, failed, skipped, time.Since(start).Round(time.Millisecond))
			}
			if failed > 0 {
				cmd.SilenceErrors = true
				return conformance.ErrFailed
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "contract to test (default: the component's kind)")
	cmd.Flags().StringVar(&cfgArg, "config", "", "instance config merged over the schema defaults: inline JSON or @file.json")
	cmd.Flags().StringVar(&filter, "run", "", "only scenarios whose kind/name matches this regexp")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print results as JSON")
	cmd.Flags().BoolVar(&wasm, "wasm", false, "the component is a WebAssembly file")
	cmd.Flags().BoolVar(&list, "list", false, "list kinds, scenarios and built-in components")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "per-scenario limit, e.g. 30m (default: conformance.scenario.timeout, or .builder_timeout for builders)")
	root.AddCommand(cmd)
}

// resolveComponent turns the arguments into a Definition: a built-in id runs in-process, a file or a
// program on PATH in process mode, with the other arguments, and a WebAssembly file in mode wasm.
func resolveComponent(ctx context.Context, args []string, wasm bool) (component.Definition, error) {
	arg := args[0]
	bin := ""
	if st, err := os.Stat(arg); err == nil && !st.IsDir() {
		bin, _ = filepath.Abs(arg)
	} else if f, ok := sdk.Builtin(arg); ok && len(args) == 1 {
		return component.Definition{ID: arg, Mode: component.ModeInProc, Factory: f}, nil
	} else if bin, err = exec.LookPath(arg); err != nil {
		return component.Definition{}, fmt.Errorf("%q is neither a file, a program on PATH nor a built-in component (built-ins: %s)", arg, strings.Join(sdk.Builtins(), ", "))
	}
	def := component.Definition{Mode: component.ModeProcess, Binary: bin, Args: args[1:]}
	if wasm {
		if len(args) > 1 {
			return def, fmt.Errorf("a component in WebAssembly gets no arguments, and there are %q. Give only the .wasm file", args[1:])
		}
		def.Mode, def.Permissions = component.ModeWasm, []component.Permission{{Name: "internet"}}
	} else if strings.EqualFold(filepath.Ext(bin), ".wasm") {
		return def, fmt.Errorf("%s is WebAssembly, which no system starts by itself. Add --wasm", arg)
	}
	info, err := conformance.Discover(ctx, def, nil)
	if err != nil {
		return def, fmt.Errorf("%s did not start as a Kild component: %w", strings.Join(args, " "), err)
	}
	def.ID = info.ID
	return def, nil
}

func readConfig(arg string) (json.RawMessage, error) {
	if arg == "" {
		return nil, nil
	}
	data := []byte(arg)
	if strings.HasPrefix(arg, "@") {
		var err error
		if data, err = os.ReadFile(arg[1:]); err != nil {
			return nil, err
		}
	}
	if !json.Valid(data) {
		return nil, fmt.Errorf("--config is not valid JSON")
	}
	return data, nil
}

func listSuites(out io.Writer, only string) error {
	var b strings.Builder
	kinds := conformance.Kinds()
	if only != "" {
		kinds = []string{only}
	}
	for _, k := range append([]string{"component"}, kinds...) {
		fmt.Fprintf(&b, "%s\n", k)
		for _, s := range conformance.Scenarios(k) {
			if k != "component" && isComponentScenario(s.Name) {
				continue
			}
			fmt.Fprintf(&b, "  %-20s %s\n", s.Name, s.Description)
		}
		if k == "component" {
			b.WriteString("  (run for every kind)\n")
		}
	}
	fmt.Fprintf(&b, "\nbuilt-in components: %s\n", strings.Join(sdk.Builtins(), ", "))
	_, err := io.WriteString(out, b.String())
	return err
}

func isComponentScenario(name string) bool {
	for _, s := range conformance.Scenarios("component") {
		if s.Name == name {
			return true
		}
	}
	return false
}

type printer struct {
	out   io.Writer
	json  bool
	color bool
}

func newPrinter(out io.Writer, asJSON bool) *printer {
	color := false
	if f, ok := out.(*os.File); ok && os.Getenv("NO_COLOR") == "" {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			color = true
		}
	}
	return &printer{out: out, json: asJSON, color: color}
}

func (p *printer) paint(ok bool, yes, no string) string {
	s, code := no, "31"
	if ok {
		s, code = yes, "32"
	}
	if !p.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (p *printer) result(r conformance.Result) {
	if p.json {
		return
	}
	mark := p.paint(r.Passed, "✓", "✗")
	if r.Skipped {
		mark = "○"
	}
	// Progress output: a failed terminal write must not abort the run.
	_, _ = fmt.Fprintf(p.out, "%s %-10s %-20s %6s\n", mark, r.Kind, r.Scenario, r.Duration.Round(time.Millisecond))
	for _, m := range r.Messages {
		_, _ = fmt.Fprintf(p.out, "      %s\n", m)
	}
}
