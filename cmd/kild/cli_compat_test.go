package main

import (
	"slices"
	"testing"
)

// Turning a connection string off applies the services it changed, but never
// other changes that were waiting in the draft.
func TestNewlyChanged(t *testing.T) {
	cs := func(ids ...string) (c apiChangeset) {
		for _, id := range ids {
			c.Changes = append(c.Changes, apiChange{ResourceID: id})
		}
		return c
	}
	apply, waiting := newlyChanged(cs("web", "other"), cs("web", "web", "other", "kv", "worker", "worker"), "kv")
	if !slices.Equal(apply, []string{"kv", "worker"}) || !slices.Equal(waiting, []string{"web"}) {
		t.Errorf("apply %v, waiting %v", apply, waiting)
	}
}
