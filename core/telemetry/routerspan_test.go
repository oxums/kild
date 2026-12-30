package telemetry

import (
	"testing"
	"time"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func TestRouterSpan(t *testing.T) {
	lb := map[string]string{LabelResource: "svc_1", LabelEnvironment: "env_1", LabelDeployment: "dep_1"}
	sp := RouterSpan(lb, &ingressv1.AccessLogEntry{Method: "GET", Host: "app.example.com:8443", Path: "/a?token=x&b=1", Status: 503, BytesOut: 9, RemoteAddr: "10.0.0.1",
		TraceId: "t", SpanId: "s", ParentSpanId: "p", StartUs: 5000, DurationUs: 70, Attributes: map[string]string{"client.address": "203.0.113.9"}}, "caddy")
	if sp.Name != "GET /a" || sp.Service != "svc_1" || sp.Kind != "server" || !sp.Error || sp.StartMs != 5 || sp.ParentSpanId != "p" || sp.Labels[KeyDeployment] != "dep_1" || sp.Labels[KeyEnvironment] != "env_1" {
		t.Errorf("span %v", sp)
	}
	for k, v := range map[string]string{"url.path": "/a", "url.query": "token=REDACTED&b=1", "server.address": "app.example.com", "server.port": "8443", "client.address": "203.0.113.9",
		"error.type": "503", "http.response.body.size": "9", "http.request.body.size": ""} {
		if sp.Attributes[k] != v {
			t.Errorf("%s is %q, want %q", k, sp.Attributes[k], v)
		}
	}
}

func TestSpanBudget(t *testing.T) {
	var b spanBudget
	now := time.Unix(100, 0)
	first, _ := b.take("a", 1, now)
	over, warn := b.take("a", 1, now)
	_, again := b.take("a", 1, now)
	other, _ := b.take("b", 1, now)
	next, _ := b.take("a", 1, now.Add(time.Second))
	if !first || over || !warn || again || !other || !next {
		t.Errorf("first %v, over %v, warn %v, again %v, other %v, next second %v", first, over, warn, again, other, next)
	}
}
