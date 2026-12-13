package parity

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// P2 obs area (OXU-643): traces, the OTLP receiver and OpenTelemetry export.
// The receiver would listen on :4317/:4318, outside the parity range and
// shared by every kild on the machine: before the harness starts kild, its
// two addresses are moved to free ports of KILD_PARITY_PORTS (top end).
func init() {
	if !enabled {
		return
	}
	var held []net.Listener
	for _, k := range []string{"KILD_TELEMETRY_OTLP_HTTP_LISTEN", "KILD_TELEMETRY_OTLP_GRPC_LISTEN"} {
		if os.Getenv(k) != "" {
			continue
		}
		if l, err := opsListen(); err == nil {
			held = append(held, l)
			_ = os.Setenv(k, l.Addr().String())
		}
	}
	for _, l := range held {
		_ = l.Close()
	}
}

// opsOTLP is a service's OTLP target as GET /v1/resources/{id}/otlp gives it.
type opsOTLP struct {
	Endpoint string            `json:"endpoint"`
	Env      map[string]string `json:"env"`
	Enabled  bool              `json:"enabled"`
}

func otlpOf(t *testing.T, c *client, id string) opsOTLP {
	t.Helper()
	var o opsOTLP
	c.ok(t, "GET", "/v1/resources/"+id+"/otlp", nil, &o)
	if !o.Enabled || o.Endpoint == "" {
		t.Fatalf("the OTLP receiver is off (%+v); is %s free? kild's output:\n%s", o, os.Getenv("KILD_TELEMETRY_OTLP_HTTP_LISTEN"), srv.output())
	}
	return o
}

// auth is the authorization header OTEL_EXPORTER_OTLP_HEADERS carries (W3C baggage-style, URL-encoded).
func (o opsOTLP) auth() string {
	for _, kv := range strings.Split(o.Env["OTEL_EXPORTER_OTLP_HEADERS"], ",") {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(strings.TrimSpace(k), "authorization") {
			s, _ := url.QueryUnescape(v)
			return s
		}
	}
	return ""
}

// post sends one OTLP/HTTP request as an SDK would and returns the status and body.
func (o opsOTLP) post(t *testing.T, path, ctype, auth string, body []byte) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", strings.TrimSuffix(o.Endpoint, "/")+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", ctype)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s%s: %v", o.Endpoint, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func opsID(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// opsTrace is a two-span trace (a server span and a failing client child) from service.name svc.
func opsTrace(svc, root string) (*coltracepb.ExportTraceServiceRequest, string) {
	trace, rootID, child := opsID(16), opsID(8), opsID(8)
	now := uint64(time.Now().UnixNano())
	return &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{str("service.name", svc)}},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{TraceId: trace, SpanId: rootID, Name: root, Kind: tracepb.Span_SPAN_KIND_SERVER, StartTimeUnixNano: now, EndTimeUnixNano: now + 40e6,
				Attributes: []*commonpb.KeyValue{str("http.route", "/orders")}},
			{TraceId: trace, SpanId: child, ParentSpanId: rootID, Name: "SELECT orders", Kind: tracepb.Span_SPAN_KIND_CLIENT, StartTimeUnixNano: now + 5e6, EndTimeUnixNano: now + 30e6,
				Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "connection reset"}},
		}}},
	}}}, hex.EncodeToString(trace)
}

