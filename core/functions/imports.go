package functions

// What a component asks for (D363): its imports and exports, read from the
// binary, in words, against what its runner provides (capabilities.imports).
// A component that needs something the runner lacks is refused before it is
// deployed, with the interface, the likely cause and the fix.

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/functions/wit"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// SetWasmImports bounds what is read out of a component.
var SetWasmImports = config.NewInt("functions.wasm.max_imports", 1000, config.Range(10, 100_000), config.GroupOf("Functions"), config.IsAdvanced(),
	config.Desc("Component interfaces", "The most interfaces a WebAssembly component may import, or export. A component with more is refused: real ones have a few dozen."))

// States of an import or export.
const (
	WitOK      = "ok"
	WitDenied  = "denied"
	WitMissing = "missing"
	WitUnused  = "unused"
)

// WitImport is one interface a component imports.
type WitImport struct {
	Name   string `json:"name" doc:"As the component names it: wasi:http/outgoing-handler@0.2.12."`
	Label  string `json:"label" doc:"In words: HTTP requests, Clock, Files. Interfaces that belong together have the same one."`
	Detail string `json:"detail,omitempty" doc:"What the function can do with it here."`
	State  string `json:"state" enum:"ok,denied,missing" doc:"denied: the runner has it and it always answers that it is not allowed (files, sockets). missing: the runner does not have it, so the function cannot be deployed there."`
	Cause  string `json:"cause,omitempty" doc:"missing: where it probably comes from."`
	Fix    string `json:"fix,omitempty" doc:"missing: what to change."`
}

// WitExport is one interface a component exports.
type WitExport struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	State string `json:"state" enum:"ok,unused" doc:"unused: nothing on this runner calls it."`
}

// WitView is what a component imports and exports, checked against its runner.
type WitView struct {
	Imports []WitImport `json:"imports" nullable:"false"`
	Exports []WitExport `json:"exports" nullable:"false"`
	Missing int         `json:"missing" doc:"How many imports the runner does not have. Over 0: a deploy is refused."`
}

// words says what an interface is, by its longest matching prefix.
var words = []struct{ prefix, label, detail, state string }{
	{"wasi:http/outgoing-handler", "HTTP requests", "Calls other servers, as far as the project's egress policy allows.", ""},
	{"wasi:http/client", "HTTP requests", "Calls other servers, as far as the project's egress policy allows.", ""},
	{"wasi:http/", "HTTP messages", "Reads requests and writes answers.", ""},
	{"wasi:clocks/", "Clock", "Reads the time and waits.", ""},
	{"wasi:random/", "Random numbers", "", ""},
	{"wasi:config/", "Configuration", "Reads the function's variables.", ""},
	{"fermyon:spin/variables", "Spin variables", "Reads a variable of the Spin app: the function's variable SPIN_VARIABLE_ and its name in capitals.", ""},
	{"fermyon:spin/key-value", "Spin key-value store", "Uses the key-value store that the function's variable SPIN_KV_ and the label in capitals names, through Kild's data API.", ""},
	{"fermyon:spin/postgres", "Spin Postgres", "Queries a Postgres of the same environment by its DATABASE_URL, through Kild's data API. SQL over HTTP (dataapi.sql.enabled) has to be on.", ""},
	{"fermyon:spin/rdbms-types", "Spin Postgres", "The values of its queries.", ""},
	{"wasi:cli/environment", "Variables", "Reads the function's variables.", ""},
	{"wasi:cli/stdout", "Logs", "What it prints is its log.", ""},
	{"wasi:cli/stderr", "Logs", "What it prints is its log.", ""},
	{"wasi:cli/", "Process", "Ends itself, or looks for a terminal, which there is none.", ""},
	{"wasi:io/", "Streams", "Moves the bytes of the others.", ""},
	{"wasi:filesystem/", "Files", "Functions have no file system: it finds no folder. Language runtimes import this even when your code never opens a file.", WitDenied},
	{"wasi:sockets/", "Network sockets", "Functions open no sockets, only HTTP requests: every attempt is refused. Language runtimes import this even when your code opens none.", WitDenied},
}

