package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

// layerBuilder is a builder with a made-up cache.
type layerBuilder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	info   *builderv1.CacheInfo
	layers []*builderv1.CacheLayer
	pruned []string
	refuse error
	mu     sync.Mutex // for what a test changes while a call may still run
	hang   bool       // the list never comes
	second *builderv1.CacheInfo
	others []*builderv1.CacheLayer // in the second cache
	policy *builderv1.CachePolicy
}

func (b *layerBuilder) GetCapabilities(context.Context, *connect.Request[builderv1.GetCapabilitiesRequest]) (*connect.Response[builderv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&builderv1.GetCapabilitiesResponse{Capabilities: &builderv1.Capabilities{CacheStore: "/data"}}), nil
}

func (b *layerBuilder) ReadCaches(ctx context.Context, _ *connect.Request[builderv1.ReadCachesRequest], st *connect.ServerStream[builderv1.ReadCachesResponse]) error {
	b.mu.Lock()
	if b.hang {
		b.mu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	defer b.mu.Unlock()
	if err := st.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Info{Info: b.info}}); err != nil {
		return err
	}
	for part := range slices.Chunk(b.layers, 500) {
		if err := st.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Layers{Layers: &builderv1.CacheLayers{Layers: part}}}); err != nil {
			return err
		}
	}
	if b.second == nil {
		return nil
	}
	if err := st.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Info{Info: b.second}}); err != nil {
		return err
	}
	return st.Send(&builderv1.ReadCachesResponse{Part: &builderv1.ReadCachesResponse_Layers{Layers: &builderv1.CacheLayers{Layers: b.others}}})
}

func (b *layerBuilder) PruneCache(_ context.Context, req *connect.Request[builderv1.PruneCacheRequest]) (*connect.Response[builderv1.PruneCacheResponse], error) {
	if b.refuse != nil {
		return nil, b.refuse
	}
	b.policy = req.Msg.Policy
	res := &builderv1.PruneCacheResponse{}
	for _, id := range req.Msg.Ids {
		b.pruned = append(b.pruned, id)
		b.layers = slices.DeleteFunc(b.layers, func(l *builderv1.CacheLayer) bool {
			if l.Id == id {
				res.Deleted, res.FreedBytes = append(res.Deleted, id), res.FreedBytes+l.SizeBytes
			}
			return l.Id == id
		})
	}
	return connect.NewResponse(res), nil
}

type layerWorld struct {
	t                *testing.T
	s                *Server
	st               *countingStore
	b                *layerBuilder
	shop, bank       *domain.Project
	shopEnv, bankEnv *domain.Environment
	now              time.Time
}

func newLayerWorld(t *testing.T) *layerWorld {
	s, st := newInternal(t)
	ctx := t.Context()
	w := &layerWorld{t: t, s: s, st: st, now: time.Now().Truncate(time.Second)}
	w.b = &layerBuilder{info: &builderv1.CacheInfo{Id: "main", Running: true, ReadMs: w.now.UnixMilli(), LimitBytes: 10 << 30}}
	mux := http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(w.b))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.layers.builders = []builderv1connect.BuilderServiceClient{builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL), builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL)}
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setLayersRefresh.Key, 0, ""))
	project := func(name, svc string) (*domain.Project, *domain.Environment) {
		ws := &domain.Workspace{Name: name + " team"}
		must(t, st.CreateWorkspace(ctx, ws, ""))
		p := &domain.Project{WorkspaceID: ws.ID, Name: name}
		must(t, st.CreateProject(ctx, p))
		doc := domain.NewDocument()
		doc.Resources["res_"+svc] = &domain.Resource{Kind: domain.KindService, Name: svc}
		e := &domain.Environment{ProjectID: p.ID, Name: "production"}
		must(t, st.CreateEnvironment(ctx, e, doc))
		return p, e
	}
	w.shop, w.shopEnv = project("shop", "web")
	w.bank, w.bankEnv = project("secretbank", "vault")
	return w
}

// as is a person with a role in shop; "" for an admin of the server.
func (w *layerWorld) as(role domain.ProjectRole) context.Context {
	u := &domain.User{Email: strings.ToLower(domain.NewID("u")) + "@example.com", Name: "u", Role: domain.InstanceUser}
	if role == "" {
		u.Role = domain.InstanceAdmin
	}
	must(w.t, w.st.CreateUser(w.t.Context(), u))
	if role != "" {
		must(w.t, w.st.PutMembership(w.t.Context(), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: w.shop.ID, UserID: u.ID, Role: string(role)}))
	}
	return context.WithValue(w.t.Context(), principalKey{}, &auth.Principal{User: u})
}

func (w *layerWorld) add(id string, size int64, unused time.Duration, desc string, parents []string, owners ...string) {
	l := &builderv1.CacheLayer{Id: id, Parents: parents, SizeBytes: size, CreatedMs: w.now.Add(-unused - time.Hour).UnixMilli(), LastUsedMs: w.now.Add(-unused).UnixMilli(), Type: "regular", Description: desc}
	for _, o := range owners {
		l.UsedBy = append(l.UsedBy, &builderv1.CacheUse{Owner: o, BuildId: "dep_" + id + ".lim_1", AtMs: l.LastUsedMs})
	}
	w.b.layers = append(w.b.layers, l)
}

