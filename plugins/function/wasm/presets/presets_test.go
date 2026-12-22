package presets

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testImage = "registry.test/kild/toolchains/wasm@sha256:0000000000000000000000000000000000000000000000000000000000000000"

func options(entry string, files []File) Options {
	return Options{Toolchain: testImage, Entry: entry, Files: files, CacheKey: "c4f3", CacheBytes: 5 << 30, CacheAge: 24 * time.Hour, MemoryMB: 2048, LogBytes: 1 << 20}
}

func texts(files ...string) (out []File) {
	for i := 0; i < len(files); i += 2 {
		out = append(out, File{Path: files[i], Content: []byte(files[i+1])})
	}
	return out
}

func only(list []Diagnostic, severity string) (out []Diagnostic) {
	for _, d := range list {
		if d.Severity == severity {
			out = append(out, d)
		}
	}
	return out
}

func build(t *testing.T, id string, o Options) string {
	t.Helper()
	df, err := Build(id, o)
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return df
}

func TestStarters(t *testing.T) {
	for _, id := range IDs() {
		entry, files := Starter("  Billing  ", id)
		if found := Check(id, entry, files); len(found) > 0 {
			t.Errorf("%s: the starter has findings: %+v", id, found)
		}
		for _, l := range Of(id).locks[:min(1, len(Of(id).locks))] {
			if _, ok := content(l, files); !ok && id != "javascript" {
				t.Errorf("%s: the starter has no %s", id, l)
			}
		}
		readme, _ := content("README.md", files)
		if !strings.HasPrefix(string(readme), "# Billing\n") || strings.Contains(string(readme), "{{") || strings.Contains(string(readme), "<no value>") {
			t.Errorf("%s: README.md:\n%s", id, readme)
		}
		build(t, id, options(entry, files))
	}
	if entry, files := Starter("x", "cobol"); entry != "" || files != nil || Of("cobol") != nil || Toolchain("cobol", "x") != "" {
		t.Error("cobol is a language")
	}
	if _, err := Build("cobol", options("a.cob", nil)); err == nil {
		t.Error("cobol is built")
	}
}

// TestToolchainPinned: every image, download and package of a toolchain is named by its content.
func TestToolchainPinned(t *testing.T) {
	image := regexp.MustCompile(`^FROM (\S+@sha256:[0-9a-f]{64}|scratch|tool-\$\{TARGETARCH\})( AS [\w-]+)?$`)
	for _, l := range Languages {
		if !regexp.MustCompile(`^docker\.io/library/[a-z]+:[\w.-]+@sha256:[0-9a-f]{64}$`).MatchString(l.Image) {
			t.Errorf("%s: %s has no digest", l.ID, l.Image)
		}
		for _, arch := range []string{"amd64", "arm64"} {
			if l.Download[arch] < 50_000_000 {
				t.Errorf("%s: the download for %s is %d bytes", l.ID, arch, l.Download[arch])
			}
		}
		df := Toolchain(l.ID, l.Image)
		if strings.Contains(df, "syntax=") {
			t.Errorf("%s: a frontend would be downloaded for every build", l.ID)
		}
		for _, line := range strings.Split(df, "\n") {
			switch {
			case strings.HasPrefix(line, "FROM ") && !image.MatchString(line):
				t.Errorf("%s: %s", l.ID, line)
			case strings.HasPrefix(line, "ADD ") && !regexp.MustCompile(`^ADD --checksum=sha256:[0-9a-f]{64} https://`).MatchString(line):
				t.Errorf("%s: %s", l.ID, line)
			case strings.Contains(line, "pip install") && !strings.Contains(line, "--require-hashes"):
				t.Errorf("%s: %s", l.ID, line)
			case strings.Contains(line, "npm i") || strings.Contains(line, "npm ci") && !strings.Contains(line, "--ignore-scripts"):
				t.Errorf("%s: %s", l.ID, line)
			case regexp.MustCompile(`\b(curl|wget|apt-get|apk)\b`).MatchString(line):
				t.Errorf("%s: %s", l.ID, line)
			}
			if len(line) > 120<<10 {
				t.Errorf("%s: a step of %d bytes: Linux takes 128 KiB for an argument", l.ID, len(line))
			}
		}
	}
	lock := file("javascript/package-lock.json")
	if n := strings.Count(lock, `"resolved": "https://registry.npmjs.org/`); n == 0 || n != strings.Count(lock, `"integrity": "sha512-`) || n != strings.Count(lock, `"resolved":`) {
		t.Error("package-lock.json has a package without a hash, or from another place")
	}
	if cargo := file("rust/starter/Cargo.lock"); strings.Count(cargo, "source = ") != strings.Count(cargo, "checksum = ") {
		t.Error("Cargo.lock has a crate without a checksum")
	}
	if tool := file("python/tool.txt"); strings.Count(tool, "--hash=sha256:") != 2 {
		t.Error("tool.txt has not one hash for each architecture")
	}
}

