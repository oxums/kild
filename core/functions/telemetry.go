package functions

// Tracing and logs in functions (D130). Every invocation gets a W3C trace
// context: Kild continues the caller's traceparent (the router's, or an app's)
// or starts a trace, records its own invocation span, and hands the runner a
// traceparent whose parent is that span, so the runtime's spans nest under it.
// Isolate runners also get the OTEL_* variables of the OTLP receiver plus
// KILD_TELEMETRY, which the shared bootstrap and the runners read: Deno
// exports with its built-in OpenTelemetry, workerd through the bootstrap's
// prelude; both give the code the global `kild` API (kild.d.ts).
//
// Sampling is by trace id (OTel's TraceIdRatioBased over the id's last 56
// bits, tracectx.Sampled), so Kild, the runtime and the receiver agree on every
// span of a trace without talking to each other.

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/otlp"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/tracectx"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var (
	SetTelemetry = config.NewBool("functions.telemetry.enabled", true, scoped, config.GroupOf("Functions"),
		config.Desc("Tracing and logs in functions", "Trace every invocation and give f/deno and f/workerd functions the global kild API (kild.trace, kild.log, kild.metric) with incoming requests, outgoing fetch and console output traced automatically. A function's own telemetry settings (.kild/function.json) override this."))
	SetSampleRatio = config.NewFloat("functions.telemetry.sample_ratio", 1, scoped, config.GroupOf("Functions"), config.Range(0, 1), config.StepOf(0.01),
		config.Desc("Trace sample ratio", "Share of traces kept, chosen by trace id so every span of a trace is kept or dropped together: 1 keeps all, 0.1 one in ten. Logs are never sampled."))
	SetTraces = config.NewBool("functions.telemetry.traces", true, scoped, config.GroupOf("Functions"),
		config.Desc("Send traces", "Spans of invocations, outgoing fetch and kild.trace go to Traces."))
	SetLogs = config.NewBool("functions.telemetry.logs", true, scoped, config.GroupOf("Functions"),
		config.Desc("Correlate logs", "console.* and kild.log lines carry their level, trace and attributes, so each links to its trace."))
	SetMetrics = config.NewBool("functions.telemetry.metrics", true, scoped, config.GroupOf("Functions"),
		config.Desc("Send metrics", "kild.metric values and the runtime's own metrics (Deno: memory, HTTP server) go to the metrics store."))
)

// Telemetry is a function's own telemetry settings (spec.function.telemetry,
// .kild/function.json); unset fields follow functions.telemetry.*.
type Telemetry struct {
	Enabled     *bool    `json:"enabled,omitempty" doc:"Off: no traces, no kild API data, plain log lines (functions.telemetry.enabled)."`
	SampleRatio *float64 `json:"sampleRatio,omitempty" minimum:"0" maximum:"1" doc:"Share of traces kept, 0 to 1 (functions.telemetry.sample_ratio)."`
	Traces      *bool    `json:"traces,omitempty" doc:"Send spans (functions.telemetry.traces)."`
	Logs        *bool    `json:"logs,omitempty" doc:"Tag log lines with level, trace and attributes (functions.telemetry.logs)."`
	Metrics     *bool    `json:"metrics,omitempty" doc:"Send kild.metric values and runtime metrics (functions.telemetry.metrics)."`
}

// Signals is the telemetry a function runs with: settings and spec merged.
// Its JSON is KILD_TELEMETRY (the bootstrap and the runners read it).
type Signals struct {
	Traces  bool    `json:"traces"`
	Logs    bool    `json:"logs"`
	Metrics bool    `json:"metrics"`
	Sample  float64 `json:"sample"`
}

// EnvTelemetry is the variable that carries Signals to isolate runners.
const EnvTelemetry = "KILD_TELEMETRY"

// TelemetryOf merges the settings of projectID/envID with sp.Telemetry.
func (s *Service) TelemetryOf(projectID, envID string, sp *Spec) Signals {
	ch := s.chain(projectID, envID)
	t := sp.Telemetry
	if t == nil {
		t = &Telemetry{}
	}
	pick := func(v *bool, set config.BoolSetting) bool {
		if v != nil {
			return *v
		}
		return set.Get(s.Config, ch)
	}
	if !pick(t.Enabled, SetTelemetry) {
		return Signals{}
	}
	out := Signals{Traces: pick(t.Traces, SetTraces), Logs: pick(t.Logs, SetLogs), Metrics: pick(t.Metrics, SetMetrics), Sample: SetSampleRatio.Get(s.Config, ch)}
	if t.SampleRatio != nil {
		out.Sample = *t.SampleRatio
	}
	out.Sample = min(max(out.Sample, 0), 1)
	return out
}

