package static

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

func staticResource(spec string) *domain.Resource {
	return &domain.Resource{Kind: domain.KindStatic, Name: "Web", Spec: json.RawMessage(spec)}
}

func TestProxyRules(t *testing.T) {
	r := staticResource(`{"config":{"proxy":[{"path":"/api/*","service":"api"},{"path":"/health","service":"web"}]}}`)
	rs := ProxyRules(r)
	if len(rs) != 2 {
		t.Fatalf("%d rules", len(rs))
	}
	for i, want := range []struct{ id, op, value, service string }{
		{"static-proxy-1", "prefix", "/api/", "api"},
		{"static-proxy-2", "equals", "/health", "web"},
	} {
		got := rs[i]
		if got.ID != want.id || got.When == nil || got.When.Field != "path" || got.When.Op != want.op || got.When.Value != want.value ||
			got.Then.Type != "route" || got.Then.Service != want.service {
			t.Errorf("rule %d: %+v when %+v", i, got, got.When)
		}
	}
	if ProxyRules(nil) != nil || ProxyRules(staticResource(`{}`)) != nil {
		t.Error("rules without proxies")
	}
	svc := staticResource(`{"config":{"proxy":[{"path":"/api/*","service":"api"}]}}`)
	svc.Kind = domain.KindService
	if ProxyRules(svc) != nil {
		t.Error("rules for a service")
	}

	services := map[string]bool{"api": true}
	for _, c := range []struct {
		proxy Proxy
		ok    bool
	}{
		{Proxy{Path: "/api/*", Service: "api"}, true},
		{Proxy{Path: "/api", Service: "api"}, true},
		{Proxy{Path: "api/*", Service: "api"}, false},
		{Proxy{Path: "/a*b", Service: "api"}, false},
		{Proxy{Path: "/a b", Service: "api"}, false},
		{Proxy{Path: "/a?x", Service: "api"}, false},
		{Proxy{Path: "/api/*", Service: ""}, false},
		{Proxy{Path: "/api/*", Service: "db"}, false},
	} {
		err := Config{Proxy: []Proxy{c.proxy}}.Check(services)
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, store.ErrInvalid)) {
			t.Errorf("proxy %+v: %v", c.proxy, err)
		}
	}
	if err := (Config{Proxy: []Proxy{{Path: "/x", Service: "any"}}}).Check(nil); err != nil {
		t.Errorf("services not checked: %v", err)
	}
}

