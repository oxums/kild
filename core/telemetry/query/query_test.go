package query

import (
	"testing"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestMatchSpanAndSummarize(t *testing.T) {
	root := &telemetryv1.Span{TraceId: "t", SpanId: "a", Name: "GET /orders", Service: "web", StartMs: 1, StartUs: 1000, DurationUs: 5000,
		Labels: map[string]string{"project": "p1", "service": "r1"}}
	child := &telemetryv1.Span{TraceId: "t", SpanId: "b", ParentSpanId: "a", Name: "SELECT", Service: "db", StartUs: 2000, DurationUs: 6000, Error: true,
		Attributes: map[string]string{"db.system": "postgres"}, Labels: map[string]string{"project": "p1"}}
	for q, want := range map[string]bool{
		"project=p1": true, "project=p2": false, "name=SELECT": false, "get": true, "status=error": false,
		"@db.system=postgres": false, "service=r1 orders": true, "level>=warn": false,
	} {
		f, err := Parse(q)
		if err != nil {
			t.Fatal(q, err)
		}
		if got := f.MatchSpan(root); got != want {
			t.Errorf("%q on root = %v, want %v", q, got, want)
		}
	}
	if f, _ := Parse("status=error @db.system=postgres"); !f.MatchSpan(child) {
		t.Error("child should match status=error and its attribute")
	}
	s := (&Filter{}).Summarize([]*telemetryv1.Span{child, root})
	if s.RootName != "GET /orders" || s.DurationUs != 7000 || s.Spans != 2 || !s.Error || len(s.Services) != 2 || s.StartMs != 1 {
		t.Fatalf("summary = %+v", s)
	}
	// a trace that passes through two projects tells each only about its own spans
	other := &telemetryv1.Span{TraceId: "t", SpanId: "c", Name: "GET /secret", Service: "theirs", StartUs: 500, DurationUs: 9000, Error: true, Labels: map[string]string{"project": "p2"}}
	f, _ := Parse("project=p1")
	if s := f.Summarize([]*telemetryv1.Span{other, root}); s.RootName != "GET /orders" || s.Spans != 1 || s.Error || len(s.Services) != 1 || s.DurationUs != 5000 {
		t.Fatalf("summary = %+v", s)
	}
	if s := f.Summarize([]*telemetryv1.Span{other}); s != nil {
		t.Fatalf("summary = %+v", s)
	}
}
