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
// bits, otlp.Sampled), so Kild, the runtime and the receiver agree on every
// span of a trace without talking to each other.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/otlp"
	"github.com/lu2000luk/kild/core/telemetry"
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
	traceID, spanID, parent string
	start                   time.Time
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
	traceID, parent, ok := parseTraceparent(h.Get("traceparent"))
	if !ok {
		traceID, parent = randHex(16), ""
	}
	id, _ := hex.DecodeString(traceID)
	if !otlp.Sampled(id, sig.Sample) {
		return nil
	}
	in := &invSpan{traceID: traceID, spanID: randHex(8), parent: parent, start: time.Now()}
	h.Set("traceparent", "00-"+in.traceID+"-"+in.spanID+"-01")
	h.Del("tracestate") // its entries were the parent's; ours carries none
	return in
}

// end sends the invocation span and marks inv with its trace.
func (s *Service) endInvocation(in *invSpan, projectID, envID, depID string, inv *Invocation, query string) {
	if in == nil {
		return
	}
	inv.TraceID, inv.SpanID = in.traceID, in.spanID
	kind, name := "server", inv.Method+" "+inv.Path
	attrs := map[string]string{"kild.trigger": inv.Trigger, "kild.invocation.id": inv.ID, "faas.trigger": "http",
		"http.response.status_code": strconv.Itoa(inv.Status)}
	switch inv.Trigger {
	case TriggerSchedule:
		kind, name, attrs["faas.trigger"] = "internal", "schedule "+inv.Detail, "timer"
	case TriggerQueue:
		kind, name, attrs["faas.trigger"] = "consumer", "queue "+inv.Detail, "pubsub"
	default:
		attrs["http.request.method"], attrs["url.path"] = inv.Method, inv.Path
		if query != "" {
			attrs["url.query"] = scrubQuery(query)
		}
	}
	if inv.Detail != "" {
		attrs["kild.detail"] = inv.Detail
	}
	sp := &telemetryv1.Span{TraceId: in.traceID, SpanId: in.spanID, ParentSpanId: in.parent, Name: strings.TrimSpace(name), Service: inv.FunctionID, Kind: kind,
		StartMs: in.start.UnixMilli(), StartUs: in.start.UnixMicro(), DurationUs: time.Since(in.start).Microseconds(),
		Error: inv.Error != "" || inv.Status >= 500 || inv.Status == 0, StatusMessage: inv.Error, Attributes: attrs,
		Labels: map[string]string{telemetry.KeyProject: projectID, telemetry.KeyEnvironment: envID, telemetry.KeyService: inv.FunctionID, telemetry.KeyStream: "otlp"}}
	if depID != "" {
		sp.Labels[telemetry.KeyDeployment] = depID
	}
	s.Spans(sp)
}

// secretParams are query parameters whose values never reach a trace: the
// OpenTelemetry semantic conventions' list for url.query (AWSAccessKeyId,
// Signature, sig, X-Goog-Signature) plus common credential names.
var secretParams = map[string]bool{"awsaccesskeyid": true, "signature": true, "sig": true, "x-goog-signature": true,
	"token": true, "access_token": true, "refresh_token": true, "id_token": true, "api_key": true, "apikey": true, "key": true,
	"secret": true, "client_secret": true, "password": true, "passwd": true, "auth": true, "code": true, "session": true}

// scrubQuery is a raw query with the values of secretParams replaced by
// REDACTED; everything else is kept as sent.
func scrubQuery(q string) string {
	parts := strings.Split(q, "&")
	for i, p := range parts {
		k, _, has := strings.Cut(p, "=")
		if name, err := url.QueryUnescape(k); has && err == nil && secretParams[strings.ToLower(name)] {
			parts[i] = k + "=REDACTED"
		}
	}
	return strings.Join(parts, "&")
}

// parseTraceparent reads a W3C traceparent (version 00 and future versions,
// www.w3.org/TR/trace-context/#traceparent-header); ok is false when invalid.
func parseTraceparent(v string) (traceID, parent string, ok bool) {
	p := strings.Split(strings.TrimSpace(v), "-")
	if len(p) < 4 || len(p[0]) != 2 || p[0] == "ff" || len(p[1]) != 32 || len(p[2]) != 16 || (p[0] == "00" && len(p) != 4) {
		return "", "", false
	}
	for _, x := range p[:3] {
		if _, err := hex.DecodeString(x); err != nil || strings.ToLower(x) != x {
			return "", "", false
		}
	}
	if strings.Trim(p[1], "0") == "" || strings.Trim(p[2], "0") == "" {
		return "", "", false
	}
	return p[1], p[2], true
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