func TestDockerfile(t *testing.T) {
	df := Dockerfile(Config{BuildCommand: "npm run build", OutputDirectory: "dist"}, "node:22-bookworm-slim")
	for _, want := range []string{"FROM node:22-bookworm-slim AS build\n", "WORKDIR /site\nCOPY . .\n", "RUN " + installScript + "\n",
		"RUN npm run build\n", "FROM scratch\nCOPY --from=build /site/dist/ /kild-static/\n"} {
		if !strings.Contains(df, want) {
			t.Errorf("Vite Dockerfile lacks %q:\n%s", want, df)
		}
	}
	// The install command comes from the lock file.
	for _, want := range []string{"pnpm-lock.yaml ]; then corepack enable && pnpm install --frozen-lockfile", "yarn.lock", "bun.lockb", "package-lock.json ]; then npm ci", "package.json ]; then npm install"} {
		if !strings.Contains(installScript, want) {
			t.Errorf("install script lacks %q", want)
		}
	}
	// A custom image and install command replace the defaults.
	df = Dockerfile(Config{BuildCommand: "bun run build", InstallCommand: "bun install", BuildImage: "oven/bun:1", OutputDirectory: "/out/"}, "node:22")
	if !strings.Contains(df, "FROM oven/bun:1 AS build\n") || !strings.Contains(df, "RUN bun install\n") || strings.Contains(df, "corepack") || !strings.Contains(df, "/site/out/ /kild-static/") {
		t.Errorf("custom Dockerfile:\n%s", df)
	}
	// No build command: the repository holds the site; nothing is installed.
	df = Dockerfile(Config{OutputDirectory: "."}, "node:22")
	if strings.Contains(df, "corepack") || strings.Count(df, "RUN ") != 1 || !strings.Contains(df, "/site/./ /kild-static/") {
		t.Errorf("prebuilt Dockerfile:\n%s", df)
	}
	if got := (Config{}).Output(); got != "dist" {
		t.Errorf("default output %q", got)
	}

	// The plan builds in the root directory with the configured image.
	svc := &Service{Config: newResolver()}
	r := staticResource(`{"source":{"repo":"https://git.example/x/y","branch":"main"},"config":{"rootDirectory":"apps/web","buildCommand":"npm run build","outputDirectory":"build"}}`)
	p := svc.plan(r)
	if p == nil || p.RootDirectory != "apps/web" || p.Branch != "main" || p.Builder != "dockerfile" || p.Dir != buildDir ||
		!strings.Contains(p.DockerfileInline, "FROM node:22-bookworm-slim AS build") || !strings.Contains(p.DockerfileInline, "/site/build/") || !strings.Contains(p.What, "output build") {
		t.Fatalf("plan %+v", p)
	}
	if svc.plan(staticResource(`{"config":{}}`)) != nil {
		t.Error("a plan without a repository")
	}
	withFiles, err := WithState(r, &State{FileSet: hashOf("files")})
	if err != nil || svc.plan(withFiles) != nil || FilesOf(withFiles) != hashOf("files") {
		t.Errorf("a deployment that names its files builds again: %v", err)
	}

	// Bad folders and commands are refused by Check.
	for _, c := range []Config{
		{OutputDirectory: "../x"}, {OutputDirectory: "a/../../x"}, {OutputDirectory: "dist/.."}, {OutputDirectory: ".."},
		{OutputDirectory: "$(rm -rf /)"}, {OutputDirectory: "a;b"}, {OutputDirectory: `a\b`}, {RootDirectory: "../other"},
		{BuildCommand: "npm i\nnpm run build"}, {NotFound: pstr("../x.html")},
	} {
		if err := c.Check(nil); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("Check(%+v) = %v, want ErrInvalid", c, err)
		}
	}
	for _, c := range []Config{{OutputDirectory: "dist"}, {OutputDirectory: "apps/web/dist"}, {OutputDirectory: "/dist/"}, {OutputDirectory: "."}, {}, {RootDirectory: "apps/web", BuildCommand: "npm ci && npm run build"}} {
		if err := c.Check(nil); err != nil {
			t.Errorf("Check(%+v) = %v", c, err)
		}
	}
}

func pstr(s string) *string { return &s }

func TestPropose(t *testing.T) {
	d := Propose("vite", "npm run build", "")
	if d.OutputDirectory != "dist" || d.BuildCommand != "npm run build" || len(d.Notes) != 0 {
		t.Errorf("vite: %+v", d)
	}
	d = Propose("Next", "next build", "")
	if d.OutputDirectory != "out" || len(d.Notes) != 1 || !strings.Contains(d.Notes[0], "output: 'export'") {
		t.Errorf("next: %+v", d)
	}
	d = Propose("hugo", "", "")
	if d.OutputDirectory != "public" || d.BuildCommand != "hugo --minify" || len(d.Notes) != 1 || !strings.Contains(d.Notes[0], "hugomods/hugo") {
		t.Errorf("hugo: %+v", d)
	}
	d = Propose("", "", "")
	if d.OutputDirectory != "dist" || len(d.Notes) != 1 || !strings.Contains(d.Notes[0], "No framework") {
		t.Errorf("unknown: %+v", d)
	}
	d = Propose("astro", " astro build ", " pnpm i ")
	if d.OutputDirectory != "dist" || d.BuildCommand != "astro build" || d.InstallCommand != "pnpm i" {
		t.Errorf("astro: %+v", d)
	}
	if d := Propose("sveltekit", "vite build", ""); d.OutputDirectory != "build" || len(d.Notes) != 1 {
		t.Errorf("sveltekit: %+v", d)
	}
}
