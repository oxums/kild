package edge

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/geoip"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/store/sqlite"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Edge case 14 (stage side): without a country database, country rules are
// refused with the setting to set; with one, they are accepted.
func TestGeoIPMissing(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	GeoIPDownloaded = nil
	if ok, why := GeoIPReady(cfg); ok || !strings.Contains(why, "geoip.database.path") || !strings.Contains(why, "kild geoip download") {
		t.Fatalf("no database: %v %q", ok, why)
	}
	missing := filepath.Join(t.TempDir(), "gone.mmdb")
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetGeoIPPath.Key, missing, "test"))
	if ok, why := GeoIPReady(cfg); ok || !strings.Contains(why, missing) {
		t.Fatalf("missing file: %v %q", ok, why)
	}
	db := filepath.Join(t.TempDir(), "c.mmdb")
	must(t, geoip.WriteTestDB(db, "DBIP-Country-Lite", map[netip.Prefix]string{netip.MustParsePrefix("203.0.113.0/24"): "NL"}, 0, time.Now()))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetGeoIPPath.Key, "", "test"))
	GeoIPDownloaded = func(string) string { return db }
	t.Cleanup(func() { GeoIPDownloaded = nil })
	if ok, why := GeoIPReady(cfg); !ok || GeoIPPath(cfg) != db {
		t.Fatalf("downloaded file: %v %q", ok, why)
	}
}

// A service with gate rules gets a gate config with its project's keys, the
// core's address and the settings; its body limit comes from the setting or
// its own config; with the gate flag off its gate rules are left out.
func TestDecorateGate(t *testing.T) {
	ctx := context.Background()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	s := New(st, cfg, nil, slog.New(slog.DiscardHandler))
	key := gate.NewKey("k1")
	var asked []string
	GateBase = func(_ context.Context, pids []string) (string, string, map[string][]gate.Key) {
		asked = append(asked, pids...)
		return "127.0.0.1:4100", "tok", map[string][]gate.Key{pids[0]: {key}}
	}
	t.Cleanup(func() { GateBase = nil })

	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, st.CreateProject(ctx, p))
	rules := []router.Rule{{ID: "limit", Then: router.Action{Type: "rate_limit", Key: "ip", Rate: 10, Per: "minute"}},
		{ID: "hdr", Then: router.Action{Type: "headers", Headers: []router.HeaderOp{{Name: "X-A", Value: "1"}}}}}
	spec := func(extra string) json.RawMessage {
		raw, _ := json.Marshal(rules)
		return json.RawMessage(`{"config":{"routerRules":` + string(raw) + extra + `}}`)
	}
	doc := domain.NewDocument()
	doc.Resources["res_gated"] = &domain.Resource{Kind: domain.KindService, Name: "gated", Spec: spec("")}
	doc.Resources["res_own"] = &domain.Resource{Kind: domain.KindService, Name: "own", Spec: spec(`,"maxBodyBytes":5`)}
	doc.Resources["res_plain"] = &domain.Resource{Kind: domain.KindService, Name: "plain"}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeProject, ID: p.ID}, SetBodyMax.Key, 1000, "test"))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetRateMaxDelay.Key, 0, "test"))

	run := func() map[string]*ingressv1.HttpRoute {
		meta := map[string]deploy.RouteMeta{}
		out := map[string]*ingressv1.HttpRoute{}
		var routes []*ingressv1.HttpRoute
		for _, id := range []string{"res_gated", "res_own", "res_plain"} {
			meta[id] = deploy.RouteMeta{ProjectID: p.ID, EnvironmentID: e.ID, ResourceID: id, Name: id}
			rt := &ingressv1.HttpRoute{Id: id + ":80", ResourceId: id, Hosts: []string{id + ".example.com"}}
			routes = append(routes, rt)
			out[id] = rt
		}
		s.Decorate(ctx, map[string]*ingressv1.RouteSnapshot{"r": {HttpRoutes: routes}}, meta, nil)
		return out
	}
	rts := run()
	c, err := gate.Parse(rts["res_gated"].GateJson)
	must(t, err)
	if c == nil || c.Resource != "res_gated" || c.Project != p.ID || c.Core != "127.0.0.1:4100" || c.Token != "tok" || len(c.Keys) != 1 ||
		c.Clearance != 12*3600 || c.Reserved != "/.kild" || c.Rate.MaxKeys != 100_000 || c.Rate.MaxDelayMs != -1 {
		t.Fatalf("gate config: %+v", c)
	}
	if len(asked) != 1 {
		t.Fatalf("keys asked for %v: one call for every project", asked)
	}
	if rts["res_plain"].GateJson != "" || rts["res_gated"].MaxBodyBytes != 1000 || rts["res_own"].MaxBodyBytes != 5 || rts["res_plain"].MaxBodyBytes != 1000 {
		t.Fatalf("plain gate %q, body limits %d %d %d", rts["res_plain"].GateJson, rts["res_gated"].MaxBodyBytes, rts["res_own"].MaxBodyBytes, rts["res_plain"].MaxBodyBytes)
	}

	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, FlagGate.Key, false, "test"))
	rts = run()
	if rts["res_gated"].GateJson != "" || strings.Contains(rts["res_gated"].RulesJson, "rate_limit") || !strings.Contains(rts["res_gated"].RulesJson, `"headers"`) {
		t.Fatalf("flag off: gate %q rules %s", rts["res_gated"].GateJson, rts["res_gated"].RulesJson)
	}
}

