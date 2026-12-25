package deploy

import (
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// TestWrittenWhileNoted: something else is noted about a volume between a deployment making it and noting that.
func TestWrittenWhileNoted(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: config.NewResolver(config.NewMemStore(), nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, c := range []struct {
		name, node string
		state      string
		ok         bool
	}{
		{"an old copy was closed", "nd_a", placement.LeaseEmpty, true},
		{"another call noted it already", "nd_a", placement.LeaseReady, true},
		{"it went to another machine", "nd_b", placement.LeaseReady, false},
		{"it is being moved", "nd_a", placement.LeaseHeld, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			book := placement.NewBook(st)
			if err := book.Load(ctx); err != nil {
				t.Fatal(err)
			}
			e := &Engine{fleet: &Fleet{Book: book}}
			read, err := book.Take(ctx, store.VolumeLease{}, store.VolumeLease{Volume: "env/" + c.name, EnvironmentID: "env", ResourceID: "vol", Node: "nd_a", State: placement.LeaseEmpty},
				placement.LeaseDetail{Driver: "dir", Kept: []placement.Kept{{Node: "nd_c", Open: true}}})
			if err != nil {
				t.Fatal(err)
			}
			now := read
			now.Node, now.State = c.node, c.state
			if now, err = book.Take(ctx, read, now, placement.LeaseDetail{Driver: "dir", Kept: []placement.Kept{{Node: "nd_c"}}}); err != nil {
				t.Fatal(err)
			}
			got, err := e.written(ctx, read)
			if !c.ok {
				if connect.CodeOf(err) != connect.CodeUnavailable {
					t.Fatalf("%+v: %v, want one that is tried again", got, err)
				}
				return
			}
			if kept := placement.ReadLease(got).Kept; err != nil || got.State != placement.LeaseReady || got.Generation < now.Generation || len(kept) != 1 || kept[0].Open {
				t.Fatalf("%+v: %v", got, err)
			}
		})
	}
}
