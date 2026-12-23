package tmpl

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func gateTable(t *testing.T, core string) *ingressv1.RouteSnapshot {
	t.Helper()
	b, _ := json.Marshal(gate.Config{Resource: "res_g", Keys: []gate.Key{gate.NewKey("k1")}, Core: core, Token: "tok"})
	ep := []*ingressv1.Endpoint{{Address: "10.0.0.9:80", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	return &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "g", Hosts: []string{"gated.example.com"}, PathPrefix: "/", Endpoints: ep, GateJson: string(b), MaxBodyBytes: 100,
			RulesJson: `[{"id":"rl","when":{"field":"path","op":"prefix","value":"/api"},"then":{"type":"rate_limit","rate":1,"per":"hour"}},
			             {"id":"ch","when":{"field":"path","op":"prefix","value":"/app"},"then":{"type":"challenge"}}]`},
		{Id: "g2", Hosts: []string{"gated.example.com"}, PathPrefix: "/other", Endpoints: ep, GateJson: string(b)},
	}}
}

// Edge case 13: a program on a challenged route: 403, X-Kild-Challenge,
// JSON when it accepts JSON; a browser is sent to the page. On nginx the
// auth ask gets a bare 403 and /render the real answer.
func TestChallengeNonBrowser(t *testing.T) {
	s := gateTable(t, "127.0.0.1:1")
	d := &responder{flavor: "traefik"}
	d.set(s, build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }))
	w := decide(t, d, "traefik", "gated.example.com", "/app/x", map[string]string{"Accept": "application/json"})
	if w.Code != 403 || w.Header().Get("X-Kild-Challenge") != "required" || !strings.Contains(w.Body.String(), "challenge_required") || w.Header().Get("X-Kild-Rule") != "ch" {
		t.Fatalf("%d %v %q", w.Code, w.Header(), w.Body.String())
	}
	w = decide(t, d, "traefik", "gated.example.com", "/app/x", map[string]string{"Accept": "text/html", "User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0 Safari/537.36"})
	if w.Code != 302 || w.Header().Get("Location") != "/.kild/challenge?rd=%2Fapp%2Fx" {
		t.Fatalf("browser: %d %v", w.Code, w.Header())
	}
	d.flavor = "nginx"
	if w := decide(t, d, "nginx", "gated.example.com", "/app/x", nil); w.Code != 403 || w.Body.Len() != 0 {
		t.Fatalf("nginx auth: %d %q", w.Code, w.Body.String())
	}
}

// nginx asks twice for a refused request: the render only peeks, so the
// limit counts each client request once; and the address is nginx's
// X-Real-Ip, never a client's X-Forwarded-For (Traefik and Envoy: the last
// X-Forwarded-For entry, which they append).
func TestNginxRenderPeeks(t *testing.T) {
	s := gateTable(t, "127.0.0.1:1")
	d := &responder{flavor: "nginx"}
	d.set(s, build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }))
	if w := decide(t, d, "nginx", "gated.example.com", "/api/a", map[string]string{"X-Forwarded-For": "198.51.100.1"}); w.Code != 200 {
		t.Fatalf("first: %d", w.Code)
	}
	if w := decide(t, d, "nginx", "gated.example.com", "/api/a", map[string]string{"X-Forwarded-For": "198.51.100.2"}); w.Code != 403 {
		t.Fatalf("second, same X-Real-Ip: %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/render?router=nginx", nil)
	r.Header.Set("X-Forwarded-Host", "gated.example.com")
	r.Header.Set("X-Forwarded-Uri", "/api/a")
	r.Header.Set("X-Real-Ip", "203.0.113.5")
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("render: %d %v", w.Code, w.Header())
	}
	if got := trustedIP("envoy", &http.Request{Header: http.Header{"X-Forwarded-For": {"1.1.1.1, 203.0.113.9"}, "X-Real-Ip": {"6.6.6.6"}}}); got != "203.0.113.9" {
		t.Fatalf("envoy address: %s", got)
	}
}

