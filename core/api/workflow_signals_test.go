package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

// observed gives an app with workflows a telemetry store, and the way into it that no page has.
func (f *flows) observed() telemetryv1connect.TelemetryServiceClient {
	f.h.t.Helper()
	f.h.set("telemetry.pipeline.flush_interval", 50)
	var comp struct{ ID string }
	f.owner.ok("POST", "/v1/components", map[string]any{"component": "o/fake", "name": "Store", "config": map[string]any{"syntheticLogsPerMinute": 0, "maxLogs": 1000, "maxPoints": 1000, "retentionHours": 1, "defaultLimit": 100}}, &comp)
	f.soon("the store serves", func() bool {
		var v struct{ Instance struct{ State string } }
		f.owner.ok("GET", "/v1/components/"+comp.ID, nil, &v)
		return v.Instance.State == "serving"
	})
	conn, err := f.h.host.Conn(comp.ID)
	if err != nil {
		f.h.t.Fatal(err)
	}
	return telemetryv1connect.NewTelemetryServiceClient(conn.HTTPClient, conn.BaseURL)
}

func (f *flows) soon(what string, ok func() bool) {
	f.h.t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(30 * time.Millisecond) {
		if time.Now().After(end) {
			f.h.t.Fatal("not true in time: " + what)
		}
	}
}

// otlp sends as the app of a service does, with what Kild gives it.
func (f *flows) otlp(service, path string, m proto.Message) {
	f.h.t.Helper()
	var v struct {
		Endpoint string
		Env      map[string]string
	}
	f.owner.ok("GET", "/v1/resources/"+service+"/otlp", nil, &v)
	auth, err := url.PathUnescape(strings.TrimPrefix(v.Env["OTEL_EXPORTER_OTLP_HEADERS"], "authorization="))
	if err != nil {
		f.h.t.Fatal(err)
	}
	b, _ := proto.Marshal(m)
	req, _ := http.NewRequest("POST", v.Endpoint+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Authorization", auth)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.h.t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		f.h.t.Fatalf("%s: %d", path, res.StatusCode)
	}
}

type runTrace struct {
	Run *struct {
		ID, Workflow, Status string
		Running              bool
	}
	Spans []struct {
		Name, SpanID, Kind string
		Running            bool
	}
}

// named are the spans of the run, or of a step of it, or the requests.
func (r runTrace) named(kind, name string) (n int, running bool) {
	for _, s := range r.Spans {
		if s.Name == name && s.Kind == kind {
			n, running = n+1, running || s.Running
		}
	}
	return n, running
}

// query is the one number of a query, or the number of its rows.
func (f *flows) query(q string) float64 {
	f.h.t.Helper()
	var out struct {
		Series []struct{ Points [][2]float64 }
		Rows   []struct{}
	}
	f.owner.ok("POST", "/v1/projects/"+f.p.Project.ID+"/telemetry/query", map[string]any{"query": q, "whole": true}, &out)
	n := float64(len(out.Rows))
	for _, s := range out.Series {
		for _, p := range s.Points {
			n += p[1]
		}
	}
	return n
}