// TestCacheMounts: a mount's id is secret, there is none without a key, and the limits reach the script.
func TestCacheMounts(t *testing.T) {
	for _, id := range IDs() {
		entry, files := Starter("", id)
		o := options(entry, files)
		df := build(t, id, o)
		if want := "--mount=type=cache,sharing=locked,id=kild-wasm-c4f3-" + id + ",target=/kild/cache "; strings.Count(df, "--mount") != 1 || !strings.Contains(df, want) {
			t.Errorf("%s: no %q in\n%s", id, want, df)
		}
		if !strings.Contains(df, "KILD_CACHE_KB=5242880 KILD_CACHE_SECONDS=86400 ") {
			t.Errorf("%s: the limits are not there", id)
		}
		o.CacheKey = ""
		if df := build(t, id, o); strings.Contains(df, "--mount") {
			t.Errorf("%s: a cache without a key", id)
		}
		o.CacheKey = "a,target=/etc"
		if _, err := Build(id, o); err == nil {
			t.Errorf("%s: the key %q", id, o.CacheKey)
		}
	}
}

// TestPresetFileNames: a file may be called anything that a file system takes, the entry what a command line takes.
func TestPresetFileNames(t *testing.T) {
	odd := texts(`a "b" 'c' $(d).txt`, "x", "-rf", "x", "--help.py", "x", "sp ace/ü 🎉.md", "x")
	for _, id := range IDs() {
		entry, files := Starter("", id)
		df := build(t, id, options(entry, slices.Concat(files, odd)))
		if want := build(t, id, options(entry, files)); df != want {
			t.Errorf("%s: a file's name changes the build:\n%s", id, df)
		}
		ext := Of(id).Ext[0]
		for _, name := range []string{"a b" + ext, `a"` + ext, "a'" + ext, "$(x)" + ext, "a\n" + ext, "ü" + ext} {
			if len(only(Check(id, name, texts(name, "x")), "error")) == 0 {
				t.Errorf("%s: the entry %q passes", id, name)
			}
			if _, err := Build(id, options(name, texts(name, "x"))); err == nil {
				t.Errorf("%s: the entry %q is built", id, name)
			}
		}
		for _, name := range []string{"/etc/passwd", "../x", "a/../b", "a//b", `a\b`, ".", "a\rb", strings.Repeat("x", 256)} {
			if len(only(Check(id, entry, append(texts(name, "x"), files...)), "error")) == 0 {
				t.Errorf("%s: the file %q passes", id, name)
			}
		}
	}
	df := build(t, "python", options("-x.py", texts("-x.py", "def fetch(r, e, c): return 1")))
	if !strings.Contains(df, "KILD_ENTRY='-x.py' ") {
		t.Errorf("a leading dash: %s", df)
	}
	if found := Check("go", "a/b.go", texts("a/b.go", "package main", "a", "x")); len(only(found, "error")) != 1 || !strings.Contains(found[0].Message, "a file and a folder") {
		t.Errorf("a file and a folder: %+v", found)
	}
}

