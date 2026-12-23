package component

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/component/nativeshim"
	"github.com/lu2000luk/kild/core/component/wasmhost"
	"github.com/lu2000luk/kild/core/config"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Components written as WebAssembly (D367, docs/04 "WebAssembly"): run.mode
// wasm. What one may do is decided by what it is given, so here, and only here,
// the permissions of the manifest are enforced.

// WasmPlatform is the key of run.binaries for run.mode wasm: one file for every platform.
const WasmPlatform = "wasm"

// WasmRunner is what the server brings for components in WebAssembly (plugins/function/fwasm).
type WasmRunner struct {
	// Find is the f-wasm program, downloaded when Kild has it for this system, or why it is not there and how to get it.
	Find  func(context.Context) (string, error)
	Env   func() []string               // everything it finds in its environment
	Rules func() (wasmhost.Node, error) // the addresses nothing reaches
}

const (
	mib = 1 << 20
	// farewell is what the calls of a component that ended get to pass their errors on.
	farewell = 100 * time.Millisecond
)

// Every limit of a component in WebAssembly. They apply at its next start.
var (
	setWasmMemory = config.NewInt("component.wasm.memory", 128*mib, config.UnitOf("bytes"), config.Range(mib, 4<<30),
		config.Desc("WebAssembly: memory", "What a component in WebAssembly may use, all its memories together. Over it, the component is stopped and starts again."))
	setWasmCallTimeout = config.NewDuration("component.wasm.call_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(100, 3_600_000),
		config.Desc("WebAssembly: time for a call", "How long one call may take before the component is stopped and starts again. It does one call at a time, so others wait for it."))
	setWasmStartTimeout = config.NewDuration("component.wasm.start_timeout", time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("WebAssembly: time to start", "Kild compiles a component each time it starts it: this is for the compiler and for what the component does before it is ready."))
	setWasmSandbox = config.NewEnum("component.wasm.sandbox", "strict", []string{"strict", "best-effort"},
		config.Desc("WebAssembly: sandbox", "The walls around the process that runs a component in WebAssembly, for the day it finds a hole in Wasmtime. strict: no component runs without all of them (Linux 5.13 or newer with Landlock). best-effort: take what the kernel has and say in the log what is missing."))
	setWasmRunnerMemory = config.NewInt("component.wasm.runner_memory", 1<<30, config.UnitOf("bytes"), config.Range(64*mib, 16<<30), config.IsAdvanced(),
		config.Desc("WebAssembly: memory for the compiler", "What the process around a component may use besides the component's own memory, on Linux. It needs most of it while it compiles."))
	setWasmThreads = config.NewInt("component.wasm.compile_threads", 2, config.Range(1, 256), config.IsAdvanced(),
		config.Desc("WebAssembly: compiler threads", "How many processor cores compiling one component may keep busy."))
	setWasmMaxMessage = config.NewInt("component.wasm.max_message", 4*mib, config.UnitOf("bytes"), config.Range(64<<10, 256*mib), config.IsAdvanced(),
		config.Desc("WebAssembly: largest message", "The largest request to a component in WebAssembly, and its largest answer."))
	setWasmLogLines = config.NewInt("component.wasm.log_lines", 200, config.Range(1, 100_000), config.IsAdvanced(),
		config.Desc("WebAssembly: log lines for a call", "What a component in WebAssembly writes to its log beyond this in one call is not kept."))
	setWasmTables = config.NewInt("component.wasm.table_elements", 100_000, config.Range(100, 10_000_000), config.IsAdvanced(),
		config.Desc("WebAssembly: table elements", "How large the tables of a component in WebAssembly (of its functions, mostly) may be together."))
	setWasmInstances = config.NewInt("component.wasm.instances", 100, config.Range(1, 10_000), config.IsAdvanced(),
		config.Desc("WebAssembly: parts", "How many modules, memories and tables a component in WebAssembly may be made of, each."))
	setWasmHandles = config.NewInt("component.wasm.handles", 4096, config.Range(16, 1_000_000), config.IsAdvanced(),
		config.Desc("WebAssembly: open handles", "How many requests, responses, streams and timers a component in WebAssembly may hold at once. Over it, the component is stopped and starts again."))
	setWasmRequests = config.NewInt("component.wasm.http_requests", 16, config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("WebAssembly: HTTP requests at once", "How many HTTP requests a component in WebAssembly may have under way. More wait."))
	setWasmConnect = config.NewDuration("component.wasm.connect_timeout", 10*time.Second, config.UnitOf("ms"), config.Range(100, 600_000), config.IsAdvanced(),
		config.Desc("WebAssembly: connect timeout", "How long looking up a host and connecting to it may take."))
	setWasmAllow = config.NewString("component.wasm.allow_cidrs", "",
		config.Desc("WebAssembly: private addresses to allow", "Components in WebAssembly reach public addresses only, whatever hosts they declare. List ranges they may reach too, like 192.168.1.10/32, separated by commas or new lines: for an API in your own network."))
)

