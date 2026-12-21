package tmpl

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func TestRouteIDRoundTrip(t *testing.T) {
	for _, id := range []string{"web:80", "svc:80:x:cf1", "a_b@c"} {
		name := ident("r_", id)
		for _, logged := range []string{name, name + "_0_1", name + "_2_0@file"} {
			if got := RouteID(logged); got != id {
				t.Errorf("RouteID(%q) = %q, want %q", logged, got, id)
			}
		}
	}
}

func decide(t *testing.T, d *responder, router, host, uri string, h map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/auth?router="+router, nil)
	r.Header.Set("X-Forwarded-Host", host)
	r.Header.Set("X-Forwarded-Uri", uri)
	r.Header.Set("X-Real-Ip", "203.0.113.5")
	for k, v := range h {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	return w
}

// The decision service runs core/router's evaluator: a block rule answers
// 403 (nginx gets the bare 403 and renders it with /render), a header rule
// sets the request header, a route rule picks the target upstream.
func TestDecisions(t *testing.T) {
	s := SampleTable()
	m := build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" })
	d := &responder{}
	d.set(s, m)
	if w := decide(t, d, "traefik", "app.example.com", "/admin/x", nil); w.Code != 403 || w.Header().Get("X-Kild-Rule") != "admin" {
		t.Errorf("block: %d %v", w.Code, w.Header())
	}
	w := decide(t, d, "envoy", "app.example.com", "/v2/items?x=1", nil)
	if w.Code != 200 || w.Header().Get("X-Tenant") != "a" || w.Header().Get("X-Served-By") != "kild" || !strings.HasPrefix(w.Header().Get("X-Kild-Upstream"), "t_") {
		t.Errorf("carry on: %d %v", w.Code, w.Header())
	}
	if w := decide(t, d, "nginx", "app.example.com", "/", nil); w.Header().Get("X-Kild-Req-0") != "a" || w.Header().Get("X-Kild-Resp-0") != "kild" || w.Header().Get("X-Kild-Uri") != "/" {
		t.Errorf("nginx numbered headers: %v", w.Header())
	}
	// /api is its own route (longest prefix) with no rules: the decision service is not asked for it in config,
	// and a stray ask carries on.
	if w := decide(t, d, "nginx", "app.example.com", "/api/x", nil); w.Code != 200 {
		t.Errorf("api: %d", w.Code)
	}
	// Maintenance: 503 unless the client is in a bypass range.
	if w := decide(t, d, "traefik", "tunnel.example.com", "/", nil); w.Code != 503 {
		t.Errorf("maintenance: %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/auth?router=traefik", nil)
	r.Header.Set("X-Forwarded-Host", "tunnel.example.com")
	r.Header.Set("X-Real-Ip", "192.0.2.9")
	w = httptest.NewRecorder()
	d.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("maintenance bypass range: %d", w.Code)
	}
	if w := decide(t, d, "traefik", "nobody.example.org", "/", nil); w.Code != 404 {
		t.Errorf("unknown host: %d", w.Code)
	}
}

func TestModel(t *testing.T) {
	m := build(SampleTable(), Model{}, func(_ *ingressv1.HttpRoute, h string) (string, string) { return h + ".crt", h + ".key" })
	var app *Server
	for _, s := range m.Servers {
		if s.Host == "app.example.com" && s.TLS {
			app = s
		}
	}
	if app == nil || !app.Redirect || len(app.Locations) != 2 || app.Locations[0].Prefix != "/api" {
		t.Fatalf("app server: %+v", app)
	}
	web := m.Routes[0]
	if !web.Auth || len(web.ReqHeaders) != 1 || len(web.RespHeaders) != 1 || len(web.Targets) != 1 || len(web.Upstreams) != 2 || !web.Upstreams[1].Backup {
		t.Errorf("web route: %+v", web)
	}
}

// tail hands every complete line written after it starts to record, and
// picks up again after the file is replaced (rotation).
func TestTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 10)
	stop := make(chan struct{})
	defer close(stop)
	go tail(path, 5*time.Millisecond, stop, func(b []byte) *ingressv1.AccessLogEntry {
		return &ingressv1.AccessLogEntry{Path: strings.TrimSpace(string(b))}
	}, func(e *ingressv1.AccessLogEntry) { got <- e.Path })
	time.Sleep(50 * time.Millisecond)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString("one\ntw")
	_ = f.Close()
	want := func(s string) {
		select {
		case g := <-got:
			if g != s {
				t.Fatalf("got %q, want %q", g, s)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no line %q", s)
		}
	}
	want("one")
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString("o\n")
	_ = f.Close()
	want("two")
}

