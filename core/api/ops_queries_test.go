package api_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/queries"
	"github.com/lu2000luk/kild/core/store"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// recordingStore is a telemetry store that answers nothing and remembers
// what it was asked.
type recordingStore struct {
	mu  sync.Mutex
	got []*telemetryv1.LogStatsRequest
}

func (r *recordingStore) LogStats(_ context.Context, q *telemetryv1.LogStatsRequest) (*telemetryv1.LogStatsResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, q)
	return &telemetryv1.LogStatsResponse{}, nil
}
func (r *recordingStore) QueryMetrics(context.Context, *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	return &telemetryv1.QueryMetricsResponse{}, nil
}
func (r *recordingStore) SearchLogs(context.Context, *telemetryv1.SearchLogsRequest) (*telemetryv1.SearchLogsResponse, error) {
	return &telemetryv1.SearchLogsResponse{}, nil
}
func (r *recordingStore) SearchTraces(context.Context, *telemetryv1.SearchTracesRequest) (*telemetryv1.SearchTracesResponse, error) {
	return &telemetryv1.SearchTracesResponse{}, nil
}
func (r *recordingStore) GetTrace(context.Context, *telemetryv1.GetTraceRequest) (*telemetryv1.GetTraceResponse, error) {
	return &telemetryv1.GetTraceResponse{}, nil
}

func (r *recordingStore) last() *telemetryv1.LogStatsRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.got) == 0 {
		return nil
	}
	return r.got[len(r.got)-1]
}

type savedQ struct {
	ID, Name, Query, Share, ProjectID string
	CanEdit                           bool
}

type queryUser struct {
	Kind, ID, Name string
	Hidden         bool
}

func (c *client) save(name, q, share, project string) savedQ {
	c.h.t.Helper()
	var out savedQ
	c.ok("POST", "/v1/queries", map[string]any{"name": name, "query": q, "share": share, "projectId": project}, &out)
	return out
}

func (c *client) listSaved(project string) map[string]bool {
	c.h.t.Helper()
	var out struct{ Queries []savedQ }
	c.ok("GET", "/v1/queries?project="+project, nil, &out)
	got := map[string]bool{}
	for _, q := range out.Queries {
		got[q.Name] = true
	}
	return got
}

func userID(t *testing.T, owner *client, email string) string {
	t.Helper()
	var page struct{ Items []struct{ ID, Email string } }
	owner.ok("GET", "/v1/team/users", nil, &page)
	for _, u := range page.Items {
		if u.Email == email {
			return u.ID
		}
	}
	t.Fatalf("no user %s", email)
	return ""
}

