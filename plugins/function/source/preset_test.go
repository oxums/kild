package source

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// sample is a small valid function in preset, with extra files (path, content...).
func sample(preset string, extra ...string) *functionv1.Manifest {
	m := &functionv1.Manifest{FunctionId: "res_1", Version: "dep_1", Preset: preset, TriggerToken: "a secret"}
	if m.Entry, m.Files = Starter("", preset); m.Entry == "" {
		m.Entry = entries[preset]
		m.Files = []*functionv1.File{{Path: m.Entry, Content: []byte("x = 1\n")}}
	}
	for i := 0; i < len(extra); i += 2 {
		m.Files = slices.DeleteFunc(m.Files, func(f *functionv1.File) bool { return f.Path == extra[i] })
		m.Files = append(m.Files, &functionv1.File{Path: extra[i], Content: []byte(extra[i+1])})
	}
	return m
}

func dockerfile(t *testing.T, m *functionv1.Manifest) string {
	t.Helper()
	df, err := Dockerfile(&Config{}, m, 8080)
	if err != nil {
		t.Fatal(err)
	}
	return df
}

func problems(m *functionv1.Manifest) (errs, warns string) {
	d := planner{}.Check(m).D
	for _, e := range d.Errors {
		errs += e.Path + " " + e.Code + " " + e.Message + "\n"
	}
	for _, e := range d.Warnings {
		warns += e.Path + " " + e.Code + " " + e.Message + "\n"
	}
	return errs, warns
}

func TestStartersPassTheCheck(t *testing.T) {
	for _, preset := range Presets {
		if errs, _ := problems(sample(preset)); errs != "" {
			t.Errorf("%s: %s", preset, errs)
		}
	}
}

// TestMissingLockfile: dependencies without a lock file are installed, with a warning (edge case 2).
func TestMissingLockfile(t *testing.T) {
	for _, c := range []struct{ preset, file, text, lock, install, locked string }{
		{"node", "package.json", `{"dependencies":{"ms":"^2"}}`, "package-lock.json", "npm install ", "npm ci "},
		{"bun", "package.json", `{"dependencies":{"ms":"^2"}}`, "bun.lock", "bun install ", " files/bun.lock "},
		{"python", "requirements.txt", "httpx>=0.27\n", "", "pip install ", ""},
		{"go", "go.mod", "module x.test/y\n\ngo 1.24\n\nrequire rsc.io/quote v1.5.2\n", "go.sum", "go mod tidy && ", ""},
		{"rust", "Cargo.toml", "[package]\nname = \"function\"\n[dependencies]\nhttp = \"1\"\n", "Cargo.lock", "cargo build ", "cp Cargo.lock "},
		{"php", "composer.json", `{"require":{"php":">=8","psr/log":"^3"}}`, "composer.lock", "composer install ", " files/composer.lock "},
		{"ruby", "Gemfile", "source 'https://rubygems.org'\ngem 'rack'\n", "Gemfile.lock", "bundle install", "cp Gemfile.lock "},
		{"dotnet", "function.csproj", `<Project><ItemGroup><PackageReference Include="Dapper" Version="2.*" /></ItemGroup></Project>`, "packages.lock.json", "dotnet publish ", "--locked-mode "},
	} {
		m := sample(c.preset, c.file, c.text)
		m.Files = slices.DeleteFunc(m.Files, func(f *functionv1.File) bool { return f.Path == c.lock }) // a starter may bring one
		errs, warns := problems(m)
		if errs != "" || !strings.Contains(warns, "no_lockfile") {
			t.Errorf("%s without a lock file: errors %q, warnings %q", c.preset, errs, warns)
		}
		if df := dockerfile(t, m); !strings.Contains(df, c.install) {
			t.Errorf("%s does not install: %s", c.preset, df)
		}
		if c.lock == "" {
			continue
		}
		m = sample(c.preset, c.file, c.text, c.lock, "x")
		if _, warns := problems(m); warns != "" {
			t.Errorf("%s with %s: %s", c.preset, c.lock, warns)
		}
		if df := dockerfile(t, m); !strings.Contains(df, c.locked) {
			t.Errorf("%s with a lock file lacks %q: %s", c.preset, c.locked, df)
		} else if c.preset == "go" && strings.Contains(df, "go mod tidy") {
			t.Errorf("go mod tidy may change what go.sum pins: %s", df)
		}
	}
	for preset, file := range map[string][2]string{"python": {"requirements.txt", "httpx==0.27.0\n# a comment\n-r more.txt\nyarl==1.0 ; python_version > '3'\n"}, "node": {"package.json", `{"type":"module","dependencies":{}}`}, "php": {"composer.json", `{"require":{"php":">=8"}}`}, "go": {"go.mod", "module x.test/y\n"}} {
		if _, warns := problems(sample(preset, file[0], file[1])); warns != "" {
			t.Errorf("%s asks for nothing that moves: %s", preset, warns)
		}
	}
}

