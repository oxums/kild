package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/telemetry"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// countingStore counts the reads a live tick could make.
type countingStore struct {
	store.Store
	heads, latest, projects, deployments, records atomic.Int64
}

func (c *countingStore) GetRecord(ctx context.Context, kind, id string) (*store.Record, error) {
	c.records.Add(1)
	return c.Store.GetRecord(ctx, kind, id)
}

func (c *countingStore) ListDeployments(ctx context.Context, f store.DeploymentFilter, p store.Page) (store.List[*domain.Deployment], error) {
	c.deployments.Add(1)
	return c.Store.ListDeployments(ctx, f, p)
}

func (c *countingStore) HeadDocuments(ctx context.Context, ids []string) (map[string]*domain.Revision, error) {
	c.heads.Add(1)
	return c.Store.HeadDocuments(ctx, ids)
}

func (c *countingStore) LatestDeployments(ctx context.Context, envID string) (map[string]*domain.Deployment, error) {
	c.latest.Add(1)
	return c.Store.LatestDeployments(ctx, envID)
}

func (c *countingStore) ListProjects(ctx context.Context, f store.ProjectFilter, p store.Page) (store.List[*domain.Project], error) {
	c.projects.Add(1)
	return c.Store.ListProjects(ctx, f, p)
}

func (c *countingStore) reads() int64 { return c.heads.Load() + c.latest.Load() + c.projects.Load() }

