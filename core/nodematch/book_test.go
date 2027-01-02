package nodematch_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/store"
)

const gb = float64(1 << 30)

// disk is a database that outlives its Kild. At call dies the process ends: that call is
// done or not (saved), and everything after it is not.
type disk struct {
	mu    sync.Mutex
	rows  map[string]*store.Record
	calls int
	dies  int // 0: never
	saved bool
	slow  time.Duration // so that two that do not wait for each other meet
}

var errDied = errors.New("the database does not answer")

func (d *disk) do(f func()) error {
	time.Sleep(d.slow)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if d.dies > 0 && d.calls >= d.dies {
		if d.calls == d.dies && d.saved {
			f()
		}
		return errDied
	}
	f()
	return nil
}

func (d *disk) PutRecord(_ context.Context, r *store.Record) error {
	return d.do(func() { c := *r; c.Data = slices.Clone(r.Data); d.rows[r.ID] = &c })
}
func (d *disk) DeleteRecord(_ context.Context, _, id string) error {
	return d.do(func() { delete(d.rows, id) })
}
func (d *disk) ListRecords(context.Context, store.RecordFilter, store.Page) (l store.List[*store.Record], err error) {
	err = d.do(func() { l.Items = slices.Collect(maps.Values(d.rows)) })
	return l, err
}

func newDisk() *disk                 { return &disk{rows: map[string]*store.Record{}} }
func book(d *disk) *nodematch.Book   { return nodematch.NewBook(d, slog.New(slog.DiscardHandler)) }
func step(id string) nodematch.Owner { return nodematch.Owner{Kind: "step", ID: id} }
func ram(a string) nodematch.Question {
	return ask(nodematch.Need{Type: nodematch.TypeRAM, Amount: nodematch.Amount(a)})
}
func ask(n ...nodematch.Need) nodematch.Question {
	return nodematch.Question{Needs: nodematch.Needs{Required: n}}
}

// free is one machine that says so much of its memory is free now.
func free(free, total float64) func() []nodematch.Machine {
	return func() []nodematch.Machine {
		return []nodematch.Machine{{ID: "a", RAM: nodematch.Measure{Free: free * gb, Total: total * gb, Known: true}}}
	}
}

func take(t *testing.T, b *nodematch.Book, id string, q nodematch.Question, m func() []nodematch.Machine) bool {
	t.Helper()
	a, err := b.Take(t.Context(), step(id), q, m)
	if err != nil {
		t.Fatal(err)
	}
	return a.Best() != ""
}

// TestTwoWantTheLastOne: many ask in the same moment for the memory or the card that is there for
// one. One gets it, and when that one ends, somebody who waited gets it at once.
func TestTwoWantTheLastOne(t *testing.T) {
	card := nodematch.Card{Yours: true}
	card.UUID = "gpu-1"
	for name, c := range map[string]struct {
		q nodematch.Question
		m func() []nodematch.Machine
	}{
		"memory": {ram("6gb+"), free(10, 16)},
		"gpu":    {ask(nodematch.Need{Type: nodematch.TypeGPU}), func() []nodematch.Machine { return []nodematch.Machine{{ID: "a", Cards: []nodematch.Card{card}}} }},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDisk()
			d.slow = time.Millisecond
			b := book(d)
			got := make([]bool, 8)
			var wg sync.WaitGroup
			for i := range got {
				wg.Go(func() {
					a, err := b.Take(t.Context(), step(fmt.Sprint(i)), c.q, c.m)
					got[i] = err == nil && a.Best() == "a"
				})
			}
			wg.Wait()
			first := slices.Index(got, true)
			if first < 0 || slices.Contains(got[first+1:], true) {
				t.Fatalf("one of them gets it, not %v", got)
			}
			next := make(chan string, 1)
			b.OnRelease(func() { // it asks from inside, so nothing may be locked here
				a, _ := b.Take(t.Context(), step("waits"), c.q, c.m)
				next <- a.Best()
			})
			go func() { _ = b.Release(t.Context(), step(fmt.Sprint(first))) }()
			select {
			case at := <-next:
				if at != "a" {
					t.Fatal("it was released, and who waited did not get it")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("who is told of a release cannot ask for the machine: the book is still locked")
			}
		})
	}
}

