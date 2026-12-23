// Package wasm is f/wasm: functions that are WebAssembly components (docs/10,
// D123). One Rust process per server, f-wasm (tools/f-wasm), runs all of them
// with Wasmtime; this package starts it, feeds it, restarts it and answers
// kild.function.v1 for it.
//
//   - runner.go: which process runs, which functions it should have, and how it
//     is replaced without losing a call.
//   - proc.go: one process and its control protocol (tools/f-wasm/README.md).
//   - invoke.go, service.go: the contract.
//   - dataapi.go: the functions' tokens for Kild's data API.
//   - artifacts.go: the components on disk, by digest.
//   - compiled.go: compiled code from another runner, and for others.
//   - gvisor.go: the process inside gVisor, where that is wanted.
//   - host.go: what is read from this server (addresses, memory, the binary).
package wasm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/fwasm"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

// ID is the component's id.
const ID = "f/wasm"

func init() { sdk.Register(ID, New) }

// tableElements: Wasmtime's own default (20000) is little more than what one
// .NET app needs (10511, bytecodealliance/wasmtime#8504), and Python and
// JavaScript components bring a whole interpreter. Spin, which runs both, uses
// 100000 (spinframework/spin, crates/core/src/lib.rs); it costs address space
// (8 bytes each), not memory.
var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "WebAssembly functions",
  "properties": {
    "binary": {"type": "string", "default": "f-wasm", "title": "Runner binary",
      "description": "Path to f-wasm, or a name looked up on PATH. The default is also looked for next to the kild program; on Linux, Kild downloads it when it finds none.", "x-ui": {"group": "Runtime", "order": 1, "placeholder": "/usr/local/bin/f-wasm"}},
    "sandbox": {"type": "string", "enum": ["strict", "best-effort"], "default": "strict", "title": "Sandbox",
      "description": "The second wall around every function (Linux: no capabilities, Landlock, seccomp). strict refuses to run when the kernel lacks one of the three (Landlock: Linux 5.13 or newer; from 6.12 on it covers the most). best-effort takes what the kernel has: only for a server where you deploy every function yourself. Windows and macOS have none.", "x-ui": {"group": "Runtime", "order": 2, "widget": "radio"}},
    "gvisor": {"type": "string", "enum": ["auto", "on", "off"], "default": "auto", "title": "gVisor around the runner",
      "description": "Runs the whole runner process inside gVisor, so that a hole in Wasmtime does not reach this server's kernel. auto: on arm64 Linux, where Wasmtime calls its compiler less proven, if gVisor (runsc) is installed. on: always, and functions do not run without it. Costs some speed on every network request.", "x-ui": {"group": "Runtime", "order": 2.5, "widget": "radio", "advanced": true}},
    "wasi03": {"type": "boolean", "default": false, "title": "WASI 0.3 (experimental)",
      "description": "Also run components built for WASI 0.3 (wasi:http/handler@0.3). Wasmtime still calls its support experimental.", "x-ui": {"group": "Runtime", "order": 3, "advanced": true}},
    "startTimeoutMs": {"type": "integer", "default": 15000, "minimum": 500, "maximum": 600000, "title": "Start timeout",
      "description": "How long the runner process may take to get ready, and how long a call waits for it while it restarts.", "x-ui": {"group": "Runtime", "order": 4, "unit": "ms", "advanced": true}},
    "drainMs": {"type": "integer", "default": 30000, "minimum": 0, "maximum": 1800000, "title": "Drain time",
      "description": "When the runner process is replaced (new settings or a new binary), how long running calls may take to finish on the old one.", "x-ui": {"group": "Runtime", "order": 5, "unit": "ms", "advanced": true}},
    "compileJobs": {"type": "integer", "default": 2, "minimum": 1, "maximum": 256, "title": "Compile jobs",
      "description": "Components compiled at once, and the threads they are compiled on. Each takes a processor and some hundred MiB while it runs.", "x-ui": {"group": "Runtime", "order": 6, "advanced": true}},
    "compileTimeoutMs": {"type": "integer", "default": 120000, "minimum": 1000, "maximum": 3600000, "title": "Compile timeout",
      "description": "How long a deployment waits for its component to be compiled and loaded.", "x-ui": {"group": "Runtime", "order": 7, "unit": "ms", "advanced": true}},
    "compileMemoryBytes": {"type": "integer", "default": 2147483648, "minimum": 134217728, "maximum": 1099511627776, "title": "Memory to compile for other runners",
      "description": "The most memory a process may take that compiles a component for Kild's shared cache (functions.wasm.cache.shared). A component that needs more is compiled by each runner itself. Linux only.", "x-ui": {"group": "Runtime", "order": 7.5, "unit": "bytes", "advanced": true}},
    "cacheBytes": {"type": "integer", "default": 1073741824, "minimum": 1048576, "maximum": 1099511627776, "title": "Compile cache",
      "description": "Compiled components kept on disk, so that a restart does not compile them again.", "x-ui": {"group": "Runtime", "order": 8, "unit": "bytes", "advanced": true}},
    "epochTickMs": {"type": "integer", "default": 10, "minimum": 1, "maximum": 1000, "title": "Time slice",
      "description": "How often a busy function gives its processor to the others and its timeout is checked.", "x-ui": {"group": "Runtime", "order": 9, "unit": "ms", "advanced": true}},

    "defaultTimeoutMs": {"type": "integer", "default": 30000, "minimum": 100, "maximum": 1800000, "title": "Default call timeout",
      "description": "Per call, for functions that set none.", "x-ui": {"group": "Limits", "order": 20, "unit": "ms"}},
    "maxTimeoutMs": {"type": "integer", "default": 1800000, "minimum": 100, "maximum": 1800000, "title": "Longest call timeout",
      "description": "The longest timeout a function may set. The server's functions.invoke.max_timeout counts too.", "x-ui": {"group": "Limits", "order": 21, "unit": "ms"}},
    "fuelDefault": {"type": "integer", "default": 0, "minimum": 0, "maximum": 9007199254740991, "title": "Default fuel per call",
      "description": "How much one call may compute, for functions that set no fuel limit: about one unit for each WebAssembly instruction. 0: no limit but time. Counting makes functions slower.", "x-ui": {"group": "Limits", "order": 21.5, "advanced": true}},
    "memoryBytes": {"type": "integer", "default": 134217728, "minimum": 1048576, "maximum": 4294967296, "title": "Memory per call",
      "description": "The most memory one call may use, and what a function gets that sets no limit. A function may only set less.", "x-ui": {"group": "Limits", "order": 22, "unit": "bytes"}},
    "maxMemoryTotal": {"type": "integer", "default": 0, "minimum": 0, "maximum": 1099511627776, "title": "Memory for all calls",
      "description": "The most memory all running calls together may use. 0: half of this server's memory (2 GiB where it cannot be read).", "x-ui": {"group": "Limits", "order": 23, "unit": "bytes"}},
    "defaultConcurrency": {"type": "integer", "default": 64, "minimum": 1, "maximum": 100000, "title": "Concurrent calls",
      "description": "Calls one function answers at once when it sets no limit; more are refused as busy.", "x-ui": {"group": "Limits", "order": 24}},
    "projectShare": {"type": "integer", "default": 75, "minimum": 1, "maximum": 100, "title": "One project's share",
      "description": "The most of the call slots, the memory for all calls and the name lookups that one project's functions may take together, in percent, so that a busy project leaves some to the others. 100: no such limit.", "x-ui": {"group": "Limits", "order": 24.5, "unit": "%"}},
    "poolSlots": {"type": "integer", "default": 1000, "minimum": 1, "maximum": 30000, "title": "Call slots",
      "description": "Calls the runner answers at once, all functions together. A slot reserves address space, not memory.", "x-ui": {"group": "Limits", "order": 25, "advanced": true}},
    "poolWaitMs": {"type": "integer", "default": 1000, "minimum": 0, "maximum": 60000, "title": "Wait for a slot",
      "description": "How long a call waits when all call slots, or its project's share of them, are taken. After that it is answered with 503 and Retry-After; schedules and queue batches come again by themselves.", "x-ui": {"group": "Limits", "order": 25.5, "unit": "ms", "advanced": true}},
    "maxArtifactBytes": {"type": "integer", "default": 52428800, "minimum": 1024, "maximum": 1073741824, "title": "Largest component",
      "description": "The size of one function's .wasm file. A Python component is about 17 MB.", "x-ui": {"group": "Limits", "order": 26, "unit": "bytes"}},
    "maxResponseBytes": {"type": "integer", "default": 10485760, "minimum": 1024, "maximum": 1073741824, "title": "Largest buffered response",
      "description": "Only for calls whose answer is kept whole (Test, schedules and queues). Streamed answers have no limit.", "x-ui": {"group": "Limits", "order": 27, "unit": "bytes", "advanced": true}},
    "tableElements": {"type": "integer", "default": 100000, "minimum": 1000, "maximum": 10000000, "title": "Table size",
      "description": "The most function references a component's table may hold. Languages that bring an interpreter (Python, JavaScript, .NET) need many. Costs address space, not memory.", "x-ui": {"group": "Limits", "order": 28, "advanced": true}},

    "reuseIdleMs": {"type": "integer", "default": 30000, "minimum": 100, "maximum": 86400000, "title": "Keep a warm instance for",
      "description": "Only for functions that reuse a warm instance: how long one waits for the next call before it is thrown away.", "x-ui": {"group": "Warm instances", "order": 30, "unit": "ms", "advanced": true}},
    "reuseMaxRequests": {"type": "integer", "default": 1000, "minimum": 1, "maximum": 1000000000, "title": "Calls per warm instance",
      "description": "After so many calls a warm instance is replaced by a new one, whatever it remembers.", "x-ui": {"group": "Warm instances", "order": 31, "advanced": true}},
    "reuseMemoryPercent": {"type": "integer", "default": 75, "minimum": 1, "maximum": 100, "title": "Memory of a warm instance",
      "description": "A warm instance that has more than this part of the function's memory limit is replaced after its call, so that a function that forgets to free memory does not run out of it.", "x-ui": {"group": "Warm instances", "order": 32, "unit": "%", "advanced": true}},

    "logLines": {"type": "integer", "default": 1000, "minimum": 10, "maximum": 1000000, "title": "Log lines kept",
      "description": "Recent output kept per function.", "x-ui": {"group": "Logs", "order": 40}},
    "logLinesPerCall": {"type": "integer", "default": 1000, "minimum": 1, "maximum": 1000000, "title": "Log lines per call",
      "description": "What one call prints beyond this is not kept.", "x-ui": {"group": "Logs", "order": 41, "advanced": true}},
    "logLineBytes": {"type": "integer", "default": 16384, "minimum": 256, "maximum": 1048576, "title": "Longest log line",
      "description": "Longer lines are split.", "x-ui": {"group": "Logs", "order": 42, "unit": "bytes", "advanced": true}},
    "logSettleMs": {"type": "integer", "default": 250, "minimum": 0, "maximum": 10000, "title": "Log settle time",
      "description": "How long an answer waits at most for the last lines its call printed. It does not wait when they are all there.", "x-ui": {"group": "Logs", "order": 43, "unit": "ms", "advanced": true}},

    "egressDefault": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["*"], "title": "Default outbound hosts",
      "description": "Hosts (name, *.name, address range, each with :port if wanted) a function may reach when it names none itself. * is the internet. A project's egress policy always applies as well.", "x-ui": {"group": "Network", "order": 60, "widget": "tags"}},
    "allowCidrs": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "title": "Allowed private ranges",
      "description": "Exceptions to what no function may reach (private networks, metadata services, this server), e.g. 10.20.0.0/16.", "x-ui": {"group": "Network", "order": 61, "widget": "tags"}},
    "denyCidrs": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "title": "Also blocked ranges",
      "description": "Address ranges no function may reach, on top of the built-in list.", "x-ui": {"group": "Network", "order": 62, "widget": "tags"}},
    "hostPorts": {"type": "array", "items": {"type": "integer", "minimum": 1, "maximum": 65535}, "default": [], "title": "Ports open on this server",
      "description": "Ports on this server and its own networks that functions may connect to. Everything else there is refused.", "x-ui": {"group": "Network", "order": 63, "advanced": true}},
    "outboundConcurrency": {"type": "integer", "default": 128, "minimum": 1, "maximum": 100000, "title": "Outbound requests",
      "description": "Requests one function may have open at once; more wait.", "x-ui": {"group": "Network", "order": 64, "advanced": true}},
    "connectTimeoutMs": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 600000, "title": "Connect timeout",
      "description": "How long an outbound request may take to look up its host and connect.", "x-ui": {"group": "Network", "order": 65, "unit": "ms", "advanced": true}},
    "hostCheckMs": {"type": "integer", "default": 60000, "minimum": 1000, "maximum": 86400000, "title": "Server check interval",
      "description": "How often Kild looks for changes of this server's addresses, its DNS files and the runner binary.", "x-ui": {"group": "Network", "order": 66, "unit": "ms", "advanced": true}},
    "signatureMaxAgeMs": {"type": "integer", "default": 30000, "minimum": 1000, "maximum": 600000, "title": "Signature lifetime",
      "description": "How old a signed call to the runner may be. Raise it only if calls are refused as too old.", "x-ui": {"group": "Network", "order": 67, "unit": "ms", "advanced": true}}
  }
}`)

// Config is the instance's settings, documented in instanceSchema.
type Config struct {
	Binary              string   `json:"binary"`
	Sandbox             string   `json:"sandbox"`
	Gvisor              string   `json:"gvisor"`
	Wasi03              bool     `json:"wasi03"`
	StartTimeoutMs      int64    `json:"startTimeoutMs"`
	DrainMs             int64    `json:"drainMs"`
	CompileJobs         int      `json:"compileJobs"`
	CompileTimeoutMs    int64    `json:"compileTimeoutMs"`
	CompileMemoryBytes  uint64   `json:"compileMemoryBytes"`
	CacheBytes          uint64   `json:"cacheBytes"`
	EpochTickMs         uint64   `json:"epochTickMs"`
	DefaultTimeoutMs    uint32   `json:"defaultTimeoutMs"`
	MaxTimeoutMs        uint32   `json:"maxTimeoutMs"`
	FuelDefault         uint64   `json:"fuelDefault"`
	MemoryBytes         uint64   `json:"memoryBytes"`
	MaxMemoryTotal      uint64   `json:"maxMemoryTotal"`
	DefaultConcurrency  uint32   `json:"defaultConcurrency"`
	ProjectShare        uint32   `json:"projectShare"`
	PoolSlots           uint32   `json:"poolSlots"`
	PoolWaitMs          uint32   `json:"poolWaitMs"`
	ReuseIdleMs         uint64   `json:"reuseIdleMs"`
	ReuseMaxRequests    uint32   `json:"reuseMaxRequests"`
	ReuseMemoryPercent  uint32   `json:"reuseMemoryPercent"`
	MaxArtifactBytes    uint64   `json:"maxArtifactBytes"`
	MaxResponseBytes    int64    `json:"maxResponseBytes"`
	TableElements       uint64   `json:"tableElements"`
	LogLines            int      `json:"logLines"`
	LogLinesPerCall     uint64   `json:"logLinesPerCall"`
	LogLineBytes        int      `json:"logLineBytes"`
	LogSettleMs         int64    `json:"logSettleMs"`
	EgressDefault       []string `json:"egressDefault"`
	AllowCidrs          []string `json:"allowCidrs"`
	DenyCidrs           []string `json:"denyCidrs"`
	HostPorts           []uint16 `json:"hostPorts"`
	OutboundConcurrency uint64   `json:"outboundConcurrency"`
	ConnectTimeoutMs    uint64   `json:"connectTimeoutMs"`
	HostCheckMs         int64    `json:"hostCheckMs"`
	SignatureMaxAgeMs   uint32   `json:"signatureMaxAgeMs"`
}

func ms[T int64 | uint32](n T) time.Duration { return time.Duration(n) * time.Millisecond }

// parse reads settings over the schema's defaults.
func parse(raw json.RawMessage) (*Config, error) {
	sch, err := schema.Compile(instanceSchema)
	if err != nil {
		return nil, err
	}
	defaults, err := json.Marshal(sch.Defaults())
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	for _, b := range [][]byte{defaults, raw} {
		if len(b) == 0 {
			continue
		}
		if err := json.Unmarshal(b, cfg); err != nil {
			return nil, fmt.Errorf("read the settings: %w", err)
		}
	}
	return cfg, nil
}

// check finds what the schema cannot express.
func check(raw json.RawMessage) *componentv1.Diagnostics {
	d := manifest.NewDiag()
	cfg, err := parse(raw)
	if err != nil {
		d.Error("", "invalid", "%s", err)
		return d.D
	}
	if cfg.DefaultTimeoutMs > cfg.MaxTimeoutMs {
		d.Error("/defaultTimeoutMs", "too_large", "%d ms is over maxTimeoutMs (%d ms): lower it, or raise maxTimeoutMs", cfg.DefaultTimeoutMs, cfg.MaxTimeoutMs)
	}
	if cfg.MaxMemoryTotal > 0 && cfg.MaxMemoryTotal < cfg.MemoryBytes {
		d.Error("/maxMemoryTotal", "too_small", "%d bytes for all calls is less than one call may use (memoryBytes, %d): raise it, or set 0 for half of this server's memory", cfg.MaxMemoryTotal, cfg.MemoryBytes)
	}
	for name, list := range map[string][]string{"allowCidrs": cfg.AllowCidrs, "denyCidrs": cfg.DenyCidrs} {
		for i, s := range list {
			if _, err := prefix(s); err != nil {
				d.Error(fmt.Sprintf("/%s/%d", name, i), "invalid", "%s", err)
			}
		}
	}
	return d.D
}

// prefix reads "10.0.0.0/8" or a single address. The runner stops on a range it
// cannot read, so nothing unchecked may reach it.
func prefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" {
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return p, fmt.Errorf("%q is not an address range: write it like 203.0.113.0/24 or 2001:db8::/32", s)
	}
	return p.Masked(), nil
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	r := newRunner(env.StateDir, env.Logger)
	needs := []require.Requirement{hostreq.FWasm}
	if p, err := findBinary(hostreq.FWasm.Name); err == nil {
		needs[0].Paths = append(slices.Clone(needs[0].Paths), p) // the requirement card looks where the runner looks
	} else if fwasm.Downloads() {
		needs = nil // nobody has to install it
	}
	gvisor := hostreq.Runsc
	gvisor.Optional, gvisor.Why = true, "A second wall around the whole runner process: needed when this component's gvisor setting is on, and used by auto on arm64."
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "function", Version: "0.1.0", DisplayName: "WebAssembly functions", Icon: "box",
			Description:    "Runs WebAssembly components that answer HTTP (WASI 0.2): Rust, Go, JavaScript, Python and more. A fresh sandboxed instance per call (or a warm one, where a function asks for it), one runner process per server.",
			DocsURL:        "https://github.com/WebAssembly/wasi-http",
			Contracts:      map[string][]string{"function": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Requirements: append(needs, gvisor),
		},
		Validate: func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics { return check(raw) },
		Configure: func(ctx context.Context, raw json.RawMessage) error {
			cfg, err := parse(raw)
			if err != nil {
				return err
			}
			return r.configure(ctx, cfg)
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(functionv1connect.NewFunctionServiceHandler(&service{r: r}, opts...))
		},
		Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
			cfg, err := parse(raw)
			if err != nil {
				return &componentv1.TestConfigResponse{Message: err.Error()}
			}
			getBinary(ctx, cfg.Binary)
			version, err := r.version(cfg.Binary)
			if err != nil {
				return &componentv1.TestConfigResponse{Message: err.Error()}
			}
			runsc, err := gvisorFor(cfg.Gvisor)
			if err != nil {
				return &componentv1.TestConfigResponse{Message: err.Error()}
			}
			if runsc != "" {
				version += ", run inside gVisor (" + runsc + ")"
			}
			return &componentv1.TestConfigResponse{Ok: true, Message: "Found " + version}
		},
		Close: r.close,
	}, nil
}
