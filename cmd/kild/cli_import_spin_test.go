package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/imports"
)

func TestSpinSaveFailures(t *testing.T) {
	dir := t.TempDir()
	if err := saveFailures(dir, imports.ImportReport{From: "spin"}); err != nil {
		t.Fatal(err)
	}
	if fs, _ := os.ReadDir(dir); len(fs) != 0 {
		t.Fatal("a file without a failure")
	}
	r := imports.ImportReport{From: "spin", Project: "shop", Failed: []imports.Unmapped{{Item: "api: Files", Why: "no. Fix: x."}}}
	for _, to := range []string{dir, filepath.Join(dir, "mine.txt")} {
		if err := saveFailures(to, r); err != nil {
			t.Fatal(err)
		}
	}
	fs, _ := filepath.Glob(filepath.Join(dir, "*.txt"))
	if len(fs) != 2 || !strings.HasPrefix(filepath.Base(fs[0]), "kild-import-spin-shop-") {
		t.Fatal(fs)
	}
	if b, _ := os.ReadFile(fs[1]); !strings.Contains(string(b), "1. [ ] Files") {
		t.Errorf("%s", b)
	}
	if err := saveFailures(filepath.Join(dir, "no", "x.txt"), r); err == nil {
		t.Error("a folder that is not there")
	}
}

func TestSpinCommand(t *testing.T) {
	got := spinCommand("github.com/a/b", "", "apps/my shop", []string{"component/admin"}, []string{"db_url", "key"})
	if want := "kild import spin github.com/a/b --path " + quoteArg("apps/my shop") + " --skip component/admin --set db_url=value --set key=value"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
}