// wasmKinds are the kinds a component in WebAssembly may have, with "", and why not for each other one. It gets calls
// that have one answer, does its work in memory and over HTTP, and nothing else.
var wasmKinds = map[string]string{
	"chat":       "",
	"dns":        "",
	"egress":     "",
	"ai":         "its answers arrive piece by piece, and a component in WebAssembly has no streams",
	"buildcache": "it passes layers on as streams and keeps them on disk",
	"builder":    "it starts build programs and streams their log",
	"container":  "it needs the server's container engine, and streams logs and terminals",
	"function":   "it starts the programs that run functions, and serves them over the network",
	"ingress":    "it listens on the server's ports and streams traffic and status",
	"kv":         "it keeps its data on disk or in a database it connects to, and streams changes",
	"network":    "it changes the network of the server's kernel",
	"queue":      "it keeps messages on disk or in a database it connects to",
	"source":     "its calls work with keys and webhooks at the same time as others, and one at a time would hold up deploys",
	"storage":    "it passes objects on as streams",
	"telemetry":  "it keeps logs and metrics on disk and streams them",
	"volume":     "it works on the files of the server",
}

// wasmNever are the permissions such a component could not use if it had them.
var wasmNever = map[string]string{
	"root":     "it runs without any rights on the server",
	"files":    "it sees no files",
	"programs": "it starts no programs",
	"network":  "it does not see the server's network",
	"devices":  "it sees no devices",
	"listen":   "it opens no ports",
}

// binary is the file of the package that this server runs, and whether there is one.
func (m *PackageManifest) binary() (string, bool) {
	key := Platform()
	if m.Run.Mode == ModeWasm {
		key = WasmPlatform
	}
	p, ok := m.Run.Binaries[key]
	return p, ok
}

// checkWasm says what of the manifest a component in WebAssembly cannot have.
func (m *PackageManifest) checkWasm() error {
	const instead = "or build it as a program and set run.mode: process"
	if _, ok := m.Run.Binaries[WasmPlatform]; !ok || len(m.Run.Binaries) != 1 {
		return errors.New("run.mode wasm needs one file, which runs on every platform: binaries: { wasm: bin/hello.wasm }")
	}
	if len(m.Run.Args) > 0 {
		return errors.New("run.args needs run.mode process: a component in WebAssembly gets no arguments. Remove them and use its settings")
	}
	why, known := wasmKinds[m.Kind]
	if why != "" || !known {
		if !known {
			why = "Kild has not looked at it yet"
		}
		return fmt.Errorf("a component of kind %s cannot be WebAssembly: %s. Possible are %s. Build it as a program and set run.mode: process", m.Kind, why, strings.Join(WasmKinds(), ", "))
	}
	for _, p := range m.Permissions {
		if why := wasmNever[p.Name]; why != "" {
			return fmt.Errorf("permission %s: a component in WebAssembly never gets it, because %s. Remove it from permissions in manifest.yaml, %s", p.Name, why, instead)
		}
		if p.Name != "internet" {
			continue
		}
		for _, v := range p.Values {
			if _, err := netip.ParsePrefix(v); err != nil && (v == "" || strings.ContainsAny(v, "/@ \t\r\n") || strings.Contains(strings.TrimPrefix(v, "*."), "*")) {
				return fmt.Errorf("permission internet: %q is no host. Kild holds a component in WebAssembly to these, so write each like api.example.com, *.example.com, api.example.com:8443 or 203.0.113.0/24", v)
			}
		}
	}
	return nil
}

