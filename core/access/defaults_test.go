package access

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/share"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// flaky is a store whose reads can fail, and whose projects can be in
// another workspace than they were made in.
type flaky struct {
	store.Store
	failKind  string // records of this kind can't be read ("*": nor can projects)
	workspace string
	lists     map[string]int // ListRecords calls by kind
}

var errDisk = errors.New("disk I/O error")

func (s *flaky) GetRecord(ctx context.Context, kind, id string) (*store.Record, error) {
	if s.failKind == "*" || s.failKind == kind {
		return nil, errDisk
	}
	return s.Store.GetRecord(ctx, kind, id)
}

func (s *flaky) ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error) {
	s.lists[f.Kind]++
	if s.failKind == "*" || s.failKind == f.Kind {
		return store.List[*store.Record]{}, errDisk
	}
	return s.Store.ListRecords(ctx, f, p)
}

func (s *flaky) GetProject(ctx context.Context, id string) (*domain.Project, error) {
	if s.failKind == "*" {
		return nil, errDisk
	}
	p, err := s.Store.GetProject(ctx, id)
	if err == nil && s.workspace != "" {
		p.WorkspaceID = s.workspace
	}
	return p, err
}

func (f *fixture) flaky() *flaky {
	s := &flaky{Store: f.st, lists: map[string]int{}}
	f.svc.st = s
	return s
}

func (f *fixture) setDefault(kind string, d *ProjectDflt) {
	f.t.Helper()
	id := map[string]string{"project": f.pid, "workspace": f.ws}[kind]
	if _, err := f.svc.SetDefault(f.ctx, f.st, DefaultScope{kind, id}, d); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) preview(name string) string {
	f.t.Helper()
	env := f.newEnv(name, nil)
	if err := f.st.PutRecord(f.ctx, &store.Record{Kind: previews.RecordKind, ID: env, Scope: "project", ScopeID: f.pid,
		Data: json.RawMessage(`{"environmentId":"` + env + `","projectId":"` + f.pid + `","state":"active"}`)}); err != nil {
		f.t.Fatal(err)
	}
	f.svc.Invalidate()
	return env
}

// The nearest scope that sets a default decides, a public one included; one
// for previews only is skipped elsewhere, at every scope.
func TestDefaultsPrecedence(t *testing.T) {
	on := func() *ProjectDflt { return &ProjectDflt{Policy: *pwPolicy()} }
	public := &ProjectDflt{}
	prev := func() *ProjectDflt { return &ProjectDflt{Policy: *pwPolicy(), PreviewsOnly: true} }
	for name, c := range map[string]struct {
		d                Defaults
		scope, inPreview string
	}{
		"none":                              {Defaults{}, "", ""},
		"instance":                          {Defaults{Instance: on()}, "instance", "instance"},
		"workspace over instance":           {Defaults{Workspace: on(), Instance: on()}, "workspace", "workspace"},
		"project over all":                  {Defaults{on(), on(), on()}, "project", "project"},
		"public project over a protected":   {Defaults{public, nil, on()}, "project", "project"},
		"public workspace over a protected": {Defaults{nil, public, on()}, "workspace", "workspace"},
		"previews-only project":             {Defaults{prev(), on(), nil}, "workspace", "project"},
		"previews-only workspace":           {Defaults{nil, prev(), on()}, "instance", "workspace"},
		"previews-only instance":            {Defaults{nil, nil, prev()}, "", "instance"},
		"previews-only everywhere":          {Defaults{prev(), prev(), prev()}, "", "project"},
	} {
		if _, got := c.d.For(false); got != c.scope {
			t.Errorf("%s: %q decides, want %q", name, got, c.scope)
		}
		if _, got := c.d.For(true); got != c.inPreview {
			t.Errorf("%s, in a preview: %q decides, want %q", name, got, c.inPreview)
		}
	}
}