// TestTraceOfARun: a run is one trace from its start on, and what stands in for its span until it is over is replaced
// by it, and goes to nobody else. What an app says about runs is taken for no run, and nothing of it is in the app's logs.
func TestTraceOfARun(t *testing.T) {
	f := newFlows(t)
	store := f.observed()
	var mu sync.Mutex
	exported := map[string]int{}
	outside := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if err != nil || r.URL.Path != "/v1/traces" {
			return
		}
		b, _ := io.ReadAll(zr)
		var td tracepb.TracesData
		_ = proto.Unmarshal(b, &td)
		mu.Lock()
		defer mu.Unlock()
		for _, rs := range td.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					if s.Kind == tracepb.Span_SPAN_KIND_INTERNAL { // the run and its steps, not the requests for them
						exported[s.Name]++
					}
				}
			}
		}
	}))
	t.Cleanup(outside.Close)
	f.h.set("telemetry.export.interval", 200)
	f.h.set("telemetry.export.otlp.endpoint", outside.URL)
	f.owner.ok("GET", "/v1/admin/telemetry", nil, nil) // it looks at the setting
	f.ready()

	id := f.start(map[string]any{})
	f.until(id, "waiting")
	project := "/v1/projects/" + f.p.Project.ID
	var found struct {
		Items []struct {
			TraceID string
			Run     *struct {
				ID, Status string
				Running    bool
			}
		}
	}
	f.soon("the run has a trace", func() bool {
		f.owner.ok("GET", project+"/traces?workflow=signup", nil, &found)
		return len(found.Items) == 1
	})
	if r := found.Items[0].Run; r == nil || r.ID != id || r.Status != "waiting" || !r.Running {
		t.Fatalf("the trace of a run that waits: %+v", r)
	}
	trace := project + "/traces/" + found.Items[0].TraceID
	read := func() (r runTrace) { f.owner.ok("GET", trace, nil, &r); return r }
	r := read()
	if n, running := r.named("internal", "signup"); n != 1 || !running {
		t.Errorf("the run is %d spans, running %v: %+v", n, running, r.Spans)
	}
	if n, running := r.named("internal", "confirmed"); n != 1 || !running {
		t.Errorf("the step that waits is %d spans, running %v: %+v", n, running, r.Spans)
	}

	// An app that names itself a workflow, in all the words Kild uses.
	now := uint64(time.Now().UnixNano())
	says := []*commonpb.KeyValue{otlpStr("kild.workflow", "forged"), otlpStr("kild.run", "run_forged"), otlpStr("kild.status", "failed"), otlpStr("kild.stream", "workflow"), otlpStr("stream", "workflow"),
		otlpStr("kild.event", "run_ended"), otlpStr("workflow", "forged"), otlpStr("status", "failed"), otlpStr("kild.workflow.run.id", "run_forged")}
	f.otlp(f.res, "/v1/traces", &tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{Resource: &resourcepb.Resource{Attributes: says}, ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
		{TraceId: bytes.Repeat([]byte{7}, 16), SpanId: bytes.Repeat([]byte{7}, 8), Name: "forged", StartTimeUnixNano: now - 5e6, EndTimeUnixNano: now, Attributes: says}}}}}}})
	f.otlp(f.res, "/v1/logs", &logspb.LogsData{ResourceLogs: []*logspb.ResourceLogs{{Resource: &resourcepb.Resource{Attributes: says}, ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
		{TimeUnixNano: now, Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "forged line"}}, Attributes: says}}}}}}})
	var lines struct {
		Items []struct {
			Body   string
			Labels map[string]string
		}
	}
	f.soon("the app's own line and span are there", func() bool {
		found.Items, lines.Items = nil, nil // JSON keeps what an element had and the answer leaves out
		f.owner.ok("GET", project+"/telemetry/logs?q=forged", nil, &lines)
		f.owner.ok("GET", project+"/traces?q=forged", nil, &found)
		return len(lines.Items) == 1 && len(found.Items) == 1
	})
	if found.Items[0].Run != nil {
		t.Errorf("a span of the app is taken for a run: %+v", found.Items[0].Run)
	}
	if n := f.query("failed_workflows"); n != 0 {
		t.Errorf("a line of the app counts as %v failed runs", n)
	}
	f.owner.ok("GET", project+"/telemetry/logs", nil, &lines)
	for _, l := range lines.Items {
		if l.Labels["stream"] == "workflow" {
			t.Errorf("a record of Kild is in the app's logs: %s", l.Body)
		}
	}
	var count struct{ Total int }
	if f.owner.ok("GET", project+"/telemetry/logs/count", nil, &count); count.Total != len(lines.Items) {
		t.Errorf("%d lines are counted and %d listed", count.Total, len(lines.Items))
	}

	f.owner.ok("POST", "/v1/environments/"+f.p.Environment.ID+"/workflows/events", map[string]any{"name": "user.confirmed", "match": "ada"}, nil)
	f.until(id, "done")
	f.soon("its end is stored", func() bool { return f.query("succeeded_workflows") > 0 })
	// The store still has the one that stood in for it.
	all, err := store.GetTrace(t.Context(), connect.NewRequest(&telemetryv1.GetTraceRequest{TraceId: strings.TrimPrefix(trace, project+"/traces/")}))
	if err != nil {
		t.Fatal(err)
	}
	two := 0
	for _, s := range all.Msg.Spans {
		if s.Name == "signup" && s.Kind == "internal" {
			two++
		}
	}
	r = read()
	n, running := r.named("internal", "signup")
	if two != 2 || r.Run == nil || r.Run.Running || r.Run.Status != "done" || running || n != 1 {
		t.Errorf("after its end the store has %d spans of the run and the trace shows %d, running %v: %+v", two, n, running, r)
	}
	for _, s := range r.Spans {
		if s.Running {
			t.Errorf("%s goes on after the end of the run", s.Name)
		}
	}
	if a, b := f.query("runs"), f.query("succeeded_workflows"); a != 1 || b != 1 {
		t.Errorf("one run counts as %v started and %v succeeded", a, b)
	}
	defer func() {
		if t.Failed() {
			var v struct{ Exporters any }
			f.owner.ok("GET", "/v1/admin/telemetry", nil, &v)
			mu.Lock()
			defer mu.Unlock()
			t.Logf("outside: %v; exporters: %+v", exported, v.Exporters)
		}
	}()
	f.soon("the spans are outside too", func() bool { mu.Lock(); defer mu.Unlock(); return exported["greet"] > 0 && exported["signup"] > 0 })
	time.Sleep(400 * time.Millisecond) // and one more batch
	mu.Lock()
	defer mu.Unlock()
	if exported["signup"] != 1 {
		t.Errorf("the span of the run went outside %d times", exported["signup"])
	}
}

