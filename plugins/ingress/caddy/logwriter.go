package caddy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	caddyv2 "github.com/caddyserver/caddy/v2"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Caddy writes its logs through zap to a writer module. This one hands each
// JSON line to the running router: access logs become AccessLogEntry values
// in the fixed schema, the rest goes to the component's own log.

func init() { caddyv2.RegisterModule(logWriter{}) }

// active is the router Caddy logs to. Caddy's config is process-global, so
// there is one built-in router per process.
var active atomic.Pointer[router]

type logWriter struct {
	Stream string `json:"stream,omitempty"` // "access" | "log"
}

func (logWriter) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "caddy.logging.writers.kild", New: func() caddyv2.Module { return new(logWriter) }}
}

func (w logWriter) String() string                      { return "kild:" + w.Stream }
func (w logWriter) WriterKey() string                   { return "kild:" + w.Stream }
func (w logWriter) OpenWriter() (io.WriteCloser, error) { return sink{stream: w.Stream}, nil }

type sink struct{ stream string }

func (sink) Close() error { return nil }

func (s sink) Write(p []byte) (int, error) {
	r := active.Load()
	if r == nil {
		return len(p), nil
	}
	for _, line := range strings.Split(strings.TrimSpace(string(p)), "\n") {
		if line == "" {
			continue
		}
		if s.stream == "access" {
			if e := r.parseAccess([]byte(line)); e != nil {
				r.record(e)
			}
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			r.env.Logger.Info(line)
			continue
		}
		level := slog.LevelInfo
		switch m["level"] {
		case "debug":
			level = slog.LevelDebug
		case "warn":
			level = slog.LevelWarn
		case "error", "panic", "fatal":
			level = slog.LevelError
		}
		msg, _ := m["msg"].(string)
		attrs := []any{"source", "caddy"}
		for k, v := range m {
			if k != "level" && k != "msg" && k != "ts" {
				attrs = append(attrs, k, v)
			}
		}
		r.env.Logger.Log(context.Background(), level, msg, attrs...)
	}
	return len(p), nil
}

type accessLine struct {
	TS      float64 `json:"ts"`
	Request struct {
		RemoteIP string              `json:"remote_ip"`
		Method   string              `json:"method"`
		Host     string              `json:"host"`
		URI      string              `json:"uri"`
		Proto    string              `json:"proto"`
		Headers  map[string][]string `json:"headers"`
		TLS      struct {
			Version uint16 `json:"version"`
		} `json:"tls"`
	} `json:"request"`
	RespHeaders map[string][]string `json:"resp_headers"`
	BytesRead   uint64              `json:"bytes_read"`
	Size        uint64              `json:"size"`
	Status      uint32              `json:"status"`
	Duration    float64             `json:"duration"` // seconds
	Route       string              `json:"kild_route"`
	Upstream    string              `json:"kild_upstream"`
	UpstreamMs  any                 `json:"kild_upstream_ms"` // a number, or "" when nothing was proxied
	Trace       string              `json:"kild_trace"`
	Rule        string              `json:"kild_rule"`    // the router rule that decided (rules.go)
	Country     string              `json:"kild_country"` // gate.go
	Gate        string              `json:"kild_gate"`    // what the gate did (gate.go)
	Span        string              `json:"kild_span"`    // trace.go
	Parent      string              `json:"kild_parent_span"`
	Client      string              `json:"kild_client"`
	Scheme      string              `json:"kild_scheme"`
}

// parseAccess maps one Caddy access-log line to the fixed schema.
func (r *router) parseAccess(line []byte) *ingressv1.AccessLogEntry {
	var a accessLine
	if json.Unmarshal(line, &a) != nil {
		return nil
	}
	e := &ingressv1.AccessLogEntry{
		TimeMs: int64(a.TS * 1000), RouteId: a.Route, Method: a.Request.Method, Host: a.Request.Host, Path: a.Request.URI,
		Status: a.Status, BytesIn: a.BytesRead, BytesOut: a.Size, DurationMs: uint32(a.Duration * 1000), RemoteAddr: a.Request.RemoteIP,
		TraceId: traceID(a.Trace), RuleId: a.Rule, Country: a.Country, Gate: a.Gate,
	}
	if ua := a.Request.Headers["User-Agent"]; len(ua) > 0 {
		e.UserAgent = ua[0]
	}
	if ref := a.Request.Headers["Referer"]; len(ref) > 0 {
		e.Referer = ref[0]
	}
	switch v := a.UpstreamMs.(type) {
	case float64:
		e.UpstreamMs = uint32(v)
	case string:
		if ms, err := strconv.ParseFloat(v, 64); err == nil {
			e.UpstreamMs = uint32(ms)
		}
	}
	if m := r.tracing.Load(); m != nil {
		a.span(e, (*m)[a.Route])
	}
	if ep := r.endpoint(a.Route, a.Upstream); ep != nil {
		e.DeploymentId, e.Replica = ep.DeploymentId, ep.Replica
	}
	return e
}

// traceID takes the trace id from a W3C traceparent ("00-<32 hex>-<16 hex>-<2 hex>"),
// or makes one up so every entry can be referred to.
func traceID(traceparent string) string {
	if p := strings.Split(traceparent, "-"); len(p) == 4 && len(p[1]) == 32 {
		return p[1]
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
