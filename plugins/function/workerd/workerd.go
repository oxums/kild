// Package workerd is f/workerd: isolate-tier functions on workerd, the
// open-source Workers runtime (docs/10). It shares the adapter, the bundler
// and the TypeScript bootstrap with f/deno (D13).
//
// Each function gets a generated config.capnp (github.com/cloudflare/workerd,
// src/workerd/server/workerd.capnp): one module worker with the bundle as its
// ES module, variables as text bindings, an HTTP socket on a loopback port,
// and global fetch() through a "network" service whose allow list is
// ["public"] (no loopback or private addresses).
package workerd

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	functionv1 "github.com/oxums/kild/gen/kild/function/v1"
	"github.com/oxums/kild/plugins/function/internal/isolate"
	"github.com/oxums/kild/plugins/hostreq"
	sdk "github.com/oxums/kild/sdk/go"
)

const ID = "f/workerd"

func init() { sdk.Register(ID, New) }

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "workerd functions",
  "properties": {
    "binary": {"type": "string", "default": "workerd", "title": "workerd binary",
      "description": "Path to workerd, or a name looked up on PATH (workerd is also found in ~/.local/bin). The add form shows the install command for this host; or download it from github.com/cloudflare/workerd/releases.", "x-ui": {"group": "Runtime", "order": 1, "placeholder": "/usr/local/bin/workerd"}},
    "compatibilityDate": {"type": "string", "default": "2025-09-01", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$", "title": "Compatibility date",
      "description": "Used by functions that set none; must not be newer than the workerd binary.", "x-ui": {"group": "Runtime", "order": 2}},
    "compatibilityFlags": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["nodejs_compat"], "title": "Compatibility flags",
      "description": "nodejs_compat lets functions import node: modules.", "x-ui": {"group": "Runtime", "order": 3}},
    "extraFlags": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "title": "Extra flags",
      "description": "Added to every workerd serve command, e.g. --verbose.", "x-ui": {"group": "Runtime", "order": 4}},
    "startTimeoutMs": {"type": "integer", "default": 15000, "minimum": 500, "maximum": 600000, "title": "Start timeout",
      "x-ui": {"group": "Limits", "order": 10, "unit": "ms"}},
    "defaultTimeoutMs": {"type": "integer", "default": 30000, "minimum": 100, "maximum": 3600000, "title": "Default call timeout",
      "x-ui": {"group": "Limits", "order": 11, "unit": "ms"}},
    "maxTimeoutMs": {"type": "integer", "default": 300000, "minimum": 100, "maximum": 3600000, "title": "Longest call timeout",
      "x-ui": {"group": "Limits", "order": 12, "unit": "ms"}},
    "maxBundleBytes": {"type": "integer", "default": 10485760, "minimum": 1024, "maximum": 1073741824, "title": "Largest function",
      "x-ui": {"group": "Limits", "order": 13, "unit": "bytes"}},
    "maxResponseBytes": {"type": "integer", "default": 10485760, "minimum": 1024, "maximum": 1073741824, "title": "Largest response",
      "x-ui": {"group": "Limits", "order": 14, "unit": "bytes"}},
    "defaultConcurrency": {"type": "integer", "default": 64, "minimum": 1, "maximum": 100000, "title": "Concurrent calls",
      "x-ui": {"group": "Limits", "order": 15}},
    "logLines": {"type": "integer", "default": 1000, "minimum": 10, "maximum": 1000000, "title": "Log lines kept",
      "x-ui": {"group": "Limits", "order": 16}},
    "logSettleMs": {"type": "integer", "default": 1, "minimum": 0, "maximum": 1000, "title": "Log settle time",
      "description": "How long each call waits after the answer so log lines printed just before it are kept with the invocation. Lines printed later still reach the function's logs. 0: no wait (fastest; the last lines may miss the invocation record).", "x-ui": {"group": "Limits", "order": 17, "unit": "ms", "advanced": true}},
    "egressDefault": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["*"], "title": "Default outbound",
      "description": "* lets functions reach public addresses. workerd filters by address, not host name: a host list blocks all outbound traffic (use f/deno for host allow-lists).", "x-ui": {"group": "Network", "order": 20}}
  }
}`)

// Runtime is f/workerd's half of the shared adapter.
var Runtime = &isolate.Runtime{
	ID: ID, Name: "workerd", Language: []string{"typescript", "javascript"}, VersionArgs: []string{"--version"},
	Requirement: hostreq.Workerd,
	Prepare:     prepare,
	Check:       check,
	Assets:      isolate.AssetsModules,
}

// quote is a Cap'n Proto text literal.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// Config is the config.capnp for one function (tested on its own).
func Config(cfg *isolate.Config, m *functionv1.Manifest, port int, env map[string]string) string {
	date := m.CompatibilityDate
	if date == "" {
		date = cfg.CompatibilityDate
	}
	if date == "" {
		date = "2025-09-01"
	}
	allow := `["public"]`
	if all, _ := isolate.NetFlags(m, cfg); !all {
		allow = `[]` // a host list cannot be enforced by address: fail closed
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var binds []string
	for _, k := range keys {
		binds = append(binds, fmt.Sprintf("(name = %s, text = %s)", quote(k), quote(env[k])))
	}
	flags := make([]string, len(cfg.CompatibilityFlags))
	als := false
	for i, f := range cfg.CompatibilityFlags {
		flags[i] = quote(f)
		als = als || f == "nodejs_compat" || f == "nodejs_compat_v2" || f == "nodejs_als"
	}
	if !als { // the bootstrap's telemetry prelude imports node:async_hooks (AsyncLocalStorage)
		flags = append(flags, quote("nodejs_als"))
	}
	// Telemetry (D130): spans and metrics go to the OTLP receiver through a
	// service of their own, bound as KILD_OTLP, never through globalOutbound,
	// so the function's egress rules do not apply to them and open nothing.
	otlp := ""
	if s := isolate.SignalsOf(env); s.Traces || s.Metrics {
		if addr := isolate.OTLPAddress(env["OTEL_EXPORTER_OTLP_ENDPOINT"]); addr != "" {
			otlp = fmt.Sprintf("\n    (name = \"kild-otlp\", external = (address = %s, http = ())),", quote(addr))
			binds = append(binds, `(name = "KILD_OTLP", service = "kild-otlp")`)
		}
	}
	mods := []string{`(name = "worker.js", esModule = embed "worker.js")`}
	for _, f := range m.Files { // binary files (D121), written next to worker.js: a wasm module or an ArrayBuffer
		if isolate.IsAsset(f.Path) {
			kind := "data"
			if path.Ext(f.Path) == ".wasm" {
				kind = "wasm"
			}
			mods = append(mods, fmt.Sprintf("(name = %s, %s = embed %s)", quote(f.Path), kind, quote(f.Path)))
		}
	}
	return fmt.Sprintf(`# Generated by Kild (f/workerd) for function %s. Do not edit: redeploy instead.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "main", worker = .fn),
    (name = "internet", network = (allow = %s, deny = ["168.63.129.16/32"], tlsOptions = (trustBrowserCas = true))),%s
  ],
  sockets = [ (name = "http", address = "127.0.0.1:%d", http = (), service = "main") ],
);

