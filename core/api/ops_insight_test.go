package api_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// fakeMetrics answers right-sizing's queries with a steady week for the
// services in peak (bytes) and the capacity queries with one workload.
type fakeMetrics struct {
	mu    sync.Mutex
	peak  map[string]float64 // resource id → memory peak
	calls int
}

func (f *fakeMetrics) QueryMetrics(_ context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := &telemetryv1.QueryMetricsResponse{}
	name := strings.Fields(r.GetQuery())[0]
	switch name {
	case "memory", "cpu":
		for id, peak := range f.peak {
			s := &telemetryv1.Series{Labels: map[string]string{"service": id, "replica": "0", "backend": "c-fake", "environment": "", "deployment": "dep"}}
			for t := r.GetStartMs() + r.GetStepMs(); t <= r.GetEndMs(); t += r.GetStepMs() {
				v := peak * (0.9 + 0.1*math.Sin(float64(t)/3.6e6))
				if name == "cpu" {
					v = 0.05
				}
				s.Points = append(s.Points, &telemetryv1.Point{TimeMs: t, Value: v})
			}
			out.Series = append(out.Series, s)
		}
	case "host_disk_size":
		out.Series = []*telemetryv1.Series{{Points: []*telemetryv1.Point{{TimeMs: r.GetEndMs(), Value: 100 << 30}}}}
	case "host_disk_used":
		s := &telemetryv1.Series{}
		for t := r.GetStartMs() + r.GetStepMs(); t <= r.GetEndMs(); t += r.GetStepMs() {
			s.Points = append(s.Points, &telemetryv1.Point{TimeMs: t, Value: 40<<30 + float64(t-r.GetStartMs())/86_400_000*(1<<30)})
		}
		out.Series = []*telemetryv1.Series{s}
	}
	return out, nil
}

func (f *fakeMetrics) set(id string, peak float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peak[id] = peak
}

type suggestionList struct {
	Suggestions []struct {
		ID, Dimension, Direction, Quota string
		Suggested                       float64
		Staged                          *struct{ Value float64 }
	}
	Notes     []struct{ Text string }
	Dismissed []struct{ Suggestion struct{ ID string } }
}

// Every route answers (the Huma embedded-input gotcha would 404 them); a
// staged suggestion is a normal draft edit; recomputing with new data leaves
// the staged change alone (edge case 7); dismiss and undo; capacity, fit and
// the forecast for an admin.
func TestStagedUntouched(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	m := &fakeMetrics{peak: map[string]float64{}}
	defer api.SetInsightMetrics(m)()
	owner := h.setupOwner()
	p := owner.project("rightsize")
	env := p.Environment.ID
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "api", "kind": "service", "config": map[string]any{"memoryLimit": 2 << 30}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	id := resourcesOrDraft(owner, env)["api"]
	m.set(id, 300<<20)

	var list suggestionList
	owner.ok("GET", "/v1/environments/"+env+"/suggestions?refresh=true", nil, &list)
	if len(list.Suggestions) == 0 || list.Suggestions[0].Dimension != "memory" || list.Suggestions[0].Direction != "lower" {
		t.Fatalf("%+v", list)
	}
	sg := list.Suggestions[0]
	var staged struct {
		Changeset  json.RawMessage
		Suggestion struct{ Staged *struct{ Value float64 } }
	}
	owner.ok("POST", "/v1/suggestions/"+sg.ID+"/stage", nil, &staged)
	if staged.Suggestion.Staged == nil || staged.Suggestion.Staged.Value != sg.Suggested {
		t.Fatalf("%s", staged.Changeset)
	}
	draft := func() string {
		var cs json.RawMessage
		owner.ok("GET", "/v1/environments/"+env+"/changeset", nil, &cs)
		return string(cs)
	}
	before := draft()
	if !strings.Contains(before, "memoryLimit") {
		t.Fatalf("the draft has no memoryLimit change: %s", before)
	}

	m.set(id, 600<<20) // a heavier week
	owner.ok("GET", "/v1/environments/"+env+"/suggestions?refresh=true", nil, &list)
	if len(list.Suggestions) == 0 || list.Suggestions[0].Suggested == sg.Suggested || list.Suggestions[0].Staged == nil || list.Suggestions[0].Staged.Value != sg.Suggested {
		t.Fatalf("not recomputed, or the staged mark moved: %+v", list.Suggestions)
	}
	if after := draft(); after != before {
		t.Fatalf("recomputing touched the draft:\n%s\n%s", before, after)
	}

	sid := list.Suggestions[0].ID
	owner.ok("POST", "/v1/suggestions/"+sid+"/dismiss", map[string]any{"days": 7}, nil)
	owner.ok("GET", "/v1/environments/"+env+"/suggestions", nil, &list)
	if len(list.Suggestions) != 0 || len(list.Dismissed) != 1 {
		t.Fatalf("dismissed one still shows: %+v", list)
	}
	owner.ok("DELETE", "/v1/suggestions/"+sid+"/dismiss", nil, nil)
	owner.ok("GET", "/v1/environments/"+env+"/suggestions", nil, &list)
	if len(list.Suggestions) != 1 {
		t.Fatalf("undo did not bring it back: %+v", list)
	}
	owner.fails(404, "not_found", "POST", "/v1/suggestions/nope/stage", nil)

	var capv struct{ Nodes []struct{ ID string } }
	owner.ok("GET", "/v1/capacity", nil, &capv)
	var fit struct{ Nodes []struct{ Fits bool } }
	owner.ok("POST", "/v1/capacity/fit", map[string]any{"specs": []map[string]any{{"memory": 64 << 20, "cpu": 0.1}}}, &fit)
	owner.ok("POST", "/v1/capacity/fit", map[string]any{"resourceId": id}, &fit)
	owner.fails(400, "bad_spec", "POST", "/v1/capacity/fit", map[string]any{})
	var fc struct {
		Forecast struct {
			Growing bool
			Text    string
		}
		Shares []struct{ Category string }
	}
	owner.ok("GET", "/v1/capacity/forecast", nil, &fc)
	if !fc.Forecast.Growing || len(fc.Shares) == 0 {
		t.Fatalf("%+v", fc)
	}
}

