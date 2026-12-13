package dir_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	root := t.TempDir()
	cfg, _ := json.Marshal(map[string]any{"root": root, "minFreeGiB": 0})
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "volume", Definition: component.Definition{ID: dir.ID, Mode: component.ModeInProc, Factory: dir.New}, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestValidID(t *testing.T) {
	for id, want := range map[string]bool{"01JABC": true, "vol-1.data_x": true, "": false, "..": false, ".x": false, "a/b": false, `a\b`: false, "-x": false} {
		if got := dir.ValidID(id); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, got, want)
		}
	}
}
