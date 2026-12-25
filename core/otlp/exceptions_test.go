package otlp

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// Exceptions reach the hook whole, from log records and from span events,
// while what is stored stays cut (D375).
func TestExceptions(t *testing.T) {
	stack := "java.lang.RuntimeException: a\n" + strings.Repeat("\tat com.shop.A.a(A.java:1)\n", 300) + "Caused by: java.io.IOException: the end"
	attrs := func(msg string) []*commonpb.KeyValue {
		return []*commonpb.KeyValue{kv("exception.type", "java.lang.RuntimeException"), kv("exception.message", msg), kv("exception.stacktrace", stack)}
	}
	auth := "Bearer " + Mint(key, Claims{Project: "p1", Environment: "e1", Service: "r1"})
	res := func(more ...*commonpb.KeyValue) *resourcepb.Resource {
		return &resourcepb.Resource{Attributes: append([]*commonpb.KeyValue{kv(AttrDeployment, "d1"), kv(AttrReplica, "2")}, more...)}
	}
	trace, span := bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 8)
	logs := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: res(), ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
		{TimeUnixNano: 5_000_000, TraceId: trace, SpanId: span, Attributes: attrs("a")},
		{ObservedTimeUnixNano: 7_000_000, Attributes: []*commonpb.KeyValue{kv("exception.message", "only this")}},
		{Attributes: []*commonpb.KeyValue{kv("http.route", "/")}},
	}}}}}}
	spans := func(events []*tracepb.Span_Event, more ...*commonpb.KeyValue) *coltracepb.ExportTraceServiceRequest {
		return &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{Resource: res(more...),
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{TraceId: trace, SpanId: span, Name: "GET /", Events: events}}}}}}}
	}
	event := func(i int) *tracepb.Span_Event {
		return &tracepb.Span_Event{Name: "exception", TimeUnixNano: 9_000_000, Attributes: attrs(fmt.Sprint(i))}
	}

	r, s := newReceiver(t, map[string]any{"telemetry.otlp.max_attributes": 10})
	// Without the hook nothing is read, and everything else works.
	if _, _, err := r.logsIn(t.Context(), auth, logs); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.traces(t.Context(), auth, spans([]*tracepb.Span_Event{event(0)})); err != nil {
		t.Fatal(err)
	}

	var got []Exception
	r.Exceptions = func(e ...Exception) { got = append(got, e...) }
	if _, _, err := r.logsIn(t.Context(), auth, logs); err != nil {
		t.Fatal(err)
	}
	want := Exception{Service: "r1", Deployment: "d1", Replica: "2", Type: "java.lang.RuntimeException", Message: "a", Stack: stack,
		TraceID: strings.Repeat("01", 16), SpanID: strings.Repeat("02", 8), TimeMs: 5}
	if len(got) != 2 || got[0] != want || got[1].Message != "only this" || got[1].TimeMs != 7 || got[1].TraceID != "" {
		t.Fatalf("from log records: %d: %+v", len(got), got)
	}
	if v := s.logs[len(s.logs)-3].Attributes["exception.stacktrace"]; len(stack) <= 4096 || len(v) > 4096+len("…") {
		t.Fatalf("the stored value has %d bytes of %d: it should be cut", len(v), len(stack))
	}

	got = nil
	events := []*tracepb.Span_Event{{Name: "retry", Attributes: attrs("not an exception event")}, {Name: "exception"}}
	for i := range 50 {
		events = append(events, event(i))
	}
	if _, _, err := r.traces(t.Context(), auth, spans(events)); err != nil {
		t.Fatal(err)
	}
	want.Message, want.TimeMs = "0", 9
	if len(got) != 8 || got[0] != want { // telemetry.otlp.max_attributes events of a span are looked at
		t.Fatalf("from span events: %d: %+v", len(got), got)
	}

	// A span that is not kept: its error counts, without a trace to open.
	got = nil
	if _, _, err := r.traces(t.Context(), auth, spans([]*tracepb.Span_Event{event(1)}, kv(AttrSampleRatio, "0"))); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].TraceID != "" || got[0].SpanID != "" || got[0].Stack != stack {
		t.Fatalf("from a span that is not sampled: %+v", got)
	}
}
