package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
)

// TestClaimRoutes (D126): hosts one label under an exposure's base leave the
// router's TLS route for a TLS-off exposure route that keeps everything else
// (function header, rules, endpoints); custom and deeper hosts stay; a base
// of a disabled exposure claims nothing; running it twice changes nothing.
func TestClaimRoutes(t *testing.T) {
	ep := []*ingressv1.Endpoint{{Address: "10.0.0.2:80"}}
	tables := map[string]*ingressv1.RouteSnapshot{
		"caddy": {HttpRoutes: []*ingressv1.HttpRoute{
			{Id: "res_web:8080", Hosts: []string{"web-ab12.apps.example.com", "shop.example.com", "a.b.apps.example.com"}, DnsTarget: "web-ab12.apps.example.com", Endpoints: ep, RulesJson: `[]`},
			{Id: "res_fn:fn", Hosts: []string{"fn-x1.apps.example.com"}, Endpoints: ep, RequestHeaders: map[string]string{FunctionHeader: "env_1/res_fn"}},
			{Id: "sbx_1:3000", Hosts: []string{"3000-sbx-1.tail1.ts.net"}, Endpoints: ep},
			{Id: "res_old:x:cf", Hosts: []string{"t.apps.example.com"}, Exposure: "cf"}, // a tunnel domain: left alone
			{Id: "res_off:80", Hosts: []string{"x.off.example.com"}},
			{Id: "res_tun:80", Hosts: []string{"tun-ab12.apps.example.com"}, Endpoints: ep},
			{Id: "res_tun:80:x:cf", Hosts: []string{"tun.example.net"}, Exposure: "cf", Endpoints: ep}, // its tunnel domain on the same port
		}},
		"cf": {}, "ts": {},
	}
	exposures := map[string]bool{"cf": true, "ts": true}
	claims := map[string]string{"apps.example.com": "cf", "tail1.ts.net": "ts", "off.example.com": "gone"}
	claimRoutes(tables, exposures, claims)
	claimRoutes(tables, exposures, claims) // idempotent
	byID := map[string]*ingressv1.HttpRoute{}
	for _, r := range tables["caddy"].HttpRoutes {
		if byID[r.Id] != nil {
			t.Fatalf("route %s twice", r.Id)
		}
		byID[r.Id] = r
	}
	web := byID["res_web:8080"]
	if web == nil || !slices.Equal(web.Hosts, []string{"shop.example.com", "a.b.apps.example.com"}) || web.DnsTarget == "" {
		t.Fatalf("router route %v: want the custom and the deeper host kept", web)
	}
	x := byID["res_web:8080:x:cf"]
	if x == nil || !slices.Equal(x.Hosts, []string{"web-ab12.apps.example.com"}) || x.Exposure != "cf" || x.GetTls().GetMode() != ingressv1.TlsMode_TLS_MODE_OFF ||
		x.DnsTarget != "" || len(x.Endpoints) != 1 || x.RulesJson != `[]` {
		t.Fatalf("claimed route %v", x)
	}
	if byID["res_fn:fn"] != nil {
		t.Errorf("the function route kept no host and must go")
	}
	if fn := byID["res_fn:fn:x:cf"]; fn == nil || fn.RequestHeaders[FunctionHeader] != "env_1/res_fn" {
		t.Errorf("claimed function route %v: want the function header kept", fn)
	}
	if s := byID["sbx_1:3000:x:ts"]; s == nil || s.Exposure != "ts" {
		t.Errorf("sandbox port on the tailnet: %v", s)
	}
	if tun := byID["res_tun:80:x:cf"]; tun == nil || !slices.Equal(tun.Hosts, []string{"tun.example.net", "tun-ab12.apps.example.com"}) || byID["res_tun:80"] != nil {
		t.Errorf("a claimed host joins the resource's tunnel route of the same id: %v", tun)
	}
	if byID["res_old:x:cf"] == nil || byID["res_off:80"] == nil || byID["res_off:80:x:gone"] != nil {
		t.Errorf("tunnel routes and hosts of a disabled exposure must stay: %v", byID)
	}
}

func TestClaimOf(t *testing.T) {
	claims := map[string]string{"apps.example.com": "cf"}
	for h, want := range map[string]string{"web.apps.example.com": "cf", "WEB.Apps.Example.com": "cf", "a.b.apps.example.com": "", "apps.example.com": "",
		"*.apps.example.com": "", "web.example.com": ""} {
		if got := claimOf(h, claims); got != want {
			t.Errorf("claimOf(%q) = %q, want %q", h, got, want)
		}
	}
}

