package api_test

import (
	"bytes"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
)

func otlpStr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// An instrumented app sends OTLP with the variables Kild gives it; the trace
// shows in the project's trace search and trace view. Then monitors (an
// uptime check that fires and resolves) and dashboards through the API.
func TestObservabilityThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	inst := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{"telemetry.pipeline.flush_interval": 50, "monitors.tick": 500, "monitors.uptime.allow_local": true, "monitors.min_interval": 1000} {
		if err := h.cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(k, err)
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
	p := owner.project("obs")
	pid := p.Project.ID
	resID := deployedService(t, owner, p.Environment.ID)
	changes := "/v1/environments/" + p.Environment.ID + "/changeset"
	owner.ok("POST", changes+"/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{"sealedVariables": map[string]any{"KEY": "span-secret"}}}, nil)
	owner.ok("POST", changes+"/apply", map[string]any{"deploy": false}, nil)

	// ---- OTLP in ----
	var vars struct {
		Endpoint string
		Enabled  bool
		Env      map[string]string
	}
	owner.ok("GET", "/v1/resources/"+resID+"/otlp", nil, &vars)
	if !vars.Enabled || vars.Env["OTEL_EXPORTER_OTLP_PROTOCOL"] != "http/protobuf" || vars.Env["OTEL_SERVICE_NAME"] != "Web app" ||
		!strings.Contains(vars.Env["OTEL_RESOURCE_ATTRIBUTES"], "kild.service="+resID) {
		t.Fatalf("otel variables: %+v", vars)
	}
	hdr, err := url.PathUnescape(strings.TrimPrefix(vars.Env["OTEL_EXPORTER_OTLP_HEADERS"], "authorization="))
	if err != nil || !strings.HasPrefix(hdr, "Bearer kotlp1.") {
		t.Fatalf("headers %q", vars.Env["OTEL_EXPORTER_OTLP_HEADERS"])
	}
	traceID, root, child := make([]byte, 16), make([]byte, 8), make([]byte, 8)
	for i := range traceID {
		traceID[i] = byte(i + 1)
	}
	root[0], child[0] = 1, 2
	now := uint64(time.Now().UnixNano())
	td := &tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpStr("service.name", "web"), otlpStr("kild.project", "someone-else")}},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{TraceId: traceID, SpanId: root, Name: "GET /orders", Kind: tracepb.Span_SPAN_KIND_SERVER, StartTimeUnixNano: now - 5e6, EndTimeUnixNano: now,
				Attributes: []*commonpb.KeyValue{otlpStr("http.route", "/orders")}},
			{TraceId: traceID, SpanId: child, ParentSpanId: root, Name: "SELECT orders", Kind: tracepb.Span_SPAN_KIND_CLIENT, StartTimeUnixNano: now - 4e6, EndTimeUnixNano: now - 1e6,
				Status:     &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "deadlock"},
				Attributes: []*commonpb.KeyValue{otlpStr("db.query.text", "SELECT 1 -- span-secret")}},
		}}},
	}}}
	body, _ := proto.Marshal(td)
	send := func(auth string) int {
		req, _ := http.NewRequest("POST", vars.Endpoint+"/v1/traces", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/x-protobuf")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := send(""); code != 401 {
		t.Fatalf("no token: %d, want 401", code)
	}
	if code := send(hdr); code != 200 {
		t.Fatalf("send: %d", code)
	}

	// ---- traces out ----
	id := hex.EncodeToString(traceID)
	var found struct {
		Items []struct {
			TraceID, RootName, ResourceID string
			Spans                         int
			Error                         bool
		}
	}
	for deadline := time.Now().Add(10 * time.Second); len(found.Items) == 0; time.Sleep(50 * time.Millisecond) {
		owner.ok("GET", "/v1/projects/"+pid+"/traces?errors=true", nil, &found)
		if time.Now().After(deadline) {
			t.Fatal("the trace never showed in search")
		}
	}
	if tr := found.Items[0]; tr.TraceID != id || tr.RootName != "GET /orders" || tr.Spans != 2 || !tr.Error || tr.ResourceID != resID {
		t.Fatalf("summary %+v", tr)
	}
	owner.ok("GET", "/v1/projects/"+pid+"/traces?q=%40http.route%3D%2Fmissing", nil, &found)
	if len(found.Items) != 0 {
		t.Fatalf("attribute filter matched: %+v", found.Items)
	}
	var trace struct {
		Spans []struct {
			Name, ParentSpanID, Kind, StatusMessage string
			Error                                   bool
			Attributes                              map[string]string
		}
	}
	owner.ok("GET", "/v1/projects/"+pid+"/traces/"+id, nil, &trace)
	if len(trace.Spans) != 2 || trace.Spans[0].Name != "GET /orders" || trace.Spans[1].ParentSpanID == "" || !trace.Spans[1].Error || trace.Spans[1].StatusMessage != "deadlock" || trace.Spans[0].Kind != "server" {
		t.Fatalf("trace %+v", trace)
	}
	if got := trace.Spans[1].Attributes["db.query.text"]; got != "SELECT 1 -- [REDACTED]" {
		t.Errorf("a secret in a span: %q", got)
	}
	other := owner.project("other")
	owner.fails(404, "not_found", "GET", "/v1/projects/"+other.Project.ID+"/traces/"+id, nil)
	owner.fails(422, "invalid_query", "GET", "/v1/projects/"+pid+"/traces?q=%22unclosed", nil)

	var status struct {
		Receiver struct {
			Spans uint64
			HTTP  string
		}
	}
	owner.ok("GET", "/v1/admin/telemetry", nil, &status)
	if status.Receiver.Spans != 2 || !strings.HasPrefix(status.Receiver.HTTP, "127.0.0.1:") {
		t.Fatalf("receiver status %+v", status)
	}

	// ---- monitors: an uptime check fires and resolves ----
	var up atomic.Bool
	up.Store(true)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(503)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()
	owner.fails(422, "", "POST", "/v1/projects/"+pid+"/monitors", map[string]any{"name": "bad", "kind": "metric", "query": "\"unclosed", "enabled": true})
	var test struct {
		Breach bool
		Value  float64
	}
	owner.ok("POST", "/v1/projects/"+pid+"/monitors/test", map[string]any{"name": "t", "kind": "uptime", "url": target.URL, "enabled": true}, &test)
	if test.Breach {
		t.Fatalf("a healthy target breaches: %+v", test)
	}
	type mon struct {
		ID    string
		Name  string
		State struct{ State string }
	}
	var m mon
	owner.ok("POST", "/v1/projects/"+pid+"/monitors", map[string]any{"name": "Web up", "kind": "uptime", "url": target.URL, "intervalSeconds": 1, "enabled": true, "notify": true}, &m)
	waitState := func(want string) {
		t.Helper()
		var got mon
		for deadline := time.Now().Add(15 * time.Second); got.State.State != want; time.Sleep(50 * time.Millisecond) {
			owner.ok("GET", "/v1/projects/"+pid+"/monitors/"+m.ID, nil, &got)
			if time.Now().After(deadline) {
				t.Fatalf("monitor state %q, want %q", got.State.State, want)
			}
		}
	}
	up.Store(false)
	waitState("firing")
	var alerts struct {
		Active  []mon
		History []struct{ Kind, To string }
	}
	owner.ok("GET", "/v1/projects/"+pid+"/alerts", nil, &alerts)
	if len(alerts.Active) != 1 || len(alerts.History) == 0 || alerts.History[0].To != "firing" {
		t.Fatalf("alerts %+v", alerts)
	}
	owner.ok("POST", "/v1/projects/"+pid+"/monitors/"+m.ID+"/ack", nil, nil)
	owner.ok("POST", "/v1/projects/"+pid+"/monitors/"+m.ID+"/silence", map[string]any{"durationSeconds": 60}, nil)
	up.Store(true)
	waitState("ok")
	var activity []struct{ Kind, Text string }
	owner.ok("GET", "/v1/projects/"+pid+"/activity", nil, &activity)
	kinds := map[string]bool{}
	for _, a := range activity {
		kinds[a.Kind] = true
	}
	if !kinds["alert.firing"] || !kinds["alert.resolved"] {
		t.Fatalf("activity feed lacks the alert: %+v", activity)
	}
	owner.fails(428, "confirmation_required", "DELETE", "/v1/projects/"+pid+"/monitors/"+m.ID, nil)
	owner.ok("DELETE", "/v1/projects/"+pid+"/monitors/"+m.ID+"?confirm="+url.QueryEscape("Web up"), nil, nil)
	owner.fails(404, "not_found", "GET", "/v1/projects/"+pid+"/monitors/"+m.ID, nil)
	var audited struct {
		Items []struct{ Action, TargetID string }
	}
	owner.ok("GET", "/v1/audit?action=monitor.&target="+m.ID, nil, &audited)
	got := map[string]bool{}
	for _, a := range audited.Items {
		got[a.Action] = true
	}
	if !got["monitor.silenced"] || !got["monitor.deleted"] {
		t.Fatalf("audit log lacks the silence or the delete: %+v", audited.Items)
	}

	// ---- dashboards ----
	type dash struct {
		ID, Name string
		Builtin  bool
		Shared   bool
		Panels   []struct{ ID string }
	}
	var list struct{ Items []dash }
	owner.ok("GET", "/v1/projects/"+pid+"/dashboards", nil, &list)
	if len(list.Items) != 2 || list.Items[0].ID != "builtin-project" || list.Items[1].ID != "builtin-service-"+resID {
		t.Fatalf("dashboards %+v", list.Items)
	}
	var svc dash
	owner.ok("GET", "/v1/projects/"+pid+"/dashboards/builtin-service-"+resID, nil, &svc)
	if len(svc.Panels) == 0 {
		t.Fatal("the service dashboard has no panels")
	}
	owner.fails(409, "builtin", "PUT", "/v1/projects/"+pid+"/dashboards/builtin-project", map[string]any{"name": "x", "panels": []any{}})
	var cp dash
	owner.ok("POST", "/v1/projects/"+pid+"/dashboards/builtin-service-"+resID+"/duplicate", map[string]any{"shared": true}, &cp)
	if cp.Builtin || cp.Name != "Web app copy" || len(cp.Panels) != len(svc.Panels) {
		t.Fatalf("copy %+v", cp)
	}
	viewer := h.user(owner, "vic@example.com", "user")
	viewer.fails(404, "", "GET", "/v1/projects/"+pid+"/dashboards/"+cp.ID, nil) // not a project member
	owner.fails(428, "confirmation_required", "DELETE", "/v1/projects/"+pid+"/dashboards/"+cp.ID, nil)
	owner.ok("DELETE", "/v1/projects/"+pid+"/dashboards/"+cp.ID+"?confirm="+url.QueryEscape(cp.Name), nil, nil)

	// ---- dashboard queries ----
	var series struct {
		Series []struct{ Points [][2]float64 }
	}
	owner.ok("GET", "/v1/projects/"+pid+"/telemetry/metrics?q=uptime_up", nil, &series)
	if len(series.Series) != 1 || len(series.Series[0].Points) == 0 {
		t.Fatalf("uptime_up series %+v", series)
	}
	var count struct{ Total uint64 }
	owner.ok("GET", "/v1/projects/"+pid+"/telemetry/logs/count", nil, &count)
}
