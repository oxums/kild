package api

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/lu2000luk/kild/core/access"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// perRow counts the reads that would come once per row if a list looped.
type perRow struct {
	store.Store
	n *atomic.Int64
}

func (c perRow) GetProject(ctx context.Context, id string) (*domain.Project, error) {
	c.n.Add(1)
	return c.Store.GetProject(ctx, id)
}
func (c perRow) GetWorkspace(ctx context.Context, id string) (*domain.Workspace, error) {
	c.n.Add(1)
	return c.Store.GetWorkspace(ctx, id)
}
func (c perRow) Roles(ctx context.Context, u, w, p string) (domain.Roles, error) {
	c.n.Add(1)
	return c.Store.Roles(ctx, u, w, p)
}
func (c perRow) GetRecord(ctx context.Context, kind, id string) (*store.Record, error) {
	c.n.Add(1)
	return c.Store.GetRecord(ctx, kind, id)
}
func (c perRow) ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error) {
	c.n.Add(1)
	return c.Store.ListRecords(ctx, f, p)
}
func (c perRow) ListProjects(ctx context.Context, f store.ProjectFilter, p store.Page) (store.List[*domain.Project], error) {
	c.n.Add(1)
	return c.Store.ListProjects(ctx, f, p)
}
func (c perRow) ListWorkspaces(ctx context.Context, f store.WorkspaceFilter, p store.Page) (store.List[*domain.Workspace], error) {
	c.n.Add(1)
	return c.Store.ListWorkspaces(ctx, f, p)
}

// The overview costs the same reads for one project as for thirty, and a
// deleted workspace takes its default with it.
func TestAccessDefaultsQueries(t *testing.T) {
	s, st := newInternal(t)
	ctx := context.Background()
	u := &domain.User{Email: "a@example.com", Name: "A", Role: domain.InstanceUser}
	must(t, st.CreateUser(ctx, u))
	var n atomic.Int64
	counted := perRow{st, &n}
	s.st = counted
	s.svcAcc.svc = access.New(counted, s.cfg, s.log, nil, nil, nil)
	p := &auth.Principal{User: u}
	var last string
	add := func(from, to int) {
		for i := from; i < to; i++ {
			ws := &domain.Workspace{Name: fmt.Sprintf("Team %d", i)}
			must(t, st.CreateWorkspace(ctx, ws, u.ID))
			must(t, st.CreateProject(ctx, &domain.Project{WorkspaceID: ws.ID, Name: "shop"}))
			_, err := s.svcAcc.svc.SetDefault(ctx, st, access.DefaultScope{Kind: "workspace", ID: ws.ID}, &access.ProjectDflt{})
			must(t, err)
			last = ws.ID
		}
	}
	reads := func(projects int) int64 {
		n.Store(0)
		v, err := s.accessDefaults(ctx, p, "", "", store.Page{Limit: 500})
		must(t, err)
		got, set := 0, 0
		for _, r := range v.Scopes {
			if r.Kind == "project" {
				got++
			}
			if r.Kind == "workspace" && r.Default != nil && r.CanManage {
				set++
			}
		}
		if got != projects || set != projects {
			t.Fatalf("%d projects, %d workspace defaults, want %d", got, set, projects)
		}
		return n.Load()
	}
	add(0, 1)
	one := reads(1)
	add(1, 30)
	if many := reads(30); many != one {
		t.Fatalf("%d reads for 1 project, %d for 30", one, many)
	}
	must(t, st.DeleteWorkspace(ctx, last))
	s.queriesCleanup(ctx, domain.Event{Kind: "workspace.deleted", SubjectID: last})
	if d, err := s.svcAcc.svc.Default(ctx, st, access.DefaultScope{Kind: "workspace", ID: last}); err != nil || d != nil {
		t.Fatalf("the deleted workspace's default stays: %+v %v", d, err)
	}
}
