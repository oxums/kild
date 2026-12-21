package caddy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TestFallThrough (D210): a capture rule sends a webhook path to Kild's
// recording listener (live) with the service's own endpoints as draining
// backups. When the listener is gone (Kild down), the real Caddy retries the
// next upstream, so the webhook still reaches the service.
func TestFallThrough(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "service got "+string(b))
	}))
	defer svc.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	listener := strings.TrimPrefix(gone.URL, "http://")
	gone.Close() // the recording listener is down
	addr := strings.TrimPrefix(svc.URL, "http://")
	cfg, httpPort, _ := testConfig(t, map[string]any{"fallbackFailMillis": 500})
	r := startRouter(t, cfg)
	rules := `[{"id":"capture-0","when":{"field":"path","op":"glob","value":"/hooks/*"},"then":{"type":"route","service":"kild-capture"}}]`
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "web", Hosts: []string{"web.localhost"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}, RulesJson: rules,
			Endpoints: []*ingressv1.Endpoint{{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}},
			RuleTargets: map[string]*ingressv1.RuleTarget{"kild-capture": {Endpoints: []*ingressv1.Endpoint{
				{Address: listener, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1},
				{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_DRAINING, Weight: 1}}}}},
	}}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "web", 30*time.Second)
	c := &http.Client{Timeout: 5 * time.Second}
	for i := range 3 {
		req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+itoa(httpPort)+"/hooks/stripe", strings.NewReader("evt"))
		req.Host = "web.localhost"
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != 200 || string(b) != "service got evt" {
			t.Fatalf("request %d: %d %q", i, res.StatusCode, b)
		}
	}
	// A plain route with draining endpoints keeps its old behaviour.
	c2 := &Config{HTTPPort: 80, HTTPSPort: 443, InternalSuffixes: []string{".localhost"}, DialTimeoutMillis: 1000, LogLevel: "INFO"}
	out, err := c2.caddyJSON(snap, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); strings.Count(s, `"policy":"first"`) != 1 || !strings.Contains(s, `"fail_duration"`) {
		t.Fatalf("fallback rendering:\n%s", s)
	}
}
