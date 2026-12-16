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