// CheckWasm looks at an unpacked package with run.mode wasm in dir as a server does before it starts one, for `kild components pack`.
func CheckWasm(m *PackageManifest, dir string) error {
	if err := m.checkWasm(); err != nil {
		return err
	}
	file, err := safePath(m.Run.Binaries[WasmPlatform])
	if err != nil {
		return err
	}
	return checkWasmFile(filepath.Join(dir, filepath.FromSlash(file)), file)
}

// WasmKinds lists the kinds a component in WebAssembly may have.
func WasmKinds() []string {
	var out []string
	for k, why := range wasmKinds {
		if why == "" {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// checkWasmFile refuses what is no WebAssembly component, native code above all. Only f-wasm ever compiles the file.
func checkWasmFile(file, name string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 8)
	n, _ := io.ReadFull(f, b)
	b = b[:n]
	const build = "Build it with `cargo build --release --target wasm32-wasip2`, or `sh pack.sh wasm` in the SDK's template"
	for _, magic := range []string{"\x7fELF", "MZ", "\xcf\xfa\xed\xfe", "\xce\xfa\xed\xfe", "\xfe\xed\xfa\xcf", "\xfe\xed\xfa\xce", "\xca\xfe\xba\xbe"} {
		if bytes.HasPrefix(b, []byte(magic)) {
			return fmt.Errorf("%s is native code (a program, a library or a precompiled .cwasm), which would run outside the sandbox. Pack the .wasm it was made from, or set run.mode: process", name)
		}
	}
	switch {
	case !bytes.HasPrefix(b, []byte("\x00asm")) || len(b) < 8:
		return fmt.Errorf("%s is not WebAssembly. %s", name, build)
	case b[6] == 0:
		return fmt.Errorf("%s is a core WebAssembly module, not a component. %s", name, build)
	}
	return nil
}

// internet is what the permissions say about it: whether it is declared, and the hosts (none: any public one).
func internet(ps []Permission) (declared bool, hosts []string) {
	hosts = []string{}
	for _, p := range ps {
		if p.Name != "internet" {
			continue
		}
		if len(p.Values) == 0 {
			return true, []string{}
		}
		declared, hosts = true, append(hosts, p.Values...)
	}
	return declared, hosts
}

// WasmSandbox is what holds a component in WebAssembly, for whoever decides about it.
type WasmSandbox struct {
	Internet      bool     `json:"internet" doc:"It may send HTTP requests. Without it, it reaches nothing."`
	Hosts         []string `json:"hosts" nullable:"false" doc:"The only hosts it reaches; empty with internet: every public one."`
	MemoryBytes   int      `json:"memoryBytes" doc:"component.wasm.memory"`
	CallTimeoutMs int64    `json:"callTimeoutMs" doc:"component.wasm.call_timeout"`
}

func (h *Host) sandbox(mode Mode, ps []Permission) *WasmSandbox {
	if mode != ModeWasm {
		return nil
	}
	s := &WasmSandbox{MemoryBytes: setWasmMemory.Get(h.cfg, config.Instance), CallTimeoutMs: setWasmCallTimeout.Get(h.cfg, config.Instance).Milliseconds()}
	s.Internet, s.Hosts = internet(ps)
	return s
}

// wasmOptions is how f-wasm runs def.
func (h *Host) wasmOptions(def Definition, instanceID, logLevel string) (wasmhost.Options, error) {
	run := h.opts.Wasm
	if run == nil {
		return wasmhost.Options{}, errors.New("this program does not run components in WebAssembly: the kild server does")
	}
	ctx, cancel := context.WithTimeout(context.Background(), setWasmStartTimeout.Get(h.cfg, config.Instance))
	defer cancel()
	bin, err := run.Find(ctx)
	if err != nil {
		return wasmhost.Options{}, err
	}
	node, err := run.Rules()
	if err != nil {
		return wasmhost.Options{}, err
	}
	for _, s := range strings.FieldsFunc(setWasmAllow.Get(h.cfg, config.Instance), func(r rune) bool { return strings.ContainsRune(", \t\r\n", r) }) {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil {
				return wasmhost.Options{}, fmt.Errorf("component.wasm.allow_cidrs has %q, which is no address range. Write ranges like 192.168.1.0/24 or 10.0.0.5/32, separated by commas", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		node.Allow = append(node.Allow, p.Masked().String())
	}
	i := func(s config.IntSetting) int { return s.Get(h.cfg, config.Instance) }
	ms := func(s config.DurationSetting) int64 { return s.Get(h.cfg, config.Instance).Milliseconds() }
	set := wasmhost.Settings{
		File: def.Binary, Instance: instanceID, LogLevel: logLevel,
		MemoryBytes: i(setWasmMemory), RunnerMemoryBytes: i(setWasmRunnerMemory), CompileThreads: i(setWasmThreads),
		StartTimeoutMs: ms(setWasmStartTimeout), CallTimeoutMs: ms(setWasmCallTimeout), MaxMessageBytes: i(setWasmMaxMessage),
		LogLines: i(setWasmLogLines), LogLineBytes: max(i(setLogMaxLine)/4, 256), // the rest is for its attributes and JSON's escapes
		TableElements: i(setWasmTables), Instances: i(setWasmInstances), Handles: i(setWasmHandles), Requests: i(setWasmRequests), ConnectTimeoutMs: ms(setWasmConnect),
		Node: node, Sandbox: setWasmSandbox.Get(h.cfg, config.Instance),
	}
	if ok, hosts := internet(def.Permissions); ok {
		set.Internet = hosts
	}
	return wasmhost.Options{Binary: bin, Env: run.Env(), Settings: set}, nil
}

// startWasm serves the component in this process, over the one that runs it. When that one ends, this ends too and says why.
func startWasm(ctx context.Context, s startSpec) (*proc, error) {
	if s.wasmErr != nil {
		return nil, s.wasmErr
	}
	s.wasm.Log = func(line string) { s.sink(parseLog(line, "stderr")) }
	var child *wasmhost.Child
	s.stateDir = "" // it has no files
	s.def.Factory = func(*sdk.Env) (*sdk.Plugin, error) {
		var err error
		if child, err = wasmhost.Start(ctx, s.wasm); err != nil {
			return nil, err
		}
		return nativeshim.NewPlugin(ctx, child) // which closes it on an error
	}
	s.ended = func() error {
		child.Kill()
		return child.Err()
	}
	p, err := startInProc(s)
	if err != nil {
		if child != nil {
			if why := child.Err(); why != nil { // it says more than the call that failed
				err = why
			}
		}
		if wasmhost.Refused(err) { // the file, the manifest or this server: starting again changes nothing
			return nil, permanent(err)
		}
		return nil, err
	}
	p.mode, p.pid = ModeWasm, child.PID()
	kill := p.kill
	p.kill = func() {
		child.Kill()
		kill()
	}
	go func() {
		<-child.Done()
		p.stop()                       // the calls it had end at once now, each with its reason
		time.AfterFunc(farewell, kill) // HTTP/2 would wait a second for a connection nobody uses, and health checks fail meanwhile
	}()
	return p, nil
}
