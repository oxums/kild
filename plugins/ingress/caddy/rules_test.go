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

// Router rules, maintenance and error pages served by the real embedded
// Caddy (plain HTTP on a free port), so the CEL expressions, the replacer
// escaping and the handler order are checked by Caddy itself.
func TestRulesServe(t *testing.T) {
	echo := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private")
			_, _ = io.WriteString(w, name+" path="+r.URL.RequestURI()+" xtest="+r.Header.Get("X-Test"))
		}))
	}
	main, other := echo("main"), echo("other")
	defer main.Close()
	defer other.Close()
	ep := func(s *httptest.Server) []*ingressv1.Endpoint {
		return []*ingressv1.Endpoint{{Address: strings.TrimPrefix(s.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	}
	cfg, httpPort, _ := testConfig(t, nil)
	r := startRouter(t, cfg)
	off := &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}
	rules := `[
	  {"id":"deny-admin","when":{"field":"path","op":"prefix","value":"/admin"},"then":{"type":"block","body":"no {http.request.header.Cookie}"}},
	  {"id":"off","disabled":true,"then":{"type":"block"}},
	  {"id":"old","then":{"type":"redirect","status":301,"pattern":"^/old/(.*)$","location":"/new/$1?from={host}"}},
	  {"id":"health","when":{"field":"path","op":"equals","value":"/healthz"},"then":{"type":"respond","body":"ok","headers":[{"name":"X-R","value":"1"}]}},
	  {"id":"hdr","then":{"type":"headers","headers":[{"where":"request","name":"X-Test","value":"yes"},{"name":"X-Resp","value":"first"}]}},
	  {"id":"hdr2","then":{"type":"headers","headers":[{"name":"X-Resp","value":"second"}]}},
	  {"id":"cache","when":{"field":"path","op":"glob","value":"*.css"},"then":{"type":"cache","cache":{"mode":"set","ttl":60}}},
	  {"id":"rw","when":{"field":"path","op":"prefix","value":"/v1/"},"then":{"type":"rewrite","pattern":"^/v1/(.*)$","path":"/api/$1"}},
	  {"id":"route","when":{"all":[{"field":"header","key":"X-Route","op":"exists"},{"field":"method","op":"in","values":["GET","HEAD"]}]},"then":{"type":"route","service":"res_other"}},
	  {"id":"bot","when":{"any":[{"field":"user_agent","op":"contains","value":"BadBot"},{"field":"ip","op":"cidr","values":["192.0.2.0/24"]}]},"then":{"type":"block","status":429}}
	]`
	page := "<p>{{service}} down {{status}} {{request_id}}</p>"
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "rules", Hosts: []string{"rules.localhost"}, Tls: off, Endpoints: ep(main), RulesJson: rules,
			RuleTargets: map[string]*ingressv1.RuleTarget{"res_other": {Endpoints: ep(other)}}},
		{Id: "maint", Hosts: []string{"maint.localhost"}, Tls: off, Endpoints: ep(main),
			Maintenance: &ingressv1.Maintenance{Active: true, RetryAfterSeconds: 120}, Pages: &ingressv1.RoutePages{MaintenanceHtml: "<h1>Back soon</h1>"}},
		{Id: "bypass", Hosts: []string{"bypass.localhost"}, Tls: off, Endpoints: ep(main),
			Maintenance: &ingressv1.Maintenance{Active: true, BypassCidrs: []string{"127.0.0.1/32", "::1/128"}}},
		{Id: "broken", Hosts: []string{"broken.localhost"}, Tls: off, Pages: &ingressv1.RoutePages{UpstreamErrorHtml: page},
			Endpoints: []*ingressv1.Endpoint{{Address: "127.0.0.1:1", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}},
		{Id: "starting", Hosts: []string{"starting.localhost"}, Tls: off, Pages: &ingressv1.RoutePages{DeployingHtml: "<p>starting</p>"}},
	}}
	if res, err := r.Validate(context.Background(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: snap})); err != nil || len(res.Msg.Diagnostics.GetErrors()) > 0 {
		t.Fatalf("validate: %v %v", err, res.Msg.GetDiagnostics())
	}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "rules", 30*time.Second)
	c := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(host, path string, h map[string]string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+itoa(httpPort)+path, nil)
		req.Host = host
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatalf("GET %s%s: %v", host, path, err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		return res, string(b)
	}

	if res, body := get("rules.localhost", "/admin/x", map[string]string{"Cookie": "secret=1"}); res.StatusCode != 403 || body != "no {http.request.header.Cookie}" {
		t.Errorf("block: %d %q (a body must never expand placeholders)", res.StatusCode, body)
	}
	if res, _ := get("rules.localhost", "/old/a/b", nil); res.StatusCode != 301 || res.Header.Get("Location") != "/new/a/b?from=rules.localhost" {
		t.Errorf("redirect: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if res, body := get("rules.localhost", "/healthz", nil); res.StatusCode != 200 || body != "ok" || res.Header.Get("X-R") != "1" {
		t.Errorf("respond: %d %q %v", res.StatusCode, body, res.Header)
	}
	res, body := get("rules.localhost", "/v1/users?x=1", nil)
	if body != "main path=/api/users?x=1 xtest=yes" {
		t.Errorf("rewrite and request header: %q", body)
	}
	if res.Header.Get("X-Resp") != "first" {
		t.Errorf("response headers: the earlier rule wins, got %q", res.Header.Get("X-Resp"))
	}
	if res, _ := get("rules.localhost", "/site.css", nil); res.Header.Get("Cache-Control") != "public, max-age=60" {
		t.Errorf("cache: %q", res.Header.Get("Cache-Control"))
	}
	if _, body := get("rules.localhost", "/x", map[string]string{"X-Route": "1"}); !strings.HasPrefix(body, "other ") {
		t.Errorf("route: %q", body)
	}
	if res, _ := get("rules.localhost", "/x", map[string]string{"User-Agent": "BadBot/1.0"}); res.StatusCode != 429 {
		t.Errorf("any group: %d", res.StatusCode)
	}
	if _, body := get("rules.localhost", "/x", nil); !strings.HasPrefix(body, "main ") {
		t.Errorf("no match: %q", body)
	}

	if res, body := get("maint.localhost", "/", nil); res.StatusCode != 503 || body != "<h1>Back soon</h1>" || res.Header.Get("Retry-After") != "120" {
		t.Errorf("maintenance: %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, body := get("bypass.localhost", "/", nil); res.StatusCode != 200 || !strings.HasPrefix(body, "main ") {
		t.Errorf("maintenance bypass: %d %q", res.StatusCode, body)
	}
	if res, body := get("broken.localhost", "/", nil); res.StatusCode != 502 || !strings.Contains(body, "down 502 ") || strings.Contains(body, "{{request_id}}") {
		t.Errorf("upstream error page: %d %q", res.StatusCode, body)
	}
	if res, body := get("starting.localhost", "/", nil); res.StatusCode != 503 || body != "<p>starting</p>" {
		t.Errorf("deploying page: %d %q", res.StatusCode, body)
	}
}

func TestRulesRejected(t *testing.T) {
	cfg, _, _ := testConfig(t, nil)
	r := startRouter(t, cfg)
	snap := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "a", Hosts: []string{"a.localhost"}, RulesJson: `[{"id":"c","when":{"field":"country","op":"equals","value":"DE"},"then":{"type":"block"}}]`},
		{Id: "b", Hosts: []string{"b.localhost"}, RulesJson: `[{"id":"r","then":{"type":"route","service":"res_missing"}}]`},
		{Id: "c", Hosts: []string{"c.localhost"}, RulesJson: `[{"id":"h","then":{"type":"headers","headers":[{"where":"request","name":"Host","value":"evil"}]}}]`},
	}}
	res, err := r.Validate(context.Background(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: snap}))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range res.Msg.Diagnostics.GetErrors() {
		got[e.Path] = true
	}
	for _, p := range []string{"/httpRoutes/0/rulesJson", "/httpRoutes/1/rulesJson", "/httpRoutes/2/rulesJson"} {
		if !got[p] {
			t.Errorf("want an error at %s, got %v", p, res.Msg.Diagnostics.GetErrors())
		}
	}
}