// The routes, the sign-in page and the Kild handoff agree on each scope's
// default, and a service's own policy wins over all of them.
func TestDefaultsReachRoutes(t *testing.T) {
	kild := &ProjectDflt{Policy: Policy{Protected: true, Methods: Methods{Kild: &AllowMethod{}}}}
	for _, kind := range []string{"instance", "workspace", "project"} {
		f := newFixture(t, nil)
		prev := f.preview("pr-1")
		check := func(what string, prod, preview bool) {
			t.Helper()
			if got := f.routeCheck(f.env) != nil; got != prod {
				t.Fatalf("%s %s: production protected %v, want %v", kind, what, got, prod)
			}
			if got := f.routeCheck(prev) != nil; got != preview {
				t.Fatalf("%s %s: preview protected %v, want %v", kind, what, got, preview)
			}
			if _, at, err := f.svc.DefaultFor(f.ctx, f.pid, prev); err != nil || (at.Kind == kind) != preview {
				t.Fatalf("%s %s: DefaultFor says %+v, %v", kind, what, at, err)
			}
		}
		check("unset", false, false)
		f.setDefault(kind, &ProjectDflt{Policy: kild.Policy, PreviewsOnly: true})
		check("previews only", false, true)
		f.setDefault(kind, kild)
		check("set", true, true)
		if w := f.visit("GET", "/login?rd=%2F", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Kild") {
			t.Fatalf("%s: the sign-in page offers the default's way in: %d", kind, w.Code)
		}
		if _, err := f.svc.Handoff(f.ctx, f.env, f.rid, host, "", MethodKild, Person{UserID: "u1", Email: "a@example.com", Member: true}); err != nil {
			t.Fatalf("%s: handoff: %v", kind, err)
		}
		f.setPolicy(&Policy{Protected: false})
		if f.routeCheck(f.env) != nil {
			t.Fatalf("%s: the service's own public policy wins", kind)
		}
		f.setPolicy(pwPolicy())
		if c := f.routeCheck(f.env); c == nil || c.Policy != pwPolicy().Hash(0) {
			t.Fatalf("%s: the service's own policy wins: %+v", kind, c)
		}
		f.setPolicy(nil)
		f.setDefault(kind, nil)
		check("removed", false, false)
		f.setDefault(kind, nil) // twice is fine
	}
}

// A nearer public default opens what a farther one protects; removing it
// protects again.
func TestNearerPublicDefault(t *testing.T) {
	f := newFixture(t, nil)
	f.setDefault("instance", &ProjectDflt{Policy: *pwPolicy()})
	f.setDefault("project", &ProjectDflt{})
	if f.routeCheck(f.env) != nil {
		t.Fatal("the project says public")
	}
	f.setDefault("project", nil)
	if f.routeCheck(f.env) == nil {
		t.Fatal("without it the instance's applies")
	}
}

// When the store can't be read, what was read last keeps protecting; with
// nothing read yet (or since a change) every service is refused, except one
// public by its own policy. Whatever part fails.
func TestDefaultsReadErrorNeverOpens(t *testing.T) {
	for _, kind := range []string{"*", KindDefault, KindProject, KindState, previews.RecordKind} {
		f := newFixture(t, nil)
		db := f.flaky()
		resynced := make(chan struct{}, 8)
		if err := f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetReadRetry.Key, 1000, ""); err != nil {
			t.Fatal(err)
		}
		f.setDefault("workspace", &ProjectDflt{Policy: *pwPolicy()})
		good := f.routeCheck(f.env)
		if good == nil || good.Policy == "unread" {
			t.Fatalf("%s: read first: %+v", kind, good)
		}
		f.svc.Resync = func() { resynced <- struct{}{} }
		db.failKind = kind
		f.now = f.now.Add(time.Minute) // the memo is old: read again
		if c := f.routeCheck(f.env); c == nil || c.Policy != good.Policy {
			t.Fatalf("%s: the last good policy holds, got %+v", kind, c)
		}
		if len(resynced) != 0 {
			t.Fatalf("%s: the retry waits", kind)
		}
		// Nothing to fall back on: a change dropped it.
		f.svc.Changed()
		<-resynced
		if c := f.routeCheck(f.env); c == nil || c.Policy != "unread" || c.Open || len(c.Tokens) > 0 {
			t.Fatalf("%s: refuse rather than guess, got %+v", kind, c)
		}
		if raw := f.svc.RouteCheck(f.ctx, &ingressv1.HttpRoute{Id: share.RoutePrefix + "x", ResourceId: f.rid}, deploy.RouteMeta{ProjectID: f.pid, EnvironmentID: f.env}, nil); !strings.Contains(string(raw), `"share:x"`) {
			t.Fatalf("%s: a share link's route is refused too: %s", kind, raw)
		}
		select {
		case <-resynced: // tried again by itself
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no retry", kind)
		}
		f.setPolicy(&Policy{Protected: false})
		if f.routeCheck(f.env) != nil {
			t.Fatalf("%s: a service public by its own policy stays public", kind)
		}
		f.setPolicy(nil)
		db.failKind = ""
		f.svc.Invalidate()
		if c := f.routeCheck(f.env); c == nil || c.Policy != good.Policy {
			t.Fatalf("%s: readable again: %+v", kind, c)
		}
	}
}