const fn :Workerd.Worker = (
  modules = [ %s ],
  compatibilityDate = %s,
  compatibilityFlags = [%s],
  bindings = [%s],
  globalOutbound = "internet",
);
`, strings.ReplaceAll(m.FunctionId, "\n", " "), allow, otlp, port, strings.Join(mods, ", "), quote(date), strings.Join(flags, ", "), strings.Join(binds, ", "))
}

func prepare(cfg *isolate.Config, dir string, port int, m *functionv1.Manifest, env map[string]string) (isolate.Launch, error) {
	if err := os.WriteFile(filepath.Join(dir, "config.capnp"), []byte(Config(cfg, m, port, env)), 0o600); err != nil {
		return isolate.Launch{}, err
	}
	args := append([]string{"serve", "config.capnp"}, cfg.ExtraFlags...)
	return isolate.Launch{Args: args, Env: isolate.BaseEnv()}, nil
}

func check(cfg *isolate.Config, m *functionv1.Manifest, b *isolate.Bundle) (errs, warns []string) {
	for _, imp := range b.External {
		switch {
		case strings.HasPrefix(imp, "cloudflare:"), strings.HasPrefix(imp, "node:"):
		default:
			errs = append(errs, fmt.Sprintf("%s cannot be loaded by workerd, which has no package manager: import files of the function, node: modules, or deploy on f/deno for npm: and jsr: imports", imp))
		}
	}
	if all, hosts := isolate.NetFlags(m, cfg); !all {
		if len(hosts) > 0 {
			warns = append(warns, "workerd filters outbound traffic by address, not host name: with the host list "+strings.Join(hosts, ", ")+" this function can reach nothing. Use f/deno for host allow-lists, or allow *")
		}
	}
	if len(m.GetPermissions().GetEnv()) > 0 {
		warns = append(warns, "workerd passes variables as bindings: env permissions are ignored")
	}
	return errs, warns
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return isolate.Plugin(env, Runtime, sdk.Info{
		ID: ID, Kind: "function", Version: "0.1.0", DisplayName: "workerd functions", Icon: "svgl:cloudflare-workers",
		Description:    "Runs Workers-compatible functions on workerd, the open-source Cloudflare Workers runtime. One workerd process per function.",
		DocsURL:        "https://github.com/cloudflare/workerd",
		Contracts:      map[string][]string{"function": {"1.0"}},
		InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
	})
}
