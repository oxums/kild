package edge

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/store/sqlite"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A workspace value of a router.* setting reaches the route tables when the
// project and environment leave it unset; a project value still wins.
func TestDecorateWorkspaceSettings(t *testing.T) {
	ctx := context.Background()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	s := New(st, cfg, nil, slog.New(slog.DiscardHandler))

	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	meta := map[string]deploy.RouteMeta{}
	var routes []*ingressv1.HttpRoute
	pids := map[string]string{}
	for _, name := range []string{"plain", "override"} {
		p := &domain.Project{WorkspaceID: ws.ID, Name: name}
		must(t, st.CreateProject(ctx, p))
		pids[name] = p.ID
		doc := domain.NewDocument()
		rid := "res_" + name
		doc.Resources[rid] = &domain.Resource{Kind: domain.KindService, Name: name}
		e := &domain.Environment{ProjectID: p.ID, Name: "production"}
		must(t, st.CreateEnvironment(ctx, e, doc))
		must(t, s.SetMaintenance(ctx, st, p.ID, rid, router.Maintenance{Enabled: true}))
		meta[rid] = deploy.RouteMeta{ProjectID: p.ID, EnvironmentID: e.ID, ResourceID: rid, Name: name}
		routes = append(routes, &ingressv1.HttpRoute{Id: rid + ":80", ResourceId: rid, Hosts: []string{name + ".example.com"}})
	}
	wsRef := config.Ref{Scope: config.ScopeWorkspace, ID: ws.ID}
	must(t, cfg.Set(wsRef, SetRetryAfter.Key, 77, "test"))
	must(t, cfg.Set(wsRef, SetAllowTeam.Key, true, "test"))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeProject, ID: pids["override"]}, SetRetryAfter.Key, 88, "test"))

	s.Decorate(ctx, map[string]*ingressv1.RouteSnapshot{"r": {HttpRoutes: routes}}, meta, nil)
	plain, override := routes[0].GetMaintenance(), routes[1].GetMaintenance()
	if plain.GetRetryAfterSeconds() != 77 {
		t.Errorf("workspace retry_after not applied: %d", plain.GetRetryAfterSeconds())
	}
	if !router.ValidBypassSecret(plain.GetBypassSecret()) || plain.GetBypassCookieMaxAgeSeconds() != 12*3600 {
		t.Errorf("workspace allow_team not applied: secret set %v, max-age %d", plain.GetBypassSecret() != "", plain.GetBypassCookieMaxAgeSeconds())
	}
	if override.GetRetryAfterSeconds() != 88 {
		t.Errorf("the project value should win over the workspace's: %d", override.GetRetryAfterSeconds())
	}
}

// A rule that can't run now takes no other rule with it: they may be what
// protects the route. A target that is stopped stays one, without endpoints, and
// a limit that was lowered later switches nothing off.
func TestDecorateKeepsTheOtherRules(t *testing.T) {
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
	doc := domain.NewDocument()
	doc.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "api"}
	doc.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "web", Spec: []byte(`{"config":{"routerRules":[
		{"id":"block","when":{"field":"path","op":"prefix","value":"/admin"},"then":{"type":"block"}},
		{"id":"api","when":{"field":"path","op":"prefix","value":"/api"},"then":{"type":"route","service":"res_api"}},
		{"id":"old","when":{"field":"path","op":"prefix","value":"/old"},"then":{"type":"route","service":"res_deleted"}},
		{"id":"limit","then":{"type":"rate_limit","rate":5,"per":"minute"}}]}}`)}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeProject, ID: p.ID}, SetMaxRules.Key, 1, "test"))

	rt := &ingressv1.HttpRoute{Id: "res_web:80", ResourceId: "res_web", Hosts: []string{"web.example.com"}}
	s.Decorate(ctx, map[string]*ingressv1.RouteSnapshot{"r": {HttpRoutes: []*ingressv1.HttpRoute{rt}}},
		map[string]deploy.RouteMeta{"res_web": {ProjectID: p.ID, EnvironmentID: e.ID, ResourceID: "res_web", Name: "web"}}, nil)
	rs, err := router.Parse([]byte(rt.RulesJson))
	must(t, err)
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	if got := strings.Join(ids, " "); !strings.HasPrefix(got, "block api") || strings.Contains(got, "old") {
		t.Errorf("rules in the table: %q", got)
	}
	if tg := rt.RuleTargets["res_api"]; tg == nil || len(tg.Endpoints) != 0 {
		t.Errorf("the stopped target: %v", tg)
	}
}