// TestDockerfiles: the order of the steps, and that nothing of the user's is in them.
func TestDockerfiles(t *testing.T) {
	steps := func(df string) (out []string) {
		for _, l := range strings.Split(df, "\n") {
			if w, _, ok := strings.Cut(l, " "); ok && w == strings.ToUpper(w) && w != "" && l[0] != ' ' && l[0] != '#' {
				out = append(out, w)
			}
		}
		return slices.Compact(out)
	}
	for _, id := range IDs() {
		entry, files := Starter("secret title", id)
		df := build(t, id, options(entry, files))
		if got := strings.Join(steps(df), " "); got != "FROM WORKDIR RUN COPY RUN FROM COPY" {
			t.Errorf("%s: %s\n%s", id, got, df)
		}
		if !strings.Contains(df, "FROM "+testImage+" AS build\n") || !strings.HasSuffix(df, " sh /kild/run/compile.sh "+id+"\nFROM scratch\nCOPY --from=build /kild-function/ /kild-function/\n") {
			t.Errorf("%s:\n%s", id, df)
		}
		if strings.Contains(df, "secret title") {
			t.Errorf("%s: a user's text is in the Dockerfile", id)
		}
	}
	for _, id := range IDs() {
		for _, l := range strings.Split(Toolchain(id, "base@sha256:1"), "\n") {
			if len(l) > 65_000 { // BuildKit's scanner ends at 65,535
				t.Errorf("the %s toolchain has a line of %d bytes", id, len(l))
			}
		}
	}
	df := Toolchain("go", "base@sha256:1")
	if !strings.Contains(df, "FROM base@sha256:1 AS go\n") || strings.Index(df, "AS tool-arm64") > strings.Index(df, "FROM tool-${TARGETARCH} AS tool\n") {
		t.Errorf("the Go toolchain:\n%s", df)
	}
	// 200 MB and less than one processor's share still build.
	o := options("function.go", texts("function.go", "package main // wasihttp."))
	o.MemoryMB, o.LogBytes = 0, 0
	if df := build(t, "go", o); !strings.Contains(df, "KILD_MEMORY_MB=256 KILD_LOG_BYTES=4096 ") || !strings.Contains(df, "KILD_JOBS=1 ") || !strings.Contains(df, "KILD_OWN_MODULE=0") {
		t.Errorf("small limits: %s", df)
	}
}

func TestRustEntries(t *testing.T) {
	bin, lib := "#[wstd::http_server]\nasync fn main() {}", "// fn main()\nwasip2::http::proxy::export!(A);"
	manifest := "[package]\nname = \"x\"\n"
	for _, c := range []struct {
		entry string
		files []File
		want  crate
	}{
		{"src/main.rs", texts("src/main.rs", bin), crate{".", true, "bin", true}},
		{"function.rs", texts("function.rs", bin), crate{".", true, "bin", true}},
		{"a/b.rs", texts("a/b.rs", lib), crate{".", true, "lib", true}},
		{"src/lib.rs", texts("src/lib.rs", lib, "Cargo.toml", manifest), crate{".", false, "lib", true}},
		{"x/src/main.rs", texts("x/src/main.rs", bin, "Cargo.toml", "[workspace]\nmembers = [\"x\"]", "x/Cargo.toml", manifest), crate{"x", false, "bin", true}},
		{"src/bin/a.rs", texts("src/bin/a.rs", bin, "Cargo.toml", manifest), crate{".", false, "bin", true}},
		{"api.rs", texts("api.rs", bin, "Cargo.toml", manifest+"[[bin]]\nname = \"api\"\npath = \"./api.rs\"\n"), crate{".", false, "bin", true}},
		{"api.rs", texts("api.rs", lib, "Cargo.toml", manifest+"[lib]\r\npath = 'api.rs'\r\n"), crate{".", false, "lib", true}},
		{"api.rs", texts("api.rs", bin, "Cargo.toml", manifest+"[dependencies.a]\npath = \"api.rs\"\n"), crate{".", false, "bin", false}},
	} {
		if got := rustCrate(c.entry, c.files); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.entry, got, c.want)
		}
		if found := only(Check("rust", c.entry, c.files), "error"); (len(found) == 0) != c.want.known {
			t.Errorf("%s: %+v", c.entry, found)
		}
	}
	if toml := defaultCargo("a/b.rs", "lib"); !strings.Contains(toml, "[lib]\npath = \"a/b.rs\"\ncrate-type = [\"cdylib\"]") {
		t.Error(toml)
	}
}

