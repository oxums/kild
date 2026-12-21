package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRenameWaitsForABusyTarget: on Windows an open handle (Go opens files
// without FILE_SHARE_DELETE) makes a rename over the file fail, as an
// antivirus scan of a just-written file does. Rename outlasts a short one.
func TestRenameWaitsForABusyTarget(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "s.json.tmp"), filepath.Join(dir, "s.json")
	for _, p := range []string{from, to} {
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(to)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = f.Close()
	}()
	if err := Rename(from, to); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(to); string(b) != from {
		t.Fatalf("target holds %q", b)
	}
}
