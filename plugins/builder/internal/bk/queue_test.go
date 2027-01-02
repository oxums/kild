package bk

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// Builds over maxParallel start in the order they came, hear their place, and one
// that gives up in the middle neither blocks those behind it nor takes a slot.
func TestBuildQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &Builder{Conf: func() *Config { return &Config{MaxParallel: 1} }}
		runs, err := b.slot(t.Context(), nil) // nobody waits, so nobody is told
		if err != nil {
			t.Fatal(err)
		}
		names := []string{"a", "b", "c", "d"}
		place, cancel, release := map[string]int{}, map[string]context.CancelFunc{}, map[string]func(){}
		var order []string
		for _, name := range names { // one goroutine runs at a time here, and Wait comes between them and the reads
			var ctx context.Context
			ctx, cancel[name] = context.WithCancel(t.Context())
			defer cancel[name]()
			go func() {
				done, err := b.slot(ctx, func(at, _ int) { b.mu.Lock(); defer b.mu.Unlock(); place[name] = at })
				b.mu.Lock()
				defer b.mu.Unlock()
				if err == nil {
					order, release[name] = append(order, name), done
				}
			}()
			time.Sleep(240 * time.Millisecond) // a little less than they look again after, so the last one is the first to see a free slot
			synctest.Wait()
		}
		now := func(wantOrder []string, wantPlaces ...int) {
			t.Helper()
			time.Sleep(time.Second)
			synctest.Wait()
			b.mu.Lock()
			defer b.mu.Unlock()
			got := []int{place["a"], place["b"], place["c"], place["d"]}
			if !slices.Equal(order, wantOrder) || !slices.Equal(got, wantPlaces) || b.running != 1 {
				t.Fatalf("started %v, places %v, %d run; want %v and %v", order, got, b.running, wantOrder, wantPlaces)
			}
		}
		now(nil, 1, 2, 3, 4)
		cancel["b"]()
		now(nil, 1, 2, 2, 3) // b hears no more
		runs()
		now([]string{"a"}, 0, 2, 1, 2)
		release["a"]()
		now([]string{"a", "c"}, 0, 2, 0, 1)
		release["c"]()
		now([]string{"a", "c", "d"}, 0, 2, 0, 0)
		if release["d"](); b.running != 0 || len(b.queue) != 0 {
			t.Errorf("at the end %d run and %d wait", b.running, len(b.queue))
		}
	})
}