// telemetryEnv is env plus what an isolate runner needs for telemetry: the
// OTEL_* variables of the receiver (s.OTEL) under resID's identity, and
// KILD_TELEMETRY. Variables the function sets itself win. env is not changed.
func (s *Service) telemetryEnv(projectID, envID, resID, depID, name string, sp *Spec, env map[string]string) map[string]string {
	sig := s.TelemetryOf(projectID, envID, sp)
	if !sig.Traces && !sig.Logs && !sig.Metrics {
		return env
	}
	out := maps.Clone(env)
	if out == nil {
		out = map[string]string{}
	}
	var otel map[string]string
	if s.OTEL != nil && (sig.Traces || sig.Metrics) {
		otel = s.OTEL(projectID, envID, resID, depID, name)
	}
	if otel == nil { // no receiver: logs still carry their level and attributes
		sig.Traces, sig.Metrics = false, false
	}
	for k, v := range otel {
		if _, set := out[k]; !set {
			out[k] = v
		}
	}
	if sig.Sample < 1 && otel != nil {
		out["OTEL_RESOURCE_ATTRIBUTES"] = strings.TrimPrefix(out["OTEL_RESOURCE_ATTRIBUTES"]+","+otlp.AttrSampleRatio+"="+strconv.FormatFloat(sig.Sample, 'g', -1, 64), ",")
	}
	b, _ := json.Marshal(sig)
	out[EnvTelemetry] = string(b)
	return out
}

// ---- the invocation span ----

// invSpan is Kild's span of one invocation, sent when it ends (s.Spans).
type invSpan struct {
	tracectx.Span
	start     time.Time
	attrs     map[string]string // of the request and, once answered, of its answer
	resHeader []string          // the answer's headers to record
}

// traceInvocation continues the request's traceparent (or starts a trace)
// with a span of its own and sets the header to it, when traces are on and
// the trace is sampled; nil otherwise (the header is left as it came).
func (s *Service) traceInvocation(projectID, envID string, sp *Spec, h http.Header) *invSpan {
	if s.Spans == nil {
		return nil
	}
	sig := s.TelemetryOf(projectID, envID, sp)
	if !sig.Traces {
		return nil
	}
	span, ok := tracectx.Begin(h.Get("traceparent"), sig.Sample)
	if !ok {
		return nil
	}
	ch := s.chain(projectID, envID)
	in := &invSpan{Span: span, start: time.Now(), attrs: map[string]string{}, resHeader: tracectx.Names(telemetry.SetTraceResponseHeaders.Get(s.Config, ch))}
	in.add("server.address", hostname(h.Get("X-Forwarded-Host")))
	client, _, _ := strings.Cut(h.Get("X-Forwarded-For"), ",")
	in.add("client.address", strings.TrimSpace(client))
	in.add("url.scheme", h.Get("X-Forwarded-Proto"))
	in.add("user_agent.original", h.Get("User-Agent"))
	tracectx.Headers(in.attrs, tracectx.Request, h, tracectx.Names(telemetry.SetTraceRequestHeaders.Get(s.Config, ch)))
	span.Pass(h)
	return in
}

func (in *invSpan) add(k, v string) {
	if v != "" {
		in.attrs[k] = v
	}
}

// answered notes the answer: the sizes of both bodies (a negative one is unknown) and the headers to record.
func (in *invSpan) answered(reqBytes int64, h http.Header, resBytes int64) {
	if in == nil {
		return
	}
	if reqBytes > 0 {
		in.add("http.request.body.size", strconv.FormatInt(reqBytes, 10))
	}
	if resBytes >= 0 {
		in.add("http.response.body.size", strconv.FormatInt(resBytes, 10))
	}
	tracectx.Headers(in.attrs, tracectx.Response, h, in.resHeader)
}

// hostname is a Host header's name, without its port.
func hostname(host string) string { return (&url.URL{Host: host}).Hostname() }

// end sends the invocation span and marks inv with its trace.
func (s *Service) endInvocation(in *invSpan, projectID, envID, depID string, inv *Invocation, query string) {
	inv.Error = dataapi.Mask(inv.Error)
	if in == nil {
		return
	}
	inv.TraceID, inv.SpanID = in.TraceID, in.SpanID
	kind, name := "server", inv.Method+" "+inv.Path
	attrs := map[string]string{"kild.trigger": inv.Trigger, "kild.invocation.id": inv.ID, "faas.trigger": "http",
		"http.response.status_code": strconv.Itoa(inv.Status)}
	maps.Copy(attrs, in.attrs)
	switch inv.Trigger {
	case TriggerSchedule:
		kind, name, attrs["faas.trigger"] = "internal", "schedule "+inv.Detail, "timer"
	case TriggerQueue:
		kind, name, attrs["faas.trigger"] = "consumer", "queue "+inv.Detail, "pubsub"
	case TriggerWorkflow:
		kind, name, attrs["faas.trigger"] = "consumer", "workflow "+inv.Detail, "other"
	default:
		attrs["http.request.method"], attrs["url.path"] = inv.Method, inv.Path
		if query != "" {
			attrs["url.query"] = telemetry.ScrubQuery(query)
		}
	}
	if inv.Detail != "" {
		attrs["kild.detail"] = inv.Detail
	}
	sp := &telemetryv1.Span{TraceId: in.TraceID, SpanId: in.SpanID, ParentSpanId: in.Parent, Name: strings.TrimSpace(name), Service: inv.FunctionID, Kind: kind,
		StartMs: in.start.UnixMilli(), StartUs: in.start.UnixMicro(), DurationUs: time.Since(in.start).Microseconds(),
		Error: inv.Error != "" || inv.Status >= 500 || inv.Status == 0, StatusMessage: inv.Error, Attributes: attrs,
		Labels: map[string]string{telemetry.KeyProject: projectID, telemetry.KeyEnvironment: envID, telemetry.KeyService: inv.FunctionID, telemetry.KeyStream: "otlp"}}
	if depID != "" {
		sp.Labels[telemetry.KeyDeployment] = depID
	}
	s.Spans(sp)
}