// TestTargetHeaders (D126): a rule target's own headers (an isolate
// function's X-Kild-Function) are set by the decision service when a rule
// picks that target, and removed from every other request, so a client
// can't forge them.
func TestTargetHeaders(t *testing.T) {
	s := SampleTable()
	s.HttpRoutes[0].RuleTargets["svc2"].RequestHeaders = map[string]string{"x-kild-function": "env_1/res_fn"}
	m := build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" })
	if web := m.Routes[0]; len(web.ReqHeaders) != 2 || web.ReqHeaders[1] != "X-Kild-Function" {
		t.Fatalf("request headers: %v", web.ReqHeaders)
	}
	d := &responder{}
	d.set(s, m)
	if w := decide(t, d, "envoy", "app.example.com", "/v2/items", map[string]string{"X-Kild-Function": "forged"}); w.Header().Get("X-Kild-Function") != "env_1/res_fn" {
		t.Errorf("routed to the function: %v", w.Header())
	}
	w := decide(t, d, "envoy", "app.example.com", "/", map[string]string{"X-Kild-Function": "env_1/other"})
	if w.Header().Get("X-Kild-Function") != "" || !strings.Contains(w.Header().Get("X-Envoy-Auth-Headers-To-Remove"), "x-kild-function") {
		t.Errorf("not routed there: the header must go: %v", w.Header())
	}
	if w := decide(t, d, "nginx", "app.example.com", "/v2/items", nil); w.Header().Get("X-Kild-Req-1") != "env_1/res_fn" {
		t.Errorf("nginx: %v", w.Header())
	}
}

// TestNoEndpointPages: a route with no endpoints is sent to the decision
// service, which answers its page like n/caddy: the crashed page to a
// browser (503, no Retry-After), JSON and text to programs, and the
// starting page with Retry-After when nothing else applies.
func TestNoEndpointPages(t *testing.T) {
	s := SampleTable()
	for _, rt := range s.HttpRoutes {
		if rt.Id == "empty:80" {
			rt.Pages = &ingressv1.RoutePages{DeployingHtml: "<p>starting {{status}}</p>", FailedHtml: "<p>crashed {{status}} {{request_id}}</p>", FailedState: "crashed", RetryAfterSeconds: 7}
		}
	}
	d := &responder{}
	d.set(s, build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }))
	get := func(h map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/x", nil)
		r.Host = "empty.example.com"
		r.Header.Set("X-Request-Id", "rid1")
		for k, v := range h {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		d.ServeHTTP(w, r)
		return w
	}
	w := get(map[string]string{"User-Agent": "Mozilla/5.0 Firefox", "Accept": "text/html"})
	if w.Code != 503 || w.Body.String() != "<p>crashed 503 rid1</p>" || w.Header().Get("Retry-After") != "" {
		t.Errorf("browser: %d %q %v", w.Code, w.Body, w.Header())
	}
	if w := get(map[string]string{"Accept": "application/json"}); w.Code != 503 || !strings.Contains(w.Body.String(), `"crashed"`) {
		t.Errorf("json: %d %q", w.Code, w.Body)
	}
	if w := get(nil); !strings.Contains(w.Body.String(), "empty.example.com has no running deployment: it crashed") {
		t.Errorf("text: %q", w.Body)
	}
	for _, rt := range s.HttpRoutes {
		if rt.Id == "empty:80" {
			rt.Pages.FailedHtml = ""
		}
	}
	d.set(s, build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }))
	if w := get(map[string]string{"User-Agent": "Mozilla/5.0", "Accept": "text/html"}); w.Body.String() != "<p>starting 503</p>" || w.Header().Get("Retry-After") != "7" {
		t.Errorf("starting: %q %v", w.Body, w.Header())
	}
}

// TestFallThrough (D210): a capture rule's target lists Kild's recording
// listener live and the service's endpoints draining; nginx and the other
// template routers render the draining ones as backup upstreams, so the
// webhook reaches the service when Kild is down.
func TestFallThrough(t *testing.T) {
	ups := upstreams([]*ingressv1.Endpoint{
		{Address: "10.0.0.1:7000", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE},
		{Address: "10.0.0.9:80", State: ingressv1.EndpointState_ENDPOINT_STATE_DRAINING}})
	if len(ups) != 2 || ups[0].Backup || !ups[1].Backup || ups[1].Addr != "10.0.0.9:80" {
		t.Fatalf("%+v", ups)
	}
}