// A default that can't be decoded is a failed read, not "no default".
func TestBrokenDefaultRefuses(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.st.PutRecord(f.ctx, &store.Record{Kind: KindDefault, ID: "instance", Scope: "instance", Data: json.RawMessage(`[1]`)}); err != nil {
		t.Fatal(err)
	}
	if c := f.routeCheck(f.env); c == nil || c.Policy != "unread" {
		t.Fatalf("got %+v", c)
	}
	if w := f.visit("GET", "/login", nil); w.Code != 503 {
		t.Fatalf("the sign-in page says it is unavailable: %d", w.Code)
	}
}

// A project moved to another workspace follows that one's default.
func TestProjectMoveFollowsWorkspace(t *testing.T) {
	f := newFixture(t, nil)
	other := &domain.Workspace{Name: "Other"}
	if err := f.st.CreateWorkspace(f.ctx, other, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetDefault(f.ctx, f.st, DefaultScope{"workspace", other.ID}, &ProjectDflt{Policy: *pwPolicy()}); err != nil {
		t.Fatal(err)
	}
	if f.routeCheck(f.env) != nil {
		t.Fatal("another workspace's default")
	}
	f.flaky().workspace = other.ID
	f.now = f.now.Add(time.Minute) // the next sync
	if f.routeCheck(f.env) == nil {
		t.Fatal("the new workspace's default applies")
	}
	if _, at, err := f.svc.DefaultFor(f.ctx, f.pid, f.env); err != nil || at != (DefaultScope{"workspace", other.ID}) {
		t.Fatalf("DefaultFor: %+v %v", at, err)
	}
}

// A workspace deleted while its default is being saved leaves no record.
func TestDefaultOfDeletedWorkspace(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.svc.SetDefault(f.ctx, f.st, DefaultScope{"workspace", "wsp_gone"}, &ProjectDflt{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

// One read of the upper defaults per route table, whatever the number of
// projects.
func TestDefaultsReadOncePerTable(t *testing.T) {
	f := newFixture(t, nil)
	db := f.flaky()
	pids := []string{f.pid}
	for _, n := range []string{"a", "b", "c"} {
		p := &domain.Project{WorkspaceID: f.ws, Name: n}
		if err := f.st.CreateProject(f.ctx, p); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, p.ID)
	}
	for range 3 {
		for _, pid := range pids {
			f.svc.RouteCheck(f.ctx, &ingressv1.HttpRoute{Id: "r", ResourceId: "r"}, deploy.RouteMeta{ProjectID: pid, EnvironmentID: f.env}, nil)
		}
	}
	if db.lists[KindDefault] != 1 {
		t.Fatalf("%d reads of the instance and workspace defaults for one table", db.lists[KindDefault])
	}
}