// Sharing is checked on every read: list, get, users and run. A shared query
// is text that runs with the viewer's permissions, so one naming another
// project's environment reads nothing of it (edge case 8).
func TestViewerPermissions(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a, b := owner.project("alpha"), owner.project("beta")
	bob := h.user(owner, "bob@example.com", "user")
	carol := h.user(owner, "carol@example.com", "user")
	owner.ok("PUT", "/v1/projects/"+b.Project.ID+"/members/"+userID(t, owner, "bob@example.com"), map[string]string{"role": "viewer"}, nil)
	owner.ok("PUT", "/v1/workspaces/"+a.Project.WorkspaceID+"/members/"+userID(t, owner, "carol@example.com"), map[string]string{"role": "viewer"}, nil)

	mine := owner.save("Mine", "logs{level=error}", "private", a.Project.ID)
	qa := owner.save("Alpha errors", "logs{level=error}", "project", a.Project.ID)
	qw := owner.save("Everywhere", "logs{level=warn}", "workspace", a.Project.ID)
	qb := owner.save("Beta peek", "logs{environment="+a.Environment.ID+"} rollup count", "project", b.Project.ID)

	if got := bob.listSaved(b.Project.ID); !got["Beta peek"] || len(got) != 1 {
		t.Fatalf("bob sees %v, want only Beta peek", got)
	}
	if got := carol.listSaved(b.Project.ID); !got["Beta peek"] || !got["Everywhere"] || len(got) != 2 {
		t.Fatalf("carol sees %v", got)
	}
	if got := owner.listSaved(a.Project.ID); !got["Mine"] || !got["Alpha errors"] || !got["Everywhere"] || got["Beta peek"] {
		t.Fatalf("owner in alpha sees %v", got)
	}
	for _, id := range []string{mine.ID, qa.ID, qw.ID} {
		bob.fails(404, "not_found", "GET", "/v1/queries/"+id, nil)
		bob.fails(404, "not_found", "GET", "/v1/queries/"+id+"/users", nil)
		bob.fails(404, "not_found", "POST", "/v1/queries/"+id+"/run", map[string]any{"projectId": b.Project.ID})
	}
	carol.fails(404, "not_found", "GET", "/v1/queries/"+mine.ID, nil)
	var got savedQ
	bob.ok("GET", "/v1/queries/"+qb.ID, nil, &got)
	if got.CanEdit {
		t.Fatal("a viewer may edit a project query")
	}
	bob.fails(403, "", "PATCH", "/v1/queries/"+qb.ID, map[string]any{"name": "Mine now"})
	bob.fails(403, "", "POST", "/v1/queries", map[string]any{"name": "x", "query": "logs", "share": "project", "projectId": b.Project.ID})
	// a readable query run where bob cannot read: the project is not found, as everywhere else
	bob.fails(404, "not_found", "POST", "/v1/queries/"+qb.ID+"/run", map[string]any{"projectId": a.Project.ID})

	st := &recordingStore{}
	defer api.SetQueryBackend(st)()
	bob.ok("POST", "/v1/queries/"+qb.ID+"/run", map[string]any{"projectId": b.Project.ID}, nil)
	req := st.last()
	if req == nil || !strings.Contains(req.Query, "project="+b.Project.ID) || strings.Contains(req.Query, "project="+a.Project.ID) {
		t.Fatalf("the store was asked %v, want it scoped to bob's project", req)
	}
}

// A query is checked when it is saved: what, why and how to fix it; names
// are unique per sharing; importing the browser's queries twice adds nothing
// the second time (edge case 9, server side).
func TestSaveValidates(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a := owner.project("alpha")
	var pb struct {
		Code        string
		Diagnostics []struct{ Code, Message, Fix string }
	}
	owner.do("POST", "/v1/queries", map[string]any{"name": "x", "query": "logz{level=error}", "projectId": a.Project.ID}, &pb)
	if pb.Code != "invalid_query" || len(pb.Diagnostics) == 0 || pb.Diagnostics[0].Fix == "" {
		t.Fatalf("bad query: %+v", pb)
	}
	owner.save("Errors", "logs{level=error}", "", a.Project.ID)
	owner.fails(409, "conflict", "POST", "/v1/queries", map[string]any{"name": "errors", "query": "logs", "projectId": a.Project.ID})
	owner.save("Errors", "logs{level=error}", "project", a.Project.ID) // another sharing: its own names

	items := []map[string]string{{"title": "5xx", "query": "http{http_status>=500}"}, {"title": "dupe", "query": "http{http_status>=500}"},
		{"title": "Errors", "query": "logs{level=fatal}"}, {"title": "broken", "query": "logs{"}, {"title": "", "query": "logs{level=error}"}}
	var first, again struct {
		Created []savedQ
		Skipped []struct{ Query, Why string }
	}
	owner.ok("POST", "/v1/queries/import", map[string]any{"projectId": a.Project.ID, "items": items}, &first)
	if len(first.Created) != 2 || len(first.Skipped) != 3 {
		t.Fatalf("first import %+v", first)
	}
	if first.Created[1].Name != "Errors (2)" {
		t.Fatalf("a taken name is not made unique: %+v", first.Created)
	}
	owner.ok("POST", "/v1/queries/import", map[string]any{"projectId": a.Project.ID, "items": items}, &again)
	if len(again.Created) != 0 {
		t.Fatalf("importing twice duplicated %+v", again.Created)
	}
}

