package telemetry

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

func access(t time.Time, svc, status, method, dur string) *telemetryv1.LogRecord {
	return &telemetryv1.LogRecord{TimeMs: t.UnixMilli(), Labels: map[string]string{KeyService: svc, KeyReplica: "0", KeyStream: "http", KeyProject: "p", KeyEnvironment: "e"},
		Attributes: map[string]string{"status": status, "method": method, "duration_ms": dur}}
}

func TestRequestMetrics(t *testing.T) {
	// a rate limit of 1 line/s: the request metrics still count every request
	cfg := config.NewResolver(nil, map[string]any{"telemetry.logs.rate_limit": 1.0, "telemetry.logs.burst": 1, "telemetry.requests.buckets": "10, 100"})
	p := NewPipeline(cfg, nil, func() (telemetryv1connect.TelemetryServiceClient, bool) { return nil, false })
	t0 := time.Unix(600, 0)
	now := t0.Add(10 * time.Second)
	p.now = func() time.Time { return now }
	p.Log(access(t0, "a", "200", "GET", "5"))
	p.Log(access(t0.Add(time.Second), "a", "200", "get", "50"))
	p.Log(access(t0.Add(2*time.Second), "a", "503", "BREW", "5000"))
	p.Log(access(t0.Add(3*time.Second), "a", "0", "GET", "x"))
	p.Log(&telemetryv1.LogRecord{TimeMs: t0.UnixMilli(), Labels: map[string]string{KeyService: "a", KeyStream: "stdout"}})
	if pts := p.closedRequests(false); len(pts) != 0 {
		t.Fatalf("an open interval was sent: %v", pts)
	}
	now = t0.Add(time.Minute)
	pts := p.closedRequests(false)
	got := map[string]float64{}
	for _, pt := range pts {
		if pt.TimeMs != t0.Add(time.Minute).UnixMilli() || pt.Labels[KeyProject] != "p" || pt.Labels[KeyEnvironment] != "e" {
			t.Errorf("point %v", pt)
		}
		got[pt.Name+" "+pt.Labels["status_class"]+" "+pt.Labels["method"]+pt.Labels["vmrange"]] = pt.Value
	}
	want := map[string]float64{
		MetricRequests + " 2xx GET": 2, MetricRequests + " 5xx other": 1, MetricRequests + " other GET": 1,
		MetricDuration + " 2xx 0...10": 1, MetricDuration + " 2xx 10...100": 1, MetricDuration + " 5xx 100...+Inf": 1,
	}
	if len(got) != len(want) {
		t.Errorf("points %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v (all %v)", k, got[k], v, got)
		}
	}
	// a late line for a sent interval lands in the current one, not a duplicate sample
	p.Log(access(t0, "a", "200", "GET", "5"))
	now = t0.Add(2 * time.Minute)
	for _, pt := range p.closedRequests(false) {
		if pt.TimeMs != t0.Add(2*time.Minute).UnixMilli() {
			t.Errorf("late point at %d", pt.TimeMs)
		}
	}
	// final takes the open interval too
	p.Log(access(now, "a", "200", "GET", "5"))
	if pts := p.closedRequests(true); len(pts) != 2 {
		t.Errorf("final %v", pts)
	}
}

func TestRequestBucketsFallBack(t *testing.T) {
	if b := parseBuckets("5, 3"); len(b) != 12 || b[0] != 5 {
		t.Errorf("a descending list must fall back to the default, got %v", b)
	}
	if b := parseBuckets("1,2.5"); len(b) != 2 || b[1] != 2.5 {
		t.Errorf("got %v", b)
	}
	if statusClass("404") != "4xx" || statusClass("") != "other" || statusClass("700") != "other" {
		t.Error("status classes")
	}
}

// Functions are routed like services (an isolate function's endpoint is the
// gateway with its deployment id, core/deploy TestFunctionRoutes), so the
// collector labels their access lines with the function's resource id and
// they count into the request metrics under it, which is what the request
// charts' {service=<id>} filter selects (D156).
func TestRequestMetricsCountFunctions(t *testing.T) {
	p := NewPipeline(config.NewResolver(nil, nil), nil, func() (telemetryv1connect.TelemetryServiceClient, bool) { return nil, false })
	t0 := time.Unix(600, 0)
	p.now = func() time.Time { return t0.Add(time.Minute) }
	l := accessLine(&ingressv1.AccessLogEntry{TimeMs: t0.UnixMilli(), Method: "POST", Host: "hello.example.com", Path: "/", Status: 502, DurationMs: 40, DeploymentId: "dep_fn", RouteId: "res_fn:fn"}, "caddy")
	if l.Stream != "http" || l.Attrs["status_class"] != "5xx" {
		t.Fatalf("access line %+v", l)
	}
	p.Log(&telemetryv1.LogRecord{TimeMs: l.Time.UnixMilli(), Labels: map[string]string{KeyService: "res_fn", KeyStream: l.Stream, KeyProject: "p", KeyEnvironment: "e"}, Attributes: l.Attrs})
	n := 0
	for _, pt := range p.closedRequests(false) {
		if pt.Labels[KeyService] != "res_fn" || pt.Labels["status_class"] != "5xx" {
			t.Errorf("point %v", pt)
		}
		n++
	}
	if n != 2 { // the count and one latency bucket
		t.Errorf("%d points, want 2", n)
	}
}

// Requests to a static site's deployment preview are marked on the access
// line and counted under preview="true", apart from the site's live requests,
// whose points carry no preview label at all (so older series read the same,
// D310).
func TestRequestMetricsSplitPreviews(t *testing.T) {
	p := NewPipeline(config.NewResolver(nil, nil), nil, func() (telemetryv1connect.TelemetryServiceClient, bool) { return nil, false })
	t0 := time.Unix(600, 0)
	p.now = func() time.Time { return t0.Add(time.Minute) }
	for _, route := range []string{"res_web:site", "res_web:site:p:dep_01jfx3k9w2", "res_web:site:p:dep_01jfx3k9w2"} {
		l := accessLine(&ingressv1.AccessLogEntry{TimeMs: t0.UnixMilli(), Method: "GET", Host: "x.example.com", Path: "/", Status: 200, DurationMs: 3, RouteId: route}, "caddy")
		if _, marked := l.Attrs[AttrPreview]; marked != IsPreviewRoute(route) || marked && l.Attrs[AttrPreview] != "true" {
			t.Fatalf("route %s: attrs %v", route, l.Attrs)
		}
		p.Log(&telemetryv1.LogRecord{TimeMs: l.Time.UnixMilli(), Labels: map[string]string{KeyService: "res_web", KeyStream: l.Stream, KeyProject: "p", KeyEnvironment: "e"}, Attributes: l.Attrs})
	}
	got := map[string]float64{}
	for _, pt := range p.closedRequests(false) {
		v, has := pt.Labels[AttrPreview]
		if has && v != "true" {
			t.Errorf("point %v", pt)
		}
		got[pt.Name+" "+v] += pt.Value
	}
	if got[MetricRequests+" "] != 1 || got[MetricRequests+" true"] != 2 || got[MetricDuration+" "] != 1 || got[MetricDuration+" true"] != 2 {
		t.Errorf("points %v", got)
	}
}
