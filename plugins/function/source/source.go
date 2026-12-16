// Package source is f/source: a process-tier function built from its files
// (docs/10). Deploy returns an inline Dockerfile (D72) that the core builds
// through the existing builders (b/dockerfile) and runs like a service on
// the container backend. A shim serves the user's module over HTTP with the
// isolate bootstrap's contract, so the same `export default { fetch,
// scheduled, queue }` runs on every runner: shim.mjs for Node and Bun,
// shim.py for Python.
package source

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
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

// Config is the instance config: the base image per preset.
type Config struct {
	NodeImage   string `json:"nodeImage"`
	BunImage    string `json:"bunImage"`
	PythonImage string `json:"pythonImage"`
	DefaultPort int    `json:"defaultPort"`
	User        string `json:"user"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Source functions",
  "properties": {
    "nodeImage": {"type": "string", "default": "node:24-alpine", "title": "Node image", "description": "Base image of Node functions. Node 24 runs .ts files directly (type stripping).", "x-ui": {"group": "Images", "order": 1}},
    "bunImage": {"type": "string", "default": "oven/bun:1-alpine", "title": "Bun image", "description": "Base image of Bun functions.", "x-ui": {"group": "Images", "order": 2}},
    "pythonImage": {"type": "string", "default": "python:3.13-slim", "title": "Python image", "description": "Base image of Python functions.", "x-ui": {"group": "Images", "order": 3}},
    "defaultPort": {"type": "integer", "default": 8080, "minimum": 1, "maximum": 65535, "title": "Port", "description": "The port the shim listens on ($PORT).", "x-ui": {"group": "Runtime", "order": 1}},
    "user": {"type": "string", "default": "10001:10001", "title": "Run as", "description": "The uid:gid functions run as. Not root, so a function that is broken into cannot own its container.", "x-ui": {"group": "Runtime", "order": 2, "advanced": true}}
  }
}`)

// Presets are the languages f/source builds.
var Presets = []string{"node", "bun", "python"}

var safePath = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

type planner struct{ cfg *sdk.Config[Config] }

func (p planner) Capabilities() *functionv1.Capabilities {
	return &functionv1.Capabilities{Runtimes: []string{"node 24", "bun 1", "python 3.13"}, Presets: Presets,
		Concurrency: "instance: one server per function", Isolation: "container (the bound container backend)",
		Languages: []string{"javascript", "typescript", "python"}}
}

func (p planner) Check(m *functionv1.Manifest) *manifest.Diag {
	d := manifest.Common(m, true, 0)
	if m == nil {
		return d
	}
	switch m.Preset {
	case "node", "bun", "python":
	case "":
		d.Error("/preset", "required", "pick a language preset: node, bun or python")
	default:
		d.Error("/preset", "invalid", "%q is not a preset of f/source: use node, bun or python", m.Preset)
	}
	for i, f := range m.Files {
		if !safePath.MatchString(f.Path) {
			d.Error(fmt.Sprintf("/files/%d/path", i), "invalid", "%q has characters f/source cannot copy into an image: use letters, digits, . _ - and /", f.Path)
		}
		if !utf8.Valid(f.Content) {
			d.Error(fmt.Sprintf("/files/%d/content", i), "binary", "%s is not UTF-8 text: put binary assets in a bucket, or use f/oci with your own image", f.Path)
		}
	}
	if m.Preset == "python" && m.Entry != "" && !strings.HasSuffix(m.Entry, ".py") {
		d.Error("/entry", "invalid", "a Python function's entry is a .py file, not %s", m.Entry)
	}
	if m.Image != "" {
		d.Warn("/image", "ignored", "f/source builds its own image from the preset; to run %s, pick the f/oci runner", m.Image)
	}
	if len(m.GetPermissions().GetRead()) > 0 || len(m.GetPermissions().GetWrite()) > 0 || len(m.GetPermissions().GetEnv()) > 0 {
		d.Warn("/permissions", "ignored", "permission flags apply to f/deno; a container is limited by the container backend instead")
	}
	return d
}