// CPU and memory in one query (D392), from the API down to the store: two
// graphs with their own units, and the places that need one number say what
// to do instead, also when a query they follow grows a second graph.
func TestSeveralGraphs(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a := owner.project("alpha")
	base := "/v1/projects/" + a.Project.ID
	defer api.SetQueryBackend(&recordingStore{})()
	q := `metric cpu as "CPU" ; metric memory as "Memory"`
	var res struct {
		Unit   string
		Graphs []struct {
			Name   string
			Parts  []int
			Result struct{ Unit string }
		}
	}
	owner.ok("POST", base+"/telemetry/query", map[string]any{"query": q}, &res)
	if len(res.Graphs) != 2 || res.Graphs[0].Name != "CPU" || res.Graphs[1].Result.Unit != "B" || res.Unit != "cores" || res.Graphs[1].Parts[0] != 1 {
		t.Fatalf("%+v", res)
	}
	var check struct {
		OK          bool
		Diagnostics []struct{ Code string }
	}
	setFlag(t, h, "telemetry.query.max_graphs", 1)
	owner.ok("POST", base+"/telemetry/query/validate", map[string]any{"query": q}, &check)
	if check.OK || check.Diagnostics[0].Code != "E_TOO_MANY_GRAPHS" {
		t.Fatalf("%+v", check)
	}
	setFlag(t, h, "telemetry.query.max_graphs", 6)

	pb := owner.fails(422, "", "POST", base+"/monitors", map[string]any{"name": "Both", "kind": "query", "query": q, "op": ">", "threshold": 1})
	if !strings.Contains(pb.Detail, "a monitor watches one number, and this query has 2 parts") || !strings.Contains(pb.Detail, "Make a monitor for each") {
		t.Fatalf("monitor: %s", pb.Detail)
	}
	pb = owner.fails(422, "", "POST", base+"/dashboards/panels", map[string]any{"title": "Both", "query": q, "kind": "stat"})
	if !strings.Contains(pb.Detail, "a number panel shows one number") {
		t.Fatalf("stat: %s", pb.Detail)
	}
	pb = owner.fails(422, "", "POST", "/v1/environments/"+a.Environment.ID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "api", "kind": "service", "source": map[string]string{"image": "nginx:1"}, "position": map[string]float64{"x": 1, "y": 1},
		"config": map[string]any{"release": map[string]any{"strategy": "blue-green", "analysis": []any{map[string]any{"metric": "query", "query": q}}}}}})
	if !strings.Contains(pb.Detail, "a release check compares one number") {
		t.Fatalf("release: %s", pb.Detail)
	}
	var added struct {
		Panel struct {
			Kind  string
			Views []string
			H     int
		}
	}
	owner.ok("POST", base+"/dashboards/panels", map[string]any{"title": "Both", "query": q, "views": []string{"line", "indexed"}}, &added)
	if added.Panel.Kind != "line" || len(added.Panel.Views) != 2 || added.Panel.H != 5 {
		t.Fatalf("%+v", added)
	}

	saved := owner.save("Traffic", "http rollup count", "project", a.Project.ID)
	owner.ok("POST", base+"/monitors", map[string]any{"name": "Follows", "kind": "query", "savedQuery": saved.ID, "op": ">", "threshold": 1}, nil)
	var upd struct{ Warnings []string }
	owner.ok("PATCH", "/v1/queries/"+saved.ID, map[string]any{"query": q}, &upd)
	if len(upd.Warnings) != 1 || !strings.Contains(upd.Warnings[0], "one number") {
		t.Fatalf("the monitor that follows it: %v", upd.Warnings)
	}
	if text, err := h.api.SavedQueryText(context.Background(), saved.ID, a.Project.ID); err != nil || text != q {
		t.Fatalf("the saved query keeps both graphs: %q %v", text, err)
	}
	// a name or a ; at the end does not break the preview of a log metric
	owner.ok("POST", base+"/log-metrics/preview", map[string]any{"query": "logs{level=error} ;"}, nil)
	owner.fails(422, "", "POST", base+"/log-metrics/preview", map[string]any{"query": "logs{level=error} ; logs"})
}