// TestGuardExposureRoutes: every exposure route gets the exposure-only rule
// first, once, then the rule that removes the exposure's token, keeping its
// own rules; router routes get none. The guard wants the loopback address and
// the token of the route's own exposure (D140), so a request for a Cloudflare
// name that came through Tailscale's origin front (with ts's token) is refused.
func TestGuardExposureRoutes(t *testing.T) {
	e := &Engine{cfg: config.NewResolver(config.NewMemStore(), nil), log: slog.Default()}
	private := `[{"id":"kild-sandbox-private","then":{"type":"block","status":401}}]`
	tables := map[string]*ingressv1.RouteSnapshot{"caddy": {HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "a:x:cf", Hosts: []string{"a.apps.example.com"}, Exposure: "cf", RulesJson: private},
		{Id: "b:80", Hosts: []string{"b.example.com"}},
	}}}
	e.guardExposureRoutes(tables, map[string]bool{"cf": true})
	e.guardExposureRoutes(tables, map[string]bool{"cf": true})
	var rs []router.Rule
	if err := json.Unmarshal([]byte(tables["caddy"].HttpRoutes[0].RulesJson), &rs); err != nil {
		t.Fatal(err)
	}
	if len(rs) != 3 || rs[0].ID != ExposureGuardID || rs[1].ID != ExposureStripID || rs[2].ID != "kild-sandbox-private" {
		t.Fatalf("rules %+v: want the guard and the strip once, then the route's own", rs)
	}
	g := rs[0]
	if !g.When.Not || len(g.When.All) != 2 || g.Then.Status != 421 || !strings.Contains(g.Then.Body, "net.publish.exposure_sources") {
		t.Fatalf("guard %+v", g)
	}
	if ip := g.When.All[0]; ip.Field != "ip" || ip.Op != "cidr" || !slices.Equal(ip.Values, []string{"127.0.0.1/32", "::1/128"}) {
		t.Errorf("guard address %+v", ip)
	}
	if tok := g.When.All[1]; tok.Field != "header" || tok.Key != router.ExposureHeader || tok.Op != "equals" || tok.Value != ExposureToken(e.cfg, "cf") || tok.Value == ExposureToken(e.cfg, "ts") {
		t.Errorf("guard token %+v: want cf's own token", tok)
	}
	if st := rs[1].Then; st.Type != "headers" || len(st.Headers) != 1 || st.Headers[0].Op != "remove" || st.Headers[0].Name != router.ExposureHeader {
		t.Errorf("strip %+v", st)
	}
	// What the router decides (core/router evaluates rules as the routers do).
	for _, c := range []struct {
		ip, token string
		blocked   bool
	}{{"127.0.0.1", ExposureToken(e.cfg, "cf"), false}, {"127.0.0.1", ExposureToken(e.cfg, "ts"), true}, {"127.0.0.1", "", true}, {"203.0.113.7", ExposureToken(e.cfg, "cf"), true}} {
		res, err := router.Evaluate(rs[:2], router.Request{URL: "http://a.apps.example.com/", IP: c.ip, Headers: map[string]string{router.ExposureHeader: c.token}})
		if err != nil {
			t.Fatal(err)
		}
		if blocked := res.Outcome == "block"; blocked != c.blocked || !blocked && res.RequestHeaders[router.ExposureHeader] != "" {
			t.Errorf("from %s with token %.8s…: %+v, want blocked %v (passed: the token removed)", c.ip, c.token, res, c.blocked)
		}
	}
	if tok := ExposureToken(e.cfg, "cf"); tok != ExposureToken(e.cfg, "cf") || len(tok) != 64 {
		t.Errorf("the token must be stable for an exposure")
	}
	if err := router.Validate(rs, router.Limits{}, router.Caps{}, nil); err != nil {
		t.Errorf("the guard must be a valid rule: %v", err)
	}
	if tables["caddy"].HttpRoutes[1].RulesJson != "" || tables["caddy"].HttpRoutes[1].ExposureToken != "" {
		t.Errorf("router routes get no guard and no exposure token")
	}
	// D142: the router passes the visitor's address on for requests with this token.
	if got := tables["caddy"].HttpRoutes[0].ExposureToken; got != ExposureToken(e.cfg, "cf") {
		t.Errorf("exposure route token %.8s…: want cf's own", got)
	}
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetPassVisitor.Key, false, "test"); err != nil {
		t.Fatal(err)
	}
	off := map[string]*ingressv1.RouteSnapshot{"caddy": {HttpRoutes: []*ingressv1.HttpRoute{{Id: "a:x:cf", Hosts: []string{"a.apps.example.com"}, Exposure: "cf"}}}}
	e.guardExposureRoutes(off, map[string]bool{"cf": true})
	if off["caddy"].HttpRoutes[0].ExposureToken != "" {
		t.Errorf("net.publish.pass_visitor off: the route must carry no token")
	}
}

