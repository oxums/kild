package isolate

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/evanw/esbuild/pkg/api"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
)

// Bootstrap is the shared TypeScript bootstrap (bootstrap.ts): the bundle's entry.
//
//go:embed bootstrap.ts
var Bootstrap string

// Telemetry is the bootstrap's telemetry prelude (telemetry.ts, D130): the
// global kild API, tagged console lines and, on workerd, spans and their export.
//
//go:embed telemetry.ts
var Telemetry string

// Bundle is a function built into one ES module, the same bytes for workerd and Deno.
type Bundle struct {
	Code []byte
	// External lists the imports left to the runtime (npm:, jsr:, node:, URLs).
	External []string
	Warnings []string
}

var loaders = map[string]api.Loader{".ts": api.LoaderTS, ".mts": api.LoaderTS, ".tsx": api.LoaderTSX, ".js": api.LoaderJS, ".mjs": api.LoaderJS,
	".jsx": api.LoaderJSX, ".json": api.LoaderJSON, ".txt": api.LoaderText, ".html": api.LoaderText, ".css": api.LoaderText,
	".md": api.LoaderText} // a README is text: bundled only when imported, never shipped as an asset

// probe is what a relative import may leave out, in the order bundlers try it.
var probe = []string{"", ".ts", ".tsx", ".js", ".mjs", ".jsx", ".json", "/index.ts", "/index.js"}

// external reports imports the runtime resolves itself.
func external(spec string) bool {
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") || strings.HasPrefix(spec, "/") {
		return false
	}
	return true // npm:, jsr:, node:, https:, bare names (Deno resolves them through npm: via its node compat)
}

// Assets is how a runtime gets a function's binary files (D121): files no
// code loader reads (.wasm, data), written next to the bundle (WriteAssets).
type Assets int

const (
	// AssetsFiles (Deno): an import of one reads the file next to the bundle:
	// a .wasm file is a WebAssembly.Module, anything else an ArrayBuffer.
	AssetsFiles Assets = iota
	// AssetsModules (workerd): imports stay imports of modules the runtime's
	// config declares (wasm and data modules), with the same values.
	AssetsModules
)

// IsAsset reports a file the bundler does not read as code or text: it is
// delivered as is (a .wasm module, data).
func IsAsset(p string) bool {
	_, code := loaders[path.Ext(p)]
	return !code
}

// WriteAssets writes m's asset files into dir at their paths, next to the
// bundle (dir/worker.js), so new URL("./<path>", import.meta.url) reads them.
func WriteAssets(dir string, files []*functionv1.File) error {
	for _, f := range files {
		if !IsAsset(f.Path) {
			continue
		}
		if err := manifest.CleanPath(f.Path); err != nil { // never write outside dir
			return err
		}
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return fmt.Errorf("write %s: %w (is the runner's state directory writable?)", f.Path, err)
		}
		if err := os.WriteFile(p, f.Content, 0o600); err != nil {
			return fmt.Errorf("write %s: %w (is the runner's state directory writable, with space left?)", f.Path, err)
		}
	}
	return nil
}

// reserved are names the runners write next to the bundle themselves.
var reserved = map[string]bool{"worker.js": true, "config.capnp": true, "deployed.json": true}

// Build bundles with assets read as files (BuildWith, AssetsFiles).
func Build(files []*functionv1.File, entry string, envKeys []string) (*Bundle, error) {
	return BuildWith(files, entry, envKeys, AssetsFiles)
}