func setFlag(t *testing.T, h *harness, key string, v any) {
	t.Helper()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		t.Fatal(err)
	}
}

// Deleting a query a dashboard and a monitor follow answers 409 with them;
// with detach they keep the text. A new text reaches both; a rename breaks
// neither; a release analysis that follows it blocks deleting (edge case 7).
func TestDeleteInUse(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a := owner.project("alpha")
	q := owner.save("Requests", "http rollup count", "project", a.Project.ID)
	private := owner.save("Mine", "http rollup count", "private", a.Project.ID)
	base := "/v1/projects/" + a.Project.ID
	panel := func(id string) map[string]any {
		return map[string]any{"id": "", "title": "Requests", "kind": "line", "signal": "query", "query": "", "savedQuery": id, "x": 0, "y": 0, "w": 6, "h": 3}
	}
	var dash struct {
		ID     string
		Panels []struct{ Query, SavedQuery string }
	}
	owner.ok("POST", base+"/dashboards", map[string]any{"name": "Ops", "shared": true, "panels": []any{panel(q.ID)}}, &dash)
	if dash.Panels[0].Query != "http rollup count" {
		t.Fatalf("the panel did not take the saved text: %+v", dash)
	}
	pb := owner.fails(422, "saved_query_private", "POST", base+"/dashboards", map[string]any{"name": "Shared", "shared": true, "panels": []any{panel(private.ID)}})
	if !strings.Contains(pb.Detail, "Share it with the project") {
		t.Fatalf("no fix: %s", pb.Detail)
	}
	owner.ok("POST", base+"/dashboards", map[string]any{"name": "Just me", "panels": []any{panel(private.ID)}}, nil)
	var mon struct{ ID, Query, SavedQuery string }
	owner.ok("POST", base+"/monitors", map[string]any{"name": "Traffic", "kind": "query", "savedQuery": q.ID, "op": ">", "threshold": 100}, &mon)
	if mon.Query != "http rollup count" {
		t.Fatalf("monitor %+v", mon)
	}

	var upd struct {
		Users    []queryUser
		Warnings []string
	}
	owner.ok("PATCH", "/v1/queries/"+q.ID, map[string]any{"name": "All requests"}, &upd)
	if len(upd.Users) != 2 {
		t.Fatalf("a rename does not list its followers: %+v", upd)
	}
	owner.ok("PATCH", "/v1/queries/"+q.ID, map[string]any{"query": "http{http_status>=500} rollup count"}, &upd)
	if len(upd.Warnings) != 0 {
		t.Fatalf("warnings %v", upd.Warnings)
	}
	owner.ok("GET", base+"/dashboards/"+dash.ID, nil, &dash)
	owner.ok("GET", base+"/monitors/"+mon.ID, nil, &mon)
	if dash.Panels[0].Query != "http{http_status>=500} rollup count" || mon.Query != dash.Panels[0].Query {
		t.Fatalf("the new text did not reach its followers: %+v %+v", dash, mon)
	}
	owner.fails(409, "has_dependents", "PATCH", "/v1/queries/"+q.ID, map[string]any{"share": "private"})

	owner.fails(428, "confirmation_required", "DELETE", "/v1/queries/"+q.ID, nil)
	var del struct {
		Code       string
		QueryUsers []queryUser
	}
	if res := owner.do("DELETE", "/v1/queries/"+q.ID+"?confirm="+url.QueryEscape("All requests"), nil, &del); res.StatusCode != 409 || del.Code != "has_dependents" || len(del.QueryUsers) != 2 {
		t.Fatalf("delete in use: %d %+v", res.StatusCode, del)
	}
	owner.ok("DELETE", "/v1/queries/"+q.ID+"?detach=true&confirm="+url.QueryEscape("All requests"), nil, nil)
	dashID, monID := dash.ID, mon.ID
	dash.Panels, mon.SavedQuery = nil, "" // JSON leaves absent fields as they were
	owner.ok("GET", base+"/dashboards/"+dashID, nil, &dash)
	owner.ok("GET", base+"/monitors/"+monID, nil, &mon)
	if dash.Panels[0].SavedQuery != "" || dash.Panels[0].Query != "http{http_status>=500} rollup count" || mon.SavedQuery != "" || mon.Query == "" {
		t.Fatalf("detached followers lost their text: %+v %+v", dash, mon)
	}
	owner.fails(404, "not_found", "GET", "/v1/queries/"+q.ID, nil)

	// A release analysis follows a query: deleting it is refused, detach or not.
	r := owner.save("Release errors", "http{http_status>=500} rollup count by deployment", "project", a.Project.ID)
	var cs changeset
	owner.ok("POST", "/v1/environments/"+a.Environment.ID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "api", "kind": "service", "source": map[string]string{"image": "nginx:1"}, "position": map[string]float64{"x": 1, "y": 1},
		"config": map[string]any{"release": map[string]any{"strategy": "blue-green", "analysis": []any{map[string]any{"metric": "query", "savedQuery": r.ID}}}}}}, &cs)
	owner.ok("POST", "/v1/environments/"+a.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	if res := owner.do("DELETE", "/v1/queries/"+r.ID+"?detach=true&confirm="+url.QueryEscape("Release errors"), nil, &del); res.StatusCode != 409 || len(del.QueryUsers) != 1 || del.QueryUsers[0].Kind != "release" {
		t.Fatalf("delete followed by a release: %d %+v", res.StatusCode, del)
	}
}

