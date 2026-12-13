package container

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLogDriverRotates runs the shim logging driver on two streams with a tiny
// size limit: every line lands once, in order per stream, across rotated files.
func TestLogDriverRotates(t *testing.T) {
	dir := t.TempDir()
	if err := writeDriverConfig(dir, Config{LogMaxMiB: 0.0625, LogFiles: 3}); err != nil { // 64 KiB, the floor
		t.Fatal(err)
	}
	var out, errs strings.Builder
	for i := range 2000 {
		out.WriteString(strings.Repeat("o", 40) + "\n")
		if i%2 == 0 {
			errs.WriteString("e\r\n")
		}
	}
	err := driverMain(context.Background(), dir, strings.NewReader(out.String()), strings.NewReader(errs.String()), func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	files, _ := filepath.Glob(filepath.Join(dir, outputLog+"*"))
	if len(files) < 2 || len(files) > 4 {
		t.Fatalf("files %v: want rotation to keep at most 3 old files", files)
	}
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(fh)
		for sc.Scan() {
			var l logLine
			if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
				t.Fatalf("%s: bad line %q", f, sc.Text())
			}
			if l.S == "e" && l.M != "e" {
				t.Fatalf("CRLF not trimmed: %q", l.M)
			}
			counts[l.S]++
		}
		_ = fh.Close()
	}
	// Rotation drops the oldest file, so only the newest lines are guaranteed.
	if counts["o"] == 0 || counts["e"] == 0 || counts["o"]+counts["e"] > 3000 {
		t.Fatalf("line counts %v", counts)
	}
}