// TestHandlerMissing: the save says what was found and what is expected (edge case 4).
func TestHandlerMissing(t *testing.T) {
	for _, c := range []struct{ preset, entry, code, found, expected string }{
		{"go", "function.go", "package function\n\nfunc handle() {}\nfunc Serve() {}\n", "handle, Serve", "func Handle(w http.ResponseWriter, r *http.Request)"},
		{"go", "function.go", "package main\n\nfunc Handle() {}\n", "is package main", "package function"},
		{"go", "function.go", "package function\n\nfunc Serve(\n", "function.go:3:13", "expected"},
		{"rust", "src/lib.rs", "pub struct A;\nimpl A { pub async fn queue(&self) {} }\npub fn b() { let s = \"}\"; }\n", "b,", "pub async fn queue"},
		{"dotnet", "Function.cs", "class Function { public void Handle(HttpContext c) {} }", "not public", "public class Function"},
		{"rust", "src/lib.rs", "async fn handle() {}\npub fn other() {}\n/* pub async fn handle() */\n", "other", "pub async fn handle"},
		{"ruby", "function.rb", "# HANDLE = 1\nNAME = 1\nx == HANDLE\n", "NAME", "HANDLE = "},
		{"java", "Function.java", "public class Function { public Function() {} public void Handle(int a) {} }", "Handle,", "public void handle(HttpExchange exchange)"},
		{"java", "Function.java", "public class Other { public void handle(int a) {} }", "no class Function", "rename one"},
		{"dotnet", "Function.cs", "public class Function { public Task<List<string>> handle(HttpContext c) {} }", "handle,", "public async Task Handle(HttpContext context)"},
	} {
		errs, _ := problems(sample(c.preset, c.entry, c.code))
		if !strings.HasPrefix(errs, "/entry ") || !strings.Contains(errs, c.found) || !strings.Contains(errs, c.expected) {
			t.Errorf("%s: %q lacks %q or %q", c.preset, errs, c.found, c.expected)
		}
	}
	for _, c := range []struct{ preset, entry, code string }{ // handlers a scan could miss
		{"go", "function.go", "package function\n\nfunc Handle() {}\nfunc broken("},
		{"rust", "src/lib.rs", "mod api;\npub use crate::api::*;\n"},
		{"rust", "src/lib.rs", "const A: &str = \"{\n{\";\nconst B: char = '{';\nconst C: &str = r#\"{\"{\"#;\npub async fn handle<'a>() {}\n"},
		{"java", "Function.java", "public class Function { public @Nullable List<String> queue(Map<String, Object> b) { return a(1); } }"},
		{"dotnet", "Function.cs", "public sealed partial class Function { public (int a, string b) Handle(HttpContext c) => Other(c); }"},
		{"rust", "src/lib.rs", "mod api;\npub use api::{handle, other as queue};\n"},
		{"rust", "src/lib.rs", "const GLOB: &str = \"/*\";\npub async fn handle() {}\nconst X: &str = \"*/\";\n"},
		{"java", "Function.java", "package a.b;\npublic final class Function extends Base {\n  @Override public static java.util.List<String> queue(java.util.Map<String, Object> b) { return null; }\n}"},
		{"dotnet", "Function.cs", "namespace A.B;\npublic static class Function { public static async Task<Dictionary<string, int>> Scheduled(Tick t) {} }"},
		{"java", "Function.java", "public class Function {\n  String request = \"\"\"\n    Accept: */*\n    \"\"\";\n  public void handle(HttpExchange e) { /* */ }\n}"},
		{"dotnet", "Function.cs", "public class Function {\n  string a = \"\"\"\n    Accept: */*\n    \"\"\";\n  public void Handle(HttpContext c) { /* */ }\n}"},
		{"dotnet", "Function.cs", "public class Function {\n  string a = @\"\n  \"\"C:\\*\\/*\";\n  public void Handle(HttpContext c) { /* */ }\n}"},
		{"ruby", "function.rb", "\ufeffHANDLE = ->(env) { [200, {}, []] }\r\n"},
		{"go", "function.go", "\ufeffpackage function\r\n\r\nfunc Handle() {}\r\n"},
	} {
		if errs, _ := problems(sample(c.preset, c.entry, c.code, "src/api.rs", "pub async fn queue() {}\n")); errs != "" {
			t.Errorf("%s: %s", c.preset, errs)
		}
	}
	// Only what the crate has at its top is named in main.rs, under the name it is exported as.
	main := rustMain(sample("rust", "src/lib.rs", "pub use a::{b::answer as handle, queue as other};\nimpl A { pub fn queue(&self) {} }\n"))
	if !strings.Contains(main, "function::handle") || strings.Contains(main, "function::queue") {
		t.Errorf("main.rs: %s", main)
	}
	// Files the build leaves out do not count.
	if errs, _ := problems(sample("go", "gen.go", "//go:build ignore\n\npackage main\n", "x_windows.go", "package main\n")); errs != "" {
		t.Errorf("a generator beside the function: %s", errs)
	}
	if c := javaClass(sample("java", "Function.java", "// package no;\npackage a.b;\nclass Function {}")); c != "a.b.Function" {
		t.Errorf("the class is %s", c)
	}
	if c := csharpClass(sample("dotnet", "Function.cs", "\ufeffnamespace A.B;\r\n\r\npublic class Function {}")); c != "A.B.Function" { // as Visual Studio saves it
		t.Errorf("the class is %s", c)
	}
	if f := phpFuncs(sample("php", "index.php", "<?php\n#[Pure] function scheduled($event) {}\n")); !f.has["scheduled"] {
		t.Error("a PHP function behind an attribute is not found")
	}
}

