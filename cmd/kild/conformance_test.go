package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What a component's author gets wrong first, and the way out each error names.
func TestConformanceErrors(t *testing.T) {
	script := filepath.Join(t.TempDir(), "main.py")
	if err := os.WriteFile(script, []byte("print()\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for arg, want := range map[string]string{filepath.Join("target", "debug", "not-built"): "conformance --list", script: "conformance uv run " + script} {
		var ce *cliError
		if _, err := resolveComponent(t.Context(), []string{arg}, false); !errors.As(err, &ce) || !strings.Contains(ce.Cmd, want) {
			t.Errorf("%s: %#v, want the command %q", arg, err, want)
		}
	}
}

// A package no server would take is refused where it is made, and the good one before it stays.
func TestPackChecksThePackage(t *testing.T) {
	dir, out := t.TempDir(), filepath.Join(t.TempDir(), "hello.kpkg")
	write := func(name, text string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755), os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	const manifest = "format: 1\nid: e/hello\nkind: egress\nversion: 0.1.0\ncontracts: {egress: \">=1.0 <2\"}\nrun: {mode: process, binaries: {linux/amd64: bin/hello}}\n"
	write("manifest.yaml", manifest)
	write("bin/hello", "a program")
	if err := runPack(dir, out, false); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string][2]string{"a missing file": {"bin/hello}", "bin/helo}"}, "a kind that does not exist": {"kind: egress", "kind: egres"}} {
		write("manifest.yaml", strings.Replace(manifest, c[0], c[1], 1))
		var ce *cliError
		if err := runPack(dir, out, false); !errors.As(err, &ce) || ce.Code != "bad_package" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if now, err := os.ReadFile(out); err != nil || string(now) != string(good) {
		t.Errorf("the package from before is gone (%v)", err)
	}
	if left, _ := filepath.Glob(out + ".*"); len(left) > 0 {
		t.Errorf("left behind: %s", left)
	}
}