// TestCrashAtEveryStep ends Kild at each call of the database, before and after that call is done.
// Whatever it was: work that was told to begin is still held after the next start, and what is
// held for nobody is free again once it is known what runs.
func TestCrashAtEveryStep(t *testing.T) {
	ctx := t.Context()
	const all = 7
	for _, saved := range []bool{false, true} {
		for dies := 1; dies <= all+1; dies++ {
			d := newDisk()
			d.dies, d.saved = dies, saved
			runs := map[string]bool{}
			b := book(d)
			begin := func(id string) {
				if a, err := b.Take(ctx, step(id), ram("2gb"), free(10, 16)); err == nil && a.Best() != "" {
					runs[id] = true
				}
			}
			end := func(id string) {
				delete(runs, id) // it is over, whether that could be written down or not
				_ = b.Release(ctx, step(id))
			}
			begin("one")
			begin("two")
			end("one")
			begin("two") // its next try, by the same name
			begin("three")
			end("two")
			if dies > all && d.calls != all {
				t.Fatalf("%d calls of the database, so dies goes too far or not far enough", d.calls)
			}

			d.dies = 0
			b = book(d)
			b.Watch("step", func(_ context.Context, ids []string) (map[string]bool, error) {
				for id := range runs {
					if !slices.Contains(ids, id) {
						t.Errorf("call %d, saved %v: %s runs, and after the restart nothing is held for it", dies, saved, id)
					}
				}
				return runs, nil
			})
			if err := b.Sweep(ctx, time.Hour); err != nil {
				t.Fatal(err)
			}
			var left []string
			for _, h := range b.Held()["a"] {
				left = append(left, h.Owner.ID)
			}
			if slices.Sort(left); !slices.Equal(left, slices.Sorted(maps.Keys(runs))) {
				t.Errorf("call %d, saved %v: %v run, and %v hold something", dies, saved, slices.Sorted(maps.Keys(runs)), left)
			}
		}
	}
}

// TestSweepLeavesWhatIsNeeded: what somebody took while it was being looked at, what only just
// began, what nobody can answer for, and everything while the answer does not come.
func TestSweepLeavesWhatIsNeeded(t *testing.T) {
	d := newDisk()
	take(t, book(d), "again", ram("2gb"), free(10, 16))
	take(t, book(d), "over", ram("2gb"), free(10, 16))
	b := book(d) // after a restart
	held := func() (ids []string) {
		for _, h := range b.Held()["a"] {
			ids = append(ids, h.Owner.ID)
		}
		slices.Sort(ids)
		return ids
	}
	if err := b.Sweep(t.Context(), 0); err != nil || len(held()) != 2 {
		t.Fatalf("nobody watches the kind, and %v is left (%v)", held(), err)
	}
	fails := errors.New("busy")
	b.Watch("step", func(context.Context, []string) (map[string]bool, error) { return nil, fails })
	if err := b.Sweep(t.Context(), 0); !errors.Is(err, fails) || len(held()) != 2 {
		t.Fatalf("what runs is not known, and %v is left (%v)", held(), err)
	}
	time.Sleep(20 * time.Millisecond) // the clock of Windows moves in steps
	b.Watch("step", func(context.Context, []string) (map[string]bool, error) {
		take(t, b, "again", ram("2gb"), free(10, 16)) // its next try begins just after it was looked up
		take(t, b, "new", ram("2gb"), free(10, 16))
		return nil, nil
	})
	for range 2 {
		if err := b.Sweep(t.Context(), time.Hour); err != nil {
			t.Fatal(err)
		}
		if got := held(); !slices.Equal(got, []string{"again", "new"}) {
			t.Fatalf("left is %v", got)
		}
	}
}

// TestNothingCountsTwice: a step that asked for 5 GB takes them little by little. All the time
// there is room for one more of 5 GB and none for 6.
func TestNothingCountsTwice(t *testing.T) {
	b := book(newDisk())
	take(t, b, "runs", ram("5gb"), free(10, 16))
	for used := 0.0; used <= 5; used++ {
		m := free(10-used, 16)
		if !take(t, b, "fits", ram("5gb"), m) {
			t.Errorf("with %g of 5 GB used, 5 GB are free and nobody gets them", used)
		}
		if err := b.Release(t.Context(), step("fits")); err != nil {
			t.Fatal(err)
		}
		if take(t, b, "large", ram("6gb"), m) {
			t.Fatalf("with %g of 5 GB used, somebody got 6 GB of 5", used)
		}
	}
}

// TestHoldFromBetterTimes: a small step began while 100 GB were free, and services took most of it
// since. Two that want 15 of the last 20 GB in the same moment still do not both get them.
func TestHoldFromBetterTimes(t *testing.T) {
	b := book(newDisk())
	take(t, b, "small and long", ram("1gb"), free(100, 128))
	now := free(20, 128)
	if !take(t, b, "first", ram("15gb"), now) {
		t.Fatal("15 of 20 GB are free, and nobody gets them")
	}
	if take(t, b, "second", ram("15gb"), now) {
		t.Fatal("15 GB were given away twice, of 20")
	}
}

// TestStepAfterStep: a step ends and the next one of the same workflow begins at once, before the
// machine says again what it has. What the first one used is free and may not be missing for as long
// as the second one runs.
func TestStepAfterStep(t *testing.T) {
	b := book(newDisk())
	take(t, b, "first", ram("5gb"), free(10, 16))
	if err := b.Release(t.Context(), step("first")); err != nil {
		t.Fatal(err)
	}
	if !take(t, b, "second", ram("5gb"), free(5, 16)) { // the last report is from when the first one ran
		t.Fatal("5 GB are free, and the next step does not get them")
	}
	if !take(t, b, "another", ram("5gb"), free(5, 16)) { // the second one uses its 5 GB now
		t.Fatal("5 GB are free beside the step that runs, and nobody gets them")
	}
}