func (w *layerWorld) fill() {
	web, vault := string(layers.NewOwner(w.shop.ID, w.shopEnv.ID, "res_web", false)), string(layers.NewOwner(w.bank.ID, w.bankEnv.ID, "res_vault", false))
	run := "mount / from exec /bin/sh -c "
	w.add("base", 100, time.Hour, "pulled from docker.io/library/node:24@sha256:1", nil, web, vault)
	w.add("deps", 50, 40*24*time.Hour, run+"npm ci", []string{"base"}, web)
	w.add("app", 20, 40*24*time.Hour, run+"npm run build", []string{"deps"}, web)
	w.add("vault", 500, 50*24*time.Hour, run+"build --top-secret", []string{"base"}, vault)
	w.add("nobody", 7, 60*24*time.Hour, run+"unknown-command", nil)
}

const dayH = int64(24)

func hours(n int64) *int64 { return &n }

// What a person may not see is only a number: no name, no id, no command.
func TestLayerMapHidesOthers(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	m, err := w.s.layerMap(w.as(domain.ProjectViewer), "")
	must(t, err)
	raw, _ := json.Marshal(m)
	for _, secret := range []string{"secretbank", w.bank.ID, w.bankEnv.ID, "vault", "top-secret", "unknown-command"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("%q is in the answer: %s", secret, raw)
		}
	}
	var got []string
	for _, g := range m.Groups {
		got = append(got, fmt.Sprintf("%s %d %d", g.Name, g.Bytes, g.Layers))
	}
	if want := []string{"shop 70 2", "Shared between services 100 1", "Other projects 507 2"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if m.Bytes != 677 || m.Admin || len(m.Caches) != 1 || m.Caches[0].Layers != 5 {
		t.Errorf("%+v", m)
	}
	if l := m.Groups[1].Top[0]; !l.Others || len(l.Users) != 1 || l.Users[0].Service != "web" || l.Users[0].DeploymentID != "dep_base" || l.Label != "node:24" {
		t.Errorf("shared %+v", l)
	}
	if _, err := w.s.layerDetail(w.as(domain.ProjectDeployer), "server:main", "vault"); err != errLayerGone {
		t.Errorf("another project's layer: %v", err)
	}
	if _, err := w.s.layerMap(w.as(domain.ProjectOwner), w.bank.ID); err == nil {
		t.Error("another project's map")
	}

	m, err = w.s.layerMap(w.as(""), "")
	must(t, err)
	if len(m.Groups) != 3 || m.Groups[0].Name != "secretbank" || m.Groups[2].Layers != 2 || !m.Admin {
		t.Errorf("an admin sees all: %+v", m.Groups)
	}
	m, err = w.s.layerMap(w.as(""), w.shop.ID)
	must(t, err)
	if len(m.Groups) != 1 || m.Groups[0].Name != "web" || m.Groups[0].Bytes != 170 {
		t.Errorf("one project, by service: %+v", m.Groups)
	}
}

