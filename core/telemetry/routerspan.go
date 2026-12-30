package telemetry

import (
	"maps"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Spans the routers record for services with request tracing on (D462). They
// follow OpenTelemetry's HTTP conventions
// (opentelemetry.io/docs/specs/semconv/http/http-spans), as function spans do.

var (
	spanScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

	SetTraceRequestHeaders = config.NewString("telemetry.traces.request_headers", "content-type", spanScopes,
		config.Desc("Request headers in traces", "Request headers recorded on the spans of services with request tracing and of functions, comma-separated. Cookies, authorization and Kild's own headers are never recorded."))
	SetTraceResponseHeaders = config.NewString("telemetry.traces.response_headers", "content-type,content-encoding,cache-control", spanScopes,
		config.Desc("Response headers in traces", "Response headers recorded on the spans of services with request tracing and of functions, comma-separated. Cookies are never recorded."))
	setTracesPerSecond = config.NewInt("router.tracing.max_per_second", 200, config.Range(1, 100_000),
		config.Desc("Traced requests per second", "The most requests of one service whose traces are kept each second, so a flood of traffic does not fill the disk. Its log lines are kept either way."))
)

// spanBudget counts the spans of each service in the current second.
type spanBudget struct {
	mu     sync.Mutex
	second int64
	spans  map[string]int
	warned time.Time
}

// take reports whether service may keep one more span now, and whether to say that it may not (at most once a minute).
func (b *spanBudget) take(service string, limit int, now time.Time) (ok, warn bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := now.Unix(); s != b.second {
		b.second, b.spans = s, map[string]int{}
	}
	b.spans[service]++
	if b.spans[service] <= limit {
		return true, false
	}
	if now.Sub(b.warned) < time.Minute {
		return false, false
	}
	b.warned = now
	return false, true
}

// routerSpan passes on the span of an access log entry that has one.
func (c *Collector) routerSpan(lb map[string]string, e *ingressv1.AccessLogEntry, router string) {
	if e.SpanId == "" || c.OnSpan == nil {
		return
	}
	limit := setTracesPerSecond.Get(c.Config, config.Instance)
	ok, warn := c.spans.take(lb[LabelResource], limit, time.Now())
	if ok {
		c.OnSpan(RouterSpan(lb, e, router))
	} else if warn {
		c.Log.Warn("a service gets more traced requests than are kept: raise router.tracing.max_per_second, or lower router.tracing.sample_ratio for its project",
			"service", lb[LabelResource], "max_per_second", limit)
	}
}

// RouterSpan is the span of one request, from the router's access log entry
// and the labels of the workload that served it.
func RouterSpan(lb map[string]string, e *ingressv1.AccessLogEntry, router string) *telemetryv1.Span {
	path, query, _ := strings.Cut(e.Path, "?")
	host := &url.URL{Host: e.Host}
	attrs := map[string]string{"http.request.method": e.Method, "http.response.status_code": strconv.Itoa(int(e.Status)),
		"http.response.body.size": strconv.FormatUint(e.BytesOut, 10), "kild.router": router, "kild.route.id": e.RouteId}
	if e.BytesIn > 0 {
		attrs["http.request.body.size"] = strconv.FormatUint(e.BytesIn, 10)
	}
	if e.UpstreamMs > 0 {
		attrs["kild.upstream.duration_ms"] = strconv.Itoa(int(e.UpstreamMs))
	}
	failed := e.Status >= 500 || e.Status == 0
	if failed {
		attrs["error.type"] = strconv.Itoa(int(e.Status))
	}
	for k, v := range map[string]string{"url.path": path, "url.query": ScrubQuery(query), "server.address": host.Hostname(), "server.port": host.Port(),
		"client.address": e.RemoteAddr, "user_agent.original": e.UserAgent, "kild.rule.id": e.RuleId, "kild.gate": e.Gate, "client.geo.country.iso_code": e.Country} {
		if v != "" {
			attrs[k] = v
		}
	}
	maps.Copy(attrs, e.Attributes) // the router's own word on the client's address wins over the peer's
	labels := map[string]string{KeyStream: "otlp"}
	for _, k := range [][2]string{{LabelProject, KeyProject}, {LabelEnvironment, KeyEnvironment}, {LabelResource, KeyService}, {LabelDeployment, KeyDeployment}, {LabelReplica, KeyReplica}} {
		if v := lb[k[0]]; v != "" {
			labels[k[1]] = v
		}
	}
	return &telemetryv1.Span{TraceId: e.TraceId, SpanId: e.SpanId, ParentSpanId: e.ParentSpanId, Name: strings.TrimSpace(e.Method + " " + path), Service: lb[LabelResource], Kind: "server",
		StartMs: e.StartUs / 1000, StartUs: e.StartUs, DurationUs: e.DurationUs, Error: failed, Attributes: attrs, Labels: labels}
}