func newInternal(t *testing.T) (*Server, *countingStore) {
	t.Helper()
	ctx := context.Background()
	raw, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	st := &countingStore{Store: raw}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	bus, err := events.New(ctx, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bus.Close)
	s, err := New(Options{Store: st, Config: cfg, Bus: bus, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return s, st
}

func TestLiveTicksReadNoDatabaseOnceWarm(t *testing.T) {
	s, st := newInternal(t)
	ctx := context.Background()
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, st.CreateProject(ctx, p))
	doc := domain.NewDocument()
	doc.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "api"}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))
	// Volume usage counts as fresh: its background refresh reads the index too
	// and, landing late on a slow runner, would add to the counts below.
	s.vols.envs = map[string]*envVolUsage{e.ID: {at: time.Now()}}

	metrics := &metricsProducer{s}
	topic := "env." + e.ID + ".metrics"
	sample := func() *livev1.MetricsSample {
		t.Helper()
		ev, err := metrics.Sample(ctx, topic)
		must(t, err)
		return ev.Data.(*livev1.MetricsSample)
	}
	if got := sample(); len(got.Resources) != 1 {
		t.Fatalf("first sample %+v", got)
	}
	if _, err := s.index.env(ctx, "res_api"); err != nil {
		t.Fatal(err)
	}
	warm := st.reads()
	for range 5 {
		sample()
		if _, err := (&wiresProducer{s}).Sample(ctx, "env."+e.ID+".wires"); err != nil {
			t.Fatal(err)
		}
		if _, err := (&runtimeLogProducer{s}).Sample(ctx, "resource.res_api.logs"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.index.env(ctx, "res_nope"); err == nil {
			t.Fatal("unknown resource found")
		}
	}
	if n := st.reads() - warm; n != 0 {
		t.Fatalf("warm ticks made %d queries", n)
	}

	// A new revision invalidates both the cache and the index; one reload each, then quiet again.
	head, err := st.GetRevision(ctx, e.ID, 0)
	must(t, err)
	next := head.Document.Clone()
	next.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "web"}
	_, err = st.AppendRevision(ctx, e.ID, head.Number, next, "add web")
	must(t, err)
	if got := sample(); len(got.Resources) != 2 {
		t.Fatalf("after revision: %+v", got)
	}
	if env, err := s.index.env(ctx, "res_web"); err != nil || env != e.ID {
		t.Fatalf("index after revision: %q %v", env, err)
	}
	before := st.reads()
	sample()
	_, _ = s.index.env(ctx, "res_web")
	if n := st.reads() - before; n != 0 {
		t.Fatalf("ticks after reload made %d queries", n)
	}

	// A deployment event drops the cached deployments.
	must(t, st.CreateDeployment(ctx, &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_web", Revision: head.Number + 1}))
	before = st.latest.Load()
	sample()
	if st.latest.Load() != before+1 {
		t.Fatal("deployment event did not invalidate the cache")
	}

	// Deleting the environment forgets its resources.
	must(t, st.DeleteEnvironment(ctx, e.ID))
	if _, err := s.index.env(ctx, "res_web"); err == nil {
		t.Fatal("deleted environment still indexed")
	}
}

// TestSecretsOfWhatIsDeleted: what a deployment runs with is masked until it ends, also after its service and
// its environment are deleted, and not for ever. All who ask after a change get the same redactor.
func TestSecretsOfWhatIsDeleted(t *testing.T) {
	s, st := newInternal(t)
	ctx := context.Background()
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, st.CreateProject(ctx, p))
	doc, of := domain.NewDocument(), map[string]*domain.Deployment{}
	for _, name := range []string{"web", "worker"} {
		r := &domain.Resource{Kind: domain.KindService, Name: name, Variables: map[string]domain.Variable{"API_TOKEN": {Value: name + "-token"}}}
		doc.Resources["res_"+name] = r
		raw, err := json.Marshal(deploy.Snapshot{Resource: r, Env: map[string]string{"API_TOKEN": name + "-token"}})
		must(t, err)
		of[name] = &domain.Deployment{ResourceID: "res_" + name, Revision: 1, State: domain.DeployActive, Snapshot: raw}
	}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, doc))
	for _, d := range of {
		d.EnvironmentID = e.ID
		must(t, st.CreateDeployment(ctx, d))
	}
	said := func(when, want string) {
		t.Helper()
		s.collectedLine(map[string]string{telemetry.LabelResource: "res_web", telemetry.LabelEnvironment: e.ID}, telemetry.Line{Stream: "stdout", Text: "web-token worker-token"})
		if l := s.logs.lines(ctx, "res_web", 0, 1, nil); len(l) != 1 || l[0].Text != want {
			t.Errorf("%s: %v, want %q", when, l, want)
		}
	}
	said("both run", "[REDACTED] [REDACTED]")
	head, err := st.GetRevision(ctx, e.ID, 0)
	must(t, err)
	_, err = st.AppendRevision(ctx, e.ID, head.Number, domain.NewDocument(), "delete both")
	must(t, err)
	said("deleted, and still stopping", "[REDACTED] [REDACTED]")
	for _, to := range [][2]domain.DeploymentState{{domain.DeployActive, domain.DeployDraining}, {domain.DeployDraining, domain.DeployRemoved}} {
		_, err = st.TransitionDeployment(ctx, of["worker"].ID, to[0], to[1], "", "")
		must(t, err)
	}
	said("one has ended", "[REDACTED] worker-token")

	s.index.invalidateAll()
	st.deployments.Store(0)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { s.redactorOf(e.ID) })
	}
	wg.Wait()
	if n := st.deployments.Load(); n > 2 { // 2: one looked just before the first was done
		t.Errorf("built %d times for 20 who asked at once", n)
	}

	must(t, st.DeleteEnvironment(ctx, e.ID))
	said("the environment is gone, too", "[REDACTED] worker-token")
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestIdempotencyMiddleware(t *testing.T) {
	s, _ := newInternal(t)
	var runs, seen atomic.Int64
	release := make(chan struct{})
	h := s.idem.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		switch r.URL.Path {
		case "/v1/fail":
			w.WriteHeader(503)
		case "/v1/panic":
			panic("boom")
		case "/v1/slow":
			<-release
		case "/v1/len":
			n, _ := io.Copy(io.Discard, r.Body)
			seen.Store(n)
		}
		w.Header().Set("X-Run", "yes")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	who := &auth.Principal{User: &domain.User{ID: "usr_1"}}
	post := func(path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Idempotency-Key", key)
		r = r.WithContext(context.WithValue(r.Context(), principalKey{}, who))
		w := httptest.NewRecorder()
		func() {
			defer func() { _ = recover() }()
			h.ServeHTTP(w, r)
		}()
		return w
	}

	if w := post("/v1/x", "k1", "a"); w.Code != 201 {
		t.Fatalf("first %d", w.Code)
	}
	if w := post("/v1/x", "k1", "a"); w.Code != 201 || w.Header().Get("Idempotent-Replayed") != "true" || w.Header().Get("X-Run") != "yes" || w.Body.String() != `{"ok":true}` || runs.Load() != 1 {
		t.Fatalf("replay %d %v %q runs=%d", w.Code, w.Header(), w.Body, runs.Load())
	}
	if w := post("/v1/x", "k1", "b"); w.Code != 422 {
		t.Fatalf("other body %d", w.Code)
	}

	// A body over what is kept passes through whole; its start and length tell it apart.
	max := setMaxBody.Get(s.cfg, config.Instance)
	big := func(tail string) string { return strings.Repeat("x", max+10) + tail }
	if w := post("/v1/len", "k0", big("a")); w.Code != 201 || seen.Load() != int64(max+11) {
		t.Fatalf("a large body: %d, the handler read %d bytes", w.Code, seen.Load())
	}
	if w := post("/v1/len", "k0", big("a")); w.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a large body again: %d %v", w.Code, w.Header())
	}
	if w := post("/v1/len", "k0", big("ab")); w.Code != 422 {
		t.Fatalf("a longer one: %d", w.Code)
	}
	runs.Store(1)

	// 5xx and panics are not stored: the retry runs again.
	post("/v1/fail", "k2", "")
	post("/v1/fail", "k2", "")
	post("/v1/panic", "k3", "")
	post("/v1/panic", "k3", "")
	if runs.Load() != 5 {
		t.Fatalf("runs %d, want 5", runs.Load())
	}

	// A retry while the first still runs is 409.
	done := make(chan struct{})
	go func() { post("/v1/slow", "k4", ""); close(done) }()
	for runs.Load() != 6 {
		time.Sleep(time.Millisecond)
	}
	if w := post("/v1/slow", "k4", ""); w.Code != 409 {
		t.Fatalf("concurrent %d", w.Code)
	}
	close(release)
	<-done
	if w := post("/v1/slow", "k4", ""); w.Code != 201 || w.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("after finish %d", w.Code)
	}
}
