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
