// Command gen writes the contracts of the Rust and Python component SDKs (D366):
// `just gen` runs it. It needs buf, and neither Rust nor Python.
//
//   - Rust: sdk/rust/kild.binpb, a descriptor set. The crate's build.rs turns the kinds an
//     author selects into code. As source it would be 13 MB, most of it for kinds nobody selected.
//   - Python: sdk/python/src/kild_component/gen, from two plugins that run on buf.build, because they
//     are Python programs. That needs the network, and buf.build allows 10 runs an hour without a login
//     (https://buf.build/docs/bsr/rate-limits/), so it runs only when the contracts changed: gen/SOURCE
//     holds the hash of what the code was made from and of the code itself.
//
// Without a network the Python code stays as it was, with a warning. In CI, or with KILD_GEN_STRICT=1, that fails.
package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	rustSet   = "sdk/rust/kild.binpb"
	pythonDir = "sdk/python/src/kild_component/gen"
	stampFile = "SOURCE"

	// trimVersion changes when trim does, so the code is made again.
	trimVersion = "1"
)

// template pins both plugins: keep them equal to the versions in sdk/python/pyproject.toml.
const template = `version: v2
plugins:
  - remote: buf.build/bufbuild/py:v0.7.0
    out: .
  - remote: buf.build/connectrpc/py:v0.14.0
    out: .
`

// internal contracts, which no component implements.
var internal = []string{"--exclude-path", "proto/kild/agent", "--exclude-path", "proto/kild/guest", "--exclude-path", "proto/kild/live", "--exclude-path", "proto/kild/node"}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "sdk/gen:", err)
		os.Exit(1)
	}
}

func run() error {
	if err := buf(append([]string{"build", "--as-file-descriptor-set", "-o", rustSet}, internal...)...); err != nil {
		return fmt.Errorf("buf build: %w", err)
	}
	set, err := os.ReadFile(rustSet)
	if err != nil {
		return err
	}
	source := hash(set, []byte(template), []byte(trimVersion))
	if have, err := os.ReadFile(filepath.Join(pythonDir, stampFile)); err == nil {
		if code, err := hashDir(pythonDir); err == nil && string(have) == stamp(source, code) {
			return nil
		}
	}
	if err := python(source); err != nil {
		if os.Getenv("CI") != "" || os.Getenv("KILD_GEN_STRICT") != "" {
			return err
		}
		fmt.Fprintf(os.Stderr, "warning: the Python SDK's contracts (%s) are out of date and stay as they are: %v\n"+
			"Its generator runs on buf.build: check the network, or run `buf registry login` for a higher limit, then `just gen` again. CI refuses old ones.\n", pythonDir, err)
	}
	return nil
}

func python(source string) error {
	tmp, err := os.MkdirTemp("", "kild-sdk-gen-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := buf(append([]string{"generate", "--template", template, "-o", tmp}, internal...)...); err != nil {
		return fmt.Errorf("buf generate: %w", err)
	}
	files := map[string][]byte{"__init__.py": nil}
	err = filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tmp, p)
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, "_connect.py") {
			b = trim(b)
		}
		files[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		return err
	}
	if len(files) < 2 {
		return errors.New("buf.build answered without any code")
	}
	// Everything is here: only now does the old code go.
	if err := os.RemoveAll(pythonDir); err != nil {
		return err
	}
	for name, b := range files {
		p := filepath.Join(pythonDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
	}
	code, err := hashDir(pythonDir)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(pythonDir, stampFile), []byte(stamp(source, code)), 0o644)
}

var (
	classStart = regexp.MustCompile(`(?m)^class `)
	unused     = regexp.MustCompile(`^class \w+(Client|ClientSync|ASGIApplication|WSGIApplication)\(`)
	imports    = regexp.MustCompile(`(?m)^from connectrpc\.(client|method|server) import .*\n`)
)

// trim leaves the service classes, which a component implements. The clients import a library with
// native code, which cannot be loaded from the zip file a component ships as.
func trim(b []byte) []byte {
	var out bytes.Buffer
	at := classStart.FindAllIndex(b, -1)
	if len(at) == 0 {
		return b
	}
	out.Write(b[:at[0][0]])
	for i, m := range at {
		end := len(b)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		if c := b[m[0]:end]; !unused.Match(c) {
			out.Write(c)
		}
	}
	return append(bytes.TrimRight(imports.ReplaceAll(out.Bytes(), nil), "\n"), '\n')
}

func buf(args ...string) error {
	cmd := exec.Command("buf", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func stamp(source, code string) string {
	return "# Written by sdk/gen: what this code was made from, and the code. Do not edit; run `just gen`.\nsource " + source + "\ncode " + code + "\n"
}

func hash(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d\n", len(p))
		_, _ = h.Write(p)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// hashDir covers every .py file's name and text. WalkDir goes in lexical order.
func hashDir(dir string) (string, error) {
	var parts [][]byte
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".py" {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		parts = append(parts, []byte(filepath.ToSlash(rel)), b)
		return err
	})
	return hash(parts...), err
}