// TestForeignSpanHidesNone: whoever a run calls gets the trace's id, and the id of the span that called. A service of
// another project that sends a span under the same id, and a later end, takes nothing away from the trace of the run.
func TestForeignSpanHidesNone(t *testing.T) {
	f := newFlows(t)
	f.observed()
	f.ready()
	id := f.start(map[string]any{})
	f.until(id, "waiting")
	var run struct{ TraceID string }
	f.owner.ok("GET", f.base+"/runs/"+id, nil, &run)
	trace := "/v1/projects/" + f.p.Project.ID + "/traces/" + run.TraceID
	var r runTrace
	f.soon("the request is a span", func() bool { f.owner.do("GET", trace, nil, &r); n, _ := r.named("client", "try 1"); return n == 1 })
	was := len(r.Spans)
	var caller string
	for _, s := range r.Spans {
		if s.Name == "try 1" {
			caller = s.SpanID
		}
	}

	other := f.owner.project("other")
	theirs, _ := f.owner.stageService(other.Environment.ID, "theirs")
	f.owner.ok("POST", "/v1/environments/"+other.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	tid, _ := hex.DecodeString(run.TraceID)
	sid, _ := hex.DecodeString(caller)
	now := uint64(time.Now().UnixNano())
	f.otlp(theirs, "/v1/traces", &tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
		{TraceId: tid, SpanId: sid, Name: "theirs", StartTimeUnixNano: now, EndTimeUnixNano: now + 60e9}}}}}}})
	f.soon("their span is stored", func() bool {
		return f.owner.do("GET", "/v1/projects/"+other.Project.ID+"/traces/"+run.TraceID, nil, nil).StatusCode == http.StatusOK
	})
	r = runTrace{}
	f.owner.ok("GET", trace, nil, &r)
	foreign := false
	for _, s := range r.Spans {
		foreign = foreign || s.Name == "theirs"
	}
	if n, _ := r.named("client", "try 1"); n != 1 || len(r.Spans) < was || foreign { // more: the run went on meanwhile
		t.Errorf("the trace had %d spans and has %d, %d of them the request: %+v", was, len(r.Spans), n, r.Spans)
	}
}

// TestStopLosesNoEvent: Kild stops while a step runs, and lets it end. That it did, and how long it took, is known afterwards.
func TestStopLosesNoEvent(t *testing.T) {
	f := newFlows(t)
	store := f.observed()
	f.ready()
	in, gate := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.during = func(string) { in <- struct{}{}; <-gate }
	f.mu.Unlock()
	f.start(map[string]any{})
	<-in
	stopped := make(chan error, 1)
	go func() { stopped <- f.h.api.Shutdown(context.Background()) }()
	time.Sleep(300 * time.Millisecond) // everything that waits for nobody has ended
	close(gate)
	if err := <-stopped; err != nil {
		t.Log(err)
	}
	if n := f.did("load user"); n != 1 {
		t.Fatalf("the step ended %d times", n)
	}
	res, err := store.SearchLogs(t.Context(), connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: "stream=workflow @kild.event=step_ended"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Msg.Records) != 1 {
		t.Errorf("one step ended, and %d ends are stored", len(res.Msg.Records))
	}
}