func mustProto(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type opsSpan struct {
	SpanID       string            `json:"spanId"`
	ParentSpanID string            `json:"parentSpanId"`
	Name         string            `json:"name"`
	Service      string            `json:"service"`
	ResourceID   string            `json:"resourceId"`
	Kind         string            `json:"kind"`
	Error        bool              `json:"error"`
	Attributes   map[string]string `json:"attributes"`
}

// waitTrace polls the trace API until the trace's spans are stored.
func waitTrace(t *testing.T, c *client, projectID, traceID string, n int) []opsSpan {
	t.Helper()
	var tr struct{ Spans []opsSpan }
	var last string
	eventually(t, func() string { return fmt.Sprintf("trace %s never had %d spans: %s", traceID, n, last) }, func() bool {
		code, _, b, err := c.raw("GET", "/v1/projects/"+projectID+"/traces/"+traceID, nil)
		last = fmt.Sprintf("%d %s %v", code, b, err)
		if code != 200 || err != nil {
			return false
		}
		tr.Spans = nil
		_ = json.Unmarshal(b, &tr)
		return len(tr.Spans) >= n
	})
	return tr.Spans
}

func TestObsTraces(t *testing.T) {
	c := item(t, "obs.traces")
	p := newProject(t, c)
	id := p.service(t, "api", nil, nil)
	p.deployOne(t, id)
	o := otlpOf(t, c, id)
	req, traceID := opsTrace("api", "GET /orders")
	if code, body := o.post(t, "/v1/traces", "application/x-protobuf", o.auth(), mustProto(t, req)); code != 200 {
		t.Fatalf("sending spans: %d %s", code, body)
	}
	spans := waitTrace(t, c, p.ID, traceID, 2)
	var root, child *opsSpan
	for i := range spans {
		switch spans[i].Name {
		case "GET /orders":
			root = &spans[i]
		case "SELECT orders":
			child = &spans[i]
		}
	}
	if root == nil || child == nil {
		t.Fatalf("the trace's spans are %+v", spans)
	}
	if child.ParentSpanID != root.SpanID || root.ResourceID != id || !child.Error || root.Error || root.Attributes["http.route"] != "/orders" || root.Kind != "server" {
		t.Errorf("spans lost their tree, service, status or attributes: root %+v child %+v", *root, *child)
	}

	var found struct {
		Items []struct {
			TraceID, RootName, ResourceID string
			Spans                         int
			Error                         bool
		}
	}
	search := func(q url.Values) bool {
		c.ok(t, "GET", "/v1/projects/"+p.ID+"/traces?"+q.Encode(), nil, &found)
		for _, it := range found.Items {
			if it.TraceID == traceID {
				return it.RootName == "GET /orders" && it.Spans == 2 && it.Error && it.ResourceID == id
			}
		}
		return false
	}
	eventually(t, func() string {
		return fmt.Sprintf("trace search does not list %s with its root, 2 spans and the error: %+v", traceID, found.Items)
	},
		func() bool { return search(url.Values{"service": {id}}) })
	if !search(url.Values{"errors": {"true"}}) {
		t.Errorf("errors=true does not find the failing trace: %+v", found.Items)
	}
	if search(url.Values{"minDurationMs": {"10000"}}) {
		t.Error("minDurationMs=10000 still lists a 40 ms trace")
	}
	// Another project does not see it.
	q := newProject(t, c)
	if code, _, _, _ := c.raw("GET", "/v1/projects/"+q.ID+"/traces/"+traceID, nil); code != 404 {
		t.Errorf("another project reads the trace: %d", code)
	}
}

func TestObsOtlpReceiver(t *testing.T) {
	c := item(t, "obs.otlp-receiver")
	p := newProject(t, c)
	id := p.service(t, "worker", nil, nil)
	p.deployOne(t, id)
	o := otlpOf(t, c, id)
	if o.Env["OTEL_SERVICE_NAME"] != "worker" || !strings.Contains(o.Env["OTEL_RESOURCE_ATTRIBUTES"], "kild.service="+id) || o.auth() == "" {
		t.Errorf("the OTEL_* variables do not identify the service: %v", o.Env)
	}

	// Without the ingest token nothing is accepted, and the answer says how to fix it.
	req, traceID := opsTrace("worker", "job run")
	if code, body := o.post(t, "/v1/traces", "application/x-protobuf", "Bearer not-a-token", mustProto(t, req)); code != 401 || !strings.Contains(body, "OTEL_EXPORTER_OTLP_HEADERS") {
		t.Errorf("a wrong token: %d %s, want 401 explaining OTEL_EXPORTER_OTLP_HEADERS", code, body)
	}
	if code, _ := o.post(t, "/v1/nope", "application/x-protobuf", o.auth(), nil); code != 404 {
		t.Errorf("an unknown OTLP path answers %d, want 404", code)
	}

	// Logs, metrics and traces in protobuf (OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf).
	marker := fmt.Sprintf("otlp-log-%d", time.Now().UnixNano())
	now := uint64(time.Now().UnixNano())
	res := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{str("service.name", "worker")}}
	logs := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: res, ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{
		TimeUnixNano: now, SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_WARN, SeverityText: "WARN",
		Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: marker}}, TraceId: opsID(16), SpanId: opsID(8)}}}}}}}
	metric := "parity_jobs_done"
	metrics := &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{Resource: res, ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{
		Name: metric, Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{{TimeUnixNano: now, Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: 42}}}}}}}}}}}}
	for path, m := range map[string]proto.Message{"/v1/logs": logs, "/v1/metrics": metrics, "/v1/traces": req} {
		if code, body := o.post(t, path, "application/x-protobuf", o.auth(), mustProto(t, m)); code != 200 {
			t.Errorf("POST %s (protobuf): %d %s", path, code, body)
		}
	}
	waitTrace(t, c, p.ID, traceID, 2)
	var lines []struct {
		Body  string `json:"body"`
		Level string `json:"level"`
	}
	eventually(t, func() string {
		return fmt.Sprintf("the OTLP log %q is not in the project's logs (%d lines)", marker, len(lines))
	}, func() bool {
		var page struct {
			Items *[]struct {
				Body  string `json:"body"`
				Level string `json:"level"`
			} `json:"items"`
		}
		page.Items = &lines
		code, _, b, _ := c.raw("GET", "/v1/projects/"+p.ID+"/telemetry/logs?q="+url.QueryEscape(marker), nil)
		if code != 200 {
			return false
		}
		_ = json.Unmarshal(b, &page)
		for _, l := range lines {
			if strings.Contains(l.Body, marker) {
				return true
			}
		}
		return false
	})
	var series struct {
		Series []struct {
			Points [][]float64 `json:"points"`
		} `json:"series"`
	}
	var raw string
	eventually(t, func() string { return fmt.Sprintf("the OTLP metric %s is not queryable: %s", metric, raw) }, func() bool {
		code, _, b, _ := c.raw("GET", "/v1/projects/"+p.ID+"/telemetry/metrics?q="+url.QueryEscape(metric+" service="+id)+"&start="+fmt.Sprint(time.Now().Add(-10*time.Minute).UnixMilli()), nil)
		raw = string(b)
		_ = json.Unmarshal(b, &series)
		return code == 200 && len(series.Series) > 0 && strings.Contains(raw, "42")
	})

	// OTLP/HTTP JSON (OTEL_EXPORTER_OTLP_PROTOCOL=http/json, the browser SDK's default):
	// trace and span ids are hex strings (opentelemetry.io/docs/specs/otlp/#json-protobuf-encoding).
	jsonTrace := hex.EncodeToString(opsID(16))
	body := fmt.Sprintf(`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"worker"}}]},"scopeSpans":[{"spans":[`+
		`{"traceId":%q,"spanId":%q,"name":"json span","kind":2,"startTimeUnixNano":"%d","endTimeUnixNano":"%d"}]}]}]}`,
		jsonTrace, hex.EncodeToString(opsID(8)), now, now+1e6)
	code, answer := o.post(t, "/v1/traces", "application/json", o.auth(), []byte(body))
	if code != 200 || strings.Contains(answer, "rejectedSpans") {
		t.Errorf("an OTLP/JSON span with hex ids (as the spec requires) was refused: %d %s", code, answer)
	} else {
		waitTrace(t, c, p.ID, jsonTrace, 1)
	}
}