// A release analysis names a saved query by id: a rename keeps it working,
// and only a query shared with the release's project resolves (edge case 12).
func TestReferenceById(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a, b := owner.project("alpha"), owner.project("beta")
	q := owner.save("Errors", "http{http_status>=500} rollup count by deployment", "project", a.Project.ID)
	owner.ok("PATCH", "/v1/queries/"+q.ID, map[string]any{"name": "Server errors"}, nil)
	ctx := context.Background()
	if text, err := h.api.SavedQueryText(ctx, q.ID, a.Project.ID); err != nil || text != q.Query {
		t.Fatalf("after a rename: %q %v", text, err)
	}
	if _, err := h.api.SavedQueryText(ctx, q.ID, b.Project.ID); err == nil {
		t.Fatal("another project's release read it")
	}
	private := owner.save("Mine", "http rollup count by deployment", "private", a.Project.ID)
	if _, err := h.api.SavedQueryText(ctx, private.ID, a.Project.ID); err == nil {
		t.Fatal("a release read a private query")
	}
	w := owner.save("Shared", "http rollup count by deployment", "workspace", a.Project.ID)
	if _, err := h.api.SavedQueryText(ctx, w.ID, b.Project.ID); err != nil {
		t.Fatalf("a workspace query in another project of the workspace: %v", err)
	}
	if errs := deploy.ValidateRelease(deploy.ReleaseConfig{Strategy: deploy.StrategyBlueGreen, Analysis: []deploy.AnalysisSpec{{Metric: deploy.MetricQuery, SavedQuery: q.ID}}}, deploy.ReleaseBounds); len(errs) != 0 {
		t.Fatalf("a saved query alone is refused: %v", errs)
	}
}