// BuildWith bundles the bootstrap and the function's files with esbuild, all
// in memory. envKeys are the variable names the bootstrap reads under Deno.
// Errors name the file, line and column, as people fix them.
func BuildWith(files []*functionv1.File, entry string, envKeys []string, assets Assets) (*Bundle, error) {
	byPath := make(map[string][]byte, len(files))
	for _, f := range files {
		byPath[f.Path] = f.Content
	}
	if _, ok := byPath[entry]; !ok {
		return nil, fmt.Errorf("the entry file %s is not among the function's files", entry)
	}
	if IsAsset(entry) {
		return nil, fmt.Errorf("the entry file %s is not code: the entry is a .ts or .js file that exports the handlers; import %s from it", entry, entry)
	}
	for p := range byPath {
		if IsAsset(p) && reserved[p] {
			return nil, fmt.Errorf("%s is a name the runner uses for itself: rename the file", p)
		}
	}
	keys := append([]string(nil), envKeys...)
	keys = append(keys, "KILD_TRIGGER_TOKEN")
	sort.Strings(keys)
	keyJSON, _ := json.Marshal(keys)
	var mu sync.Mutex // esbuild resolves the imports of several files at once
	ext := map[string]bool{}
	plugin := api.Plugin{Name: "kild-memfs", Setup: func(b api.PluginBuild) {
		b.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			switch {
			case a.Kind == api.ResolveEntryPoint:
				return api.OnResolveResult{Path: "bootstrap.ts", Namespace: "kild"}, nil
			case a.Path == "kild:user":
				return api.OnResolveResult{Path: entry, Namespace: "fn"}, nil
			case a.Path == "kild:telemetry":
				return api.OnResolveResult{Path: "telemetry.ts", Namespace: "kild"}, nil
			case external(a.Path):
				mu.Lock()
				defer mu.Unlock()
				ext[a.Path] = ext[a.Path] || a.Namespace != "kild" // Kild's own (telemetry.ts's node:async_hooks) are not the function's imports
				return api.OnResolveResult{Path: a.Path, External: true}, nil
			}
			base := ""
			if a.Namespace == "fn" {
				base = path.Dir(a.Importer)
			}
			want := path.Clean(path.Join(base, a.Path))
			if strings.HasPrefix(want, "../") || want == ".." {
				return api.OnResolveResult{}, fmt.Errorf("%s points outside the function's files", a.Path)
			}
			for _, sfx := range probe {
				if _, ok := byPath[want+sfx]; ok {
					switch {
					case !IsAsset(want + sfx):
					case assets == AssetsModules: // a module of the worker's config (workerd.go), named by its path
						return api.OnResolveResult{Path: "./" + want + sfx, External: true}, nil
					default:
						return api.OnResolveResult{Path: want + sfx, Namespace: "asset"}, nil
					}
					return api.OnResolveResult{Path: want + sfx, Namespace: "fn"}, nil
				}
			}
			return api.OnResolveResult{}, fmt.Errorf("no file %s among the function's files (tried %s)", a.Path, strings.Join(withSuffixes(want), ", "))
		})
		b.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "asset"}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			// Read next to the bundle (WriteAssets): the same values workerd's wasm and data modules give.
			u, _ := json.Marshal("./" + a.Path)
			s := "const bytes = await Deno.readFile(new URL(" + string(u) + ", import.meta.url));\nexport default bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);\n"
			if path.Ext(a.Path) == ".wasm" {
				s = "export default await WebAssembly.compile(await Deno.readFile(new URL(" + string(u) + ", import.meta.url)));\n"
			}
			return api.OnLoadResult{Contents: &s, Loader: api.LoaderJS}, nil
		})
		b.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "kild"}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			if a.Path == "telemetry.ts" {
				return api.OnLoadResult{Contents: &Telemetry, Loader: api.LoaderTS}, nil
			}
			return api.OnLoadResult{Contents: &Bootstrap, Loader: api.LoaderTS}, nil
		})
		b.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "fn"}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			l, ok := loaders[path.Ext(a.Path)]
			if !ok {
				return api.OnLoadResult{}, fmt.Errorf("%s: files of type %q cannot be imported; use .ts, .js, .json or .txt", a.Path, path.Ext(a.Path))
			}
			s := string(byPath[a.Path])
			return api.OnLoadResult{Contents: &s, Loader: l, ResolveDir: path.Dir(a.Path)}, nil
		})
	}}
	res := api.Build(api.BuildOptions{
		EntryPoints:   []string{"kild-bootstrap"},
		Bundle:        true,
		Write:         false,
		Outfile:       "worker.js",
		Format:        api.FormatESModule,
		Platform:      api.PlatformNeutral,
		Target:        api.ES2022,
		Define:        map[string]string{"__KILD_ENV_KEYS__": string(keyJSON)},
		Plugins:       []api.Plugin{plugin},
		LogLevel:      api.LogLevelSilent,
		Charset:       api.CharsetUTF8,
		LegalComments: api.LegalCommentsNone,
	})
	if len(res.Errors) > 0 {
		var msgs []string
		for _, e := range res.Errors {
			msgs = append(msgs, describe(e))
		}
		return nil, fmt.Errorf("the function does not build: %s", strings.Join(msgs, "; "))
	}
	if len(res.OutputFiles) == 0 {
		return nil, fmt.Errorf("the bundler produced no output")
	}
	out := &Bundle{Code: res.OutputFiles[0].Contents}
	for k, own := range ext {
		if own {
			out.External = append(out.External, k)
		}
	}
	sort.Strings(out.External)
	for _, w := range res.Warnings {
		out.Warnings = append(out.Warnings, describe(w))
	}
	return out, nil
}

func describe(m api.Message) string {
	if l := m.Location; l != nil && l.Namespace != "kild" {
		return fmt.Sprintf("%s:%d:%d: %s", l.File, l.Line, l.Column+1, m.Text)
	}
	return m.Text
}

func withSuffixes(p string) []string {
	out := make([]string, 0, len(probe))
	for _, s := range probe {
		out = append(out, p+s)
	}
	return out
}