// A TCP address's route (core_stream, D325) keeps only the service's rules
// about who may connect, and none of the router's access, maintenance or
// page work; the same rules guard the path form, which no router sees.
func TestDecorateTCPRoutes(t *testing.T) {
	ctx := context.Background()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	s := New(st, cfg, nil, slog.New(slog.DiscardHandler))
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, st.CreateProject(ctx, p))
	raw, _ := json.Marshal([]router.Rule{
		{ID: "block", When: &router.Cond{Field: "ip", Op: "equals", Value: "203.0.113.1"}, Then: router.Action{Type: "block"}},
		{ID: "limit", Then: router.Action{Type: "rate_limit", Key: "ip", Rate: 10, Per: "minute"}},
		{ID: "hdr", Then: router.Action{Type: "headers", Headers: []router.HeaderOp{{Name: "X-A", Value: "1"}}}},
		{ID: "hello", Then: router.Action{Type: "respond", Body: "hello"}}})
	doc := domain.NewDocument()
	doc.Resources["res_pg"] = &domain.Resource{Kind: domain.KindService, Name: "pg", Spec: json.RawMessage(`{"config":{"routerRules":` + string(raw) + `}}`)}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))
	RegisterGateCheck("access-test", func(context.Context, *ingressv1.HttpRoute, deploy.RouteMeta, *domain.Resource) json.RawMessage { return json.RawMessage(`{}`) })
	t.Cleanup(func() { delete(gateChecks, "access-test") })
	TCPRoutes = func(_ context.Context, tables map[string]*ingressv1.RouteSnapshot, _ map[string]deploy.RouteMeta) {
		tables["r"].HttpRoutes = append(tables["r"].HttpRoutes, &ingressv1.HttpRoute{Id: "tcp:pg-1", ResourceId: "res_pg", Hosts: []string{"pg-1.example.com"}, CoreStream: true})
	}
	t.Cleanup(func() { TCPRoutes = nil })
	m := deploy.RouteMeta{ProjectID: p.ID, EnvironmentID: e.ID, ResourceID: "res_pg", Name: "pg"}
	web := &ingressv1.HttpRoute{Id: "res_pg:80", ResourceId: "res_pg", Hosts: []string{"pg.example.com"}}
	tables := map[string]*ingressv1.RouteSnapshot{"r": {HttpRoutes: []*ingressv1.HttpRoute{web}}}
	s.Decorate(ctx, tables, map[string]deploy.RouteMeta{"res_pg": m}, nil)
	tcp := tables["r"].HttpRoutes[1]
	ids := func(js string) string {
		rs, err := router.Parse([]byte(js))
		must(t, err)
		out := ""
		for _, r := range rs {
			out += r.ID + " "
		}
		return out
	}
	if got := ids(tcp.RulesJson); got != "block limit " {
		t.Errorf("rules on the TCP route: %s", got)
	}
	if got := ids(web.RulesJson); got != "block limit hdr hello " {
		t.Errorf("rules on the web route: %s", got)
	}
	if strings.Contains(tcp.GateJson, "access-test") || !strings.Contains(web.GateJson, "access-test") {
		t.Errorf("checks: %s and %s", tcp.GateJson, web.GateJson)
	}
	rules, g := s.UpgradeGate(ctx, "tcp:pg-1", m, doc.Resources["res_pg"])
	if len(rules) != 2 || g == "" || strings.Contains(g, "access-test") {
		t.Errorf("path form: %d rules, gate %s", len(rules), g)
	}
	if rules, g := s.UpgradeGate(ctx, "tcp:x", m, nil); rules != nil || g != "" {
		t.Error("a service without rules has none")
	}
}