func TestObsOtelExport(t *testing.T) {
	c := item(t, "obs.otel-export")
	rec := &opsRecorder{}
	collector := opsFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") == "gzip" { // as a Collector does
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "bad gzip", http.StatusBadRequest)
				return
			}
			r.Body = zr
		}
		rec.add(r)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	opsSet(t, c, "telemetry.export.interval", 300)
	opsSet(t, c, "telemetry.export.otlp.headers", "x-parity-key=s3cret")
	opsSet(t, c, "telemetry.export.otlp.endpoint", collector.URL)

	p := newProject(t, c)
	id := p.service(t, "api", nil, nil)
	p.deployOne(t, id)
	o := otlpOf(t, c, id)
	// The exporter picks the setting up on its next tick (telemetry.export.interval); records offered before are not queued.
	var status struct {
		Exporters []struct {
			Target  string `json:"target"`
			Enabled bool   `json:"enabled"`
		} `json:"exporters"`
	}
	eventually(t, func() string {
		return fmt.Sprintf("the admin telemetry status never shows the OTLP export as on: %+v", status)
	}, func() bool {
		c.ok(t, "GET", "/v1/admin/telemetry", nil, &status)
		for _, e := range status.Exporters {
			if e.Target == "otlp" && e.Enabled {
				return true
			}
		}
		return false
	})
	root := fmt.Sprintf("export-span-%d", time.Now().UnixNano())
	req, _ := opsTrace("api", root)
	if code, body := o.post(t, "/v1/traces", "application/x-protobuf", o.auth(), mustProto(t, req)); code != 200 {
		t.Fatalf("sending spans: %d %s", code, body)
	}
	var got *opsReq
	eventually(t, func() string {
		paths := map[string]int{}
		for _, r := range rec.all() {
			paths[r.Path]++
		}
		_, _, st, _ := c.raw("GET", "/v1/admin/telemetry", nil)
		return fmt.Sprintf("the collector never got the span %s (requests by path: %v); export status: %s", root, paths, st)
	}, func() bool {
		for _, r := range rec.all() {
			if r.Path == "/v1/traces" && bytes.Contains(r.Body, []byte(root)) {
				got = &r
				return true
			}
		}
		return false
	})
	if got.Header.Get("x-parity-key") != "s3cret" || !strings.HasPrefix(got.Header.Get("Content-Type"), "application/x-protobuf") {
		t.Errorf("the export lacks the configured header or the OTLP protobuf content type: %v", got.Header)
	}
	var td coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(got.Body, &td); err != nil || len(td.ResourceSpans) == 0 {
		t.Fatalf("the exported body is not an OTLP ExportTraceServiceRequest: %v", err)
	}
	var svc string
	for _, kv := range td.ResourceSpans[0].GetResource().GetAttributes() {
		if kv.Key == "service.name" {
			svc = kv.GetValue().GetStringValue()
		}
	}
	if svc != "api" {
		t.Errorf("the exported spans' service.name is %q, want api", svc)
	}
}