func shell(t *testing.T) string {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	return sh
}

// compile runs compile.sh around a compiler that writes output and exits with code.
func compile(t *testing.T, setting, output, code string) []string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "out.txt"), []byte(output), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compile.sh"), []byte(shimFile("compile.sh")), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(shell(t), "compile.sh", setting, "2048", "sh", "-c", "cat out.txt; exit "+code)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if (err != nil) != (code != "0") {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.Split(string(out), "\n")
}

// TestCompileErrorLocation: the log of a build that fails starts at the user's file and line (edge case 3).
func TestCompileErrorLocation(t *testing.T) {
	for name, c := range map[string]struct{ output, first string }{
		"go":    {"go: downloading rsc.io/quote v1.5.2\n# function\n./function.go:12:5: undefined: x\n./function.go:14:1: missing return\n", "function.go:12:5: undefined: x"},
		"javac": {"/app/a b/Function.java:12: error: ';' expected\n    int x\n         ^\n1 error\n", "a b/Function.java:12: error: ';' expected"},
	} {
		if got := compile(t, "goBuildMemoryMB", c.output, "1"); got[0] != c.first {
			t.Errorf("%s: the log starts with %q, want %q", name, got[0], c.first)
		} else if !strings.Contains(strings.Join(got, "\n"), c.output) {
			t.Errorf("%s: the compiler's own output is gone", name)
		}
	}
	for file, first := range map[string]string{"rust/compile-error.txt": `^src/lib\.rs:\d+:\d+: error`, "dotnet/compile-error.txt": `^Function\.cs:\d+:\d+: error CS\d+: `, "java/compile-error.txt": `^Function\.java:\d+: error: `, "java/maven-error.txt": `^src/main/java/Function\.java:\d+:\d+: `} {
		recorded, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if got := compile(t, "xBuildMemoryMB", string(recorded), "1"); !regexp.MustCompile(first).MatchString(got[0]) {
			t.Errorf("%s: the log starts with %q", file, got[0])
		}
	}
	if got := compile(t, "goBuildMemoryMB", "a warning: x.go:1:2: fine\n", "0"); got[0] != "a warning: x.go:1:2: fine" {
		t.Errorf("a build that worked is changed: %q", got)
	}
}

