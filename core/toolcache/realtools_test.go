package toolcache

import (
	"errors"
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
		t.Run(id, func(t *testing.T) {
			if c, ok := compiledProjects[id]; ok {
				realCompiled(t, c)
			} else {
				realTool(t, id)
			}
		})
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
	// own_marker is in a package of the project itself: it is in the folder, and not in what others get of it.
	"npm": {files: map[string]string{"package.json": `{"name":"a","version":"1.0.0","dependencies":{"is-odd":"3.0.1","own":"file:own-1.0.0.tgz"}}`, "own/package.json": `{"name":"own","version":"1.0.0"}`},
		lock: "npm pack ./own && npm install --package-lock-only", install: "npm ci && grep -rq own-1.0.0.tgz $HOME/.npm/_cacache/index-v5", offline: "! grep -r own-1.0.0.tgz $HOME/.npm && npm ci --offline"},
	"yarn": {files: map[string]string{"package.json": `{"name":"a","version":"1.0.0","license":"MIT","dependencies":{"is-odd":"3.0.1","own":"file:./own"}}`, "own/package.json": `{"name":"own","version":"1.0.0"}`, "own/index.js": "own_marker"},
		install: "yarn install && grep -rq own_marker $(yarn cache dir)", offline: "! grep -r own_marker $(yarn cache dir) && yarn install --offline --frozen-lockfile"},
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
	"uv": {files: map[string]string{"pyproject.toml": "[project]\nname = \"a\"\nversion = \"0.1.0\"\nrequires-python = \">=3.9\"\ndependencies = [\"six==1.17.0\", \"own\"]\n[tool.uv.sources]\nown = { path = \"own\" }\n",
		"own/pyproject.toml": "[project]\nname = \"own\"\nversion = \"0.1.0\"\nrequires-python = \">=3.9\"\n[build-system]\nrequires = [\"uv_build\"]\nbuild-backend = \"uv_build\"\n", "own/src/own/__init__.py": "own_marker = 1\n"},
		install: "uv sync && grep -rq own_marker $UV_CACHE_DIR", offline: "! grep -r own_marker $UV_CACHE_DIR && uv sync --offline --locked"},
	"poetry": {files: map[string]string{"pyproject.toml": "[project]\nname = \"a\"\nversion = \"0.1.0\"\nrequires-python = \">=3.9\"\ndependencies = [\"six==1.17.0\"]\n[tool.poetry]\npackage-mode = false\n"},
		install: "poetry install", offline: "poetry install", network: true},
	"composer": {files: map[string]string{"composer.json": `{"require":{"psr/log":"3.0.2"}}`},
		lock: "composer update --no-install --no-interaction", install: "composer install --no-interaction", offline: "COMPOSER_DISABLE_NETWORK=1 composer install --no-interaction"},
	"bundler": {files: map[string]string{"Gemfile": "source 'https://rubygems.org'\ngem 'rack', '3.1.8'\n"},
		install: "BUNDLE_GLOBAL_GEM_CACHE=true BUNDLE_PATH=v bundle install", offline: "BUNDLE_GLOBAL_GEM_CACHE=true BUNDLE_PATH=v BUNDLE_FROZEN=true bundle install | tee log && ! grep 'Fetching rack' log", network: true},
	"maven": {files: map[string]string{"pom.xml": `<project xmlns="http://maven.apache.org/POM/4.0.0"><modelVersion>4.0.0</modelVersion><groupId>a</groupId><artifactId>a</artifactId><version>1</version><packaging>pom</packaging><dependencies><dependency><groupId>org.slf4j</groupId><artifactId>slf4j-api</artifactId><version>2.0.16</version></dependency></dependencies></project>`},
		install: "mvn -q -B -Dmaven.repo.local=$HOME/.m2/repository install dependency:resolve && ls $HOME/.m2/repository/a/a/1", offline: "! ls $HOME/.m2/repository/a/a/1 && mvn -q -B -o -Dmaven.repo.local=$HOME/.m2/repository dependency:resolve"},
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
	b := newBench(t, id)
	b.write(p.files)
	run := func(fill, cmd string) {
		t.Helper()
		if said, _ := b.run(cmd); !strings.Contains(said, fill) {
			t.Errorf("it does not say %q", fill)
		}
	}
	b.home()
	if p.lock != "" {
		b.sh(p.lock)
		b.home()
	}
	run(": kept, ", p.install)
	for _, made := range []string{"node_modules", "target", "v", ".venv", "vendor", "obj", "deps", "_build", ".dart_tool", ".gradle", "a"} {
		if err := os.RemoveAll(filepath.Join(b.dir, made)); err != nil {
			t.Fatal(err)
		}
	}
	if id == "yarn" { // root's is in no home
		if err := os.RemoveAll("/usr/local/share/.cache/yarn"); err != nil {
			t.Fatal(err)
		}
	}
	b.home()
	if !p.network { // nothing listens there
		for _, v := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			t.Setenv(v, "http://127.0.0.1:9")
		}
	}
	run(": filled with ", p.offline)
}

