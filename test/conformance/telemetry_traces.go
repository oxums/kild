package conformance

import (
	"crypto/rand"
	"encoding/hex"
	"sort"
	"time"

	"connectrpc.com/connect"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func hexID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// confTrace ingests a three-span trace (web → api → db, the db span failed)
// for a project of its own and returns its spans, root first.
func confTrace(t *T, project string, start time.Time) []*telemetryv1.Span {
	tid := hexID(16)
	us := start.UnixMicro()
	lb := func(svc string) map[string]string {
		return map[string]string{"project": project, "environment": "conf-env", "service": svc}
	}
	root := &telemetryv1.Span{TraceId: tid, SpanId: hexID(8), Name: "GET /orders", Service: "web", Kind: "server",
		StartMs: us / 1000, StartUs: us, DurationUs: 120_000, Labels: lb("r-web"), Attributes: map[string]string{"http.route": "/orders"},
		Resource: map[string]string{"service.version": "1.2.3"}}
	api := &telemetryv1.Span{TraceId: tid, SpanId: hexID(8), ParentSpanId: root.SpanId, Name: "orders.list", Service: "api", Kind: "internal",
		StartMs: (us + 10_000) / 1000, StartUs: us + 10_000, DurationUs: 90_000, Labels: lb("r-api")}
	db := &telemetryv1.Span{TraceId: tid, SpanId: hexID(8), ParentSpanId: api.SpanId, Name: "SELECT orders", Service: "api", Kind: "client",
		StartMs: (us + 20_000) / 1000, StartUs: us + 20_000, DurationUs: 60_000, Error: true, StatusMessage: "deadlock detected", Labels: lb("r-api"),
		Attributes: map[string]string{"db.system": "postgresql"},
		Events:     []*telemetryv1.SpanEvent{{TimeUs: us + 70_000, Name: "exception", Attributes: map[string]string{"exception.message": "deadlock detected"}}}}
	res, err := telemetryClient(t).Ingest(t.Context(), connect.NewRequest(&telemetryv1.IngestRequest{Spans: []*telemetryv1.Span{root, api, db}}))
	t.Must(err, "Ingest spans")
	if res.Msg.Accepted != 3 {
		t.Fatalf("Ingest accepted %d of 3 spans (rejected %d)", res.Msg.Accepted, res.Msg.Rejected)
	}
	return []*telemetryv1.Span{root, api, db}
}

func tracesCaps(t *T) {
	if !telemetryCaps(t).GetTraces() {
		t.Skipf("no traces")
	}
}

// eventually retries fn until it reports done (stores make spans searchable after a flush).
func eventually(t *T, what string, fn func() (bool, error)) {
	deadline := time.Now().Add(20 * time.Second)
	for {
		done, err := fn()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not true after 20s (last error: %v)", what, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func init() {
	Register("telemetry",
		Scenario{Name: "trace-get", Description: "GetTrace returns every span of an ingested trace with parents, names, services, kinds, status, attributes, labels and events", Run: func(t *T) {
			tracesCaps(t)
			want := confTrace(t, "conf-"+randID(), time.Now().Add(-time.Minute))
			var got []*telemetryv1.Span
			eventually(t, "GetTrace finds all 3 spans", func() (bool, error) {
				res, err := telemetryClient(t).GetTrace(t.Context(), connect.NewRequest(&telemetryv1.GetTraceRequest{TraceId: want[0].TraceId}))
				if err != nil {
					return false, err
				}
				got = res.Msg.Spans
				return len(got) == 3, nil
			})
			byID := map[string]*telemetryv1.Span{}
			for _, s := range got {
				byID[s.SpanId] = s
			}
			for _, w := range want {
				g := byID[w.SpanId]
				switch {
				case g == nil:
					t.Fatalf("span %s (%s) missing", w.SpanId, w.Name)
				case g.ParentSpanId != w.ParentSpanId || g.Name != w.Name || g.Service != w.Service || g.Kind != w.Kind || g.Error != w.Error:
					t.Errorf("span %s: got parent=%q name=%q service=%q kind=%q error=%v, want %q %q %q %q %v", w.Name, g.ParentSpanId, g.Name, g.Service, g.Kind, g.Error, w.ParentSpanId, w.Name, w.Service, w.Kind, w.Error)
				case g.DurationUs/1000 != w.DurationUs/1000 || g.StartMs != w.StartMs:
					t.Errorf("span %s: start %d duration %dus, want %d %dus", w.Name, g.StartMs, g.DurationUs, w.StartMs, w.DurationUs)
				case g.Labels["project"] != w.Labels["project"] || g.Labels["service"] != w.Labels["service"]:
					t.Errorf("span %s labels %v, want %v", w.Name, g.Labels, w.Labels)
				}
				for k, v := range w.Attributes {
					if g.Attributes[k] != v {
						t.Errorf("span %s attribute %s = %q, want %q", w.Name, k, g.Attributes[k], v)
					}
				}
			}
			db := byID[want[2].SpanId]
			if db.StatusMessage != want[2].StatusMessage || len(db.Events) != 1 || db.Events[0].Name != "exception" {
				t.Errorf("failed span: status %q events %v, want %q and one exception event", db.StatusMessage, db.Events, want[2].StatusMessage)
			}
			if byID[want[0].SpanId].Resource["service.version"] != "1.2.3" {
				t.Errorf("root span lost its resource attribute service.version: %v", byID[want[0].SpanId].Resource)
			}
			_, err := telemetryClient(t).GetTrace(t.Context(), connect.NewRequest(&telemetryv1.GetTraceRequest{TraceId: hexID(16)}))
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("an unknown trace id should answer NotFound, got %v", err)
			}
		}},
		Scenario{Name: "trace-search", Description: "SearchTraces finds traces by label query, service, minimum duration and errors, newest first, with summaries", Run: func(t *T) {
			tracesCaps(t)
			project := "conf-" + randID()
			now := time.Now()
			older := confTrace(t, project, now.Add(-3*time.Minute))
			newer := confTrace(t, project, now.Add(-2*time.Minute))
			c := telemetryClient(t)
			search := func(m *telemetryv1.SearchTracesRequest) []*telemetryv1.TraceSummary {
				m.StartMs, m.EndMs = now.Add(-10*time.Minute).UnixMilli(), now.Add(time.Minute).UnixMilli()
				res, err := c.SearchTraces(t.Context(), connect.NewRequest(m))
				t.Must(err, "SearchTraces")
				return res.Msg.Traces
			}
			var all []*telemetryv1.TraceSummary
			eventually(t, "SearchTraces finds both traces", func() (bool, error) {
				all = search(&telemetryv1.SearchTracesRequest{Query: "project=" + project})
				return len(all) == 2, nil
			})
			if all[0].TraceId != newer[0].TraceId || all[1].TraceId != older[0].TraceId {
				t.Errorf("want newest first: got %s, %s", all[0].TraceId, all[1].TraceId)
			}
			s := all[0]
			if s.RootName != "GET /orders" || s.Service != "web" || s.Spans != 3 || !s.Error || s.DurationUs/1000 != 120 || s.StartMs != newer[0].StartMs {
				t.Errorf("summary = %+v, want root GET /orders on web, 3 spans, error, 120ms", s)
			}
			sort.Strings(s.Services)
			if len(s.Services) != 2 || s.Services[0] != "api" || s.Services[1] != "web" {
				t.Errorf("summary services %v, want [api web]", s.Services)
			}
			if s.Labels["project"] != project {
				t.Errorf("summary labels %v, want project=%s", s.Labels, project)
			}
			for name, m := range map[string]*telemetryv1.SearchTracesRequest{
				"service":      {Query: "project=" + project, Service: "api"},
				"min duration": {Query: "project=" + project, MinDurationUs: 100_000},
				"errors only":  {Query: "project=" + project, ErrorsOnly: true},
				"span name":    {Query: "project=" + project + " name=orders.list"},
				"attribute":    {Query: "project=" + project + " @db.system=postgresql"},
			} {
				if got := search(m); len(got) != 2 {
					t.Errorf("%s: found %d traces, want 2", name, len(got))
				}
			}
			if got := search(&telemetryv1.SearchTracesRequest{Query: "project=" + project, Limit: 1}); len(got) != 1 || got[0].TraceId != newer[0].TraceId {
				t.Errorf("limit 1: got %d traces, want the newest", len(got))
			}
			if got := search(&telemetryv1.SearchTracesRequest{Query: "project=" + project, MinDurationUs: 500_000}); len(got) != 0 {
				t.Errorf("min duration 500ms matched %d traces of 120ms", len(got))
			}
			if got := search(&telemetryv1.SearchTracesRequest{Query: "project=other-" + project}); len(got) != 0 {
				t.Errorf("another project's query matched %d traces", len(got))
			}
		}},
		Scenario{Name: "count-logs", Description: "CountLogs counts matching records per step (stores without it answer Unimplemented)", Run: func(t *T) {
			if !telemetryCaps(t).GetLogs() {
				t.Skipf("no logs")
			}
			svc := "conf-count-" + randID()
			base := time.Now().Add(-time.Minute).Truncate(time.Second).UnixMilli()
			var recs []*telemetryv1.LogRecord
			for _, ms := range []int64{0, 100, 1500, 2500, 2600, 2700} {
				recs = append(recs, &telemetryv1.LogRecord{TimeMs: base + ms, Level: "info", Body: "count", Labels: map[string]string{"service": svc}})
			}
			_, err := telemetryClient(t).Ingest(t.Context(), connect.NewRequest(&telemetryv1.IngestRequest{Logs: recs}))
			t.Must(err, "Ingest")
			res, err := telemetryClient(t).CountLogs(t.Context(), connect.NewRequest(&telemetryv1.CountLogsRequest{Query: "service=" + svc, StartMs: base, EndMs: base + 3000, StepMs: 1000}))
			if connect.CodeOf(err) == connect.CodeUnimplemented {
				t.Skipf("CountLogs not implemented")
			}
			t.Must(err, "CountLogs")
			got := map[int64]float64{}
			for _, p := range res.Msg.Points {
				got[p.TimeMs-base] = p.Value
			}
			if res.Msg.Total != 6 || got[0] != 2 || got[1000] != 1 || got[2000] != 3 {
				t.Errorf("CountLogs = total %d, buckets %v; want 6 and {0:2 1000:1 2000:3}", res.Msg.Total, got)
			}
		}},
	)
}