// The building page reaches a route only while nothing serves it and a
// deployment is on its way, and only when router.pages.building (or the
// service's buildingPage) allows it. Pages a route cannot serve now stay out
// of the table (each built-in page is ~15 KB).
func TestDecorateBuildingPage(t *testing.T) {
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
	doc := domain.NewDocument()
	spec := map[string]string{
		"pending": `{}`, "serving": `{}`, "idle": `{}`, "optin": `{"config":{"buildingPage":true}}`, "optout": `{"config":{"buildingPage":false}}`,
		"broken": `{}`, "crashed": `{}`, "paused": `{}`,
	}
	for name, sp := range spec {
		doc.Resources["res_"+name] = &domain.Resource{Kind: domain.KindService, Name: name, Spec: []byte(sp)}
	}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))

	run := func() map[string]*ingressv1.RoutePages {
		meta := map[string]deploy.RouteMeta{}
		var routes []*ingressv1.HttpRoute
		for name := range spec {
			rid := "res_" + name
			m := deploy.RouteMeta{ProjectID: p.ID, EnvironmentID: e.ID, ResourceID: rid, Name: name, Pending: domain.DeployBuilding}
			rt := &ingressv1.HttpRoute{Id: rid + ":80", ResourceId: rid, Hosts: []string{name + ".example.com"}}
			switch name {
			case "serving":
				rt.Endpoints = []*ingressv1.Endpoint{{Address: "10.0.0.2:80", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}
			case "idle":
				m.Pending = ""
			case "broken":
				m.Pending, m.Failed = "", true
			case "crashed":
				m.Pending, m.Failed, m.Crashed = "", true, true
			case "paused": // a deploy while paused is held, not building
				m.Paused = true
			}
			meta[rid] = m
			routes = append(routes, rt)
		}
		s.Decorate(ctx, map[string]*ingressv1.RouteSnapshot{"r": {HttpRoutes: routes}}, meta, nil)
		out := map[string]*ingressv1.RoutePages{}
		for _, rt := range routes {
			out[strings.TrimPrefix(strings.TrimSuffix(rt.Id, ":80"), "res_")] = rt.Pages
		}
		return out
	}

	got := run()
	if b := got["pending"].GetBuildingHtml(); !strings.Contains(b, `<h1 id="t">Building</h1>`) || got["pending"].GetBuildingState() != "building" || got["pending"].GetRetryAfterSeconds() != 5 {
		t.Errorf("pending, nothing serving: want the building page, got state %q retry %d", got["pending"].GetBuildingState(), got["pending"].GetRetryAfterSeconds())
	}
	if got["serving"].GetBuildingHtml() != "" {
		t.Error("a route with endpoints passes through: no building page")
	}
	if got["idle"].GetBuildingHtml() != "" || got["idle"].GetDeployingHtml() == "" {
		t.Error("nothing on its way: the starting page, not the building page")
	}
	if b := got["broken"].GetFailedHtml(); !strings.Contains(b, `<h1 id="t">Deploy failed</h1>`) || strings.Contains(b, `id="n"`) || got["broken"].GetBuildingHtml() != "" {
		t.Error("newest deploy failed, nothing serving: the deploy failed page, without a countdown by default")
	}
	if b := got["crashed"].GetFailedHtml(); !strings.Contains(b, `<h1 id="t">Crashed</h1>`) || !strings.Contains(b, `data-retry="30"`) || got["crashed"].GetFailedState() != "crashed" {
		t.Errorf("newest deployment crashed, nothing serving: the crashed page counting down from router.pages.crashed_retry, got state %q", got["crashed"].GetFailedState())
	}
	if b := got["paused"].GetFailedHtml(); !strings.Contains(b, `<h1 id="t">Paused</h1>`) || got["paused"].GetFailedState() != "paused" || got["paused"].GetBuildingHtml() != "" {
		t.Errorf("paused: the paused page and no building page, got state %q", got["paused"].GetFailedState())
	}
	if got["pending"].GetFailedHtml() != "" || got["pending"].GetAllClients() {
		t.Error("no failed page while a deploy is on its way; pages go to browsers only by default")
	}
	if !strings.Contains(got["idle"].GetDeployingHtml(), `<h1 id="t">Starting</h1>`) {
		t.Error("the starting page")
	}
	if got["optout"].GetBuildingHtml() != "" {
		t.Error("buildingPage: false turns it off for the service")
	}
	if got["serving"].GetDeployingHtml() != "" || got["serving"].GetWakingHtml() != "" || got["serving"].GetMaintenanceHtml() != "" || got["serving"].GetUpstreamErrorHtml() == "" {
		t.Error("a serving route carries only the not responding page")
	}

	must(t, cfg.Set(config.Ref{Scope: config.ScopeProject, ID: p.ID}, SetBuildingPage.Key, false, "test"))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeProject, ID: p.ID}, SetBrowsersOnly.Key, false, "test"))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeProject, ID: p.ID}, SetFailedRetry.Key, 60, "test"))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeEnvironment, ID: e.ID}, SetDeployingRetry.Key, 9, "test"))
	got = run()
	if got["pending"].GetBuildingHtml() != "" {
		t.Error("router.pages.building off: no building page")
	}
	if b := got["optin"].GetBuildingHtml(); b == "" || !strings.Contains(b, `data-retry="9"`) || got["optin"].GetRetryAfterSeconds() != 9 {
		t.Error("buildingPage: true wins over the project's setting, with the environment's retry interval")
	}
	if !got["pending"].GetAllClients() {
		t.Error("router.pages.browsers_only off: pages for every client")
	}
	if b := got["broken"].GetFailedHtml(); !strings.Contains(b, `data-retry="60"`) || !strings.Contains(b, `id="n"`) {
		t.Error("router.pages.failed_retry: the deploy failed page counts down")
	}
}