// TestBuildOutOfMemory: the log names the setting (edge case 6).
func TestBuildOutOfMemory(t *testing.T) {
	for name, c := range map[string]struct{ output, code string }{
		"go killed":     {"net/http: /usr/local/go/pkg/tool/linux_amd64/compile: signal: killed\n", "1"},
		"rustc killed":  {"error: could not compile `serde` (lib)\nCaused by: process didn't exit successfully (signal: 9, SIGKILL: kill)\n", "101"},
		"javac's heap":  {"The system is out of resources.\njava.lang.OutOfMemoryError: Java heap space\n", "3"},
		"shell killed":  {"", "137"},
		"dotnet's heap": {"Out of memory.\nSystem.OutOfMemoryException\n", "134"},
	} {
		got := strings.Join(compile(t, "rustBuildMemoryMB", c.output, c.code), "\n")
		if !strings.Contains(got, "ran out of memory") || !strings.Contains(got, "2048 MB: rustBuildMemoryMB in Settings") {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := strings.Join(compile(t, "x", "x.go:1:1: undefined\n", "1"), "\n"); strings.Contains(got, "memory") {
		t.Errorf("an ordinary error blames the memory: %s", got)
	}
	if got := strings.Join(compile(t, "x", "/app/Function.java:3: error: ';' expected\n    } catch (OutOfMemoryError e) {\n", "1"), "\n"); strings.Contains(got, "ran out") {
		t.Errorf("an error in code about memory blames the memory: %s", got)
	}
	for _, preset := range []string{"go", "rust", "java", "dotnet"} {
		df, err := Dockerfile(&Config{preset + "BuildMemoryMB": float64(777)}, sample(preset), 8080)
		if err != nil || !strings.Contains(df, "compile.sh "+preset+"BuildMemoryMB 777 ") {
			t.Errorf("%s does not get its memory setting: %v %s", preset, err, df)
		}
	}
}

// TestPresetArchitectures: every image is a pinned tag that exists for amd64 and arm64 (edge case 7).
func TestPresetArchitectures(t *testing.T) {
	if build, run := rustImages("riscv64"); strings.Contains(build+run, "alpine") {
		t.Errorf("Rust on riscv64 is built in %s and runs in %s: what it compiles on Alpine there does not start", build, run)
	}
	for _, s := range settings {
		if !strings.HasSuffix(s.key, "Image") {
			continue
		}
		ref := s.def.(string)
		if !regexp.MustCompile(`(:|-debian)\d`).MatchString(ref) {
			t.Errorf("%s: %s names no version", s.key, ref)
		}
		if !docker {
			continue
		}
		out, err := exec.Command("docker", "buildx", "imagetools", "inspect", "--raw", ref).Output()
		if err != nil {
			t.Errorf("%s: %v", ref, err)
			continue
		}
		var list struct {
			Manifests []struct {
				Platform struct{ OS, Architecture string }
			}
		}
		if err := json.Unmarshal(out, &list); err != nil {
			t.Fatal(err)
		}
		for _, arch := range []string{"amd64", "arm64"} {
			if !slices.ContainsFunc(list.Manifests, func(m struct {
				Platform struct{ OS, Architecture string }
			}) bool {
				return m.Platform.OS == "linux" && m.Platform.Architecture == arch
			}) {
				t.Errorf("%s has no linux/%s", ref, arch)
			}
		}
	}
}

// TestOfferedLanguages: on riscv64 a language without an image is offered only with an image of one's own.
func TestOfferedLanguages(t *testing.T) {
	cfg := &sdk.Config[Config]{}
	p := planner{cfg}
	if got := p.offered("amd64"); !slices.Equal(got, Presets) {
		t.Errorf("amd64: %v", got)
	}
	if got := strings.Join(p.offered("riscv64"), " "); got != "python go rust php ruby" {
		t.Errorf("riscv64: %s", got)
	}
	if _, err := cfg.Set([]byte(`{"nodeImage":"ghcr.io/acme/node-riscv64:24"}`)); err != nil {
		t.Fatal(err)
	}
	if got := p.offered("riscv64"); got[0] != "node" || len(got) != 6 {
		t.Errorf("with an image for Node.js: %v", got)
	}
}

// oddFiles are names and contents that would do something, were they ever read by a shell or as a Dockerfile.
var oddFiles = []*functionv1.File{
	{Path: "-rf", Content: []byte("x")},
	{Path: "--help/--version", Content: []byte("x")},
	{Path: "it's \"here\" $(touch owned) `touch owned`.txt", Content: []byte("x")},
	{Path: "a  b;touch owned&&.txt", Content: []byte("x")},
	{Path: "*?[a].txt", Content: []byte("x")},
	{Path: "ünï/日本.txt", Content: []byte("x")},
	{Path: "Dockerfile", Content: []byte("FROM evil\nRUN touch /owned\n")},
	{Path: ".dockerignore", Content: []byte("**\n")},
	{Path: "EOF", Content: []byte("EOF\nRUN touch /owned\n' && touch /owned && '\n")},
}

// TestPresetFileNames: no name and no content of a user's file reaches the
// Dockerfile, whatever is in it (edge case 10).
func TestPresetFileNames(t *testing.T) {
	for _, preset := range Presets {
		m := sample(preset)
		plain := dockerfile(t, m)
		m.Files = append(m.Files, oddFiles...)
		if errs, _ := problems(m); errs != "" {
			t.Errorf("%s: %s", preset, errs)
		}
		if df := dockerfile(t, m); df != plain {
			t.Errorf("%s: other files change the Dockerfile:\n%s", preset, df)
		}
	}
	for name, code := range map[string]string{"a\nRUN x": "invalid", "a\tb": "invalid", "a\x7f": "invalid", strings.Repeat("a", 256): "too_long", "kildmain/x.go": "reserved", ".": "invalid", "../x": "invalid", "/etc/passwd": "invalid", `a\b`: "invalid"} {
		if errs, _ := problems(sample("go", name, "x")); !strings.Contains(errs, "/path "+code) {
			t.Errorf("%q: %q", name, errs)
		}
	}
	if errs, _ := problems(sample("dotnet", "function.csproj/x", "x")); !strings.Contains(errs, "is a folder") {
		t.Errorf("a folder where the project file goes: %q", errs)
	}
	if errs, _ := problems(sample("node", "a", "x", "a/b", "y")); !strings.Contains(errs, "a file and a folder") {
		t.Errorf("a file that is a folder too: %q", errs)
	}
}

// TestNothingInjected: the names that do get into a build, out of files the user wrote, are only ever names.
func TestNothingInjected(t *testing.T) {
	const evil = `x"; RUN touch /owned #`
	for _, m := range []*functionv1.Manifest{
		sample("go", "go.mod", "module "+evil+"\n"),
		sample("go", "go.mod", "module x$(touch)\n"),
		sample("rust", "Cargo.toml", "[package]\nname = '"+evil+"'\n"),
		sample("rust", "Cargo.toml", "[package]\nname = \"a\\nb\"\n"),
		sample("dotnet", `x"; RUN touch #.csproj`, "<Project/>"),
		{FunctionId: "f", Preset: "java", Entry: "$(x).java", Files: []*functionv1.File{{Path: "$(x).java", Content: []byte("public class x { public void handle() {} }")}}},
		{FunctionId: "f", Preset: "java", Entry: "a-b.java", Files: []*functionv1.File{{Path: "a-b.java", Content: []byte("public class x { public void handle() {} }")}}},
		{FunctionId: "f", Preset: "node", Entry: "a'\nRUN x.js", Files: []*functionv1.File{{Path: "a'\nRUN x.js", Content: []byte("x")}}},
	} {
		if errs, _ := problems(m); errs == "" {
			t.Errorf("%s with %q is taken", m.Preset, m.Files[len(m.Files)-1].Path)
		}
	}
	// A caller that plans without the check gets nothing out of it either: names are cut down or left out.
	id := sample("node", "package.json", "{}")
	id.FunctionId = "a\nRUN touch /owned,target=/"
	for _, m := range []*functionv1.Manifest{id, sample("dotnet", evil+".csproj", "<Project/>"), sample("rust", "Cargo.toml", "[package]\nname = '"+evil+"'\n")} {
		for _, text := range []string{dockerfile(t, m), written(t, dockerfile(t, m))} {
			for _, l := range strings.Split(text, "\n") {
				if strings.HasPrefix(strings.TrimSpace(l), "RUN touch") || strings.Contains(l, evil) {
					t.Errorf("%s: %s", m.Preset, l)
				}
			}
		}
	}
	if _, err := Dockerfile(&Config{}, &functionv1.Manifest{Preset: "node", Entry: "a'\nRUN x"}, 1); err == nil {
		t.Error("an entry with a line break is planned")
	}
}

// written is what a Dockerfile writes from base64.
func written(t *testing.T, df string) string {
	t.Helper()
	var all strings.Builder
	for _, m := range regexp.MustCompile(`echo '([A-Za-z0-9+/=]*)' \| base64 -d > '[A-Za-z0-9._/-]+'`).FindAllStringSubmatch(df, -1) {
		b, err := base64.StdEncoding.DecodeString(m[1])
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
	}
	return all.String()
}

// TestCachesAreTheFunctionsOwn: a build cache another function could write to would let it into this one's build.
func TestCachesAreTheFunctionsOwn(t *testing.T) {
	for _, preset := range Presets {
		m := sample(preset, "package.json", "{}", "requirements.txt", "x\n", "composer.json", "{}", "Gemfile", "", "pom.xml", "<project/>")
		m.FunctionId = "res_mine"
		mounts := regexp.MustCompile(`--mount=\S+`)
		mine := mounts.FindAllString(dockerfile(t, m), -1)
		if len(mine) == 0 {
			t.Errorf("%s has no cache", preset)
		}
		m.TriggerToken = "another secret"
		theirs := mounts.FindAllString(dockerfile(t, m), -1)
		for i, mount := range mine {
			// The function's id is public, so it alone must not be enough to name the cache.
			if !regexp.MustCompile(`,sharing=locked,id=kild-fn-res_mine-[0-9a-f]{20}-`).MatchString(mount) || mount == theirs[i] || strings.Contains(mount, "secret") {
				t.Errorf("%s: %s", preset, mount)
			}
		}
		if m.TriggerToken = ""; mounts.MatchString(dockerfile(t, m)) {
			t.Errorf("%s: a cache that anybody can name", preset)
		}
	}
}

// TestDependenciesFirst: a change of code does not install the packages again, unless they need the code.
func TestDependenciesFirst(t *testing.T) {
	order := func(m *functionv1.Manifest, install string) bool {
		df := dockerfile(t, m)
		at, all := strings.Index(df, install), strings.Index(df, " files/ /app/")
		if at < 0 || all < 0 {
			t.Fatalf("%s: %s", install, df)
		}
		return at < all
	}
	for _, c := range []struct {
		preset, file, text, install string
		first                       bool
	}{
		{"node", "package.json", `{"dependencies":{"ms":"2.1.3"}}`, "npm install", true},
		{"node", "package.json", `{"dependencies":{"mine":"file:./lib"}}`, "npm install", false},
		{"node", "package.json", `{"scripts":{"postinstall":"node setup.js"}}`, "npm install", false},
		{"node", "package.json", `{"scripts":{"dependencies":"node build.js"}}`, "npm install", false},
		{"node", "package.json", `{"dependencies":{"mine":"packages/lib/core"}}`, "npm install", false},
		{"node", "package.json", `{"dependencies":{"a":"acme/lib","b":"npm:@acme/b@1"}}`, "npm install", true},
		{"bun", "package.json", `{"workspaces":["a"]}`, "bun install", false},
		{"node", "package.json", `not json`, "npm install", false},
		{"python", "requirements.txt", "httpx==1\n", "pip install", true},
		{"python", "requirements.txt", "-e .\n", "pip install", false},
		{"python", "requirements.txt", "libs/mine\n", "pip install", false},
		{"ruby", "Gemfile", "gem 'rack'\n", "bundle install", true},
		{"ruby", "Gemfile", "gem 'mine', path: 'lib'\n", "bundle install", false},
	} {
		if got := order(sample(c.preset, c.file, c.text), c.install); got != c.first {
			t.Errorf("%s %s: dependencies first is %v", c.preset, c.text, got)
		}
	}
}

// TestVariablesCanBeSet: KILD_ names are Kild's own (core/vars), so what a start script lets the user change has another one.
func TestVariablesCanBeSet(t *testing.T) {
	for file, names := range map[string][]string{"java/start.sh": {"JAVA_OPTS"}, "php/start.sh": {"PHP_WORKERS"}, "php/php.ini": {"PHP_MEMORY_LIMIT"}, "ruby/shim.rb": {"RUBY_THREADS"}} {
		text := shimFile(file)
		for _, name := range names {
			if !strings.Contains(text, name) || strings.Contains(text, "KILD_"+name) {
				t.Errorf("%s does not read %s", file, name)
			}
		}
	}
}

func TestStartLimitLabel(t *testing.T) {
	for preset, want := range map[string]string{"node": "300", "java": "600", "dotnet": "600"} {
		if df := dockerfile(t, sample(preset)); !strings.Contains(df, "\nLABEL dev.kild.start-seconds="+want+"\n") {
			t.Errorf("%s: %s", preset, df)
		}
	}
	if df, _ := Dockerfile(&Config{"javaStartSeconds": float64(42)}, sample("java"), 1); !strings.Contains(df, "start-seconds=42\n") {
		t.Error("the setting is not used")
	}
}
