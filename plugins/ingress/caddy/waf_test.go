package caddy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	caddyv2 "github.com/caddyserver/caddy/v2"

	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The WAF inside n/caddy (D217): a route in block mode, one in detect-only
// and one without a firewall serve a small attack corpus; the app gets
// clean requests (and bodies) whole, and the access lines name the rules.
func TestWAFServe(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "app:"+string(b))
	}))
	defer app.Close()
	ep := []*ingressv1.Endpoint{{Address: strings.TrimPrefix(app.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	gateOf := func(mode string) string {
		w, _ := json.Marshal(gate.WAFConfig{Mode: mode, Methods: "GET HEAD POST OPTIONS PUT PATCH DELETE"})
		b, _ := json.Marshal(gate.Config{Version: 1, Resource: "res_" + mode, Keys: []gate.Key{gate.NewKey("k1")}, Core: "127.0.0.1:1", Checks: map[string]json.RawMessage{gate.WAFCheck: w}})
		return string(b)
	}
	tls := &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}
	cfg, httpPort, _ := testConfig(t, nil)
	r := startRouter(t, cfg)
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "block", Hosts: []string{"block.localhost"}, Tls: tls, Endpoints: ep, GateJson: gateOf(gate.WAFBlock)},
		{Id: "detect", Hosts: []string{"detect.localhost"}, Tls: tls, Endpoints: ep, GateJson: gateOf(gate.WAFDetect)},
		{Id: "open", Hosts: []string{"open.localhost"}, Tls: tls, Endpoints: ep},
	}}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"block", "detect", "open"} {
		waitReady(t, r, id, 30*time.Second)
	}
	c := &http.Client{Timeout: 10 * time.Second}
	do := func(host, method, path, ctype, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://127.0.0.1:"+itoa(httpPort)+path, strings.NewReader(body))
		req.Host = host + ".localhost"
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0")
		req.Header.Set("Accept", "text/html")
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		return res.StatusCode, string(b)
	}
	corpus := []struct{ name, method, path, ctype, body string }{
		{"sqli in the query", "GET", "/s?q=" + url.QueryEscape("1' OR '1'='1"), "", ""},
		{"xss in the query", "GET", "/s?q=" + url.QueryEscape("<script>alert(1)</script>"), "", ""},
		{"path traversal", "GET", "/files?name=" + url.QueryEscape("../../../../etc/passwd"), "", ""},
		{"sqli in json", "POST", "/api", "application/json", `{"name":"1' OR '1'='1"}`},
		{"command injection in a form", "POST", "/run", "application/x-www-form-urlencoded", "cmd=" + url.QueryEscape(";cat /etc/passwd")},
	}
	for _, a := range corpus {
		if st, _ := do("block", a.method, a.path, a.ctype, a.body); st != 403 {
			t.Errorf("block, %s: %d", a.name, st)
		}
		if st, body := do("detect", a.method, a.path, a.ctype, a.body); st != 200 || !strings.HasPrefix(body, "app:") {
			t.Errorf("detect, %s: %d %q", a.name, st, body)
		}
		if st, _ := do("open", a.method, a.path, a.ctype, a.body); st != 200 {
			t.Errorf("no firewall, %s: %d", a.name, st)
		}
	}
	// Clean requests pass, and a body reaches the app whole.
	if st, body := do("block", "PUT", "/api/items/1", "application/json", `{"name":"Ada Lovelace","qty":2}`); st != 200 || body != `app:{"name":"Ada Lovelace","qty":2}` {
		t.Fatalf("clean PUT: %d %q", st, body)
	}
	// The access lines: gate=waf and the rule ids, blocked or detected.
	var blocked, detected *ingressv1.AccessLogEntry
	for i := 0; i < 60 && (blocked == nil || detected == nil); i++ {
		r.logMu.Lock()
		for _, e := range r.backlog {
			if e.Gate == "waf" && e.RouteId == "block" && strings.HasPrefix(e.RuleId, "waf:") {
				blocked = e
			}
			if e.Gate == "waf" && e.RouteId == "detect" && strings.HasPrefix(e.RuleId, "waf-detect:") {
				detected = e
			}
		}
		r.logMu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	if blocked == nil || blocked.Status != 403 || detected == nil || detected.Status != 200 {
		t.Fatalf("access lines: blocked %v, detected %v", blocked, detected)
	}
	if !strings.Contains(blocked.RuleId, "9") {
		t.Fatalf("rule ids: %q", blocked.RuleId)
	}
}

// A rule set that does not compile fails the reload: Caddy keeps serving
// the previous config (edge case 6 at the router).
func TestWAFProvisionRefusesBadConfig(t *testing.T) {
	h := &gateHandler{Phase: "checks", Config: `{"checks":{"waf":{"paranoia":7}}}`}
	if err := h.Provision(caddyv2.Context{}); err == nil || !strings.Contains(err.Error(), "paranoia") {
		t.Fatalf("bad config: %v", err)
	}
	h = &gateHandler{Phase: "checks", Config: `{"checks":{"waf":{"mode":"detect"}}}`}
	if err := h.Provision(caddyv2.Context{}); err != nil {
		t.Fatal(err)
	}
	if err := (&gateHandler{Phase: "pre", Config: `{"checks":{"waf":{"paranoia":7}}}`}).Provision(caddyv2.Context{}); err != nil {
		t.Fatal("only the checks phase compiles the rule set")
	}
}

// n/caddy declares the firewall; it is the router to use for it.
func TestWAFCapability(t *testing.T) {
	res, err := (&router{}).GetCapabilities(context.Background(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
	if err != nil || !res.Msg.Capabilities.GetWaf() {
		t.Fatalf("n/caddy declares waf: %v %v", res, err)
	}
}
