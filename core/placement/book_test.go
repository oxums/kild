package placement_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

func books(t *testing.T) (ctx context.Context, a, b *placement.Book) {
	t.Helper()
	ctx = context.Background()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: config.NewResolver(config.NewMemStore(), nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a, b = placement.NewBook(st), placement.NewBook(st)
	for _, x := range []*placement.Book{a, b} {
		if x.Loaded() || !x.Away() {
			t.Fatal("a book that was not read yet must not say that everything is on the server")
		}
		if err := x.Load(ctx); err != nil {
			t.Fatal(err)
		}
		if x.Away() || x.Rows() {
			t.Fatal("empty tables: everything is on the server")
		}
	}
	return ctx, a, b
}

// TestSplitBrainVolumeLease (edge 5): two reconcilers decide about one volume
// from the same state; one wins, and the other one reads what was decided.
func TestSplitBrainVolumeLease(t *testing.T) {
	ctx, a, b := books(t)
	first, err := a.Take(ctx, store.VolumeLease{}, store.VolumeLease{Volume: "env/vol", EnvironmentID: "env", ResourceID: "vol", Node: "nd_a", State: placement.LeaseNew}, placement.LeaseDetail{Driver: "dir"})
	if err != nil || first.Generation != 1 {
		t.Fatalf("%+v: %v", first, err)
	}
	if _, err = b.Take(ctx, store.VolumeLease{}, store.VolumeLease{Volume: "env/vol", EnvironmentID: "env", ResourceID: "vol", Node: "nd_b", State: placement.LeaseNew}, placement.LeaseDetail{}); !errors.Is(err, placement.ErrMoved) {
		t.Fatalf("both think that they gave the volume away: %v", err)
	}
	l, ok := b.Lease("env/vol")
	if !ok || l.Node != "nd_a" || l.Generation != 1 {
		t.Fatalf("the loser does not know who won: %+v", l)
	}
	// It decides again, on what is there now: the number goes up, so the first one's is worth nothing.
	next := l
	next.Node = "nd_b"
	if next, err = b.Take(ctx, l, next, placement.LeaseDetail{}); err != nil || next.Generation != 2 {
		t.Fatalf("%+v: %v", next, err)
	}
	stale := first
	stale.State = placement.LeaseReady
	if _, err := a.Take(ctx, first, stale, placement.LeaseDetail{}); !errors.Is(err, placement.ErrMoved) {
		t.Fatalf("an old decision changed the lease: %v", err)
	}
	if l, _ := a.Lease("env/vol"); l.Node != "nd_b" || l.Generation != 2 {
		t.Fatalf("%+v", l)
	}
	// A driver that has seen a higher number (the database went back in time) is caught up with, and numbers never go down.
	l, _ = a.Lease("env/vol")
	next = l
	next.Generation = 41
	if next, err = a.Take(ctx, l, next, placement.LeaseDetail{}); err != nil || next.Generation != 41 {
		t.Fatalf("%+v: %v", next, err)
	}
	l = next
	next.Generation = 0
	if next, err = a.Take(ctx, l, next, placement.LeaseDetail{}); err != nil || next.Generation != 42 {
		t.Fatalf("%+v: %v", next, err)
	}
}

func TestBookPlacements(t *testing.T) {
	ctx, a, b := books(t)
	p, err := a.Place(ctx, store.Placement{Workload: "dep_1-0", DeploymentID: "dep_1", EnvironmentID: "env", ResourceID: "res", Node: "nd_a", Backend: "container"},
		placement.Detail{Why: placement.Why{Reason: "because"}, At: time.Now()})
	if err != nil || p.Generation != 1 || p.State != placement.StatePlaced {
		t.Fatalf("%+v: %v", p, err)
	}
	if !a.Away() || placement.ReadDetail(p).Reason != "because" {
		t.Fatalf("%+v", p)
	}
	// The second server decides without having seen it, loses, and then knows.
	if _, err := b.Place(ctx, store.Placement{Workload: "dep_1-0", DeploymentID: "dep_1", EnvironmentID: "env", ResourceID: "res", Node: "nd_b"}, placement.Detail{}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a replica got two machines: %v", err)
	}
	if r, ok := b.At("dep_1-0"); !ok || r.Node != "nd_a" {
		t.Fatalf("%+v", r)
	}
	if p, err = b.Place(ctx, store.Placement{Workload: "dep_1-0", DeploymentID: "dep_1", EnvironmentID: "env", ResourceID: "res"}, placement.Detail{}); err != nil || p.State != placement.StateWaiting || p.Generation != 2 {
		t.Fatalf("%+v: %v", p, err)
	}
	if err := b.Forget(ctx, "dep_1-0", "dep_none"); err != nil {
		t.Fatal(err)
	}
	if err := a.Load(ctx); err != nil || a.Rows() || a.Away() {
		t.Fatalf("rows left: %v %v", a.All(), err)
	}
}