// A deleted user's private queries go; the ones they shared stay (edge case 10).
func TestUserDeleted(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a := owner.project("alpha")
	bob := h.user(owner, "bob@example.com", "user")
	bobID := userID(t, owner, "bob@example.com")
	owner.ok("PUT", "/v1/projects/"+a.Project.ID+"/members/"+bobID, map[string]string{"role": "editor"}, nil)
	mine := bob.save("Bob's", "logs", "private", a.Project.ID)
	shared := bob.save("Team", "logs{level=error}", "project", a.Project.ID)
	owner.ok("DELETE", "/v1/team/users/"+bobID+"?confirm=bob@example.com", nil, nil)
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := h.st.GetRecord(ctx, queries.KindSaved, mine.ID)
		if errors.Is(err, store.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the private query of a deleted user stays: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var got savedQ
	owner.ok("GET", "/v1/queries/"+shared.ID, nil, &got)
	if got.Name != "Team" {
		t.Fatalf("the shared query went: %+v", got)
	}
}

// Log-based metrics: built-in names refused, a rollup refused naming it,
// the name fixed, edits recorded, at most max_labels labels, deleting
// confirmed; the preview reads only queries.metrics.preview_range back and
// stores nothing (bounded backfill).
func TestLogMetricsAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a := owner.project("alpha")
	base := "/v1/projects/" + a.Project.ID + "/log-metrics"
	owner.fails(422, "invalid", "POST", base, map[string]any{"name": "cpu", "query": "logs"})
	var pb struct {
		Code        string
		Diagnostics []struct{ Message string }
	}
	owner.do("POST", base, map[string]any{"name": "errs", "query": "logs{level=error} rollup count by service"}, &pb)
	if pb.Code != "invalid_query" || len(pb.Diagnostics) == 0 || !strings.Contains(pb.Diagnostics[0].Message, "rollup count") {
		t.Fatalf("rollup: %+v", pb)
	}
	owner.fails(422, "invalid", "POST", base, map[string]any{"name": "many", "query": "logs", "labels": []string{"service", "level", "stream", "@a"}})
	owner.fails(422, "invalid", "POST", base, map[string]any{"name": "env", "query": "logs", "labels": []string{"environment"}})
	var m struct {
		ID, Name, Stored string
		Changes          []struct{ What string }
		Status           struct{ Lines int }
	}
	owner.ok("POST", base, map[string]any{"name": "errs", "query": "logs{level=error}", "labels": []string{"service"}}, &m)
	if m.Stored != "kild_log_errs" {
		t.Fatalf("%+v", m)
	}
	owner.fails(409, "conflict", "POST", base, map[string]any{"name": "errs", "query": "logs"})
	owner.fails(422, "invalid", "PATCH", base+"/"+m.ID, map[string]any{"name": "other", "query": "logs"})
	owner.ok("PATCH", base+"/"+m.ID, map[string]any{"query": "logs{level>=warn}", "labels": []string{"service"}}, &m)
	if len(m.Changes) != 1 || m.Changes[0].What != "filter changed" {
		t.Fatalf("edit not recorded: %+v", m.Changes)
	}
	var list struct{ Metrics []struct{ Name string } }
	owner.ok("GET", base, nil, &list)
	if len(list.Metrics) != 1 {
		t.Fatalf("%+v", list)
	}

	st := &recordingStore{}
	defer api.SetQueryBackend(st)()
	setFlag(t, h, "queries.metrics.preview_range", 600_000)
	var prev struct {
		Query           string
		Series, RangeMs int
		MaxSeries       int
	}
	owner.ok("POST", base+"/preview", map[string]any{"query": "logs{level=error}", "field": "@ms", "labels": []string{"service"}}, &prev)
	req := st.last()
	if req == nil || req.EndMs-req.StartMs > 600_000+60_000 || prev.RangeMs != 600_000 || prev.Query != "logs{level=error} rollup sum(@ms) by environment, service" {
		t.Fatalf("preview %+v read %v", prev, req)
	}
	owner.fails(428, "confirmation_required", "DELETE", base+"/"+m.ID, nil)
	owner.ok("DELETE", base+"/"+m.ID+"?confirm=errs", nil, nil)

	setFlag(t, h, "flags.queries", false)
	owner.fails(404, "feature_off", "GET", base, nil)
}