// bench is a machine to build on, and a gateway.
type bench struct {
	t       *testing.T
	id, dir string
	gw      *httptest.Server
	token   string
	client  *http.Client
	wasHome string
}

func newBench(t *testing.T, id string) *bench {
	s := testService(t, nil, true)
	b := &bench{t: t, id: id, dir: t.TempDir(), gw: httptest.NewServer(s), token: tok(s, nil), client: &http.Client{Transport: &http.Transport{}}, wasHome: os.Getenv("HOME")} // without the proxies of a test
	t.Cleanup(b.gw.Close)
	for _, v := range []string{"CARGO_HOME", "GOPATH", "GOMODCACHE", "GOCACHE", "npm_config_cache", "BUN_INSTALL_CACHE_DIR", "DENO_DIR", "BUNDLE_APP_CONFIG", "PUB_CACHE", "MIX_HOME", "HEX_HOME", "PIP_NO_CACHE_DIR", "GRADLE_USER_HOME", "POETRY_CACHE_DIR", "XDG_CACHE_HOME", "COMPOSER_HOME", "UV_CACHE_DIR", "UV_NO_CACHE"} {
		if was, ok := os.LookupEnv(v); ok { // of the image or the runner: every home is to be empty
			_ = os.Unsetenv(v)
			t.Cleanup(func() { _ = os.Setenv(v, was) })
		}
	}
	return b
}

// write puts the files of a commit there, with old times: nothing may trust those.
func (b *bench) write(files map[string]string) {
	b.t.Helper()
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, text := range files {
		at := filepath.Join(b.dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(at), 0o755), os.WriteFile(at, []byte(text), 0o644), os.Chtimes(at, old, old)); err != nil {
			b.t.Fatal(err)
		}
	}
}

func (b *bench) home() {
	b.t.Setenv("HOME", b.t.TempDir())
	if os.Getenv("RUSTUP_HOME") == "" { // rustup's cargo finds its toolchain in the home
		b.t.Setenv("RUSTUP_HOME", filepath.Join(b.wasHome, ".rustup"))
	}
	b.t.Setenv("GOFLAGS", "-modcacherw") // or TempDir cannot be removed
}

func (b *bench) sh(cmd string, vars ...string) string {
	b.t.Helper()
	c := exec.CommandContext(b.t.Context(), "sh", "-ec", cmd) //nolint:gosec // from the table
	c.Dir, c.Env = b.dir, append(os.Environ(), vars...)
	out, err := c.CombinedOutput()
	b.t.Logf("$ %s\n%s", cmd, out)
	if err != nil {
		b.t.Fatalf("%s: %v", cmd, err)
	}
	return string(out)
}

// run is `kild cache run <tool> -- cmd`: what it said, and what the command did.
func (b *bench) run(cmd string) (said, out string) {
	b.t.Helper()
	o := folders.Outside{Client: folders.Client{Base: b.gw.URL + Base, Token: b.token, HTTP: b.client}, Tools: []string{b.id}, Dir: b.dir, Limits: folders.Limits{Bytes: 1 << 30, Files: 300_000}, Refresh: time.Hour,
		Log: func(text string, bad bool) {
			said += text + "\n"
			if bad {
				b.t.Error(text)
			}
		}}
	o.Fill(b.t.Context())
	out = b.sh(cmd, o.Vars()...)
	o.Keep(b.t.Context())
	b.t.Log(said)
	return said, out
}

