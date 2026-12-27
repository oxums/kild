package reglogin

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The dashboard's demo shows the same presets. Refresh them with
// KILD_UPDATE_MOCK=1 go test ./core/reglogin -run TestWebMirror
func TestWebMirror(t *testing.T) {
	const file = "../../web/src/registries/presets.gen.json"
	want, err := json.MarshalIndent(Presets(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("KILD_UPDATE_MOCK") != "" {
		if err := os.WriteFile(file, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if got, err := os.ReadFile(file); err != nil || strings.ReplaceAll(string(got), "\r\n", "\n") != string(want) {
		t.Fatalf("%s is not what Presets says (%v). Run this test with KILD_UPDATE_MOCK=1", file, err)
	}
}
