package api_test

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	_ "github.com/lu2000luk/kild/plugins/telemetry/fake" // o/fake: the store logs are shipped to
)

// Lines past the in-memory ring come back from the telemetry store, with
// their seqs, filters applied.
func TestLogHistoryFromTelemetryStore(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	inst := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{"logs.buffer.lines": 2, "telemetry.pipeline.flush_interval": 50} {
		if err := h.cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	var comp struct{ ID string }
	owner.ok("POST", "/v1/components", map[string]any{"component": "o/fake", "name": "Store", "config": map[string]any{"syntheticLogsPerMinute": 0, "maxLogs": 1000, "maxPoints": 1000, "retentionHours": 1, "defaultLimit": 100}}, &comp)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var v struct{ Instance struct{ State string } }
		owner.ok("GET", "/v1/components/"+comp.ID, nil, &v)
		if v.Instance.State == "serving" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("o/fake never served: %s", v.Instance.State)
		}
	}
	p := owner.project("hist")
	resID := deployedService(t, owner, p.Environment.ID)
	base := "/v1/resources/" + resID + "/logs"

	var all []logLine
	for deadline := time.Now().Add(10 * time.Second); len(all) < 4; time.Sleep(50 * time.Millisecond) {
		owner.ok("GET", base+"?streams=system,stdout,build", nil, &all)
		if time.Now().After(deadline) {
			t.Fatalf("history never arrived from the store: %+v", all)
		}
	}
	for i := 1; i < len(all); i++ {
		if all[i].Seq <= all[i-1].Seq {
			t.Fatalf("seqs not increasing: %+v", all)
		}
	}
	var hc []logLine
	owner.ok("GET", base+"?q=health+check&streams=system", nil, &hc)
	if len(hc) != 1 || hc[0].Text != "Health check passed" {
		t.Fatalf("filtered history: %+v", hc)
	}
}