func (p planner) port() uint32 {
	if v := p.cfg.Get().DefaultPort; v > 0 {
		return uint32(v) //nolint:gosec // schema range
	}
	return 8080
}

func (p planner) Plan(m *functionv1.Manifest) (*functionv1.ProcessPlan, error) {
	df, err := Dockerfile(p.cfg.Get(), m, p.port())
	if err != nil {
		return nil, err
	}
	return &functionv1.ProcessPlan{DockerfileInline: df, Port: p.port(), Env: map[string]string{"KILD_FUNCTION_ID": m.FunctionId}}, nil
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// Dockerfile writes the build of a source function. Files are written as
// base64 in one RUN, so the user's code never reads as Dockerfile
// instructions (the builder's plan parser and BuildKit agree on it) and
// needs no heredoc support.
func Dockerfile(cfg *Config, m *functionv1.Manifest, port uint32) (string, error) {
	var image, shimName, cmd, install string
	shim := shimJS
	has := map[string]bool{}
	for _, f := range m.Files {
		has[f.Path] = true
	}
	switch m.Preset {
	case "node":
		image, shimName, cmd = or(cfg.NodeImage, "node:24-alpine"), "shim.mjs", `["node", "/kild/shim.mjs"]`
		if has["package.json"] {
			install = "npm install --omit=dev --no-audit --no-fund"
			if has["package-lock.json"] {
				install = "npm ci --omit=dev --no-audit --no-fund"
			}
		}
	case "bun":
		image, shimName, cmd = or(cfg.BunImage, "oven/bun:1-alpine"), "shim.mjs", `["bun", "/kild/shim.mjs"]`
		if has["package.json"] {
			install = "bun install --production"
		}
	case "python":
		image, shimName, cmd, shim = or(cfg.PythonImage, "python:3.13-slim"), "kild.py", `["python", "/kild/kild.py"]`, shimPy
		if has["requirements.txt"] {
			install = "pip install --no-cache-dir -r requirements.txt"
		}
	default:
		return "", fmt.Errorf("unknown preset %q: use node, bun or python", m.Preset)
	}
	dirs := map[string]bool{"/kild": true, "/app": true}
	files := sortedFiles(m.Files)
	for _, f := range files {
		dirs[path.Dir("/app/"+f.Path)] = true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Built by f/source for function %s (version %s).\nFROM %s\nWORKDIR /app\n", m.FunctionId, m.Version, image)
	b.WriteString("RUN mkdir -p")
	for _, d := range sortedKeys(dirs) {
		b.WriteString(" '" + d + "'")
	}
	write := func(data []byte, dst string) {
		fmt.Fprintf(&b, " \\\n && echo '%s' | base64 -d > '%s'", base64.StdEncoding.EncodeToString(data), dst)
	}
	write(shim, "/kild/"+shimName)
	for _, f := range files {
		write(f.Content, "/app/"+f.Path)
	}
	b.WriteString("\n")
	if install != "" {
		b.WriteString("RUN " + install + "\n")
	}
	fmt.Fprintf(&b, "ENV KILD_ENTRY='/app/%s' PORT=%d NODE_ENV=production PYTHONUNBUFFERED=1\n", m.Entry, port)
	fmt.Fprintf(&b, "EXPOSE %d\n", port)
	if u := or(cfg.User, "10001:10001"); u != "root" {
		b.WriteString("USER " + u + "\n")
	}
	b.WriteString("CMD " + cmd + "\n")
	return b.String(), nil
}

func sortedFiles(in []*functionv1.File) []*functionv1.File {
	out := append([]*functionv1.File(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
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
			Description:    "Builds a Node, Bun or Python function from its files through the builders and runs it on the container backend, scaled to zero when idle.",
			Contracts:      map[string][]string{"function": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { _, err := cfg.Set(raw); return err },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(functionv1connect.NewFunctionServiceHandler(svc, opts...))
		},
	}, nil
}
