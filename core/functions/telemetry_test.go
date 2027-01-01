package functions

import (
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestInvocationSpan(t *testing.T) {
	var got []*telemetryv1.Span
	s := &Service{Config: config.NewResolver(nil, nil), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Spans: func(sp ...*telemetryv1.Span) { got = append(got, sp...) }}
	const tr, parent = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	h := http.Header{"Traceparent": {"00-" + tr + "-" + parent + "-01"}, "Tracestate": {"a=b"},
		"X-Forwarded-Host": {"api.example.com:8443"}, "X-Forwarded-For": {"203.0.113.9"}, "Content-Type": {"application/json"}, "Cookie": {"s=secret"}}
	in := s.traceInvocation("p", "e", &Spec{}, h)
	if in == nil || in.TraceID != tr || in.Parent != parent || h.Get("traceparent") != "00-"+tr+"-"+in.SpanID+"-01" || h.Get("tracestate") != "" {
		t.Fatalf("continued trace %+v, header %v", in, h)
	}
	inv := &Invocation{ID: "inv_1", Trigger: "http", Method: "GET", Path: "/x", Status: 200}
	in.answered(12, http.Header{"Content-Type": {"text/html"}, "Set-Cookie": {"s=secret"}}, 345)
	s.endInvocation(in, "p", "e", "dep_1", inv, "play=1&token=t")
	if inv.TraceID != tr || inv.SpanID != in.SpanID || len(got) != 1 || got[0].Name != "GET /x" || got[0].Attributes["url.query"] != "play=1&token=REDACTED" {
		t.Errorf("invocation %+v, spans %v", inv, got)
	}
	for k, v := range map[string]string{"server.address": "api.example.com", "client.address": "203.0.113.9", "http.request.body.size": "12", "http.response.body.size": "345",
		"http.request.header.content-type": "application/json", "http.response.header.content-type": "text/html", "http.request.header.cookie": "", "http.response.header.set-cookie": ""} {
		if got[0].Attributes[k] != v {
			t.Errorf("%s is %q, want %q", k, got[0].Attributes[k], v)
		}
	}
	zero := 0.0
	if in := s.traceInvocation("p", "e", &Spec{Telemetry: &Telemetry{SampleRatio: &zero}}, http.Header{}); in != nil {
		t.Error("a ratio of 0 keeps no trace")
	}
}
