package artifact

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeZip(t *testing.T, entries func(zw *zip.Writer)) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries(zw)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

var lim = Limits{MaxBytes: 1 << 20, MaxFiles: 10}

func TestUnpackRefusesEscapes(t *testing.T) {
	for _, name := range []string{"../evil", "a/../../evil", "/abs/evil", `..\evil`} {
		z := writeZip(t, func(zw *zip.Writer) { w, _ := zw.Create(name); _, _ = w.Write([]byte("x")) })
		if _, err := Unpack(z, t.TempDir(), lim); err == nil || !strings.Contains(err.Error(), "outside") {
			t.Errorf("%q: %v", name, err)
		}
	}
	z := writeZip(t, func(zw *zip.Writer) {
		h := &zip.FileHeader{Name: "link"}
		h.SetMode(os.ModeSymlink | 0o777)
		w, _ := zw.CreateHeader(h)
		_, _ = w.Write([]byte("/etc/passwd"))
	})
	if _, err := Unpack(z, t.TempDir(), lim); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("symlink: %v", err)
	}
}

func TestUnpackLimits(t *testing.T) {
	bomb := writeZip(t, func(zw *zip.Writer) { w, _ := zw.Create("big"); _, _ = w.Write(make([]byte, 2<<20)) }) // compresses to a few KB
	if _, err := Unpack(bomb, t.TempDir(), lim); err == nil || !strings.Contains(err.Error(), "maxExtractedMB") {
		t.Errorf("bomb: %v", err)
	}
	many := writeZip(t, func(zw *zip.Writer) {
		for i := range 11 {
			w, _ := zw.Create(strings.Repeat("f", i+1))
			_, _ = w.Write([]byte("x"))
		}
	})
	if _, err := Unpack(many, t.TempDir(), lim); err == nil || !strings.Contains(err.Error(), "maxFiles") {
		t.Errorf("files: %v", err)
	}
}

func TestUnpackNestedTarballKeepsModes(t *testing.T) {
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	_ = tw.WriteHeader(&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "bin/tool", Typeflag: tar.TypeReg, Mode: 0o4755, Size: 2})
	_, _ = tw.Write([]byte("hi"))
	_ = tw.Close()
	z := writeZip(t, func(zw *zip.Writer) { w, _ := zw.Create("dist.tar"); _, _ = w.Write(tb.Bytes()) })
	dir := t.TempDir()
	tree, err := Unpack(z, dir, lim)
	if err != nil {
		t.Fatal(err)
	}
	if tree.Modes["bin/tool"] != 0o755 { // setuid dropped
		t.Errorf("modes %v", tree.Modes)
	}
	if _, err := os.Stat(filepath.Join(dir, "dist.tar")); !os.IsNotExist(err) {
		t.Error("the tarball was left in the tree")
	}
}

func TestSplitArgs(t *testing.T) {
	for in, want := range map[string][]string{
		``:                         nil,
		`serve --port 8080`:        {"serve", "--port", "8080"},
		`--msg "hi there" 'a b' x`: {"--msg", "hi there", "a b", "x"},
		`a\ b ""`:                  {"a b", ""},
		`["x y", "z"]`:             {"x y", "z"},
	} {
		got, err := SplitArgs(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	if _, err := SplitArgs(`"open`); err == nil {
		t.Error("unclosed quote accepted")
	}
}

func TestParseRef(t *testing.T) {
	for in, want := range map[string][3]string{
		"debian:bookworm-slim":                     {"docker.io", "library/debian", "bookworm-slim"},
		"gcr.io/distroless/static-debian12":        {"gcr.io", "distroless/static-debian12", "latest"},
		"localhost:5000/a/b:1":                     {"localhost:5000", "a/b", "1"},
		"alpine@sha256:" + strings.Repeat("a", 64): {"docker.io", "library/alpine", "sha256:" + strings.Repeat("a", 64)},
	} {
		h, n, r, err := ParseRef(in)
		if err != nil || [3]string{h, n, r} != want {
			t.Errorf("%q: %s %s %s %v", in, h, n, r, err)
		}
	}
	if _, _, _, err := ParseRef("Upper/Case"); err == nil {
		t.Error("uppercase accepted")
	}
}

// Only a default base is exchanged, and only on riscv64.
func TestBaseOn(t *testing.T) {
	for _, c := range [][3]string{
		{"debian:bookworm-slim", "riscv64", "debian:trixie-slim"},
		{"gcr.io/distroless/static-debian12", "riscv64", "gcr.io/distroless/static-debian13"},
		{"debian:bookworm-slim", "amd64", "debian:bookworm-slim"},
		{"ghcr.io/acme/base:1", "riscv64", "ghcr.io/acme/base:1"},
	} {
		if got := BaseOn(c[0], c[1]); got != c[2] {
			t.Errorf("%s on %s: %s", c[0], c[1], got)
		}
	}
}

func TestInspectELFRejectsOthers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "run.sh")
	_ = os.WriteFile(p, []byte("#!/bin/sh\necho hi\n"), 0o600)
	if _, err := InspectELF(p); err == nil || !strings.Contains(err.Error(), "script") {
		t.Errorf("script: %v", err)
	}
	exe, err := os.Executable() // the test binary: ELF on Linux, PE on Windows
	if err != nil {
		t.Fatal(err)
	}
	if IsELF(exe) {
		b, err := InspectELF(exe)
		if err != nil || b.Arch == "" {
			t.Errorf("own binary: %+v %v", b, err)
		}
	}
}