func TestCheck(t *testing.T) {
	js := "export default {}"
	for _, c := range []struct {
		id, entry string
		files     []File
		severity  string // "": nothing is said
		says      string
	}{
		{"python", "", nil, "error", "no entry"},
		{"python", "main.py", texts("a.py", ""), "error", "not among"},
		{"python", "main.js", texts("main.js", ""), "error", "not a Python file"},
		{"python", "main.py", texts("main.py", "", "kild.py", ""), "error", "kild is the name of a module"},
		{"python", "main.py", texts("main.py", "", "wit/a.py", ""), "error", "wit is the name"},
		{"python", "main.py", texts("main.py", "", "sub/kild.py", "", "wither.py", ""), "", ""},
		{"python", "main.py", texts("main.py", "", "requirements.txt/x", ""), "error", "is a folder"},
		{"python", "main.py", texts("main.py", "", "requirements.txt", "jinja2>=3\n"), "warning", "exact version"},
		{"python", "main.py", texts("main.py", "", "requirements.txt", "# numpy\njinja2==3.1.6 ; python_version > '3'\n-r more.txt\nx @ https://a.test/x.whl\n"), "", ""},
		{"python", "main.py", texts("main.py", "", "requirements.txt", "httpx==0.28.1"), "warning", "opens network connections"},
		{"javascript", "a.ts", texts("a.ts", js, "package.json", `{"dependencies":{"ms":"^2"}}`), "warning", "no lock file"},
		{"javascript", "a.ts", texts("a.ts", js, "package.json", `{"dependencies":{"ms":"^2"}}`, "package-lock.json", "{}"), "", ""},
		{"javascript", "a.ts", texts("a.ts", js, "package.json", `{"devDependencies":{"ms":"^2"}}`), "", ""},
		{"go", "a.go", texts("a.go", "package function // wasihttp."), "error", "package function"},
		{"go", "a_test.go", texts("a_test.go", "package main // wasihttp."), "error", "test file"},
		{"go", "a.go", texts("a.go", "package main"), "warning", "answers HTTP"},
		{"go", "a.go", texts("a.go", "package main\nimport _ \"x/wasihttp\"\nvar _ = wasihttp.X", "go.mod", "module x\nrequire a.test/b v1.0.0\n"), "warning", "go.sum"},
		{"rust", "src/main.rs", texts("src/main.rs", "#[wstd::http_server]\nasync fn main() {}", ".cargo/config.toml", ""), "warning", "is ignored"},
		{"rust", "src/main.rs", texts("src/main.rs", "#[wstd::http_server]\nasync fn main() {}", "rust-toolchain", ""), "warning", "is ignored"},
		{"rust", "src/main.rs", texts("src/main.rs", "fn main() {}"), "warning", "answers HTTP"},
		{"rust", "x/src/main.rs", texts("x/src/main.rs", "#[wstd::http_server]\nasync fn main() {}", "x/Cargo.toml", "[dependencies]\nwstd = \"0.7\"", "Cargo.lock", "", "Cargo.toml", "[workspace]"), "", ""},
		{"cobol", "x", nil, "error", "does not compile"},
	} {
		found := Check(c.id, c.entry, c.files)
		if c.says == "" {
			if len(found) > 0 {
				t.Errorf("%s %v: %+v", c.id, c.files, found)
			}
			continue
		}
		if len(found) != 1 || found[0].Severity != c.severity || !strings.Contains(found[0].Message, c.says) || found[0].Hint == "" {
			t.Errorf("%s %s: %+v, want %s with %q and a hint", c.id, c.entry, found, c.severity, c.says)
		}
	}
}