// Edge case 17 in the template routers: each gated host gets one reserved
// location with no upstream; its requests are forwarded to the core.
func TestReservedPath(t *testing.T) {
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "core "+r.URL.Path+" "+r.Header.Get(gate.HeaderResource)+" "+r.Header.Get(gate.HeaderClientIP))
	}))
	defer core.Close()
	s := gateTable(t, strings.TrimPrefix(core.URL, "http://"))
	m := build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" })
	n := 0
	for _, sv := range m.Servers {
		for _, l := range sv.Locations {
			if l.Prefix == "/.kild" {
				n++
				if len(l.Upstreams) != 0 || RouteID(l.Name) != "g" {
					t.Fatalf("reserved location: %+v", l)
				}
			}
		}
	}
	if n != 1 {
		t.Fatalf("one reserved location per host, got %d", n)
	}
	if r := m.Routes[0]; !r.Auth || r.MaxBodyBytes != 100 {
		t.Fatalf("a gated route asks the decision service: %+v", r)
	}
	d := &responder{flavor: "nginx"}
	d.set(s, m)
	r := httptest.NewRequest(http.MethodGet, "/.kild/challenge", nil)
	r.Host = "gated.example.com"
	r.Header.Set("X-Real-Ip", "203.0.113.5")
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	if w.Body.String() != "core /.kild/challenge res_g 203.0.113.5" {
		t.Fatalf("%q", w.Body.String())
	}
}

// The access check in the template routers (D199): a client's identity
// headers and a machine token never reach the service (edge case 15).
func TestAccessHeaders(t *testing.T) {
	const tok = "kat_abc"
	ac, _ := json.Marshal(gate.AccessConfig{Scope: "res_a", Policy: "p", Bypass: []string{"/healthz"},
		Tokens: []gate.AccessToken{{ID: "t1", Name: "ci", Hash: gate.HashToken(tok)}}})
	b, _ := json.Marshal(gate.Config{Resource: "res_a", Keys: []gate.Key{gate.NewKey("k1")}, Core: "127.0.0.1:1", Checks: map[string]json.RawMessage{gate.AccessCheck: ac}})
	ep := []*ingressv1.Endpoint{{Address: "10.0.0.9:80", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	s := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{{Id: "a", Hosts: []string{"private.example.com"}, PathPrefix: "/", Endpoints: ep, GateJson: string(b)}}}
	m := build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" })
	for _, h := range append(gate.IdentityHeaders, "Authorization") {
		if !strings.Contains(strings.Join(m.Routes[0].ReqHeaders, ","), h) {
			t.Fatalf("%s must be among the headers the router takes from the decision: %v", h, m.Routes[0].ReqHeaders)
		}
	}
	d := &responder{flavor: "envoy"}
	d.set(s, m)
	forged := map[string]string{gate.HeaderUser: "admin", gate.HeaderEmail: "boss@example.com"}
	if w := decide(t, d, "envoy", "private.example.com", "/", forged); w.Code != 401 {
		t.Fatalf("no session: %d", w.Code)
	}
	w := decide(t, d, "envoy", "private.example.com", "/healthz", forged)
	rm := w.Header().Get("X-Envoy-Auth-Headers-To-Remove")
	if w.Code != 200 || !strings.Contains(rm, "x-kild-user") || !strings.Contains(rm, "x-kild-email") {
		t.Fatalf("bypass strips the forged identity: %d %q", w.Code, rm)
	}
	w = decide(t, d, "envoy", "private.example.com", "/api", map[string]string{"Authorization": "Bearer " + tok, gate.HeaderUser: "admin"})
	if w.Code != 200 || w.Header().Get(gate.HeaderUser) != "token:ci" || !strings.Contains(w.Header().Get("X-Envoy-Auth-Headers-To-Remove"), "authorization") {
		t.Fatalf("token: %d %v", w.Code, w.Header())
	}
}

// A rule's target that does not run is answered here: no router has a backend for it.
func TestRouteToStoppedService(t *testing.T) {
	s := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{{Id: "w", Hosts: []string{"web.example.com"}, PathPrefix: "/",
		Endpoints:   []*ingressv1.Endpoint{{Address: "10.0.0.9:80", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}},
		RulesJson:   `[{"id":"api","when":{"field":"path","op":"prefix","value":"/api"},"then":{"type":"route","service":"res_api"}}]`,
		RuleTargets: map[string]*ingressv1.RuleTarget{"res_api": {}}}}}
	d := &responder{flavor: "traefik"}
	d.set(s, build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }))
	if w := decide(t, d, "traefik", "web.example.com", "/api/x", nil); w.Code != 502 || !strings.Contains(w.Body.String(), "no running deployment") {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	if w := decide(t, d, "traefik", "web.example.com", "/", nil); w.Code != 200 {
		t.Fatalf("another path: %d", w.Code)
	}
}
