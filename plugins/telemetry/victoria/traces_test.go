package victoria

import (
	"encoding/hex"
	"testing"

	"github.com/lu2000luk/kild/core/telemetry/otlpenc"
	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestSpansQL(t *testing.T) {
	for q, want := range map[string]string{
		"":                         "*",
		"project=p1 name=GET":      `"resource_attr:kild.project":="p1" "name":="GET"`,
		"@http.route=/x orders":    `"span_attr:http.route":="/x" name:~"(?i)orders"`,
		"status=error kind=server": `"status_code":="2" "kind":="2"`,
		"service!=r1":              `!"resource_attr:kild.service":="r1"`,
	} {
		f, err := query.Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		got, err := spansQL(f, &telemetryv1.SearchTracesRequest{})
		if err != nil || got != want {
			t.Errorf("%q → %q (%v), want %q", q, got, err, want)
		}
	}
	f, _ := query.Parse("project=p")
	got, _ := spansQL(f, &telemetryv1.SearchTracesRequest{Service: "web", MinDurationUs: 1500, ErrorsOnly: true})
	if want := `"resource_attr:kild.project":="p" "resource_attr:service.name":="web" duration:>=1500000 "status_code":="2"`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if f, _ := query.Parse("level>=warn"); f != nil {
		if _, err := spansQL(f, &telemetryv1.SearchTracesRequest{}); err == nil {
			t.Error("level>= should be refused for spans")
		}
	}
}

func TestSpansOTLPRoundTrip(t *testing.T) {
	sp := &telemetryv1.Span{TraceId: "0123456789abcdef0123456789abcdef", SpanId: "0123456789abcdef", Name: "GET", Service: "web", Kind: "server",
		StartUs: 1_700_000_000_000_123, DurationUs: 2500, Error: true, Labels: map[string]string{"project": "p1"}}
	td, ok, bad := otlpenc.Spans([]*telemetryv1.Span{sp, {TraceId: "zz", SpanId: "1", Name: "bad"}})
	if ok != 1 || bad != 1 || len(td.ResourceSpans) != 1 {
		t.Fatalf("accepted %d rejected %d", ok, bad)
	}
	o := td.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if hex.EncodeToString(o.TraceId) != sp.TraceId || o.Kind != 2 || o.EndTimeUnixNano-o.StartTimeUnixNano != 2_500_000 || o.Status.Code != 2 {
		t.Fatalf("otlp span = %v", o)
	}
	// What VictoriaTraces gives back for it (documented field layout).
	back := spanFrom(map[string]string{"trace_id": sp.TraceId, "span_id": sp.SpanId, "parent_span_id": "-", "name": "GET", "kind": "2",
		"start_time_unix_nano": "1700000000000123000", "duration": "2500000", "status_code": "2", "resource_attr:service.name": "web",
		"resource_attr:kild.project": "p1", "resource_attr:host.name": "h", "span_attr:http.route": "/x",
		"event:event_name:0": "exception", "event:event_time_unix_nano:0": "1700000000000200000", "event:event_attr:exception.message:0": "boom"})
	if back.ParentSpanId != "" || back.Kind != "server" || back.StartUs != sp.StartUs || back.DurationUs != 2500 || !back.Error ||
		back.Labels["project"] != "p1" || back.Resource["host.name"] != "h" || back.Attributes["http.route"] != "/x" ||
		len(back.Events) != 1 || back.Events[0].Name != "exception" || back.Events[0].Attributes["exception.message"] != "boom" {
		t.Fatalf("spanFrom = %+v", back)
	}
}