func TestLayerCleanup(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	dev, viewer, admin := w.as(domain.ProjectDeployer), w.as(domain.ProjectViewer), w.as("")
	all := LayerSelection{UnusedHours: hours(0)}
	month := LayerSelection{UnusedHours: hours(30 * dayH)}

	p, err := w.s.previewCleanup(viewer, month)
	must(t, err)
	if p.Token != "" || p.Layers != 0 || len(p.Stays) != 1 || p.Stays[0].Why != "rights" || p.Stays[0].Layers != 2 {
		t.Errorf("a viewer deletes: %+v", p)
	}
	p, err = w.s.previewCleanup(dev, all)
	must(t, err)
	if p.Layers != 2 || p.Bytes != 70 || p.Confirm != "" || p.Items[0].ID != "deps" {
		t.Errorf("a developer deletes what is only theirs: %+v", p)
	}
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), "top-secret") || strings.Contains(string(raw), "secretbank") {
		t.Errorf("others' layers: %s", raw)
	}
	// Somebody else's token, and one that is unknown.
	if _, err := w.s.runCleanup(admin, p.Token, "", nil); err == nil {
		t.Error("another person's preview was run")
	}
	// A build uses one of them before the clean-up starts.
	w.b.layers[1].LastUsedMs = w.now.UnixMilli()
	got, err := w.s.runCleanup(dev, p.Token, "", nil)
	must(t, err)
	if got.Deleted != 1 || got.Kept != 1 || got.FreedBytes != 20 || !slices.Equal(w.b.pruned, []string{"app"}) {
		t.Errorf("%+v, pruned %v", got, w.b.pruned)
	}
	if _, err := w.s.runCleanup(dev, p.Token, "", nil); err == nil {
		t.Error("a preview was run twice")
	}

	// Everything asks for words.
	p, err = w.s.previewCleanup(admin, all)
	must(t, err)
	if p.Layers != 4 || p.Confirm != confirmAll {
		t.Errorf("everything: %+v", p)
	}
	if _, err := w.s.runCleanup(admin, p.Token, "yes", nil); err == nil {
		t.Error("deleted everything without the words")
	}
	// A pin made after the preview wins.
	must(t, w.s.keepStep(admin, w.shop.ID, "res_web", "npm ci", "always", 0))
	got, err = w.s.runCleanup(admin, p.Token, confirmAll, nil)
	must(t, err)
	if got.Deleted != 2 || got.Kept != 2 || slices.Contains(w.b.pruned, "deps") || slices.Contains(w.b.pruned, "base") {
		t.Errorf("%+v, pruned %v", got, w.b.pruned)
	}
	if run := w.s.layers.run; run == nil || run.Running || run.Done != 2 || run.EndedAt == "" {
		t.Errorf("progress %+v", run)
	}
	// One layer with a pin on it says why it stays.
	p, err = w.s.previewCleanup(admin, LayerSelection{Layers: []LayerRef{{"server:main", "deps"}}})
	must(t, err)
	if p.Layers != 0 || p.Stays[0].Why != layers.StayRule || p.Stays[0].Label != "npm ci" {
		t.Errorf("%+v", p)
	}
	d, err := w.s.layerDetail(admin, "server:main", "deps")
	must(t, err)
	if d.MayDelete || d.Rule != "Pinned" || d.RuleAt != w.shop.ID || len(d.Below) != 1 {
		t.Errorf("%+v", d)
	}
	// BuildKit fails half way: the reason is there and nothing is claimed.
	must(t, w.s.keepStep(admin, w.shop.ID, "res_web", "npm ci", "default", 0))
	w.b.refuse = connect.NewError(connect.CodeUnavailable, fmt.Errorf("the disk is gone"))
	p, err = w.s.previewCleanup(dev, all)
	must(t, err)
	got, err = w.s.runCleanup(dev, p.Token, "", nil)
	must(t, err)
	if got.Deleted != 0 || len(got.Errors) != 1 || got.Errors[0] != "the disk is gone" {
		t.Errorf("%+v", got)
	}
	for _, bad := range []LayerSelection{{}, {Kinds: map[string]int64{"x": 1}}, {Kinds: map[string]int64{"deps": -2}}} {
		if _, err := w.s.previewCleanup(admin, bad); err == nil {
			t.Errorf("%+v was taken", bad)
		}
	}
	// By kind, and -1 keeps.
	w.b.refuse = nil
	p, err = w.s.previewCleanup(admin, LayerSelection{Kinds: map[string]int64{"deps": 0, "base": -1}})
	must(t, err)
	if p.Layers != 1 || p.Items[0].Kind != layers.Deps {
		t.Errorf("%+v", p)
	}
}

func TestLayersOfAnOutsideBuildKit(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	w.b.info.Outside = true
	admin := w.as("")
	p, err := w.s.previewCleanup(admin, LayerSelection{UnusedHours: hours(0)})
	must(t, err)
	if p.Token != "" || p.Stays[0].Why != "outside" || p.Stays[0].Layers != 5 {
		t.Errorf("%+v", p)
	}
	d, err := w.s.layerDetail(admin, "server:main", "nobody")
	must(t, err)
	if d.MayDelete || !strings.Contains(d.WhyNot, "buildctl prune") || d.Layer.GoesAt != "" || !strings.Contains(d.Rule, "own rules") {
		t.Errorf("%+v", d)
	}
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setCachePruneMaxAge.Key, 1000, ""))
	w.s.sweepLayers(t.Context(), true)
	if len(w.b.pruned) != 0 {
		t.Errorf("the rules deleted %v", w.b.pruned)
	}
}

func TestLayerSweep(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	w.b.info.Busy = true
	if w.s.sweepLayers(t.Context(), false) || len(w.b.pruned) != 0 {
		t.Error("while a build runs it waits, and says so")
	}
	// A cache of builds with limits: its BuildKit ended with the build.
	w.b.info.Busy, w.b.info.Running = false, false
	// The bank keeps its layers longer than the server does.
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: w.bank.ID}, setLayerRules.Key, json.RawMessage(`[{"id":"a","hours":8760}]`), ""))
	if !w.s.sweepLayers(t.Context(), false) || len(w.b.policy.GetRules()) == 0 {
		t.Error("BuildKit is started with the rules of now")
	}
	if want := []string{"nobody", "app", "deps"}; !slices.Equal(w.b.pruned, want) {
		t.Errorf("pruned %v, want %v", w.b.pruned, want)
	}
	if run := w.s.layers.run; !run.Rules || run.FreedBytes != 77 {
		t.Errorf("%+v", run)
	}
}

