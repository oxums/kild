package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSwapIn(t *testing.T) {
	dir := t.TempDir()
	exe, newBin := filepath.Join(dir, "kild"), filepath.Join(dir, "download")
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	_ = os.WriteFile(newBin, []byte("new"), 0o755)
	_ = os.WriteFile(previousPath(exe), []byte("older"), 0o755)
	if err := swapIn(exe, newBin); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("exe = %q", b)
	}
	if b, _ := os.ReadFile(previousPath(exe)); string(b) != "old" {
		t.Fatalf("previous = %q", b)
	}
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Fatal("the staged file is left behind")
	}
}
