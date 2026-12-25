// Package deno is f/deno: isolate-tier functions on Deno (docs/10), with
// Deno's permission flags per function. It shares the adapter, the bundler
// and the TypeScript bootstrap with f/workerd (D13).
//
// Each function runs as `deno serve --host 127.0.0.1 --port N worker.js`
// (Deno serves a module's `export default { fetch }`, the same shape
// workerd runs), with an environment holding only its own variables and
// --allow-* flags from its permissions (docs.deno.com/runtime/fundamentals/security).
package deno

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/isolate"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "f/deno"

func init() { sdk.Register(ID, New) }

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Deno functions",
  "properties": {
    "binary": {"type": "string", "default": "deno", "title": "Deno binary",
      "description": "Path to deno, or a name looked up on PATH (deno is also found in ~/.deno/bin). The add form shows the install command for this host.", "x-ui": {"group": "Runtime", "order": 1, "placeholder": "/usr/local/bin/deno"}},
    "cacheDir": {"type": "string", "default": "", "title": "Module cache (DENO_DIR)",
      "description": "Where Deno keeps downloaded npm: and jsr: modules. Empty: inside this runner's state directory.", "x-ui": {"group": "Runtime", "order": 2}},
    "extraFlags": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "title": "Extra flags",
      "description": "Added to every deno serve command, e.g. --v8-flags=--max-old-space-size=256.", "x-ui": {"group": "Runtime", "order": 3}},
    "startTimeoutMs": {"type": "integer", "default": 15000, "minimum": 500, "maximum": 600000, "title": "Start timeout",
      "description": "How long a function's Deno process may take to listen (the first deploy of npm: imports downloads them).", "x-ui": {"group": "Limits", "order": 10, "unit": "ms"}},
    "defaultTimeoutMs": {"type": "integer", "default": 30000, "minimum": 100, "maximum": 3600000, "title": "Default call timeout",
      "description": "Per call, for functions that set none.", "x-ui": {"group": "Limits", "order": 11, "unit": "ms"}},
    "maxTimeoutMs": {"type": "integer", "default": 300000, "minimum": 100, "maximum": 3600000, "title": "Longest call timeout",
      "description": "The longest timeout a function may set.", "x-ui": {"group": "Limits", "order": 12, "unit": "ms"}},
    "maxBundleBytes": {"type": "integer", "default": 10485760, "minimum": 1024, "maximum": 1073741824, "title": "Largest function",
      "description": "Source files of one function, summed.", "x-ui": {"group": "Limits", "order": 13, "unit": "bytes"}},
    "maxResponseBytes": {"type": "integer", "default": 10485760, "minimum": 1024, "maximum": 1073741824, "title": "Largest response",
      "x-ui": {"group": "Limits", "order": 14, "unit": "bytes"}},
    "defaultConcurrency": {"type": "integer", "default": 64, "minimum": 1, "maximum": 100000, "title": "Concurrent calls",
      "description": "Calls one function serves at once when it sets no limit; more wait.", "x-ui": {"group": "Limits", "order": 15}},
    "logLines": {"type": "integer", "default": 1000, "minimum": 10, "maximum": 1000000, "title": "Log lines kept",
      "description": "Recent output kept per function.", "x-ui": {"group": "Limits", "order": 16}},
    "logSettleMs": {"type": "integer", "default": 1, "minimum": 0, "maximum": 1000, "title": "Log settle time",
      "description": "How long each call waits after the answer so log lines printed just before it are kept with the invocation. Lines printed later still reach the function's logs. 0: no wait (fastest; the last lines may miss the invocation record).", "x-ui": {"group": "Limits", "order": 17, "unit": "ms", "advanced": true}},
    "egressDefault": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["*"], "title": "Default outbound hosts",
      "description": "Hosts (host or host:port) a function may reach when neither it nor its project's egress policy names any. * is the internet.", "x-ui": {"group": "Network", "order": 20}},
    "denyNet": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["localhost", "[::1]", "169.254.169.254", "168.63.129.16", "metadata.google.internal"], "title": "Always blocked hosts",
      "description": "Passed as --deny-net. 127.0.0.1 cannot be listed: deno serve listens there.", "x-ui": {"group": "Network", "order": 21}}
  }
}`)

// Runtime is f/deno's half of the shared adapter.
var Runtime = &isolate.Runtime{
	ID: ID, Name: "deno", Language: []string{"typescript", "javascript"}, Permissions: true, VersionArgs: []string{"--version"},
	Requirement: hostreq.Deno,
	Prepare:     prepare,
	Check:       check,
}

// Flags are the permission flags for m serving on port (tested on their own).
// With a host list, the function's own loopback port is granted too, so
// deno serve may listen; with the internet ("*"), --allow-net is bare.
// reads are files the function may read besides its permissions (its assets).
func Flags(cfg *isolate.Config, m *functionv1.Manifest, envKeys []string, port int, reads ...string) []string {
	keys := append(append([]string(nil), envKeys...), "KILD_TRIGGER_TOKEN")
	keys = append(keys, m.GetPermissions().GetEnv()...)
	out := []string{"--allow-env=" + strings.Join(dedupe(keys), ",")}
	if all, hosts := isolate.NetFlags(m, cfg); all {
		out = append(out, "--allow-net")
	} else {
		out = append(out, "--allow-net="+strings.Join(append(append([]string(nil), hosts...), fmt.Sprintf("127.0.0.1:%d", port)), ","))
	}
	// Azure's host service always: a runner saved before the default had it keeps its own list.
	out = append(out, "--deny-net="+strings.Join(dedupe(append(slices.Clone(cfg.DenyNet), "168.63.129.16")), ","))
	if r := dedupe(append(append([]string(nil), m.GetPermissions().GetRead()...), reads...)); len(r) > 0 {
		out = append(out, "--allow-read="+strings.Join(r, ","))
	}
	if w := m.GetPermissions().GetWrite(); len(w) > 0 {
		out = append(out, "--allow-write="+strings.Join(w, ","))
	}
	if mb := m.GetLimits().GetMemoryBytes(); mb > 0 {
		out = append(out, fmt.Sprintf("--v8-flags=--max-old-space-size=%d", max(mb>>20, 16)))
	}
	return out
}

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if x != "" && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func prepare(cfg *isolate.Config, dir string, port int, m *functionv1.Manifest, env map[string]string) (isolate.Launch, error) {
	keys := make([]string, 0, len(m.Env))
	for k := range m.Env {
		keys = append(keys, k)
	}
	args := []string{"serve", "--host", "127.0.0.1", "--port", fmt.Sprint(port), "--no-prompt", "--no-config", "--no-check"}
	var assets []string // binary files next to worker.js (D121), read by the bundle's loaders
	for _, f := range m.Files {
		if isolate.IsAsset(f.Path) {
			p, err := filepath.Abs(filepath.Join(dir, filepath.FromSlash(f.Path))) // deno runs in dir: no relative grants
			if err != nil {
				return isolate.Launch{}, err
			}
			assets = append(assets, p)
		}
	}
	args = append(args, Flags(cfg, m, keys, port, assets...)...)
	args = append(args, cfg.ExtraFlags...)
	args = append(args, "worker.js")
	e := isolate.BaseEnv()
	for k, v := range env {
		e[k] = v
	}
	e["NO_COLOR"] = "1"
	e["DENO_NO_UPDATE_CHECK"] = "1"
	otel(e, isolate.SignalsOf(env))
	if cfg.CacheDir != "" {
		e["DENO_DIR"] = cfg.CacheDir
	} else {
		e["DENO_DIR"] = filepath.Join(dir, "..", "..", "..", "deno-cache") // <state>/deno-cache, shared by its functions
	}
	return isolate.Launch{Args: args, Env: e}, nil
}

// otel turns on Deno's built-in OpenTelemetry for the signals Kild asked for
// (D130; docs.deno.com/runtime/fundamentals/open_telemetry): Deno.serve and
// fetch spans, the runtime's metrics, exported to the OTEL_EXPORTER_OTLP_*
// receiver Kild set. Console output is not exported (OTEL_DENO_CONSOLE=ignore):
// it reaches Kild through the process's output, tagged with its trace by
// the bootstrap, so a line is never stored twice. Exporting needs no
// --allow-net: Deno's exporter is outside its permission system. Variables
// the function sets itself win.
func otel(e map[string]string, s isolate.Signals) {
	if !s.Traces && !s.Metrics || e["OTEL_EXPORTER_OTLP_ENDPOINT"] == "" {
		return
	}
	for k, v := range map[string]string{"OTEL_DENO": "true", "OTEL_DENO_CONSOLE": "ignore",
		"OTEL_DENO_TRACING": strconv.FormatBool(s.Traces), "OTEL_DENO_METRICS": strconv.FormatBool(s.Metrics)} {
		if _, set := e[k]; !set {
			e[k] = v
		}
	}
}

func check(_ *isolate.Config, _ *functionv1.Manifest, b *isolate.Bundle) (errs, warns []string) {
	for _, imp := range b.External {
		switch {
		case strings.HasPrefix(imp, "npm:"), strings.HasPrefix(imp, "jsr:"), strings.HasPrefix(imp, "node:"),
			strings.HasPrefix(imp, "https:"), strings.HasPrefix(imp, "http:"):
		case strings.HasPrefix(imp, "cloudflare:"):
			errs = append(errs, fmt.Sprintf("%s is a workerd module: Deno cannot load it; use f/workerd, or drop the import", imp))
		default:
			errs = append(errs, fmt.Sprintf("%q is a bare import Deno cannot resolve without a config: write npm:%s@<version> (or jsr:…)", imp, imp))
		}
	}
	return errs, warns
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return isolate.Plugin(env, Runtime, sdk.Info{
		ID: ID, Kind: "function", Version: "0.1.0", DisplayName: "Deno functions", Icon: "zap",
		Description:    "Runs functions on Deno: TypeScript, npm: and jsr: imports, and permission flags per function. One deno process per function.",
		DocsURL:        "https://docs.deno.com/runtime/fundamentals/security/",
		Contracts:      map[string][]string{"function": {"1.0"}},
		InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
	})
}