func TestLayerRules(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	dev, owner, admin := w.as(domain.ProjectDeployer), w.as(domain.ProjectOwner), w.as("")
	rules := func(rs ...layers.Rule) *[]layers.Rule { return &rs }
	never := layers.Rule{ID: "a", Never: true, Kind: layers.Deps}
	for name, c := range map[string]struct {
		ctx context.Context
		b   LayerRulesChange
	}{
		"a developer":     {dev, LayerRulesChange{ProjectID: w.shop.ID, Rules: rules(never)}},
		"another project": {owner, LayerRulesChange{ProjectID: w.bank.ID, Rules: rules(never)}},
		"the server":      {owner, LayerRulesChange{Rules: rules(never)}},
		"names another":   {owner, LayerRulesChange{ProjectID: w.shop.ID, Rules: rules(layers.Rule{ID: "a", Never: true, Project: w.bank.ID})}},
		"wrong":           {admin, LayerRulesChange{Rules: rules(layers.Rule{ID: "a"})}},
		"the total":       {owner, LayerRulesChange{ProjectID: w.shop.ID, MaxBytes: hours(5)}},
	} {
		if err := w.s.saveRules(c.ctx, &c.b); err == nil {
			t.Errorf("%s: saved", name)
		}
	}
	must(t, w.s.saveRules(owner, &LayerRulesChange{ProjectID: w.shop.ID, Rules: rules(never), Limits: &map[string]int64{"app": 5}}))
	v, err := w.s.rulesView(dev, w.shop.ID)
	must(t, err)
	if len(v.Rules) != 1 || v.Limits["app"] != 5 || v.Editable || v.MaxAgeMs != 30*24*3600*1000 || v.BuilderBytes != 10<<30 {
		t.Errorf("%+v", v)
	}
	p, err := w.s.layerPolicy(t.Context(), w.s.cfg)
	must(t, err)
	if len(p.Rules) != 1 || p.Rules[0].Project != w.shop.ID || p.Limits[0] != (layers.Limit{Project: w.shop.ID, Kind: layers.App, Bytes: 5}) || p.MaxBytes != -1 {
		t.Errorf("%+v", p)
	}
	// Another age in a project is a rule behind all others.
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: w.bank.ID}, setCachePruneMaxAge.Key, "90d", ""))
	p, err = w.s.layerPolicy(t.Context(), w.s.cfg)
	must(t, err)
	if last := p.Rules[len(p.Rules)-1]; last.Project != w.bank.ID || last.Hours != 90*dayH || !last.Rest {
		t.Errorf("%+v", last)
	}

	// What it would delete, and the words for everything.
	e, err := w.s.rulesEffect(admin, &LayerRulesChange{})
	must(t, err)
	if e.Layers != 2 || e.Bytes != 27 { // app over its limit, nobody's too old; deps is kept, and the bank has 90 days
		t.Errorf("%+v", e)
	}
	must(t, w.s.saveRules(owner, &LayerRulesChange{ProjectID: w.shop.ID, Rules: rules()}))
	total := LayerRulesChange{Rules: rules(layers.Rule{ID: "z", Hours: 1}), MaxBytes: hours(1)}
	w.b.layers[0].LastUsedMs -= 7_200_000
	if err := w.s.saveRules(admin, &total); err == nil || !strings.Contains(problemText(err), confirmAll) {
		t.Errorf("everything: %v", err)
	}
	if got, _ := w.s.rulesAt(w.s.cfg, rulesRef("")); len(got) != 0 {
		t.Error("refused rules were saved")
	}
	total.Confirm = confirmAll
	must(t, w.s.saveRules(admin, &total))
	if v, err = w.s.rulesView(owner, ""); err != nil || len(v.Rules) != 1 || v.Editable {
		t.Errorf("%+v %v", v, err)
	}
	// A rule of the server that names a project is not for everybody's eyes.
	must(t, w.s.saveRules(admin, &LayerRulesChange{Rules: rules(layers.Rule{ID: "z", Never: true, Project: w.bank.ID})}))
	if v, _ = w.s.rulesView(owner, ""); len(v.Rules) != 0 {
		t.Errorf("%+v", v.Rules)
	}
}

func TestLayerBuildSeam(t *testing.T) {
	w := newLayerWorld(t)
	req := &builderv1.BuildRequest{}
	w.s.layerBuild(t.Context(), w.shop.ID, w.shopEnv.ID, "res_web", req)()
	if req.CacheOwner != w.shop.ID+"/"+w.shopEnv.ID+"/res_web" {
		t.Error(req.CacheOwner)
	}
	rs := req.CachePolicy.GetRules()
	if len(rs) != 5 || rs[0].KeepSeconds != 30*24*3600 || rs[3].MaxUsedBytes != -1 || rs[4].MaxUsedBytes < 1<<50 || rs[4].MinFreeBytes != 1<<30 {
		t.Errorf("%v", rs)
	}
	w.s.layerBuild(t.Context(), "", "", "", req)() // Kild's own compilers
}

func (w *layerWorld) built(n int, commit string, changed []string, steps ...deploy.BuildStep) {
	w.s.cache.stats = append(w.s.cache.stats, deploy.BuildStats{DeploymentID: fmt.Sprintf("dep_%d", n), EnvironmentID: w.shopEnv.ID, ProjectID: w.shop.ID, ResourceID: "res_web", Steps: len(steps), StepList: steps,
		Started: w.now.Add(time.Duration(n) * time.Minute), Duration: time.Minute, Architecture: "amd64", Commit: commit, Changed: changed, ChangedTotal: len(changed), ChangedKnown: changed != nil})
}

