package share

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

type fixture struct {
	ctx context.Context
	svc *Service
	now time.Time
	in  CreateInput
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: cfg, Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, pr); err != nil {
		t.Fatal(err)
	}
	f := &fixture{ctx: ctx, svc: New(st, cfg, slog.New(slog.DiscardHandler)), now: time.Unix(1_800_000_000, 0).UTC()}
	f.svc.Now = func() time.Time { return f.now }
	f.in = CreateInput{ProjectID: pr.ID, EnvironmentID: "env_1", ResourceID: "res_web", Router: "n1", Base: "apps.example.com", Chain: config.Instance}
	return f
}

func (f *fixture) create(t *testing.T, mod func(*CreateInput)) *Link {
	t.Helper()
	in := f.in
	if mod != nil {
		mod(&in)
	}
	l, err := f.svc.Create(f.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func status(err error) int {
	var p *Problem
	if errors.As(err, &p) {
		return p.Status
	}
	return 0
}

func TestCreateDefaults(t *testing.T) {
	f := newFixture(t)
	l := f.create(t, func(in *CreateInput) { in.Password = "hunter22" })
	if !strings.HasPrefix(l.Host, "share-") || !strings.HasSuffix(l.Host, ".apps.example.com") || l.URL != "https://"+l.Host {
		t.Fatalf("host %q url %q", l.Host, l.URL)
	}
	if !l.ExpiresAt.Equal(f.now.Add(time.Hour)) || !l.HasPassword || l.Version != 1 {
		t.Fatalf("defaults: %+v", l)
	}
	if pw, err := f.svc.Password(f.ctx, l); err != nil || pw != "hunter22" {
		t.Fatalf("password: %q %v", pw, err)
	}
	if v := View(l); v.Password != "" {
		t.Fatal("the view never carries the sealed password")
	}
	for name, mod := range map[string]func(*CreateInput){
		"too long":  func(in *CreateInput) { in.Lifetime = 8 * 24 * time.Hour },
		"too short": func(in *CreateInput) { in.Lifetime = time.Second },
		"no router": func(in *CreateInput) { in.Router = "" },
		"no base":   func(in *CreateInput) { in.Base = "" },
	} {
		in := f.in
		mod(&in)
		if _, err := f.svc.Create(f.ctx, in); status(err) == 0 {
			t.Errorf("%s: want a problem, got %v", name, err)
		}
	}
}

// Edge case 11: a taken host is redrawn; a host the tables already serve is
// never given a second route.
func TestShareHostUnique(t *testing.T) {
	f := newFixture(t)
	var asked []string
	l := f.create(t, func(in *CreateInput) {
		in.Taken = func(_ context.Context, h string) (bool, error) {
			asked = append(asked, h)
			return len(asked) < 3, nil // the first two are taken
		}
	})
	if len(asked) != 3 || l.Host != asked[2] || asked[0] == asked[1] {
		t.Fatalf("redraws: %v, got %q", asked, l.Host)
	}
	if _, err := f.svc.Create(f.ctx, func() CreateInput {
		in := f.in
		in.Taken = func(context.Context, string) (bool, error) { return true, nil }
		return in
	}()); status(err) != 409 {
		t.Fatalf("always taken: 409, got %v", err)
	}
	// The route tables already serve the link's host: no share route.
	tables := map[string]*ingressv1.RouteSnapshot{"n1": {HttpRoutes: []*ingressv1.HttpRoute{{Id: "res_other", ResourceId: "res_other", Hosts: []string{l.Host}}}}}
	f.svc.Routes(f.ctx, tables, map[string]deploy.RouteMeta{"res_web": {}}, nil)
	if n := len(tables["n1"].HttpRoutes); n != 1 {
		t.Fatalf("a host belongs to one service: %d routes", n)
	}
}

// Edge case 12: extend and revoke on the same version: one wins.
func TestShareRace(t *testing.T) {
	for round := range 10 {
		f := newFixture(t)
		l := f.create(t, nil)
		var wg sync.WaitGroup
		var extErr, revErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, extErr = f.svc.Extend(f.ctx, l.ID, time.Hour, l.Version, config.Instance) }()
		go func() { defer wg.Done(); _, revErr = f.svc.Revoke(f.ctx, l.ID, l.Version) }()
		wg.Wait()
		if (extErr == nil) == (revErr == nil) {
			t.Fatalf("round %d: exactly one wins: extend %v, revoke %v", round, extErr, revErr)
		}
		if extErr != nil && status(extErr) != 409 && status(extErr) != 404 {
			t.Fatalf("the losing extend says why: %v", extErr)
		}
		if revErr != nil && status(revErr) != 409 {
			t.Fatalf("the losing revoke is a version conflict: %v", revErr)
		}
	}
	// A stale version is refused with the link as it is now.
	f := newFixture(t)
	l := f.create(t, nil)
	if _, err := f.svc.Extend(f.ctx, l.ID, time.Hour, 0, config.Instance); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.Revoke(f.ctx, l.ID, l.Version)
	var p *Problem
	if !errors.As(err, &p) || p.Status != 409 || p.CurrentLink == nil || p.CurrentLink.Version != 2 {
		t.Fatalf("stale: %v", err)
	}
	if _, err := f.svc.Extend(f.ctx, l.ID, 7*24*time.Hour, 0, config.Instance); status(err) != 422 {
		t.Fatalf("past share.max_lifetime: 422, got %v", err)
	}
}

// Edge case 17: two visitors on the last use: one gets in.
func TestShareUseLimitRace(t *testing.T) {
	f := newFixture(t)
	l := f.create(t, func(in *CreateInput) { in.MaxUses = 2 })
	if _, err := f.svc.Use(f.ctx, l.ID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); _, errs[i] = f.svc.Use(f.ctx, l.ID) }()
	}
	wg.Wait()
	in := 0
	for _, err := range errs {
		switch {
		case err == nil:
			in++
		case status(err) != 410:
			t.Fatalf("refused visitors get 410: %v", err)
		}
	}
	if in != 1 {
		t.Fatalf("one visitor gets the last use, got %d", in)
	}
	got, _ := f.svc.Get(f.ctx, f.svc.st, l.ID)
	if got.Uses != 2 || got.Live(f.now) {
		t.Fatalf("used up: %+v", got)
	}
	// An expired link is not used either.
	l2 := f.create(t, nil)
	f.now = f.now.Add(2 * time.Hour)
	if _, err := f.svc.Use(f.ctx, l2.ID); status(err) != 410 {
		t.Fatalf("expired: 410, got %v", err)
	}
}

