package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/store/sqlite"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
)

func TestSelfHostsSetting(t *testing.T) {
	got := ParseSelfHosts(" cf = https://Kild.Apps.Example.com/ , ts=kild-host.tail1.ts.net., cf=other.example.com, broken, =x, y= ")
	want := []SelfHost{{Via: "cf", Host: "kild.apps.example.com"}, {Via: "ts", Host: "kild-host.tail1.ts.net"}}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseSelfHosts = %+v, want %+v (an exposure keeps its first name; broken entries are left out)", got, want)
	}
	if s := FormatSelfHosts(got); s != "cf=kild.apps.example.com, ts=kild-host.tail1.ts.net" || !slices.Equal(ParseSelfHosts(s), want) {
		t.Errorf("FormatSelfHosts = %q: must read back the same", s)
	}
	if len(ParseSelfHosts("")) != 0 || FormatSelfHosts(nil) != "" {
		t.Errorf("empty must stay empty")
	}
}

// selfComps lists instances; its exposures answer Validate as n/cf does for
// the zone example.com (inside the zone, one level deep).
type selfComps struct {
	Components
	insts []*domain.ComponentInstance
}

func (c selfComps) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return c.insts, nil
}

func (c selfComps) Ingress(id string) (ingressv1connect.IngressServiceClient, error) {
	if id == "cf-down" {
		return nil, errors.New("not running")
	}
	return zoneIngress{}, nil
}

type zoneIngress struct {
	ingressv1connect.IngressServiceClient
}

func (zoneIngress) Validate(_ context.Context, req *connect.Request[ingressv1.ValidateRequest]) (*connect.Response[ingressv1.ValidateResponse], error) {
	d := &componentv1.Diagnostics{}
	for _, rt := range req.Msg.GetSnapshot().GetHttpRoutes() {
		for _, h := range rt.Hosts {
			label, ok := strings.CutSuffix(h, ".example.com")
			switch {
			case !ok:
				d.Errors = append(d.Errors, &componentv1.FieldError{Code: "zone", Message: h + " is outside the zone example.com this tunnel publishes: pick a name ending in .example.com"})
			case strings.Contains(label, ".") && !strings.HasSuffix(label, ".apps"):
				d.Errors = append(d.Errors, &componentv1.FieldError{Code: "depth", Message: h + " is two or more levels below example.com: use one level"})
			}
		}
	}
	return connect.NewResponse(&ingressv1.ValidateResponse{Diagnostics: d}), nil
}

func selfEngine(t *testing.T, insts ...*domain.ComponentInstance) *Engine {
	t.Helper()
	st, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	prev := SelfEndpoint
	SelfEndpoint = func() (string, error) { return "127.0.0.1:41000", nil }
	t.Cleanup(func() { SelfEndpoint = prev })
	if insts == nil {
		insts = []*domain.ComponentInstance{
			{ID: "caddy", Component: "n/caddy", Enabled: true},
			{ID: "cf", Component: "n/cf", Name: "Cloudflare", Enabled: true, Config: json.RawMessage(`{"zone":"example.com","wildcard":"*.apps.example.com"}`)},
			{ID: "ts", Component: "n/ts", Name: "Tailnet", Enabled: true, Config: json.RawMessage(`{"tailnetDomain":"tail1.ts.net"}`)},
			{ID: "cf-off", Component: "n/cf", Name: "Off"},
			{ID: "cf-down", Component: "n/cf", Name: "Down", Enabled: true},
		}
	}
	return &Engine{st: st, cfg: config.NewResolver(config.NewMemStore(), nil), log: slog.New(slog.DiscardHandler), comps: selfComps{insts: insts}}
}

func setSelf(t *testing.T, e *Engine, v string) {
	t.Helper()
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetSelfHosts.Key, v, ""); err != nil {
		t.Fatal(err)
	}
}