func TestServiceSteps(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	const from, lock, ci, copyAll, make = "[1/5] FROM docker.io/library/node:24@sha256:1", "[2/5] COPY package.json bun.lock ./", "[3/5] RUN --mount=type=cache,target=/root/.npm npm ci", "[4/5] COPY . .", "[5/5] RUN npm run build"
	step := func(name string, ms int64) deploy.BuildStep {
		return deploy.BuildStep{Name: name, Cached: ms == 0, Ms: ms}
	}
	w.built(1, "a", nil, step(from, 1000), step(lock, 10), step(ci, 60000), step(copyAll, 10), step(make, 30000))
	w.built(2, "b", []string{"src/a.ts", "README.md"}, step(from, 0), step(lock, 0), step(ci, 0), step(copyAll, 20), step(make, 31000))
	w.built(3, "c", []string{"package.json", "src/a.ts"}, step(from, 0), step(lock, 15), step(ci, 61000), step(copyAll, 12), step(make, 32000))
	v, err := w.s.serviceSteps(w.as(domain.ProjectOwner), w.shop.ID, "res_web", "", "", 24)
	must(t, err)
	var rows []string
	for _, r := range v.Steps {
		rows = append(rows, fmt.Sprintf("%s %s %d %s", r.Kind, r.Label, r.Bytes, strings.Join(r.Cells, ",")))
	}
	want := []string{
		"base node:24 100 ran,reused,reused",
		"app COPY package.json bun.lock ./ 0 ran,reused,ran",
		"deps npm ci 50 ran,reused,ran",
		"folder root/.npm 0 ",
		"app COPY . . 0 ran,ran,ran",
		"app npm run build 20 ran,ran,ran",
	}
	if !slices.Equal(rows, want) {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if b := v.Broke; b == nil || b.Row != 1 || b.Why != "files" || !slices.Equal(b.Files, []string{"package.json"}) || b.Total != 1 || b.ExtraMs != 93027 || b.Commit != "c" {
		t.Errorf("broke %+v", v.Broke)
	}
	if v.SavedMs != 1000+61000+15+1000 || v.Bytes != 170 || !v.MayKeep || v.Architecture != "amd64" || len(v.Builds) != 3 || v.Builds[0].DeploymentID != "dep_1" {
		t.Errorf("%+v", v)
	}
	if r := v.Steps[2]; r.Keep != "default" || r.DefaultHours != 30*dayH || r.TookMs != 61000 {
		t.Errorf("keep %+v", r)
	}
	must(t, w.s.keepStep(w.as(""), w.shop.ID, "res_web", "npm ci", "hours", 48))
	v, err = w.s.serviceSteps(w.as(domain.ProjectViewer), w.shop.ID, "res_web", "", "", 1)
	must(t, err)
	if r := v.Steps[2]; r.Keep != "hours" || r.Hours != 48 || r.DefaultHours != 30*dayH || len(r.Cells) != 1 || v.MayKeep {
		t.Errorf("keep %+v", r)
	}
	// Nothing changed, and a step ran again: its layer was gone. A new command. Text files alone.
	w.built(4, "c", []string{}, step(from, 0), step(lock, 0), step(ci, 0), step(copyAll, 0), step(make, 100))
	v, _ = w.s.serviceSteps(w.as(domain.ProjectOwner), w.shop.ID, "res_web", "", "", 24)
	if v.Broke == nil || v.Broke.Why != "gone" {
		t.Errorf("%+v", v.Broke)
	}
	w.built(5, "d", []string{"docs/a.md"}, step(from, 0), step(lock, 0), step(ci, 0), step(copyAll, 1), step("[5/5] RUN npm run build:prod", 100))
	v, _ = w.s.serviceSteps(w.as(domain.ProjectDeployer), w.shop.ID, "res_web", "", "", 24)
	if v.Broke == nil || v.Broke.Why != "files" || !strings.Contains(v.Tip, ".dockerignore") {
		t.Errorf("%+v %q", v.Broke, v.Tip)
	}
	list, err := w.s.layerServices(w.as(domain.ProjectEditor))
	must(t, err)
	if len(list) != 1 || list[0].Service != "web" || list[0].Builds != 5 || list[0].Bytes != 170 {
		t.Errorf("%+v", list)
	}
}

func TestCopies(t *testing.T) {
	changed := []string{"package.json", "src/a.ts", "src/deep/b.ts", "packages/x/package.json"}
	for cmd, want := range map[string]string{
		"COPY . .":                              "package.json src/a.ts src/deep/b.ts packages/x/package.json",
		"COPY package.json bun.lock ./":         "package.json",
		"COPY --chown=node:node ./src /app/src": "src/a.ts src/deep/b.ts",
		"COPY --from=build /app/dist ./":        "",
		"COPY packages/*/package.json ./":       "packages/x/package.json",
		"copy package.json, bun.lock":           "package.json",
		`ADD ["src", "/app"]`:                   "src/a.ts src/deep/b.ts",
		"COPY other/ ./":                        "",
		"npm ci":                                "",
	} {
		if got := strings.Join(copies(cmd, changed), " "); got != want {
			t.Errorf("%s: %q, want %q", cmd, got, want)
		}
	}
}

// 20,000 layers of 50 projects: few queries, a small answer, no long wait.
func TestLayerMapLarge(t *testing.T) {
	w := newLayerWorld(t)
	web := string(layers.NewOwner(w.shop.ID, w.shopEnv.ID, "res_web", false))
	for i := range 20_000 {
		var parents []string
		if i%8 != 0 {
			parents = []string{fmt.Sprint("l", i-1)}
		}
		w.add(fmt.Sprint("l", i), int64(i), time.Duration(i%2000)*time.Hour, "mount / from exec /bin/sh -c npm ci "+fmt.Sprint(i%300), parents, web)
	}
	admin := w.as("")
	before, start := w.st.reads(), time.Now()
	m, err := w.s.layerMap(admin, "")
	must(t, err)
	took := time.Since(start)
	if n := w.st.reads() - before; n > 4 {
		t.Errorf("%d queries", n)
	}
	raw, _ := json.Marshal(m)
	if len(raw) > 200_000 || m.Layers != 20_000 || took > 10*time.Second {
		t.Errorf("%d bytes, %d layers, %s", len(raw), m.Layers, took)
	}
	n, bytes := 0, int64(0)
	for _, g := range m.Groups {
		n += len(g.Top)
		for _, l := range g.Top {
			bytes += l.Bytes
		}
		for _, r := range g.Rest {
			n, bytes = n+r.Layers, bytes+r.Bytes
		}
	}
	if n != 20_000 || bytes != m.Bytes {
		t.Errorf("%d layers and %d bytes add up to %d and %d", m.Layers, m.Bytes, n, bytes)
	}
	p, err := w.s.previewCleanup(admin, LayerSelection{UnusedHours: hours(1000)})
	must(t, err)
	got, err := w.s.runCleanup(admin, p.Token, p.Confirm, nil)
	must(t, err)
	if got.Deleted != p.Layers || got.Deleted == 0 {
		t.Errorf("%d of %d", got.Deleted, p.Layers)
	}
	t.Logf("map %s, %d bytes", took, len(raw))
}

// A pinned layer does not turn "everything" into a small clean-up.
func TestWordsWhenOnlyAPinStays(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	admin := w.as("")
	// Every other layer is over its age already: a pin makes that no worse, and asks for no words.
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setCachePruneMaxAge.Key, "1h", ""))
	if e, err := w.s.rulesEffect(admin, &LayerRulesChange{Rules: &[]layers.Rule{{ID: "a", Never: true, Kind: layers.Deps}}}); err != nil || e.Layers != 3 || e.Confirm != "" {
		t.Errorf("a rule that only keeps: %+v %v", e, err)
	}
	must(t, w.s.keepStep(admin, w.shop.ID, "res_web", "npm run build", "always", 0))
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setCachePruneMaxAge.Key, "365d", ""))
	p, err := w.s.previewCleanup(admin, LayerSelection{UnusedHours: hours(0)})
	must(t, err)
	if p.Layers != 2 || p.Confirm != confirmAll {
		t.Errorf("%+v", p)
	}
	e, err := w.s.rulesEffect(admin, &LayerRulesChange{MaxAgeMs: hours(1)})
	must(t, err)
	if e.Layers != 2 || e.Confirm != confirmAll {
		t.Errorf("rules: %+v", e)
	}
	if p, err = w.s.previewCleanup(admin, LayerSelection{UnusedHours: hours(55 * dayH)}); err != nil || p.Layers != 1 || p.Confirm != "" {
		t.Errorf("one old layer: %+v %v", p, err)
	}
}