// TestPythonNativePackage: a package with machine code is named, with the reason, before and after a build (edge case 7).
func TestPythonNativePackage(t *testing.T) {
	code := File{Path: "main.py", Content: []byte("import numpy\n")}
	for line, want := range map[string]string{
		"numpy==2.4.0": "numpy", "Pandas": "Pandas", "psycopg2_binary>=2 # db": "psycopg2_binary", "psycopg[binary]==3.3": "psycopg",
		"pydantic": "pydantic-core, which pydantic 2 needs,", "pydantic==2.12.5": "pydantic-core", "pydantic>=1.10": "pydantic-core", "pillow ; sys_platform == 'linux'": "pillow",
		"cryptography~=46.0": "cryptography",
		"pydantic<2":         "", "pydantic==1.10.26": "", "pydantic>=1,<2.0": "", "pydantic~=1.10": "", "numpy-stubs-ext==1": "", "# numpy": "", "jinja2==3.1.6": "",
	} {
		found := only(Check("python", "main.py", []File{code, {Path: "requirements.txt", Content: []byte("# first\n" + line + "\n")}}), "error")
		if want == "" {
			if len(found) > 0 {
				t.Errorf("%s: %+v", line, found)
			}
			continue
		}
		if len(found) != 1 || !strings.HasPrefix(found[0].Message, want) || !strings.Contains(found[0].Message, "machine code") || found[0].Line != 2 || found[0].File != "requirements.txt" || !strings.Contains(found[0].Hint, "container") {
			t.Errorf("%s: %+v", line, found)
		}
	}
	// One that only the build finds: a dependency of a dependency.
	files := []File{code, {Path: "requirements.txt", Content: []byte("# models\nmodels==1\n")}}
	out := `kild-diagnostic: {"message":"No module named 'fast._core'","file":"requirements.txt","line":2,"kind":"native","name":"fast-core","by":"models"}` + "\n"
	found, _ := Diagnostics("python", []byte(out), files, true, 2048, 10)
	if len(found) != 1 || found[0].Message != "fast-core, which models needs, is machine code for Linux (written in C, C++ or Rust), and WebAssembly cannot load it" || found[0].Line != 2 {
		t.Errorf("%+v", found)
	}
}

// script runs compile.sh in a folder of its own around a language's build that is body.
type script struct {
	t   *testing.T
	dir string
}

