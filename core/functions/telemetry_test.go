package functions

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestScrubQuery(t *testing.T) {
	for in, want := range map[string]string{
		"play=1&round=11":                    "play=1&round=11",
		"q=a%20b&Token=abc&x":                "q=a%20b&Token=REDACTED&x",
		"api%5Fkey=zzz&sig=1&page=2&secret=": "api%5Fkey=REDACTED&sig=REDACTED&page=2&secret=REDACTED",
	} {
		if got := scrubQuery(in); got != want {
			t.Errorf("scrubQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseTraceparent(t *testing.T) {
	const tr, sp = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	if a, b, ok := parseTraceparent("00-" + tr + "-" + sp + "-01"); !ok || a != tr || b != sp {
		t.Errorf("valid header: %s %s %v", a, b, ok)
	}
	for _, bad := range []string{"", "00-" + tr + "-" + sp, "ff-" + tr + "-" + sp + "-01", "00-" + strings.ToUpper(tr) + "-" + sp + "-01",
		"00-00000000000000000000000000000000-" + sp + "-01", "00-" + tr + "-0000000000000000-01", "00-" + tr + "-" + sp + "-01-x"} {
		if _, _, ok := parseTraceparent(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, _, ok := parseTraceparent("01-" + tr + "-" + sp + "-01-future"); !ok {
		t.Error("a later version may add fields (W3C Trace Context: parse the first four)")
	}
}

func TestTelemetryOfAndEnv(t *testing.T) {
	s := &Service{Config: config.NewResolver(nil, nil), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if sig := s.TelemetryOf("p", "e", &Spec{}); !sig.Traces || !sig.Logs || !sig.Metrics || sig.Sample != 1 {
		t.Errorf("defaults %+v: all on, every trace kept", sig)
	}
	off, half := false, 0.5
	if sig := s.TelemetryOf("p", "e", &Spec{Telemetry: &Telemetry{Enabled: &off}}); sig != (Signals{}) {
		t.Errorf("disabled %+v", sig)
	}
	if sig := s.TelemetryOf("p", "e", &Spec{Telemetry: &Telemetry{Metrics: &off, SampleRatio: &half}}); sig.Metrics || sig.Sample != 0.5 || !sig.Traces {
		t.Errorf("per function %+v", sig)
	}

	// No receiver: only log tags survive.
	env := s.telemetryEnv("p", "e", "res_1", "dep_1", "hello", &Spec{}, map[string]string{"A": "1"})
	var sig Signals
	if err := json.Unmarshal([]byte(env[EnvTelemetry]), &sig); err != nil || sig.Traces || sig.Metrics || !sig.Logs {
		t.Errorf("without a receiver %+v (%v)", sig, err)
	}
	s.OTEL = func(_, _, resID, _, _ string) map[string]string {
		return map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318", "OTEL_SERVICE_NAME": resID, "A": "theirs"}
	}
	env = s.telemetryEnv("p", "e", "res_1", "dep_1", "hello", &Spec{Telemetry: &Telemetry{SampleRatio: &half}}, map[string]string{"A": "1"})
	if env["A"] != "1" || env["OTEL_SERVICE_NAME"] != "res_1" || env["OTEL_RESOURCE_ATTRIBUTES"] != "kild.sample_ratio=0.5" || !strings.Contains(env[EnvTelemetry], `"traces":true`) {
		t.Errorf("env %v: the function's own variables win, the ratio rides on the resource", env)
	}
	if env := s.telemetryEnv("p", "e", "r", "", "n", &Spec{Telemetry: &Telemetry{Enabled: &off}}, map[string]string{"A": "1"}); len(env) != 1 {
		t.Errorf("disabled telemetry must leave env alone: %v", env)
	}
}

func TestInvocationSpan(t *testing.T) {
	var got []*telemetryv1.Span
	s := &Service{Config: config.NewResolver(nil, nil), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Spans: func(sp ...*telemetryv1.Span) { got = append(got, sp...) }}
	const tr, parent = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	h := http.Header{"Traceparent": {"00-" + tr + "-" + parent + "-01"}, "Tracestate": {"a=b"}}
	in := s.traceInvocation("p", "e", &Spec{}, h)
	if in == nil || in.traceID != tr || in.parent != parent || h.Get("traceparent") != "00-"+tr+"-"+in.spanID+"-01" || h.Get("tracestate") != "" {
		t.Fatalf("continued trace %+v, header %v", in, h)
	}
	inv := &Invocation{ID: "inv_1", Trigger: "http", Method: "GET", Path: "/x", Status: 200}
	s.endInvocation(in, "p", "e", "dep_1", inv, "play=1&token=t")
	if inv.TraceID != tr || inv.SpanID != in.spanID || len(got) != 1 || got[0].Name != "GET /x" || got[0].Attributes["url.query"] != "play=1&token=REDACTED" {
		t.Errorf("invocation %+v, spans %v", inv, got)
	}
	zero := 0.0
	if in := s.traceInvocation("p", "e", &Spec{Telemetry: &Telemetry{SampleRatio: &zero}}, http.Header{}); in != nil {
		t.Error("a ratio of 0 keeps no trace")
	}
}

func TestStarterFiles(t *testing.T) {
	sp := Starter("hello", true, "", false, "")
	paths := map[string]string{}
	for _, f := range sp.Files {
		paths[f.Path] = f.Content
	}
	if !strings.Contains(paths["index.ts"], "kild.trace(") || paths[TypesPath] != KildTypes || !strings.Contains(paths["README.md"], "# hello") {
		t.Errorf("isolate starter files %v", sp.Files)
	}
	if r := paths["README.md"]; strings.Contains(r, "<!--") || strings.Contains(r, "{{") || !strings.Contains(r, "kild.log") {
		t.Errorf("isolate README keeps markers or lacks its own section:\n%s", r)
	}
	py := Starter("", false, "python", true, "")
	for _, f := range py.Files {
		if f.Path == TypesPath {
			t.Error("process starters have no kild global")
		}
		if f.Path == "README.md" && (!strings.Contains(f.Content, "# My function") || strings.Contains(f.Content, "kild.log")) {
			t.Errorf("process README:\n%s", f.Content)
		}
	}
}