// causes says where an import that is missing usually comes from.
var causes = []struct{ prefix, label, cause, fix string }{
	{"wasi:logging/", "Structured logging", "a logging library for other hosts, such as Go's wasilog package", "print with the language's own log or print functions instead: what a function prints is its log"},
	{"wasi:keyvalue/", "Key-value store", "a key-value library for wasmCloud or Spin", "connect the function to a key-value store on the canvas and call it over HTTP: Connections on its page has the code"},
	{"wasi:blobstore/", "Object storage", "a storage library for wasmCloud", "connect the function to a bucket on the canvas and call it over HTTP: Connections on its page has the code"},
	{"wasi:messaging/", "Messaging", "a messaging library for other hosts", "add a queue under Triggers & limits to receive, and send over HTTP: Connections on its page has the code"},
	{"wasi:tls/", "TLS", "a library that opens its own TLS connections", "make HTTP requests with the language's WASI HTTP client: the runner does the TLS"},
	{"wasi:nn/", "Machine learning", "a wasi-nn library", "call a model over HTTP"},
	{"wasi:threads/", "Threads", "a build for WASI threads", "build for wasm32-wasip2 without threads"},
	{"fermyon:spin/sqlite", "Spin SQLite", "the Spin SDK", "use a key-value store or a Postgres of the environment: Kild has no SQLite for functions"},
	{"fermyon:spin/redis", "Spin Redis", "the Spin SDK", "use Spin's key-value interface with a key-value store of the environment: functions open no connection to Redis"},
	{"fermyon:spin/mysql", "Spin MySQL", "the Spin SDK", "call the MySQL of the environment over HTTP: Connections on its page has the code"},
	{"fermyon:spin/llm", "Spin's language models", "the Spin SDK", "call a model over HTTP"},
	{"fermyon:spin/mqtt", "Spin MQTT", "the Spin SDK", "send over HTTP: functions open no other connections"},
	{"fermyon:spin/", "Spin's own interfaces", "the Spin SDK", "use the language's WASI HTTP library for it: of Spin's interfaces, functions have variables, key-value and Postgres, in version 2.0.0"},
	{"spin:", "Spin's own interfaces", "a newer Spin SDK, or its Postgres 3 or 4 module", "build with a Spin SDK that uses version 2.0.0 of the interfaces (the pg module of the Rust SDK, not pg3 or pg4), or call Kild's data API over HTTP: Connections on its page has the code"},
	{"wasmcloud:", "wasmCloud's own interfaces", "a wasmCloud SDK", "use the language's WASI HTTP library instead"},
	{"fastly:", "Fastly's own interfaces", "a Fastly Compute SDK", "use the language's WASI HTTP library instead"},
	{"wasix:", "WASIX", "a build for WASIX", "build for wasm32-wasip2"},
}

var version3 = regexp.MustCompile(`^(\d+)\.(\d+)\.\d+$`)

// provided reports whether list (capabilities.imports) has an interface or its
// package. Releases of one track fit each other, anything else must be the same.
func provided(list []string, name string) bool {
	if slices.Contains(list, name) {
		return true
	}
	pkg, _, _ := strings.Cut(name, "/")
	_, version, _ := strings.Cut(name, "@")
	if version == "" {
		return slices.Contains(list, pkg)
	}
	track := version
	if m := version3.FindStringSubmatch(version); m != nil && m[1] == "0" {
		track = "0." + m[2]
	} else if m != nil {
		track = m[1]
	}
	return slices.Contains(list, pkg+"@"+track) || slices.Contains(list, pkg+"@"+version)
}