// TestFunctionRuleTargets: a rule that routes to an isolate function names
// it in FunctionHeader, and the gateway learns the route's hosts.
func TestFunctionRuleTargets(t *testing.T) {
	e := &Engine{}
	tables := map[string]*ingressv1.RouteSnapshot{"caddy": {HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "res_web:8080", Hosts: []string{"Shop.example.com"}, RuleTargets: map[string]*ingressv1.RuleTarget{"res_fn": {}, "res_svc": {}}},
	}}}
	e.functionRuleTargets(tables, map[string][2]string{"res_fn": {FunctionHeader, "env_1/res_fn"}})
	rt := tables["caddy"].HttpRoutes[0].RuleTargets
	if rt["res_fn"].RequestHeaders[FunctionHeader] != "env_1/res_fn" || len(rt["res_svc"].RequestHeaders) != 0 {
		t.Errorf("targets %v", rt)
	}
	if got := e.RuleHosts("res_fn"); !slices.Equal(got, []string{"shop.example.com"}) {
		t.Errorf("RuleHosts = %v", got)
	}
	if e.RuleHosts("res_svc") != nil {
		t.Errorf("a service is no function")
	}
}

func TestCFWildcardBase(t *testing.T) {
	for raw, want := range map[string]string{`{"wildcard":"*.Apps.Example.com."}`: "apps.example.com", `{"wildcard":"apps.example.com"}`: "apps.example.com", `{}`: "", `x`: ""} {
		if got := CFWildcardBase(&domain.ComponentInstance{Component: "n/cf", Config: json.RawMessage(raw)}); got != want {
			t.Errorf("CFWildcardBase(%s) = %q, want %q", raw, got, want)
		}
	}
}

type pubComps struct {
	Components
	insts []*domain.ComponentInstance
}

func (c pubComps) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return c.insts, nil
}
func (c pubComps) Ingress(string) (ingressv1connect.IngressServiceClient, error) {
	return nil, errors.New("not running")
}

// TestPublishTarget (D126): the router, an n/cf with a wildcard and an n/ts
// with its tailnet name make names; an n/cf without a wildcard, a disabled
// one and an unknown via are refused with why; net.publish.sandbox_ports
// overrides net.publish.via for sandboxes only, per project.
func TestPublishTarget(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	e := &Engine{cfg: cfg, comps: pubComps{insts: []*domain.ComponentInstance{
		{ID: "cf", Component: "n/cf", Name: "Cloudflare", Enabled: true, Config: json.RawMessage(`{"zone":"example.com","wildcard":"*.apps.example.com"}`)},
		{ID: "cf-bare", Component: "n/cf", Name: "Bare", Enabled: true, Config: json.RawMessage(`{"zone":"example.com"}`)},
		{ID: "cf-off", Component: "n/cf", Name: "Off", Config: json.RawMessage(`{"wildcard":"*.off.example.com"}`)},
		{ID: "ts", Component: "n/ts", Name: "Tailnet", Enabled: true, Config: json.RawMessage(`{"tailnetDomain":"tail1.ts.net"}`)},
		{ID: "caddy", Component: "n/caddy", Enabled: true},
	}}}
	ctx := context.Background()
	chain := config.Chain{{Scope: config.ScopeInstance}}
	for via, base := range map[string]string{"": "kild.localhost", "router": "kild.localhost", "cf": "apps.example.com", "ts": "tail1.ts.net"} {
		if p, err := e.PublishTarget(ctx, chain, via); err != nil || p.Base != base {
			t.Errorf("PublishTarget(%q) = %+v, %v; want base %s", via, p, err, base)
		}
	}
	var pe *PublishError
	for via, code := range map[string]string{"cf-bare": "publish_unavailable", "cf-off": "publish_unavailable", "nope": "publish_via_missing", "caddy": "publish_via_missing"} {
		if _, err := e.PublishTarget(ctx, chain, via); !errors.As(err, &pe) || pe.Code != code || pe.Msg == "" {
			t.Errorf("PublishTarget(%q): %v, want %s", via, err, code)
		}
	}
	if list, err := e.Publishers(ctx, chain); err != nil || len(list) != 5 || list[0].Via != PublishRouter {
		t.Errorf("publishers %+v %v", list, err)
	}
	if got := e.claims(ctx, e.comps.(pubComps).insts); len(got) != 2 || got["apps.example.com"] != "cf" || got["tail1.ts.net"] != "ts" {
		t.Errorf("claims %v: want the enabled exposures' bases only", got)
	}

	proj := append(chain, config.Ref{Scope: config.ScopeProject, ID: "prj_1"})
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetPublishVia.Key, "cf", ""); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeProject, ID: "prj_1"}, SetPublishSandbox.Key, "ts", ""); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		chain   config.Chain
		surface string
		want    string
	}{{chain, "services", "cf"}, {chain, "sandbox_ports", "cf"}, {proj, "services", "cf"}, {proj, "sandbox_ports", "ts"}} {
		if got := DefaultVia(cfg, c.chain, c.surface); got != c.want {
			t.Errorf("DefaultVia(%v, %s) = %s, want %s", c.chain, c.surface, got, c.want)
		}
	}
}
