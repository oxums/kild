package presets

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// buildToolchain builds the toolchain image of language id and returns its name.
func buildToolchain(t *testing.T, id string) string {
	t.Helper()
	dir, image := t.TempDir(), "kild-test-wasm-"+id+":latest"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(Toolchain(id, Of(id).Image)), 0o600); err != nil {
		t.Fatal(err)
	}
	docker(t, dir, "--load", "--tag", image)
	return image
}

// docker runs a build in dir on the engine's own builder, the only one that sees its images.
func docker(t *testing.T, dir string, args ...string) {
	t.Helper()
	started := time.Now()
	out, err := exec.Command("docker", append(append([]string{"buildx", "build", "--builder", "default", "--progress", "plain"}, args...), dir)...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker buildx build %s: %v\n%s", strings.Join(args, " "), err, out[max(0, len(out)-20_000):])
	}
	t.Logf("docker buildx build %s: %s", strings.Join(args, " "), time.Since(started).Round(time.Second))
}

// compile builds a function and returns what is in /kild-function; wasm is nil when it did not work.
func compile(t *testing.T, id string, opts Options, args ...string) (wasm []byte, out []byte, code int) {
	t.Helper()
	dir := t.TempDir()
	df, err := Build(id, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range append([]File{{Path: "../Dockerfile", Content: []byte(df)}}, opts.Files...) {
		at := filepath.Join(dir, "files", filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, f.Content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	result := t.TempDir()
	docker(t, dir, append(args, "--output", "type=local,dest="+result)...)
	out, err = os.ReadFile(filepath.Join(result, "kild-function", "out"))
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(result, "kild-function", "code"))
	if err != nil {
		t.Fatal(err)
	}
	if code, err = strconv.Atoi(strings.TrimSpace(string(text))); err != nil {
		t.Fatal(err)
	}
	wasm, err = os.ReadFile(filepath.Join(result, "kild-function", "app.wasm"))
	if (err == nil) != (code == 0) {
		t.Fatalf("the status is %d and app.wasm: %v\n%s", code, err, out)
	}
	return wasm, out, code
}

func isComponent(wasm []byte) bool {
	return bytes.HasPrefix(wasm, []byte{0, 'a', 's', 'm', 0x0d, 0, 1, 0})
}

// TestPresets builds every toolchain and compiles with it, on real BuildKit.
func TestPresets(t *testing.T) {
	if os.Getenv("KILD_TEST_WASM_PRESETS") != "docker" {
		t.Skip("set KILD_TEST_WASM_PRESETS=docker: it downloads about 1 GB")
	}
	broken := map[string]struct{ file, text, at string }{
		"rust":       {"src/main.rs", "#[wstd::http_server]\nasync fn main(_: u8) {}\n\nfn other() {\n\tlet _ = \"🎉\"; missing();\n}\n", "5"},
		"go":         {"function.go", "package main\n\nimport _ \"go.bytecodealliance.org/wasi/wasihttp\"\n\nfunc main() { _ = \"🎉\"; missing() }\n", "5"},
		"javascript": {"function.ts", "export default {\n\tfetch() { const s = \"🎉\"; return new Response(s }\n};\n", "2"},
		"python":     {"main.py", "import json\n\ndef fetch(request, env, ctx):\n    return missing(\n", "4"},
	}
	templates := map[string]string{"rust": "src/main.rs", "go": "app.go", "javascript": "app.js", "python": "app.py"}
	for _, id := range IDs() {
		t.Run(id, func(t *testing.T) {
			image := buildToolchain(t, id)
			o := func(entry string, files []File) Options {
				o := options(entry, files)
				o.Toolchain, o.CacheKey, o.MemoryMB = image, "test", 4096
				return o
			}
			entry, files := Starter("Test", id)
			wasm, out, code := compile(t, id, o(entry, files))
			if code != 0 || !isComponent(wasm) {
				t.Fatalf("the starter: status %d\n%s", code, out)
			}
			t.Logf("the starter is %d bytes for %s", len(wasm), runtime.GOARCH)
			if dir := os.Getenv("KILD_TEST_WASM_OUT"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, id+".wasm"), wasm, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if found, _ := Diagnostics(id, out, files, false, 4096, 100); len(found) != 0 {
				t.Errorf("the starter has warnings: %+v", found)
			}

			b := broken[id]
			bad := texts(b.file, b.text)
			for _, f := range files {
				if f.Path != b.file {
					bad = append(bad, f)
				}
			}
			_, out, code = compile(t, id, o(b.file, bad))
			found, _ := Diagnostics(id, out, bad, code != 0, 4096, 100)
			if code == 0 {
				t.Error("the broken function compiled")
			}
			right := false
			for _, d := range found {
				right = right || d.File == b.file && strconv.Itoa(d.Line) == b.at
			}
			if !right {
				t.Errorf("no error in line %s of %s: %+v\n%s", b.at, b.file, found, out)
			}

			source, err := os.ReadFile("testdata/templates/" + id + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, out, code = compile(t, id, o(templates[id], texts(templates[id], string(source)))); code != 0 {
				t.Errorf("the template of core/functions: status %d\n%s", code, out)
			}

			// The same function with a change, without network.
			for i := range files {
				if files[i].Path == entry {
					files[i].Content = append(bytes.Clone(files[i].Content), '\n')
				}
			}
			if _, out, code = compile(t, id, o(entry, files), "--network", "none"); code != 0 {
				t.Errorf("without network: status %d\n%s", code, out)
			}
		})
	}
}
