package toolcache

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/toolcache/folders"
)

// Each tool as people run it (D470): it installs in an empty home, its folder goes to
// the gateway, and in a second empty home, filled from there, it installs again with no
// way to the internet. KILD_TEST_TOOLS names the tools; scripts/test-toolcaches.sh runs
// it in each tool's image.
func TestRealTools(t *testing.T) {
	want := strings.Fields(os.Getenv("KILD_TEST_TOOLS"))
	if len(want) == 0 {
		t.Skip("it needs the tools and the network: sh scripts/test-toolcaches.sh")
	}
	for _, id := range want {
		t.Run(id, func(t *testing.T) { realTool(t, id) })
	}
}

type project struct {
	files   map[string]string
	lock    string // makes the lockfile, when the tool needs one first
	install string // with the internet
	offline string // the same without
	network bool   // the tool asks the registry what is new even when it has all: it may
}

var projects = map[string]project{
	"npm": {files: map[string]string{"package.json": `{"name":"a","version":"1.0.0","dependencies":{"is-odd":"3.0.1"}}`},
		lock: "npm install --package-lock-only", install: "npm ci", offline: "npm ci --offline"},
	"yarn": {files: map[string]string{"package.json": `{"name":"a","version":"1.0.0","license":"MIT","dependencies":{"is-odd":"3.0.1"}}`},
		install: "yarn install", offline: "yarn install --offline --frozen-lockfile"},
	"pnpm": {files: map[string]string{"package.json": `{"name":"a","version":"1.0.0","dependencies":{"is-odd":"3.0.1"}}`},
		install: "pnpm install", offline: "pnpm install --offline --frozen-lockfile"},
	"bun": {files: map[string]string{"package.json": `{"name":"a","version":"1.0.0","dependencies":{"is-odd":"3.0.1"}}`},
		install: "bun install", offline: "bun install --frozen-lockfile"},
	"deno": {files: map[string]string{"deno.json": `{"imports":{"is-odd":"npm:is-odd@3.0.1"}}`, "main.ts": `import odd from "is-odd"; console.log(odd(3));`},
		install: "deno cache main.ts", offline: "deno run --cached-only main.ts"},
	"cargo": {files: map[string]string{"Cargo.toml": "[package]\nname = \"a\"\nversion = \"0.1.0\"\nedition = \"2021\"\n[dependencies]\nitoa = \"=1.0.11\"\n", "src/main.rs": "fn main() { println!(\"{}\", itoa::Buffer::new().format(3)); }\n"},
		install: "cargo build", offline: "cargo build --offline --locked"},
	"go": {files: map[string]string{"go.mod": "module a\n\ngo 1.21\n\nrequire rsc.io/quote v1.5.2\n", "main.go": "package main\n\nimport \"rsc.io/quote\"\n\nfunc main() { println(quote.Hello()) }\n"},
		lock: "go mod tidy", install: "go build -o a .", offline: "GOPROXY=off GONOSUMDB=* go build -o a ."},
	"pip": {files: map[string]string{"requirements.txt": "six==1.17.0\n"},
		install: "python3 -m venv v && v/bin/pip install -r requirements.txt", offline: "python3 -m venv v && v/bin/pip install -r requirements.txt | tee log && grep -q 'Using cached' log", network: true},
	"uv": {files: map[string]string{"pyproject.toml": "[project]\nname = \"a\"\nversion = \"0.1.0\"\nrequires-python = \">=3.9\"\ndependencies = [\"six==1.17.0\"]\n"},
		install: "uv sync", offline: "uv sync --offline --locked"},
	"poetry": {files: map[string]string{"pyproject.toml": "[project]\nname = \"a\"\nversion = \"0.1.0\"\nrequires-python = \">=3.9\"\ndependencies = [\"six==1.17.0\"]\n[tool.poetry]\npackage-mode = false\n"},
		install: "poetry install", offline: "poetry install", network: true},
	"composer": {files: map[string]string{"composer.json": `{"require":{"psr/log":"3.0.2"}}`},
		install: "composer install --no-interaction", offline: "COMPOSER_DISABLE_NETWORK=1 composer install --no-interaction"},
	"bundler": {files: map[string]string{"Gemfile": "source 'https://rubygems.org'\ngem 'rack', '3.1.8'\n"},
		install: "BUNDLE_GLOBAL_GEM_CACHE=true BUNDLE_PATH=v bundle install", offline: "BUNDLE_GLOBAL_GEM_CACHE=true BUNDLE_PATH=v BUNDLE_FROZEN=true bundle install | tee log && ! grep 'Fetching rack' log", network: true},
	"maven": {files: map[string]string{"pom.xml": `<project xmlns="http://maven.apache.org/POM/4.0.0"><modelVersion>4.0.0</modelVersion><groupId>a</groupId><artifactId>a</artifactId><version>1</version><packaging>pom</packaging><dependencies><dependency><groupId>org.slf4j</groupId><artifactId>slf4j-api</artifactId><version>2.0.16</version></dependency></dependencies></project>`},
		install: "mvn -q -B -Dmaven.repo.local=$HOME/.m2/repository dependency:resolve", offline: "mvn -q -B -o -Dmaven.repo.local=$HOME/.m2/repository dependency:resolve"},
	"gradle": {files: map[string]string{"settings.gradle": "", "build.gradle": "plugins { id 'java' }\nrepositories { mavenCentral() }\ndependencies { implementation 'org.slf4j:slf4j-api:2.0.16' }\ntask get { doLast { println configurations.compileClasspath.files } }\n"},
		install: "gradle --no-daemon -q get", offline: "gradle --no-daemon -q --offline get"},
	"nuget": {files: map[string]string{"a.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup><ItemGroup><PackageReference Include="Serilog" Version="4.2.0" /></ItemGroup></Project>`},
		install: "dotnet restore", offline: "mkdir -p /tmp/no-packages && dotnet restore --source /tmp/no-packages"},
	"hex": {files: map[string]string{"mix.exs": "defmodule A.MixProject do\n  use Mix.Project\n  def project, do: [app: :a, version: \"0.1.0\", deps: [{:jason, \"1.4.4\"}]]\nend\n"},
		install: "export MIX_HOME=/tmp/mix; mix local.hex --force && mix deps.get", offline: "touch /tmp/mark && sleep 1 && MIX_HOME=/tmp/mix mix deps.get && ls $HOME/.hex/packages/hexpm/jason-1.4.4.tar && ! find $HOME/.hex/packages -name '*.tar' -newer /tmp/mark | grep .", network: true},
	"rebar3": {files: map[string]string{"rebar.config": "{deps, [{jsx, \"3.1.0\"}]}.\n", "src/a.app.src": "{application, a, [{vsn, \"1\"}, {applications, [kernel, stdlib]}]}.\n"},
		install: "rebar3 get-deps", offline: "rebar3 get-deps", network: true},
	"dart": {files: map[string]string{"pubspec.yaml": "name: a\nenvironment:\n  sdk: ^3.0.0\ndependencies:\n  path: 1.9.0\n"},
		install: "dart pub get", offline: "dart pub get --offline"},
}

func realTool(t *testing.T, id string) {
	p, ok := projects[id]
	if !ok {
		t.Fatalf("no project for %s", id)
	}
	s := testService(t, nil, true)
	gw := httptest.NewServer(s)
	client := &http.Client{Transport: &http.Transport{}} // without the proxies of below
	t.Cleanup(gw.Close)
	dir := t.TempDir()
	for name, text := range p.files {
		at := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []string{"CARGO_HOME", "GOPATH", "GOMODCACHE", "GOCACHE", "npm_config_cache", "BUN_INSTALL_CACHE_DIR", "DENO_DIR", "BUNDLE_APP_CONFIG", "PUB_CACHE", "MIX_HOME", "HEX_HOME", "PIP_NO_CACHE_DIR", "GRADLE_USER_HOME", "POETRY_CACHE_DIR", "XDG_CACHE_HOME", "COMPOSER_HOME", "UV_CACHE_DIR", "UV_NO_CACHE"} {
		if was, ok := os.LookupEnv(v); ok { // of the image or the runner: both homes are to be empty
			_ = os.Unsetenv(v)
			t.Cleanup(func() { _ = os.Setenv(v, was) })
		}
	}
	wasHome := os.Getenv("HOME")
	home := func() {
		h := t.TempDir()
		t.Setenv("HOME", h)
		if r := os.Getenv("RUSTUP_HOME"); r == "" { // rustup's cargo finds its toolchain in the home
			t.Setenv("RUSTUP_HOME", filepath.Join(wasHome, ".rustup"))
		}
		t.Setenv("GOFLAGS", "-modcacherw") // or TempDir cannot be removed
	}
	sh := func(cmd string, vars ...string) {
		t.Helper()
		c := exec.CommandContext(t.Context(), "sh", "-ec", cmd) //nolint:gosec // from the table
		c.Dir, c.Env = dir, append(os.Environ(), vars...)
		out, err := c.CombinedOutput()
		t.Logf("$ %s\n%s", cmd, out)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
	run := func(fill, cmd string) {
		t.Helper()
		var said strings.Builder
		o := folders.Outside{Client: folders.Client{Base: gw.URL + Base, Token: tok(s, nil), HTTP: client}, Tools: []string{id}, Dir: dir, Limits: folders.Limits{Bytes: 1 << 30, Files: 300_000}, Refresh: time.Hour,
			Log: func(text string, bad bool) {
				said.WriteString(text + "\n")
				if bad {
					t.Error(text)
				}
			}}
		o.Fill(t.Context())
		sh(cmd, o.Vars()...)
		o.Keep(t.Context())
		t.Log(said.String())
		if !strings.Contains(said.String(), fill) {
			t.Errorf("it does not say %q", fill)
		}
	}
	home()
	if p.lock != "" {
		sh(p.lock)
		home()
	}
	run(": kept, ", p.install)
	for _, made := range []string{"node_modules", "target", "v", ".venv", "vendor", "obj", "deps", "_build", ".dart_tool", ".gradle", "a"} {
		if err := os.RemoveAll(filepath.Join(dir, made)); err != nil {
			t.Fatal(err)
		}
	}
	if id == "yarn" { // root's is in no home
		if err := os.RemoveAll("/usr/local/share/.cache/yarn"); err != nil {
			t.Fatal(err)
		}
	}
	home()
	if !p.network { // nothing listens there
		for _, v := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			t.Setenv(v, "http://127.0.0.1:9")
		}
	}
	run(": filled with ", p.offline)
}