// Numbers and rules are answers too: none about what a person may not see.
func TestLayersSayNothingOfOthers(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: w.bank.ID}, setLayerRules.Key, json.RawMessage(`[{"id":"v","never":true,"service":"res_vault","kind":"app"},{"id":"a","kind":"base","hours":7777}]`), ""))
	dev := w.as(domain.ProjectDeployer)
	d, err := w.s.layerDetail(dev, "server:main", "base")
	must(t, err)
	if d.RuleAt != "" || strings.Contains(d.Rule, "324") {
		t.Errorf("%q of %q", d.Rule, d.RuleAt)
	}
	p, err := w.s.previewCleanup(dev, LayerSelection{Kinds: map[string]int64{"app": 0}})
	must(t, err)
	if len(p.Stays) != 0 {
		t.Errorf("a hidden layer that a rule keeps: %+v", p.Stays)
	}
	for q, want := range map[string]int{"": 2, "?q=build+--top-secret": 0, "?serviceId=res_vault": 0, "?kind=app": 0, "?unusedHours=1": 0} {
		r := httptest.NewRequest(http.MethodGet, "/v1/cache/layers"+q, nil)
		rec := httptest.NewRecorder()
		w.s.mux.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), principalKey{}, principalFrom(dev))))
		var page LayerPage
		must(t, json.Unmarshal(rec.Body.Bytes(), &page))
		if rec.Code != http.StatusOK || page.Hidden != want {
			t.Errorf("%q: %d, hidden %d, want %d", q, rec.Code, page.Hidden, want)
		}
	}
}

