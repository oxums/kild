package caddy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/tracectx"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

const (
	testTrace  = "4bf92f3577b34da6a3ce929d0e0e4736"
	testParent = "00f067aa0ba902b7"
)

// A real request through the router: the app gets the router's span as its parent, and that span is in the access log.
func TestTraceServe(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		_, _ = io.WriteString(w, r.Header.Get("Traceparent"))
	}))
	defer app.Close()
	cfg, httpPort, _ := testConfig(t, nil)
	r := startRouter(t, cfg)
	ep := []*ingressv1.Endpoint{{Address: strings.TrimPrefix(app.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, DeploymentId: "dep_1"}}
	if _, err := r.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "traced", Hosts: []string{"traced.localhost"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}, Endpoints: ep,
			RulesJson: `[{"id":"no","when":{"field":"path","op":"equals","value":"/no"},"then":{"type":"block","status":403}}]`,
			Tracing:   &ingressv1.Tracing{SampleRatio: 1, ResponseHeaders: []string{"content-type"}}},
	}}})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "traced", 30*time.Second)
	get := func(path string) string {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://127.0.0.1:"+itoa(httpPort)+path, nil)
		req.Host = "traced.localhost"
		req.Header.Set("Traceparent", "00-"+testTrace+"-"+testParent+"-01")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	entry := func(path string) *ingressv1.AccessLogEntry {
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			r.logMu.Lock()
			for _, e := range r.backlog {
				if e.Path == path {
					r.logMu.Unlock()
					return e
				}
			}
			r.logMu.Unlock()
		}
		t.Fatalf("no access log entry for %s", path)
		return nil
	}
	_, got, _ := tracectx.Parse(get("/yes"))
	e := entry("/yes")
	if got == "" || e.SpanId != got || e.ParentSpanId != testParent || e.TraceId != testTrace || e.DeploymentId != "dep_1" || e.StartUs == 0 ||
		e.Attributes["http.response.header.content-type"] != "text/csv" || e.Attributes["client.address"] != "127.0.0.1" || e.Attributes["url.scheme"] != "http" || e.Attributes["network.protocol.version"] != "1.1" {
		t.Errorf("the app's parent is %q, the entry %v", got, e)
	}
	get("/no")
	if e := entry("/no"); e.Status != 403 || e.SpanId == "" || e.RuleId != "no" {
		t.Errorf("answered by a rule: %v", e)
	}
}
