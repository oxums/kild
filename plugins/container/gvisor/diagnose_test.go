package gvisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeLog(t *testing.T, dir, name string, mod time.Time, lines ...string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestStartingPrunesOldLogs(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"runsc.log.20261218-100000.000001.boot.txt", "runsc.log.20261218-100001.000002.gofer.txt", "runsc.log.20261218-100002.000003.boot.txt", "runsc.log.20261218-100003.000004.start.txt", "keep.me"} {
		writeLog(t, dir, n, time.Now(), "x")
	}
	h := &hooks{}
	h.starting("k-sb1", "") // nothing configured yet: nothing happens
	h.s.Store(&setup{logDir: dir, keep: 2})
	if lines := h.starting("k-sb1", ""); lines != nil {
		t.Errorf("a workload without a network namespace got log lines: %q", lines)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "keep.me runsc.log.20261218-100002.000003.boot.txt runsc.log.20261218-100003.000004.start.txt" {
		t.Errorf("left: %v", names)
	}
}