func TestPinsAtTheSameMoment(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	owner := w.as(domain.ProjectOwner)
	var steps []deploy.BuildStep
	for i := range 12 {
		steps = append(steps, deploy.BuildStep{Name: fmt.Sprintf("[%d/12] RUN step %d", i+1, i)})
	}
	w.built(1, "a", nil, steps...)
	var wg sync.WaitGroup
	for i := range steps {
		wg.Go(func() {
			if err := w.s.keepStep(owner, w.shop.ID, "res_web", fmt.Sprint("step ", i), "always", 0); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if rules, _ := w.s.rulesAt(w.s.cfg, rulesRef(w.shop.ID)); len(rules) != len(steps) {
		t.Errorf("%d of %d pins are saved", len(rules), len(steps))
	}
	if err := w.s.keepStep(owner, w.shop.ID, "res_web", "stepp 1", "always", 0); err == nil || !strings.Contains(problemText(err), "kild cache steps") {
		t.Errorf("a step nobody has: %v", err)
	}
	if err := w.s.keepStep(owner, w.shop.ID, "res_nope", "step 1", "always", 0); err == nil {
		t.Error("a service nobody has")
	}
	must(t, w.s.keepStep(owner, w.shop.ID, "res_nope", "gone", "default", 0)) // a pin of a deleted service
}

func TestUnpinKnowsWhosePinItIs(t *testing.T) {
	w := newLayerWorld(t)
	web, vault := string(layers.NewOwner(w.shop.ID, w.shopEnv.ID, "res_web", false)), string(layers.NewOwner(w.bank.ID, w.bankEnv.ID, "res_vault", false))
	w.add("deps", 50, time.Hour, "mount / from exec /bin/sh -c npm ci", nil, vault, web)
	admin := w.as("")
	pin := func(ctx context.Context) *LayerPin {
		t.Helper()
		d, err := w.s.layerDetail(ctx, "server:main", "deps")
		must(t, err)
		if !d.Layer.Pinned {
			t.Error("not pinned")
		}
		return d.Layer.Pin
	}
	must(t, w.s.keepStep(admin, w.shop.ID, "res_web", "npm ci", "always", 0))
	if p := pin(admin); p == nil || *p != (LayerPin{w.shop.ID, "res_web"}) {
		t.Errorf("%+v", p)
	}
	must(t, w.s.keepStep(admin, w.shop.ID, "res_web", "npm ci", "default", 0))
	must(t, w.s.keepStep(admin, w.bank.ID, "res_vault", "npm ci", "always", 0))
	if p := pin(w.as(domain.ProjectOwner)); p != nil {
		t.Errorf("a pin of a project the person cannot see: %+v", p)
	}
}

// The page shows what a person may do before they try.
func TestLayersSayWhatAPersonMay(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	for role, want := range map[domain.ProjectRole][4]bool{domain.ProjectViewer: {}, domain.ProjectDeployer: {true, false, false, true}, domain.ProjectOwner: {true, true, false, true}, "": {true, true, true, true}} {
		ctx := w.as(role)
		get := func(id string) Layer {
			d, err := w.s.layerDetail(ctx, "server:main", id)
			must(t, err)
			return d.Layer
		}
		list, err := w.s.layerServices(ctx)
		must(t, err)
		i := slices.IndexFunc(list, func(x LayerService) bool { return x.ServiceID == "res_web" })
		if got := [4]bool{get("deps").MayDelete, get("deps").MayKeep, get("base").MayDelete, list[i].MayDelete}; got != want {
			t.Errorf("%q: %v, want %v", role, got, want)
		}
	}
}

func TestCleanupChecksRightsAgain(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	dev := w.as(domain.ProjectDeployer)
	p, err := w.s.previewCleanup(dev, LayerSelection{UnusedHours: hours(0)})
	must(t, err)
	must(t, w.st.PutMembership(t.Context(), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: w.shop.ID, UserID: principalFrom(dev).User.ID, Role: string(domain.ProjectViewer)}))
	if got, err := w.s.runCleanup(dev, p.Token, "", nil); err != nil || got.Deleted != 0 || len(w.b.pruned) != 0 {
		t.Errorf("%+v %v, pruned %v", got, err, w.b.pruned)
	}
}

// Nothing is deleted by a list from before, and a page that is closed breaks nobody else's.
func TestSlowBuildKit(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	admin := w.as("")
	closed, cancel := context.WithCancel(admin)
	cancel()
	if read, err := w.s.readLayers(closed, 0); err != nil || read.problem != "" || len(read.caches) != 1 {
		t.Errorf("a closed page: %+v %v", read, err)
	}
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setLayersTimeout.Key, 1000, ""))
	p, err := w.s.previewCleanup(admin, LayerSelection{UnusedHours: hours(30 * dayH)})
	must(t, err)
	w.b.mu.Lock()
	w.b.hang = true
	w.b.mu.Unlock()
	if _, err := w.s.runCleanup(admin, p.Token, "", nil); err == nil || !strings.Contains(problemText(err), "cache.layers.timeout") {
		t.Errorf("%v", err)
	}
	w.b.mu.Lock() // the call from before may only arrive now
	w.b.hang, w.b.info.Problem = false, "the list is broken"
	w.b.mu.Unlock()
	got, err := w.s.runCleanup(admin, p.Token, "", nil) // the preview is still good
	must(t, err)
	if got.Deleted != 0 || len(w.b.pruned) != 0 || !slices.Contains(got.Errors, "the list is broken") {
		t.Errorf("%+v, pruned %v", got, w.b.pruned)
	}
}

