package edge

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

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
