package storetest

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lu2000luk/kild/core/store"
)

func testPlacements(t *testing.T, s store.Store) {
	p := store.Placement{Workload: "dep_1-0", DeploymentID: "dep_1", EnvironmentID: "env_1", ResourceID: "res_1", Node: "nd_a", Backend: "container", Bound: true, Generation: 1, State: "placed", Detail: []byte(`{"chosen":"nd_a"}`)}
	must(t, s.PutPlacement(ctx, &p, 0))
	if err := s.PutPlacement(ctx, &p, 0); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the same workload placed twice: %v", err)
	}
	next := p
	next.Node, next.Generation = "nd_b", 2
	must(t, s.PutPlacement(ctx, &next, 1))
	late := p
	late.Node, late.Generation = "nd_c", 2
	if err := s.PutPlacement(ctx, &late, 1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a decision made on an old generation: %v", err)
	}
	if err := s.PutPlacement(ctx, &p, 2); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("a generation that goes back: %v", err)
	}
	next.State = "running" // the state moves within a generation
	must(t, s.PutPlacement(ctx, &next, 2))
	must(t, s.PutPlacement(ctx, &next, 2)) // twice the same is no conflict
	must(t, s.PutPlacement(ctx, &store.Placement{Workload: "dep_1-1", DeploymentID: "dep_1", Replica: 1, Generation: 1}, 0))
	all, err := s.Placements(ctx)
	must(t, err)
	if len(all) != 2 || all[0].Node != "nd_b" || all[0].Generation != 2 || all[0].State != "running" || all[0].Backend != "container" || !all[0].Bound || all[1].Bound || string(all[0].Detail) != `{"chosen":"nd_a"}` ||
		all[0].UpdatedAt.IsZero() || all[1].Replica != 1 || string(all[1].Detail) != "{}" {
		t.Fatalf("placements: %+v", all)
	}
	must(t, s.DeletePlacements(ctx, "dep_1-0", "dep_1-1", "dep_9-9"))
	if all, err = s.Placements(ctx); err != nil || len(all) != 0 {
		t.Fatalf("after delete: %+v %v", all, err)
	}
}

// Many reconcilers want the same volume at once: exactly one gets each generation.
func testVolumeLeases(t *testing.T, s store.Store) {
	l := store.VolumeLease{Volume: "env-1.res-1", EnvironmentID: "env_1", ResourceID: "res_1", Node: "server", Generation: 1}
	must(t, s.PutVolumeLease(ctx, &l, 0))
	for gen := uint64(1); gen <= 3; gen++ {
		var won atomic.Int32
		var wg sync.WaitGroup
		for _, node := range []string{"nd_a", "nd_b", "nd_c", "nd_d"} {
			wg.Go(func() {
				err := s.PutVolumeLease(ctx, &store.VolumeLease{Volume: l.Volume, EnvironmentID: "env_1", ResourceID: "res_1", Node: node, Generation: gen + 1}, gen)
				switch {
				case err == nil:
					won.Add(1)
				case !errors.Is(err, store.ErrConflict):
					t.Errorf("taking a lease: %v", err)
				}
			})
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Fatalf("generation %d was given %d times", gen+1, won.Load())
		}
	}
	all, err := s.VolumeLeases(ctx)
	must(t, err)
	if len(all) != 1 || all[0].Generation != 4 || all[0].Node == "server" {
		t.Fatalf("leases: %+v", all)
	}
	if err := s.PutVolumeLease(ctx, &store.VolumeLease{Volume: "x", Generation: 1}, 0); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("a lease of no machine: %v", err)
	}
	if err := s.DeleteVolumeLease(ctx, l.Volume, 3); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("deleting with an old generation: %v", err)
	}
	// A volume nobody has any more is on no machine; every other one is on one.
	must(t, s.PutVolumeLease(ctx, &store.VolumeLease{Volume: "gone", EnvironmentID: "env_1", ResourceID: "res_1", Generation: 1, State: store.LeaseGone}, 0))
	must(t, s.DeleteVolumeLease(ctx, "gone", 1))
	must(t, s.DeleteVolumeLease(ctx, l.Volume, 4))
}
