package otlp

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/snappy"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var key = []byte("0123456789abcdef0123456789abcdef")

func TestToken(t *testing.T) {
	c := Claims{Project: "p1", Environment: "e1", Service: "r1"}
	tok := Mint(key, c)
	got, err := Verify(key, "Bearer "+tok)
	if err != nil || got != c {
		t.Fatalf("Verify = %v, %v", got, err)
	}
	for _, bad := range []string{"", "kotlp1.", tok + "x", strings.Replace(tok, "kotlp1.", "kotlp1.A", 1), "Bearer nope"} {
		if _, err := Verify(key, bad); err == nil {
			t.Errorf("%q verified", bad)
		}
	}
	if _, err := Verify([]byte("another key another key another k"), tok); err == nil {
		t.Error("a token verified under another key")
	}
}

type sink struct {
	mu     sync.Mutex
	logs   []*telemetryv1.LogRecord
	points []*telemetryv1.MetricPoint
	spans  []*telemetryv1.Span
}

func (s *sink) Log(r *telemetryv1.LogRecord) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, r)
	return true
}
func (s *sink) Metrics(p ...*telemetryv1.MetricPoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.points = append(s.points, p...)
}
func (s *sink) Spans(p ...*telemetryv1.Span) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, p...)
}

func kv(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func traceReq(project string) *coltracepb.ExportTraceServiceRequest {
	return &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{kv("service.name", "checkout"), kv("kild.project", project), kv("kild.deployment", "d1")}},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{TraceId: bytes.Repeat([]byte{1}, 16), SpanId: bytes.Repeat([]byte{2}, 8), Name: "POST /pay", Kind: tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: 1_700_000_000_000_000_000, EndTimeUnixNano: 1_700_000_000_250_000_000, Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}},
			{TraceId: []byte{1}, SpanId: []byte{2}, Name: "bad ids"},
		}}},
	}}}
}

func newReceiver(t *testing.T, file map[string]any) (*Receiver, *sink) {
	s := &sink{}
	r := &Receiver{Sink: s, Config: config.NewResolver(nil, file), Key: func() []byte { return key }, buckets: map[string]*bucket{}}
	return r, s
}

func TestHTTPReceiver(t *testing.T) {
	r, s := newReceiver(t, nil)
	srv := httptest.NewServer(r.httpHandler(1 << 20))
	defer srv.Close()
	tok := "Bearer " + Mint(key, Claims{Project: "p1", Environment: "e1", Service: "r1"})
	post := func(path, ctype, auth string, body []byte, gz bool) *http.Response {
		if gz {
			var b bytes.Buffer
			w := gzip.NewWriter(&b)
			_, _ = w.Write(body)
			_ = w.Close()
			body = b.Bytes()
		}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", ctype)
		req.Header.Set("Authorization", auth)
		if gz {
			req.Header.Set("Content-Encoding", "gzip")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	pb, _ := proto.Marshal(traceReq("spoofed"))
	res := post("/v1/traces", "application/x-protobuf", tok, pb, true)
	var out coltracepb.ExportTraceServiceResponse
	b, _ := io.ReadAll(res.Body)
	_ = proto.Unmarshal(b, &out)
	if res.StatusCode != 200 || out.PartialSuccess.GetRejectedSpans() != 1 {
		t.Fatalf("traces: %s, partial %v", res.Status, out.PartialSuccess)
	}
	sp := s.spans[0]
	if sp.Labels["project"] != "p1" || sp.Labels["service"] != "r1" || sp.Labels["deployment"] != "d1" || sp.Service != "checkout" ||
		sp.Kind != "server" || !sp.Error || sp.DurationUs != 250_000 || sp.TraceId != strings.Repeat("01", 16) {
		t.Fatalf("span = %+v (the token, not the resource, decides the project)", sp)
	}
	logs := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
		{TimeUnixNano: 1_700_000_000_000_000_000, SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_WARN, Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "slow"}},
			TraceId: bytes.Repeat([]byte{1}, 16)}}}}}}}
	jb, _ := protojson.Marshal(logs)
	if res := post("/v1/logs", "application/json", tok, jb, false); res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("logs json: %s", res.Status)
	}
	if l := s.logs[0]; l.Level != "warn" || l.Body != "slow" || l.TraceId != strings.Repeat("01", 16) || l.Labels["stream"] != "otlp" {
		t.Fatalf("log = %+v", l)
	}
	for _, c := range []struct {
		path, ctype, auth string
		want              int
	}{
		{"/v1/traces", "application/x-protobuf", "Bearer kotlp1.forged.x", 401},
		{"/v1/traces", "text/plain", tok, 415},
		{"/v1/nope", "application/x-protobuf", tok, 404},
		{"/v1/traces", "application/x-protobuf", tok, 400}, // garbage body
	} {
		if res := post(c.path, c.ctype, c.auth, []byte{0xff, 0xff}, false); res.StatusCode != c.want {
			t.Errorf("%s %s: %s, want %d", c.path, c.ctype, res.Status, c.want)
		}
	}
}