// TestSelfRoutes (D138): Kild's own name is one route on the router, TLS
// off, tagged with the exposure and sent to the tunnel door; the guard covers
// it and the exposure gets its copy. A name a service has, a disabled
// exposure, a second exposure with the same name and a door that can't
// listen are left out with why.
func TestSelfRoutes(t *testing.T) {
	e := selfEngine(t)
	setSelf(t, e, "cf=kild.apps.example.com, ts=web.tail1.ts.net, cf-off=kild.off.example.com, cf-down=kild.apps.example.com")
	ctx := context.Background()
	exposures := map[string]bool{"caddy": false, "cf": true, "ts": true, "cf-down": true}
	newTables := func() map[string]*ingressv1.RouteSnapshot {
		return map[string]*ingressv1.RouteSnapshot{"caddy": {HttpRoutes: []*ingressv1.HttpRoute{
			{Id: "res_web:80:x:ts", ResourceId: "res_web", Hosts: []string{"Web.tail1.ts.net"}, Exposure: "ts"},
		}}, "cf": {}, "ts": {}, "cf-down": {}}
	}
	tables := newTables()
	meta := map[string]RouteMeta{"res_web": {Name: "web"}}
	e.addSelfRoutes(ctx, tables, exposures, meta)
	e.guardExposureRoutes(tables, exposures)
	exposeRoutes(tables, exposures)

	var self *ingressv1.HttpRoute
	for _, r := range tables["caddy"].HttpRoutes {
		if strings.HasPrefix(r.Id, "kild:x:") {
			if self != nil {
				t.Fatalf("two routes of Kild's: %s and %s", self.Id, r.Id)
			}
			self = r
		}
	}
	if self == nil || self.Id != SelfRouteID("cf") || !slices.Equal(self.Hosts, []string{"kild.apps.example.com"}) || self.Exposure != "cf" ||
		self.GetTls().GetMode() != ingressv1.TlsMode_TLS_MODE_OFF || !self.Websockets || self.ResourceId != "" ||
		len(self.Endpoints) != 1 || self.Endpoints[0].Address != "127.0.0.1:41000" || self.Endpoints[0].State != ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
		t.Fatalf("Kild's route %v", self)
	}
	var rs []router.Rule
	if err := json.Unmarshal([]byte(self.RulesJson), &rs); err != nil || len(rs) != 1 || rs[0].ID != ExposureGuardID {
		t.Errorf("Kild's route must carry the exposure-only guard: %s (%v)", self.RulesJson, err)
	}
	if got := tables["cf"].HttpRoutes; len(got) != 1 || got[0].Id != SelfRouteID("cf") {
		t.Errorf("the exposure's table %v: want Kild's route copied to it", got)
	}
	for via, want := range map[string]string{"cf": "", "ts": "the service “web”", "cf-off": "disabled or was deleted", "cf-down": "already Kild's name through cf"} {
		if got := e.SelfProblem(via); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("SelfProblem(%s) = %q, want %q", via, got, want)
		}
	}

	// No door: nothing is routed, and every exposure says why with the fix.
	SelfEndpoint = func() (string, error) {
		return "", errors.New("the tunnel door can't listen on 10.9.9.9: kild config set net.publish.kild.bind 127.0.0.1")
	}
	tables = newTables()
	e.addSelfRoutes(ctx, tables, exposures, meta)
	if len(tables["caddy"].HttpRoutes) != 1 || !strings.Contains(e.SelfProblem("cf"), "net.publish.kild.bind") {
		t.Errorf("without a door: routes %v, problem %q", tables["caddy"].HttpRoutes, e.SelfProblem("cf"))
	}

	// Turned off: no route and no stale problem.
	setSelf(t, e, "")
	tables = newTables()
	e.addSelfRoutes(ctx, tables, exposures, meta)
	if len(tables["caddy"].HttpRoutes) != 1 || e.SelfProblem("ts") != "" {
		t.Errorf("turned off: routes %v, problem %q", tables["caddy"].HttpRoutes, e.SelfProblem("ts"))
	}
}

func TestSelfRoutesNeedARouter(t *testing.T) {
	e := selfEngine(t, &domain.ComponentInstance{ID: "cf", Component: "n/cf", Enabled: true})
	setSelf(t, e, "cf=kild.example.com")
	tables := map[string]*ingressv1.RouteSnapshot{"cf": {}}
	e.addSelfRoutes(context.Background(), tables, map[string]bool{"cf": true}, nil)
	if len(tables["cf"].HttpRoutes) != 0 || !strings.Contains(e.SelfProblem("cf"), "No router is set up") {
		t.Errorf("no router: %v, %q", tables, e.SelfProblem("cf"))
	}
	var pe *PublishError
	if err := e.CheckSelf(context.Background(), "cf", "kild.example.com"); !errors.As(err, &pe) || pe.Code != "no_router" {
		t.Errorf("CheckSelf without a router: %v", err)
	}
}

// TestCheckSelf (D138): every refusal says what, why and the fix, and comes
// from the right check.
func TestCheckSelf(t *testing.T) {
	e := selfEngine(t)
	setSelf(t, e, "ts=kild.example.com")
	ctx := context.Background()
	for _, c := range []struct{ via, host, code, says string }{
		{"cf", "kild.apps.example.com", "", ""},
		{"cf", "kild.example.com", "host_taken", "through ts"},
		{"ts", "kild.example.com", "", ""}, // its own current name
		{"cf", "", "host_required", "Type one"},
		{"cf", "*.apps.example.com", "host_wildcard", "single name"},
		{"cf", "10.0.0.1", "host_invalid", "DNS name"},
		{"cf", "kild.example.com:8443", "host_invalid", "port"},
		{"cf", "-kild.example.com", "host_invalid", "letters, digits and dashes"},
		{"cf", "kild_app.example.com", "host_invalid", "letters, digits and dashes"},
		{"nope", "kild.example.com", "publish_via_missing", "not an n/cf or n/ts"},
		{"caddy", "kild.example.com", "publish_via_missing", "not an n/cf or n/ts"},
		{"cf-off", "kild.example.com", "publish_unavailable", "Enable it"},
		{"cf-down", "kild2.example.com", "publish_unavailable", "not running"},
		{"cf", "kild.example.org", "host_zone", "outside the zone"},
		{"cf", "a.b.example.com", "host_depth", "one level"},
	} {
		err := e.CheckSelf(ctx, c.via, c.host)
		var pe *PublishError
		switch {
		case c.code == "" && err != nil:
			t.Errorf("CheckSelf(%s, %s): %v, want it allowed", c.via, c.host, err)
		case c.code != "" && (!errors.As(err, &pe) || pe.Code != c.code || !strings.Contains(pe.Msg, c.says)):
			t.Errorf("CheckSelf(%s, %s) = %v, want %s saying %q", c.via, c.host, err, c.code, c.says)
		}
	}
}