// A CPU suggestion can be staged, and one kept from before the values fitted
// the field does not come back.
func TestSuggestionAccepted(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	m := &fakeMetrics{peak: map[string]float64{}}
	defer api.SetInsightMetrics(m)()
	owner := h.setupOwner()
	env := owner.project("accepted").Environment.ID
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "api", "kind": "service", "config": map[string]any{"cpuLimit": 2}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	id := resourcesOrDraft(owner, env)["api"]
	m.set(id, 300<<20)
	var list suggestionList
	cpu := func() float64 {
		owner.ok("GET", "/v1/environments/"+env+"/suggestions", nil, &list)
		for _, sg := range list.Suggestions {
			if sg.Dimension == "cpu" {
				return sg.Suggested
			}
		}
		return 0
	}
	if v := cpu(); v != 0.25 {
		t.Fatalf("suggested %v vCPU", v)
	}
	ctx := context.Background()
	rec, err := h.st.GetRecord(ctx, "insight.suggestion", env)
	if err != nil {
		t.Fatal(err)
	}
	var old map[string]any
	if err := json.Unmarshal(rec.Data, &old); err != nil {
		t.Fatal(err)
	}
	delete(old, "rules")
	for _, sg := range old["suggestions"].([]any) {
		sg.(map[string]any)["suggested"] = 0.05
	}
	rec.Data, _ = json.Marshal(old)
	if err := h.st.PutRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	owner.fails(404, "not_found", "POST", "/v1/suggestions/"+env+"~"+id+"~cpu/stage", nil)
	if v := cpu(); v != 0.25 {
		t.Fatalf("an old suggestion came back: %v vCPU", v)
	}
	owner.ok("POST", "/v1/suggestions/"+env+"~"+id+"~cpu/stage", nil, nil)
}

// Edge case 6: a raise above the project's quota is shown with the quota named.
func TestQuotaConflict(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	m := &fakeMetrics{peak: map[string]float64{}}
	defer api.SetInsightMetrics(m)()
	owner := h.setupOwner()
	p := owner.project("quota")
	env := p.Environment.ID
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "api", "kind": "service", "config": map[string]any{"memoryLimit": 256 << 20}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	id := resourcesOrDraft(owner, env)["api"]
	m.set(id, 250<<20) // at the limit: a raise
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: p.Project.ID}, "quota.project.memory", float64(300<<20), ""); err != nil {
		t.Fatal(err)
	}
	var list suggestionList
	owner.ok("GET", "/v1/environments/"+env+"/suggestions?refresh=true", nil, &list)
	if len(list.Suggestions) == 0 || list.Suggestions[0].Direction != "raise" || !strings.Contains(list.Suggestions[0].Quota, "quota.project.memory") {
		t.Fatalf("%+v", list)
	}
}
