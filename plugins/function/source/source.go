// Package source is f/source: a process-tier function built from its files
// (docs/10). Deploy returns an inline Dockerfile (D72) that the core builds
// through the existing builders (b/dockerfile), with the function's files
// beside it (core/deploy, D361), and runs like a service on the container
// backend. A shim serves the user's handlers over HTTP: shim.mjs for Node and
// Bun (the isolate bootstrap's contract, so the same `export default { fetch,
// scheduled, queue }` runs on every runner), shim.py for Python, and
// presets/<language> for the others. What a shim does: presets/README.md.
package source

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"unicode/utf8"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
	"github.com/lu2000luk/kild/plugins/function/internal/process"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "f/source"

func init() { sdk.Register(ID, New) }

var (
	//go:embed shim.mjs
	shimJS []byte
	//go:embed shim.py
	shimPy []byte
)

// safePath is what the entry file may be called: its name goes into the Dockerfile.
var safePath = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

type planner struct{ cfg *sdk.Config[Config] }

// offered are the languages to choose from on arch. The images of Node.js, Bun, Java and .NET have no riscv64 build:
// there such a language is offered once the settings name an image of one's own for it.
func (p planner) offered(arch string) []string {
	if arch != "riscv64" {
		return Presets
	}
	return slices.DeleteFunc(slices.Clone(Presets), func(name string) bool {
		image := name + "Image"
		return slices.Contains([]string{"node", "bun", "java", "dotnet"}, name) && p.cfg.Get().str(image) == Config{}.str(image)
	})
}

func (p planner) Capabilities() *functionv1.Capabilities {
	c := &functionv1.Capabilities{Presets: p.offered(runtime.GOARCH), Concurrency: "instance: one server per function", Isolation: "container (the bound container backend)"}
	for _, l := range presets {
		c.Runtimes = append(c.Runtimes, l.runtime)
		for _, lang := range l.languages {
			if !slices.Contains(c.Languages, lang) {
				c.Languages = append(c.Languages, lang)
			}
		}
	}
	return c
}

func (p planner) Check(m *functionv1.Manifest) *manifest.Diag {
	d := manifest.Common(m, true, 0)
	if m == nil {
		return d
	}
	lang := presetOf(m.Preset)
	switch {
	case m.Preset == "":
		d.Error("/preset", "required", "pick a language preset: %s", presetList())
	case lang == nil:
		d.Error("/preset", "invalid", "%q is not a preset of f/source: use %s", m.Preset, presetList())
	}
	checkFiles(m, lang, d)
	for i, f := range m.Files {
		if !utf8.Valid(f.Content) {
			d.Error(fmt.Sprintf("/files/%d/content", i), "binary", "%s is not UTF-8 text: put binary assets in a bucket, or use f/oci with your own image", f.Path)
		}
	}
	if m.Entry != "" && !safePath.MatchString(m.Entry) {
		d.Error("/entry", "invalid", "the entry file %q has characters it cannot have: use letters, digits, . _ - and /", m.Entry)
	}
	if m.Image != "" {
		d.Warn("/image", "ignored", "f/source builds its own image from the preset; to run %s, pick the f/oci runner", m.Image)
	}
	if len(m.GetPermissions().GetRead()) > 0 || len(m.GetPermissions().GetWrite()) > 0 || len(m.GetPermissions().GetEnv()) > 0 {
		d.Warn("/permissions", "ignored", "permission flags apply to f/deno; a container is limited by the container backend instead")
	}
	if lang == nil || m.Entry == "" {
		return d
	}
	if len(lang.ext) > 0 && !slices.Contains(lang.ext, path.Ext(m.Entry)) {
		d.Error("/entry", "invalid", "a %s function's entry is a %s file, not %s", lang.label, lang.ext[0], m.Entry)
	} else if lang.missing != nil && len(d.D.Errors) == 0 {
		lang.missing(m, d)
	}
	checkLock(m, lang, d)
	return d
}

func (p planner) port() uint32 {
	return uint32(p.cfg.Get().num("defaultPort")) //nolint:gosec // schema range
}

func (p planner) Plan(m *functionv1.Manifest) (*functionv1.ProcessPlan, error) {
	df, err := Dockerfile(p.cfg.Get(), m, p.port())
	if err != nil {
		return nil, err
	}
	return &functionv1.ProcessPlan{DockerfileInline: df, Port: p.port(), Env: map[string]string{"KILD_FUNCTION_ID": m.FunctionId}}, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// New is the Factory.
func New(*sdk.Env) (*sdk.Plugin, error) {
	cfg := &sdk.Config[Config]{}
	svc := &process.Service{P: planner{cfg}, ID: ID}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "function", Version: "0.1.0", DisplayName: "Source functions", Icon: "file-code",
			Description:    "Builds a function from its files (Node, Bun, Python, Go, Rust, PHP, Ruby, Java or .NET) and runs it on the container backend, scaled to zero when idle.",
			Contracts:      map[string][]string{"function": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { _, err := cfg.Set(raw); return err },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(functionv1connect.NewFunctionServiceHandler(svc, opts...))
		},
	}, nil
}