func TestRateLimitAndGRPC(t *testing.T) {
	r, s := newReceiver(t, map[string]any{"telemetry.otlp.grpc_listen": "127.0.0.1:0", "telemetry.otlp.http_listen": "", "telemetry.otlp.rate_limit": 1.0, "telemetry.otlp.burst": 1})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	var addr string
	for i := 0; i < 100 && addr == ""; i++ {
		time.Sleep(20 * time.Millisecond)
		addr = r.Stats().GRPC
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	c := coltracepb.NewTraceServiceClient(conn)
	if _, err := c.Export(ctx, traceReq("x")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token: %v", err)
	}
	actx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+Mint(key, Claims{Project: "p", Service: "r"}))
	if _, err := c.Export(actx, traceReq("x")); err != nil {
		t.Fatalf("export over gRPC: %v", err)
	}
	if len(s.spans) != 1 {
		t.Fatalf("got %d spans", len(s.spans))
	}
	if _, err := c.Export(actx, traceReq("x")); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("second export within the budget of 1/s should be limited, got %v", err)
	}
}

func TestExporters(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]byte{}
	hdr := map[string]http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, _ := gzip.NewReader(bytes.NewReader(b))
			b, _ = io.ReadAll(zr)
		}
		mu.Lock()
		got[r.URL.Path], hdr[r.URL.Path] = b, r.Header
		mu.Unlock()
	}))
	defer srv.Close()
	e := &Exporters{Config: config.NewResolver(nil, map[string]any{
		"telemetry.export.otlp.endpoint": srv.URL, "telemetry.export.otlp.headers": "x-team=abc%20d",
		"telemetry.export.prometheus.url": srv.URL + "/api/v1/write", "telemetry.export.loki.url": srv.URL,
	})}
	e.refresh()
	lb := map[string]string{"project": "p1", "service": "r1"}
	e.Offer([]*telemetryv1.LogRecord{{TimeMs: 2000, Level: "error", Body: "b", Labels: lb}, {TimeMs: 1000, Level: "error", Body: "a", Labels: lb}},
		[]*telemetryv1.MetricPoint{{Name: "cpu", Labels: lb, TimeMs: 1000, Value: 0.5}},
		[]*telemetryv1.Span{{TraceId: strings.Repeat("ab", 16), SpanId: strings.Repeat("cd", 8), Name: "x", StartUs: 1, DurationUs: 2, Labels: lb}})
	e.Flush(context.Background())
	for _, p := range []string{"/v1/logs", "/v1/metrics", "/v1/traces", "/api/v1/write", "/loki/api/v1/push"} {
		if got[p] == nil {
			t.Errorf("nothing posted to %s", p)
		}
	}
	if hdr["/v1/logs"].Get("X-Team") != "abc d" {
		t.Errorf("OTLP header not sent: %v", hdr["/v1/logs"])
	}
	// Remote write: snappy-compressed WriteRequest with __name__ and the labels.
	raw, err := snappy.Decode(nil, got["/api/v1/write"])
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	var value float64
	walk(raw, func(path string, v []byte) {
		switch path {
		case "1.1.1", "1.1.2":
			labels = append(labels, string(v))
		case "1.2.1":
			u, _ := protowire.ConsumeFixed64(v)
			value = math.Float64frombits(u)
		}
	})
	if strings.Join(labels, ",") != "__name__,cpu,project,p1,service,r1" || value != 0.5 {
		t.Errorf("remote write labels %v value %v", labels, value)
	}
	var loki struct {
		Streams []struct {
			Stream map[string]string
			Values [][2]string
		}
	}
	_ = json.Unmarshal(got["/loki/api/v1/push"], &loki)
	if len(loki.Streams) != 1 || loki.Streams[0].Stream["level"] != "error" || loki.Streams[0].Values[0][1] != "a" {
		t.Errorf("loki push %s", got["/loki/api/v1/push"])
	}
	st, _ := e.Stats()
	for _, s := range st {
		if !s.Enabled || s.Sent == 0 || s.LastError != "" {
			t.Errorf("stats %+v", s)
		}
	}
}

// walk visits the length-delimited and fixed64 fields of a protobuf message,
// descending into fields 1 and 2 (the remote-write nesting), by dotted field path.
func walk(b []byte, fn func(path string, v []byte)) {
	var rec func(b []byte, prefix string, depth int)
	rec = func(b []byte, prefix string, depth int) {
		for len(b) > 0 {
			num, typ, n := protowire.ConsumeTag(b)
			b = b[n:]
			path := prefix + strconv.Itoa(int(num))
			switch typ {
			case protowire.BytesType:
				v, n := protowire.ConsumeBytes(b)
				b = b[n:]
				fn(path, v)
				if depth < 2 {
					rec(v, path+".", depth+1)
				}
			case protowire.Fixed64Type:
				fn(path, b[:8])
				b = b[8:]
			case protowire.VarintType:
				_, n := protowire.ConsumeVarint(b)
				b = b[n:]
			default:
				return
			}
		}
	}
	rec(b, "", 0)
}

func TestSampled(t *testing.T) {
	low, high := make([]byte, 16), make([]byte, 16)
	high[8] = 0xff // the last 56 bits decide: 0xff… is past any ratio below 1
	high[9] = 0xff
	if !Sampled(low, 0.01) || Sampled(high, 0.5) || !Sampled(high, 1) || Sampled(low, 0) || Sampled(low[:8], 0.5) {
		t.Error("TraceIdRatioBased over the low 56 bits")
	}
}