func (s script) run(body string, env ...string) (code, out string, wasm []byte) {
	s.t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		s.t.Skip("no sh here")
	}
	root := filepath.ToSlash(s.dir)
	text := strings.NewReplacer("/tmp/kild", root+"/tmp", "/kild-function", root+"/result", "/kild/", root+"/kild/", "/kild ", root+"/kild ", "=/kild", "="+root+"/kild").Replace(file("compile.sh"))
	for name, content := range map[string]string{"compile.sh": text, "kild/run/fake.sh": body} {
		at := filepath.Join(s.dir, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			s.t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(content), 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
	cmd := exec.Command(sh, "compile.sh", "fake")
	cmd.Dir = s.dir
	cmd.Env = append(append(os.Environ(), "KILD_LOG_BYTES=4096", "KILD_CACHE_KB=0", "KILD_CACHE_SECONDS=0", "KILD_TOOLCHAIN=one", "KILD_MEMORY_MB=512"), env...)
	if printed, err := cmd.CombinedOutput(); err != nil {
		s.t.Fatalf("the step fails: %v\n%s", err, printed)
	}
	read := func(name string) []byte { b, _ := os.ReadFile(filepath.Join(s.dir, "result", name)); return b }
	return strings.TrimSpace(string(read("code"))), string(read("out")), read("app.wasm")
}

func (s script) has(name string) bool {
	_, err := os.Stat(filepath.Join(s.dir, "kild", name))
	return err == nil
}

// TestCompileScript: the step ends with 0 whatever happens, and the cache keeps to its limits.
func TestCompileScript(t *testing.T) {
	s := script{t, t.TempDir()}
	if err := os.MkdirAll(filepath.Join(s.dir, "kild", "seed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "kild", "seed", "warm"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, wasm := s.run(`echo hello; echo oops >&2; echo 'kild-diagnostic: {}' >>"$KILD_DIAGNOSTICS"; printf wasm >"$KILD_WASM"; echo a >"$KILD_CACHE/kept"`)
	if code != "0" || string(wasm) != "wasm" || !strings.HasPrefix(out, "kild-diagnostic: {}\n") || !strings.Contains(out, "hello\noops\n") {
		t.Errorf("a build that works: %q %q %q", code, out, wasm)
	}
	if !s.has("cache/kept") || !s.has("cache/warm") {
		t.Error("the cache was not filled from the toolchain's")
	}
	if code, out, wasm := s.run(`printf wasm >"$KILD_WASM"; exit 101`); code != "101" || wasm != nil || !strings.Contains(out, "kild-exit: 101") || !s.has("cache/kept") {
		t.Errorf("a build that fails: %q %q %q", code, out, wasm)
	}
	if code, _, _ := s.run(`kill -9 $$`); code != "137" {
		t.Errorf("a build that is killed: %q", code)
	}
	if code, _, wasm := s.run(`exit 0`); code != "1" || wasm != nil {
		t.Errorf("a build that makes nothing: %q", code)
	}
	_, out, _ = s.run(`i=0; echo first; while [ $i -lt 3000 ]; do echo "line $i"; i=$((i+1)); done; echo last; exit 1`)
	if len(out) > 4096+200 || !strings.Contains(out, "first\n") || !strings.Contains(out, "\nlast\n") || !strings.Contains(out, "left out here") {
		t.Errorf("a long output is %d bytes:\n%s", len(out), out)
	}
	keep := `echo a >"$KILD_CACHE/kept"; exit 1`
	stamp := filepath.Join(s.dir, "kild", "cache", ".kild")
	for name, c := range map[string]struct {
		before func()
		env    string
		stays  bool
	}{
		"nothing changed":   {func() {}, "", true},
		"another toolchain": {func() {}, "KILD_TOOLCHAIN=two", false},
		"too old": {func() {
			_ = os.WriteFile(stamp, []byte("one "+strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)+"\n"), 0o600)
		}, "KILD_CACHE_SECONDS=3600", false},
		"young enough":     {func() {}, "KILD_CACHE_SECONDS=3600", true},
		"filling was cut":  {func() { _ = os.Remove(stamp) }, "", false},
		"a planted stamp":  {func() { _ = os.WriteFile(stamp, []byte("one 99999999999999999999999\n"), 0o600) }, "KILD_CACHE_SECONDS=3600", false},
		"from the future":  {func() { _ = os.WriteFile(stamp, []byte("one 99999999999\n"), 0o600) }, "", false},
		"no number at all": {func() { _ = os.WriteFile(stamp, []byte("one $(id)\n"), 0o600) }, "KILD_CACHE_SECONDS=3600", false},
		"too large": {func() {
			_ = os.WriteFile(filepath.Join(s.dir, "kild", "cache", "large"), make([]byte, 3<<20), 0o600)
		}, "KILD_CACHE_KB=1024", false},
	} {
		s.run(keep)
		c.before()
		s.run(`exit 1`, c.env)
		if s.has("cache/kept") != c.stays || !s.has("cache/warm") || !s.has("cache/.kild") {
			t.Errorf("%s: kept is there: %v, want %v", name, s.has("cache/kept"), c.stays)
		}
	}
}
