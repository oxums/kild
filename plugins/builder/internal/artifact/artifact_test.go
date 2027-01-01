package artifact

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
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
