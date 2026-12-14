package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestVarFieldsSplitsWholeMap(t *testing.T) {
	base := map[string]any{"name": "a"}
	draft := map[string]any{"name": "a", "variables": map[string]any{"A/B": map[string]any{"value": "1"}, "C": map[string]any{"value": "2"}}}
	got := varFields([]domain.FieldChange{{Path: "/name"}, {Path: "/variables"}}, base, draft)
	want := []string{"/name", "/variables/A~1B", "/variables/C"}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, f := range got {
		if f.Path != want[i] {
			t.Errorf("field %d: %q, want %q", i, f.Path, want[i])
		}
	}
	if ui, _ := uiPathOf(got[1].Path); ui != "variables.A/B" {
		t.Errorf("ui path %q", ui)
	}
}

func TestCheckConfig(t *testing.T) {
	for _, bad := range []map[string]any{{"healthcheckPath": "health"}, {"cpuLimit": 0.1}, {"cpuLimit": 64}, {"restartPolicy": "sometimes"}} {
		if err := checkConfig(domain.KindService, bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	if err := checkConfig(domain.KindService, map[string]any{"healthcheckPath": "/health", "cpuLimit": 1.5, "restartPolicy": nil}); err != nil {
		t.Errorf("valid config refused: %v", err)
	}
}