// describe is c against a runner with caps. One that does not say what it provides misses nothing: it says so at a deploy.
func describe(caps *functionv1.Capabilities, c *wit.Component) *WitView {
	v := &WitView{Imports: make([]WitImport, 0, len(c.Imports)), Exports: make([]WitExport, 0, len(c.Exports))}
	for _, name := range c.Imports {
		// shortcut: the one interface known to hold only types, which every Python component has; read the component's types when another turns up.
		if strings.HasPrefix(name, "componentize-py:init/types") {
			continue
		}
		im := WitImport{Name: name, Label: name, State: WitOK}
		for _, w := range words {
			if strings.HasPrefix(name, w.prefix) {
				im.Label, im.Detail = w.label, w.detail
				if w.state != "" {
					im.State = w.state
				}
				break
			}
		}
		if len(caps.GetImports()) > 0 && !provided(caps.GetImports(), name) {
			im.State, im.Detail = WitMissing, ""
			im.Cause, im.Fix = "a library the function uses", "remove or replace the library that needs it, or link an implementation into the component (`wac plug`)"
			_, version, _ := strings.Cut(name, "@")
			switch {
			case strings.HasPrefix(name, "wasi:") && strings.HasPrefix(version, "0.3"):
				im.Cause, im.Fix = "a toolchain that builds for WASI 0.3", "build for WASI 0.2, or have an admin turn on wasi03 in the runner's settings (Settings → Components)"
			case im.Label != name: // a package the runner has, in another version
				im.Cause, im.Fix = "a toolchain that builds for version "+firstNonEmpty(version, "0")+" of it", "build with a toolchain for WASI 0.2 (Kild's language presets do)"
			}
			for _, k := range causes {
				if strings.HasPrefix(name, k.prefix) {
					im.Label, im.Cause, im.Fix = k.label, k.cause, k.fix
					break
				}
			}
			v.Missing++
		}
		v.Imports = append(v.Imports, im)
	}
	for _, name := range c.Exports {
		ex := WitExport{Name: name, Label: name, State: WitUnused}
		for prefix, label := range map[string]string{"wasi:http/incoming-handler@0.2": "Answers HTTP", "wasi:http/handler@0.3": "Answers HTTP",
			"kild:function/schedule@": "Runs on a schedule", "kild:function/queue@": "Takes queue messages"} {
			if strings.HasPrefix(name, prefix) {
				ex.Label, ex.State = label, WitOK
			}
		}
		v.Exports = append(v.Exports, ex)
	}
	return v
}

// answers reports whether anything of the component can be called.
func (v *WitView) answers() bool {
	return slices.ContainsFunc(v.Exports, func(e WitExport) bool { return e.State == WitOK })
}

// refusal says why a runner cannot take the component; "" when it can.
func (v *WitView) refusal() string {
	if v.Missing == 0 {
		return ""
	}
	var lines []string
	for _, im := range v.Imports {
		if im.State == WitMissing && len(lines) < 5 {
			lines = append(lines, fmt.Sprintf("%s (%s), which probably comes from %s: %s", im.Name, im.Label, im.Cause, im.Fix))
		}
	}
	if n := v.Missing - len(lines); n > 0 {
		lines = append(lines, fmt.Sprintf("and %d more", n))
	}
	return "the component needs something this runner does not have: " + strings.Join(lines, "; ")
}

// inspect reads a component. A trusted precompiled one (.cwasm) is native code: nothing can be read from it.
func (s *Service) inspect(caps *functionv1.Capabilities, r io.Reader) (*WitView, error) {
	c, err := wit.Read(r, SetWasmImports.Get(s.Config, config.Instance))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	return describe(caps, c), nil
}

// Component is what function resID's component a imports and exports, against a runner with caps.
func (s *Service) Component(ctx context.Context, caps *functionv1.Capabilities, projectID, resID string, a *Artifact) (*Artifact, *WitView, error) {
	a, f, err := s.OpenArtifact(ctx, projectID, resID, a)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	if slices.Contains(s.trusted(), a.Digest) {
		return a, &WitView{Imports: []WitImport{}, Exports: []WitExport{}}, nil
	}
	v, err := s.inspect(caps, f)
	return a, v, err
}