func TestLimitsCountTheWholeMachine(t *testing.T) {
	w := newLayerWorld(t)
	web := string(layers.NewOwner(w.shop.ID, w.shopEnv.ID, "res_web", false))
	w.add("a", 6<<30, time.Hour, "mount / from exec /bin/sh -c npm ci", nil, web)
	w.add("b", 6<<30, 2*time.Hour, "mount / from exec /bin/sh -c npm ci", nil, web)
	w.b.others, w.b.layers = w.b.layers[1:], w.b.layers[:1]
	w.b.second = &builderv1.CacheInfo{Id: "l0", ReadMs: w.now.UnixMilli(), LimitBytes: 10 << 30}
	admin := w.as("")
	e, err := w.s.rulesEffect(admin, &LayerRulesChange{Limits: &map[string]int64{"deps": 10 << 30}})
	must(t, err)
	if e.Layers != 1 || e.Items[0].ID != "b" {
		t.Errorf("%+v", e)
	}
	m, err := w.s.layerMap(admin, "")
	must(t, err)
	if m.LimitBytes != 20<<30 {
		t.Errorf("each builder's own limit: %d", m.LimitBytes)
	}
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setLayersMax.Key, 9<<30, ""))
	if m, _ = w.s.layerMap(admin, ""); m.LimitBytes != 9<<30 {
		t.Errorf("a limit for the machine: %d", m.LimitBytes)
	}
	// A build with limits runs: its cache waits, and still counts.
	w.b.second.Busy, w.b.second.Running = true, true
	if w.s.sweepLayers(t.Context(), true) || !slices.Equal(w.b.pruned, []string{"a"}) {
		t.Errorf("pruned %v", w.b.pruned)
	}
}

// Clearing a service or a project leaves what others use, and says so.
func TestCleanupLeavesSharedLayers(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	for name, sel := range map[string]LayerSelection{"service": {UnusedHours: hours(0), ProjectID: w.shop.ID, ServiceID: "res_web"}, "project": {UnusedHours: hours(0), ProjectID: w.shop.ID}} {
		p, err := w.s.previewCleanup(w.as(""), sel)
		must(t, err)
		if p.Layers != 2 || len(p.Stays) != 1 || p.Stays[0].Why != "shared" || p.Stays[0].Label != "node:24" || p.Confirm != "" {
			t.Errorf("%s: %+v", name, p)
		}
	}
}

func TestAgeOfAProject(t *testing.T) {
	w := newLayerWorld(t)
	owner := w.as(domain.ProjectOwner)
	if v, err := w.s.rulesView(owner, w.shop.ID); err != nil || v.MaxAgeOwn {
		t.Errorf("the server's: %+v %v", v, err)
	}
	must(t, w.s.saveRules(owner, &LayerRulesChange{ProjectID: w.shop.ID, MaxAgeMs: hours(3_600_000)}))
	if v, err := w.s.rulesView(owner, w.shop.ID); err != nil || !v.MaxAgeOwn || v.MaxAgeMs != 3_600_000 {
		t.Errorf("its own: %+v %v", v, err)
	}
}

// Both pages count the same steps, and cache.kinds counts also when a step's layer is gone.
func TestServicesAgree(t *testing.T) {
	w := newLayerWorld(t)
	w.fill()
	must(t, w.s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setLayerKinds.Key, map[string]any{"deps": []any{"just install"}}, ""))
	w.built(1, "a", nil, deploy.BuildStep{Name: "[1/2] COPY . .", Cached: true}, deploy.BuildStep{Name: "[2/2] RUN just install", Ms: 60000})
	w.s.cache.stats[0].Steps, w.s.cache.stats[0].Cached = 9, 1 // with what BuildKit does around them
	owner := w.as(domain.ProjectOwner)
	list, err := w.s.layerServices(owner)
	must(t, err)
	v, err := w.s.serviceSteps(owner, w.shop.ID, "res_web", "", "", 24)
	must(t, err)
	if list[0].Reused != 0.5 || v.Reused != 0.5 || v.Steps[1].Kind != layers.Deps {
		t.Errorf("list %v, page %v, %s", list[0].Reused, v.Reused, v.Steps[1].Kind)
	}
}