// ---- compiled dependencies ----

// project2 is a project with a dependency from the internet and one in a folder of its
// own, as it was at some commits. Each is built on an empty machine.
type project2 struct {
	tool    string
	lock    string // makes the lockfile
	build   string // and runs the program, which prints what it was made of after "is: "
	remade  string // what is said when a dependency is compiled
	commits []commit
}

type commit struct {
	what  string
	files map[string]string
	is    string
	kept  bool // the dependencies come from the archive
}

func cargoFiles(own, lib, more string) map[string]string {
	return map[string]string{
		"Cargo.toml":     "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n[dependencies]\nlib = { path = \"lib\" }\nserde = { version = \"=1.0.219\", features = [\"derive\"] }\n" + more,
		"src/main.rs":    "#[derive(serde::Serialize)]\nstruct S;\nfn main() { let _ = S; println!(\"is: {} {}\", \"" + own + "\", lib::v()); }\n",
		"lib/Cargo.toml": "[package]\nname = \"lib\"\nversion = \"0.1.0\"\nedition = \"2021\"\n", "lib/src/lib.rs": "pub fn v() -> &'static str { \"" + lib + "\" }\n",
	}
}

func mixFiles(own, lib, jason, setting string) map[string]string {
	return map[string]string{
		"mix.exs":           "defmodule A.MixProject do\n  use Mix.Project\n  def project, do: [app: :a, version: \"0.1.0\", deps: [{:jason, \"== " + jason + "\"}, {:telemetry, \"== 1.3.0\"}, {:lib, path: \"lib\"}]]\n  def application, do: []\nend\n",
		"config/config.exs": "import Config\nconfig :jason, x: \"" + setting + "\"\n",
		"lib/a.ex":          "defmodule A do\n  def v, do: \"is: " + own + " #{Lib.v()} #{Application.spec(:jason, :vsn)} #{Jason.encode!(1)} #{is_list(:telemetry.list_handlers([]))}\"\nend\n",
		"lib/mix.exs":       "defmodule Lib.MixProject do\n  use Mix.Project\n  def project, do: [app: :lib, version: \"0.1.0\", elixirc_paths: [\"src\"]]\nend\n",
		"lib/src/lib.ex":    "defmodule Lib do\n  def v, do: \"" + lib + "\"\nend\n",
	}
}

func rebarFiles(own, lib, jsx string) map[string]string {
	app := func(name string) string {
		return "{application, " + name + ", [{vsn, \"1\"}, {applications, [kernel, stdlib]}]}.\n"
	}
	return map[string]string{
		"rebar.config": "{deps, [{jsx, \"" + jsx + "\"}]}.\n", "apps/a/src/a.app.src": app("a"), "apps/lib/src/lib.app.src": app("lib"),
		"apps/a/src/a.erl":     "-module(a).\n-export([v/0]).\nv() -> application:load(jsx), {ok, V} = application:get_key(jsx, vsn), io:format(\"is: " + own + " ~s ~s ~s~n\", [lib:v(), V, jsx:encode(1)]).\n",
		"apps/lib/src/lib.erl": "-module(lib).\n-export([v/0]).\nv() -> \"" + lib + "\".\n",
	}
}

