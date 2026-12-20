package parity

import (
	"strings"
	"testing"
)

// P3b right-sizing and the capacity planner (D214, D267 to D270) through the
// public API on the dev instance with o/fake. A dev instance cannot hold a
// week of metrics, so a new service gets a "not enough data" note here; the
// rules are pinned on recorded fixtures in core/insight, and staging a
// suggestion as a normal changeset in core/api (TestStagedUntouched).

func TestInsightRoutes(t *testing.T) {
	c := item(t, "insight.capacity")
	p := newProject(t, c)
	id := p.live(t, "sized", map[string]any{"memoryLimit": 268435456}, nil)

	var list struct {
		Suggestions []struct{ ID string }
		Notes       []struct{ ResourceID, Text string }
		DismissDays int
	}
	c.ok(t, "GET", p.envPath()+"/suggestions?refresh=true", nil, &list)
	if len(list.Suggestions) != 0 || list.DismissDays != 30 {
		t.Fatalf("a new service has no suggestions yet: %s", toJSON(list))
	}
	noted := false
	for _, n := range list.Notes {
		noted = noted || n.ResourceID == id && strings.Contains(n.Text, "Not enough data")
	}
	if !noted {
		t.Fatalf("no not-enough-data note for %s: %s", id, toJSON(list))
	}
	c.fails(t, 404, "not_found", "POST", "/v1/suggestions/"+p.Env+"~"+id+"~memory/stage", map[string]any{})

	var capa struct {
		Nodes []struct {
			ID     string
			Memory struct{ Capacity float64 }
		}
	}
	c.ok(t, "GET", "/v1/capacity", nil, &capa)
	if len(capa.Nodes) == 0 || capa.Nodes[0].ID != "local" || capa.Nodes[0].Memory.Capacity <= 0 {
		t.Fatalf("capacity: %s", toJSON(capa))
	}

	var fit struct {
		Nodes []struct {
			NodeID   string
			Fits     bool
			Blocking []string
		}
	}
	c.ok(t, "POST", "/v1/capacity/fit", map[string]any{"specs": []map[string]any{{"name": "huge", "memory": 1 << 50, "replicas": 1}}}, &fit)
	if len(fit.Nodes) == 0 || fit.Nodes[0].Fits || len(fit.Nodes[0].Blocking) == 0 {
		t.Fatalf("a petabyte of memory fits: %s", toJSON(fit))
	}
	c.fails(t, 400, "bad_spec", "POST", "/v1/capacity/fit", map[string]any{})

	var fc struct{ Forecast struct{ Text string } }
	c.ok(t, "GET", "/v1/capacity/forecast", nil, &fc)
	if fc.Forecast.Text == "" {
		t.Fatalf("forecast: %s", toJSON(fc))
	}
}