// D373: a sleeping service's visitor gets the service's or project's own Waking
// page, made to load again by itself, and Kild's for the rest: with its text, its
// building page's interval, and always when the wake failed.
func TestWakePage(t *testing.T) {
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
	doc := domain.NewDocument()
	doc.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "web", Spec: []byte(`{}`)}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetDeployingRetry.Key, 7, "test"))
	waking := activator.Page{Text: "Pulling the image of web."}
	if html, retry := s.WakePage(ctx, p.ID, e.ID, "res_web", "web", waking); retry != 7 || !strings.Contains(html, `data-retry="7"`) || !strings.Contains(html, ">Starting</h1>") || !strings.Contains(html, waking.Text) {
		t.Errorf("Kild's page, %d s", retry)
	}
	must(t, s.SetProjectPages(ctx, st, p.ID, router.Pages{Waking: "<h1>{{service}} naps</h1>"}))
	if html, _ := s.WakePage(ctx, p.ID, e.ID, "res_web", "web", waking); html != `<h1>web naps</h1><meta http-equiv="refresh" content="7">` {
		t.Errorf("the project's own: %s", html)
	}
	if html, _ := s.WakePage(ctx, p.ID, e.ID, "res_web", "web", activator.Page{Kind: activator.PageFailed, Text: "No room."}); !strings.Contains(html, "Still asleep") || !strings.Contains(html, "No room.") {
		t.Error("why it failed is not on Kild's page")
	}
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetAutoRetry.Key, false, "test"))
	if html, _ := s.WakePage(ctx, p.ID, e.ID, "res_web", "web", waking); html != "<h1>web naps</h1>" {
		t.Errorf("auto_retry off: %s", html)
	}
}

// A service's own choice wins over the project's; an isolate function traces itself.
func TestTracing(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	s := New(nil, cfg, nil, slog.New(slog.DiscardHandler))
	yes, no := true, false
	c := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: "p"}}
	web := &ingressv1.HttpRoute{}
	if s.tracing(web, ServiceConfig{}, c) != nil || s.tracing(web, ServiceConfig{Tracing: &yes}, c) == nil {
		t.Error("off by default, on when the service says so")
	}
	must(t, cfg.Set(config.Ref{Scope: config.ScopeProject, ID: "p"}, SetTracing.Key, true, "test"))
	if tr := s.tracing(web, ServiceConfig{}, c); tr == nil || tr.SampleRatio != 1 || len(tr.RequestHeaders) != 1 || len(tr.ResponseHeaders) != 3 {
		t.Errorf("the project's setting: %v", tr)
	}
	fn := &ingressv1.HttpRoute{RequestHeaders: map[string]string{deploy.FunctionHeader: "env_1/res_1"}}
	if s.tracing(web, ServiceConfig{Tracing: &no}, c) != nil || s.tracing(fn, ServiceConfig{}, c) != nil || s.tracing(&ingressv1.HttpRoute{CoreStream: true}, ServiceConfig{}, c) != nil {
		t.Error("not for a service that says no, a function or a stream of Kild's own")
	}
}
