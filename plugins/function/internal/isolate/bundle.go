package isolate

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/evanw/esbuild/pkg/api"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// Bootstrap is the shared TypeScript bootstrap (bootstrap.ts): the bundle's entry.
//
//go:embed bootstrap.ts
var Bootstrap string

// Bundle is a function built into one ES module, the same bytes for workerd and Deno.
type Bundle struct {
	Code []byte
	// External lists the imports left to the runtime (npm:, jsr:, node:, URLs).
	External []string
	Warnings []string
}

var loaders = map[string]api.Loader{".ts": api.LoaderTS, ".mts": api.LoaderTS, ".tsx": api.LoaderTSX, ".js": api.LoaderJS, ".mjs": api.LoaderJS,
	".jsx": api.LoaderJSX, ".json": api.LoaderJSON, ".txt": api.LoaderText, ".html": api.LoaderText, ".css": api.LoaderText}

// probe is what a relative import may leave out, in the order bundlers try it.
var probe = []string{"", ".ts", ".tsx", ".js", ".mjs", ".jsx", ".json", "/index.ts", "/index.js"}

// external reports imports the runtime resolves itself.
func external(spec string) bool {
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") || strings.HasPrefix(spec, "/") {
		return false
	}
	return true // npm:, jsr:, node:, https:, bare names (Deno resolves them through npm: via its node compat)
}

// Build bundles the bootstrap and the function's files with esbuild, all in
// memory. envKeys are the variable names the bootstrap reads under Deno.
// Errors name the file, line and column, as people fix them.
func Build(files []*functionv1.File, entry string, envKeys []string) (*Bundle, error) {
	byPath := make(map[string][]byte, len(files))
	for _, f := range files {
		byPath[f.Path] = f.Content
	}
	if _, ok := byPath[entry]; !ok {
		return nil, fmt.Errorf("the entry file %s is not among the function's files", entry)
	}
	keys := append([]string(nil), envKeys...)
	keys = append(keys, "KILD_TRIGGER_TOKEN")
	sort.Strings(keys)
	keyJSON, _ := json.Marshal(keys)
	ext := map[string]bool{}
	plugin := api.Plugin{Name: "kild-memfs", Setup: func(b api.PluginBuild) {
		b.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			switch {
			case a.Kind == api.ResolveEntryPoint:
				return api.OnResolveResult{Path: "bootstrap.ts", Namespace: "kild"}, nil
			case a.Path == "kild:user":
				return api.OnResolveResult{Path: entry, Namespace: "fn"}, nil
			case external(a.Path):
				ext[a.Path] = true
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
					return api.OnResolveResult{Path: want + sfx, Namespace: "fn"}, nil
				}
			}
			return api.OnResolveResult{}, fmt.Errorf("no file %s among the function's files (tried %s)", a.Path, strings.Join(withSuffixes(want), ", "))
		})
		b.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "kild"}, func(api.OnLoadArgs) (api.OnLoadResult, error) {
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
	for k := range ext {
		out.External = append(out.External, k)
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