// Edge case 13: a link to a sleeping service routes to its activator, which
// wakes it; a link to another port takes that port's route.
func TestShareWakes(t *testing.T) {
	f := newFixture(t)
	main := f.create(t, nil)
	port := f.create(t, func(in *CreateInput) { in.Port = 9000 })
	activator := &ingressv1.Endpoint{Address: "10.0.0.2:7001", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR}
	tables := map[string]*ingressv1.RouteSnapshot{"n1": {HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "res_web:9000", ResourceId: "res_web", Hosts: []string{"x"}, Endpoints: []*ingressv1.Endpoint{{Address: "10.0.0.5:9000"}}},
		{Id: "res_web", ResourceId: "res_web", Hosts: []string{"web.example.com"}, TimeoutMs: 1234, Endpoints: []*ingressv1.Endpoint{activator}},
	}}}
	ups := map[string][]*ingressv1.Endpoint{"res_web": {activator}}
	f.svc.Routes(f.ctx, tables, map[string]deploy.RouteMeta{"res_web": {}}, ups)
	byID := map[string]*ingressv1.HttpRoute{}
	for _, r := range tables["n1"].HttpRoutes {
		byID[r.Id] = r
	}
	m := byID[RoutePrefix+main.ID]
	if m == nil || len(m.Endpoints) != 1 || m.Endpoints[0].State != ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR || m.Hosts[0] != main.Host || m.TimeoutMs != 1234 {
		t.Fatalf("main link: %+v", m)
	}
	p := byID[RoutePrefix+port.ID]
	if p == nil || len(p.Endpoints) != 1 || p.Endpoints[0].Address != "10.0.0.5:9000" {
		t.Fatalf("port link: %+v", p)
	}
	// No route for a service that is not deployed, nor once expired.
	t2 := map[string]*ingressv1.RouteSnapshot{"n1": {}}
	f.svc.Routes(f.ctx, t2, map[string]deploy.RouteMeta{}, ups)
	f.now = f.now.Add(2 * time.Hour)
	f.svc.Routes(f.ctx, t2, map[string]deploy.RouteMeta{"res_web": {}}, ups)
	if len(t2["n1"].HttpRoutes) != 0 {
		t.Fatalf("no route: %+v", t2["n1"].HttpRoutes)
	}
}

func TestShareLimitPerEnvironment(t *testing.T) {
	f := newFixture(t)
	if err := f.svc.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "share.max_per_environment", 2, ""); err != nil {
		t.Fatal(err)
	}
	f.create(t, nil)
	f.create(t, nil)
	if _, err := f.svc.Create(f.ctx, f.in); status(err) != 409 {
		t.Fatalf("over share.max_per_environment: 409, got %v", err)
	}
	other := f.in
	other.EnvironmentID = "env_2"
	if _, err := f.svc.Create(f.ctx, other); err != nil {
		t.Fatalf("another environment has its own count: %v", err)
	}
}

func TestRunCleansUp(t *testing.T) {
	f := newFixture(t)
	l := f.create(t, nil)
	f.now = f.now.Add(26 * time.Hour)
	ctx, cancel := context.WithCancel(f.ctx)
	synced := make(chan struct{}, 4)
	f.svc.Kick() // the fake clock is far from the real one: wake Run by a kick, not a timer
	go f.svc.Run(ctx, func() { synced <- struct{}{} }, time.Millisecond)
	<-synced
	cancel()
	if _, err := f.svc.Get(f.ctx, f.svc.st, l.ID); status(err) != 404 {
		t.Fatalf("a link expired over a day ago is deleted: %v", err)
	}
}