var compiledProjects = func() map[string]project2 {
	cargo := project2{tool: "cargo", lock: "cargo generate-lockfile", build: "cargo build -v && target/debug/app", remade: "Compiling serde",
		commits: []commit{
			{"the first build", cargoFiles("1", "1", ""), "1 1", false},
			{"own code changed", cargoFiles("2", "1", ""), "2 1", true},
			{"a path dependency changed", cargoFiles("2", "2", ""), "2 2", true},
			{"one more dependency", cargoFiles("3", "2", "itoa = \"=1.0.11\"\n"), "3 2", true}, // an older archive
			{"back to the first", cargoFiles("1", "1", ""), "1 1", true},
			{"back, with the newest archive", cargoFiles("1", "1", "itoa = \"=1.0.11\"\n"), "1 1", true},
		}}
	mix := project2{tool: "hex", lock: "mix local.hex --force && mix local.rebar --force && mix deps.get", build: "mix local.hex --force && mix local.rebar --force && mix do deps.get, compile && mix run -e 'IO.puts(A.v())'", remade: "==> jason",
		commits: []commit{
			{"the first build", mixFiles("1", "1", "1.4.3", "a"), "1 1 1.4.3 1 true", false},
			{"own code changed", mixFiles("2", "1", "1.4.3", "a"), "2 1 1.4.3 1 true", true},
			{"a path dependency changed", mixFiles("2", "2", "1.4.3", "a"), "2 2 1.4.3 1 true", true},
			{"another version of a dependency", mixFiles("2", "2", "1.4.4", "a"), "2 2 1.4.4 1 true", false},
			{"another setting of a dependency", mixFiles("2", "2", "1.4.4", "b"), "2 2 1.4.4 1 true", false},
			{"back to the first", mixFiles("1", "1", "1.4.3", "a"), "1 1 1.4.3 1 true", true},
		}}
	rebar := project2{tool: "rebar3", lock: "rebar3 lock", build: "rebar3 compile && erl -noshell -pa _build/default/lib/*/ebin -eval 'a:v(), halt().'", remade: "Compiling jsx",
		commits: []commit{
			{"the first build", rebarFiles("1", "1", "3.0.0"), "1 1 3.0.0 1", false},
			{"own code changed", rebarFiles("2", "1", "3.0.0"), "2 1 3.0.0 1", true},
			{"another application of the project changed", rebarFiles("2", "2", "3.0.0"), "2 2 3.0.0 1", true},
			{"another version of a dependency", rebarFiles("2", "2", "3.1.0"), "2 2 3.1.0 1", false},
			{"back to the first", rebarFiles("1", "1", "3.0.0"), "1 1 3.0.0 1", true},
		}}
	return map[string]project2{"cargo-compiled": cargo, "cargo-compiled-old": cargo, "mix-compiled": mix, "mix-compiled-old": mix, "rebar3-compiled": rebar}
}()

// A dependency is compiled once, and what the project has of its own is what the commit
// says, on a machine that got an archive of another commit. The files of every commit are
// older than anything in an archive.
func realCompiled(t *testing.T, p project2) {
	b := newBench(t, p.tool)
	t.Setenv("MIX_HOME", "/tmp/mix")
	t.Setenv("MIX_ENV", "dev")
	locks := map[string][]byte{}
	b.home()
	home := os.Getenv("HOME") // the same one each time, as in an image: Cargo compiles again when the sources are elsewhere
	for _, c := range p.commits {
		t.Log("---- " + c.what)
		clean := func() {
			for _, made := range []string{"target", "_build", "deps"} {
				if err := os.RemoveAll(filepath.Join(b.dir, made)); err != nil {
					t.Fatal(err)
				}
			}
			if err := errors.Join(os.RemoveAll(home), os.Mkdir(home, 0o755)); err != nil {
				t.Fatal(err)
			}
		}
		clean()
		b.write(c.files)
		config := c.files["Cargo.toml"] + c.files["mix.exs"] + c.files["rebar.config"]
		for _, name := range []string{"Cargo.lock", "mix.lock", "rebar.lock"} {
			at := filepath.Join(b.dir, name)
			if locks[config] == nil {
				_ = os.Remove(at)
			} else if _, err := os.Stat(at); err == nil {
				if err := os.WriteFile(at, locks[config], 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if locks[config] == nil {
			b.sh(p.lock)
			for _, name := range []string{"Cargo.lock", "mix.lock", "rebar.lock"} {
				if text, err := os.ReadFile(filepath.Join(b.dir, name)); err == nil {
					locks[config] = text
				}
			}
			clean()
		}
		_, out := b.run(p.build)
		if !strings.Contains(out, "is: "+c.is+"\n") {
			t.Errorf("%s: a stale program: it is not %q", c.what, c.is)
		}
		if got := !strings.Contains(out, p.remade); got != c.kept {
			t.Errorf("%s: its dependencies came compiled: %v, want %v", c.what, got, c.kept)
		}
	}
}
