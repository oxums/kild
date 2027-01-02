package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oxums/kild/core/projdb"
)

func (w *world) limited(name string, r rules, fn func(c *C) (any, error), on ...Trigger) {
	w.flow(name, fn, on...)
	w.relimit(name, r)
}

// relimit gives a workflow other limits. They count from the next w.describe().
func (w *world) relimit(name string, r rules) {
	w.app.set(func() { w.app.code[w.app.current[svc]][name].rules = r })
}

func of(customer string) map[string]string { return map[string]string{"customer": customer} }

const perCustomer = "event.data.customer"

func (w *world) has() int {
	w.t.Helper()
	return w.count(`SELECT count(*) FROM turns WHERE state = 'has'`)
}
func (w *world) done() int {
	w.t.Helper()
	return w.count(`SELECT count(*) FROM runs WHERE status = 'done'`)
}

// Customers take turns, whoever of them has more: one with a single event does not wait for those with many, and one
// that always has a next event does not keep those waiting who came before it.
func TestKeysTakeTurns(t *testing.T) {
	t.Parallel()
	play := func(t *testing.T, total int) (w *world, order func() []string, gate chan struct{}, next *atomic.Int64) {
		w = newWorld(t, 0, nil)
		gate, next = make(chan struct{}), &atomic.Int64{}
		var mu sync.Mutex
		var l []string
		w.limited("w", rules{Limit: &WorkflowLimit{Total: total, Per: perCustomer}}, func(c *C) (any, error) {
			who := keyOf(perCustomer, c.req.Event)
			return c.Run("a", func() (any, error) {
				<-gate
				mu.Lock()
				l = append(l, who)
				mu.Unlock()
				if who == "steady" && next.Add(-1) >= 0 {
					w.start("w", of(who))
				}
				return nil, nil
			})
		}, Trigger{Event: "changed"})
		w.up().describe()
		return w, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(l) }, gate, next
	}
	t.Run("one event", func(t *testing.T) {
		t.Parallel()
		w, order, gate, _ := play(t, 2)
		for range 300 {
			w.send("changed", "", of("many"))
		}
		w.send("changed", "", of("one"))
		close(gate)
		w.until("the end of all", func() bool { return w.done() == 301 })
		if at := slices.Index(order(), "one"); at > 6 {
			t.Errorf("the one event of a customer came after %d of another one", at)
		}
		w.quiet()
		w.check()
	})
	t.Run("always a next one", func(t *testing.T) {
		t.Parallel()
		w, order, gate, next := play(t, 1)
		next.Store(30)
		w.start("w", of("steady"))
		for range 10 {
			w.start("w", of("many"))
		}
		close(gate)
		w.until("the end of all", func() bool { return w.done() == 41 })
		if last := slices.Index(order(), "many"); last > 3 || slices.Index(order()[last+1:], "many") > 3 {
			t.Errorf("a customer that always has a next event keeps another one waiting: %v", order())
		}
		w.quiet()
		w.check()
	})
}

// counting looks after every write whether more runs have a place than the limit allows.
type counting struct {
	DB
	t             testing.TB
	atOnce, total int
}

func (d *counting) Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error {
	return d.DB.Write(ctx, project, name, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		var most, all int
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(n), 0), coalesce(sum(n), 0) FROM (SELECT count(*) AS n FROM turns WHERE state = 'has' GROUP BY key)`).Scan(&most, &all); err != nil {
			return err
		}
		if most > d.atOnce || all > d.total {
			d.t.Errorf("%d runs of one key have a place, and %d of all", most, all)
		}
		return nil
	})
}

// Whatever happens to runs, no more of them are worked on than the limit allows, and nobody is forgotten in line.
func TestNeverMoreThanTheLimit(t *testing.T) {
	t.Parallel()
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rnd := rand.New(rand.NewPCG(seed, 2))
			w := newWorld(t, 0, map[string]any{"workflows.step.retries": 1})
			w.wrap = func(db DB) DB { return &counting{DB: db, t: t, atOnce: 2, total: 5} }
			var luck atomic.Int64
			var mu sync.Mutex
			now, touched := map[string]int{}, map[string]bool{} // run → its steps that the app does. Somebody paused or cancelled it: then its step still finishes
			work := func(c *C) func() (any, error) {
				return func() (any, error) {
					mu.Lock()
					now[c.req.Run.ID]++
					n := 0
					for id := range now {
						if !touched[id] {
							n++
						}
					}
					mu.Unlock()
					time.Sleep(200 * time.Microsecond)
					mu.Lock()
					if now[c.req.Run.ID]--; now[c.req.Run.ID] == 0 {
						delete(now, c.req.Run.ID)
					}
					mu.Unlock()
					if n > 5 {
						t.Errorf("the app works on %d runs at once", n)
					}
					if luck.Add(1)%5 == 0 {
						return nil, errors.New("this time not")
					}
					return nil, nil
				}
			}
			w.limited("w", rules{Limit: &WorkflowLimit{AtOnce: 2, Total: 5, Per: perCustomer}}, func(c *C) (any, error) {
				if _, err := c.Run("a", work(c)); err != nil {
					return nil, err
				}
				c.Sleep("s", time.Hour)
				_, err := c.All(func() (any, error) { return c.Run("b", work(c)) }, func() (any, error) { return c.Run("c", work(c)) })
				return nil, err
			})
			w.up().describe()
			var ids []string
			for i := range 150 {
				switch n := rnd.IntN(10); {
				case n < 5 || len(ids) == 0:
					ids = append(ids, w.start("w", of(fmt.Sprint(rnd.IntN(4)))))
				case n == 5:
					w.clock.add(40 * time.Minute)
					w.e.Poke()
				case n == 6 && i%4 == 0:
					w.stop()
					w.up()
				default:
					id := ids[rnd.IntN(len(ids))]
					mu.Lock()
					touched[id] = true
					mu.Unlock()
					var no Conflict
					if _, err := w.e.Act(prj, env, id, Do{Action: []string{Cancel, Pause, Resume, Retry}[rnd.IntN(4)]}); err != nil && !errors.As(err, &no) {
						t.Fatal(err)
					}
				}
				if i%25 == 0 {
					w.calm()
					w.check()
				}
			}
			if _, err := w.e.ActAll(context.Background(), prj, env, ids, Do{Action: Resume}); err != nil {
				t.Fatal(err)
			}
			for range 10 {
				w.pass(time.Hour)
			}
			w.check()
			if n := w.count(`SELECT (SELECT count(*) FROM runs WHERE ended IS NULL) + (SELECT count(*) FROM turns)`); n != 0 {
				t.Errorf("%d runs never ended, or still have a place", n)
			}
		})
	}
}

// A run that waits for another one of the same workflow needs no place meanwhile: else both would wait forever.
func TestParentAndChildShareALimit(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	w.limited("w", rules{Limit: &WorkflowLimit{AtOnce: 1}}, func(c *C) (any, error) {
		if _, err := c.Run("a", says(1)); err != nil || string(c.req.Event.Data) == "0" {
			return nil, err
		}
		if _, err := c.Call("next", "w", int(c.req.Event.Data[0]-'0')-1); err != nil {
			return nil, err
		}
		return c.Run("b", says(1))
	})
	w.up().describe()
	a, b := w.start("w", 3), w.start("w", 3)
	w.wait(a, Done)
	w.wait(b, Done)
	w.quiet()
	w.check()
	if n := w.done(); n != 8 {
		t.Errorf("%d runs are done, want 8", n)
	}
}

// Wherever Kild is killed, everybody is where they were in line, and the rate lets no one more begin.
func TestKillKeepsLineAndRate(t *testing.T) {
	t.Parallel()
	play := func(t *testing.T, at int, after bool) (writes int) {
		w := newWorld(t, 0, nil)
		w.limited("w", rules{Limit: &WorkflowLimit{AtOnce: 1}, Rate: &WorkflowRate{Starts: 3, EveryMs: 60 * minute}}, func(c *C) (any, error) {
			if _, err := c.Run("a", says(1)); err != nil {
				return nil, err
			}
			c.Sleep("s", time.Second)
			return c.Run("b", says(1))
		})
		k := &killer{at: at, after: after}
		w.wrap = func(db DB) DB { k.DB = db; return k }
		w.up()
		_ = w.e.Refresh(prj, env, svc)
		begin := func() {
			for i := range 5 {
				w.until("the start", func() bool {
					_, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "w", Key: fmt.Sprint(i)})
					return err == nil || k.isDead()
				})
			}
		}
		begin()
		asleep := func() bool {
			return k.isDead() || w.count(`SELECT count(*) FROM steps WHERE kind = 'sleep' AND state = 'open'`) == 3
		}
		w.until("the first three to sleep", asleep)
		if k.spare() {
			w.stop()
			w.wrap = nil
			w.up().describe()
			begin()
			w.until("the first three to sleep", asleep)
		}
		began := func(when string, want int) {
			w.quiet()
			w.check()
			if n := w.count(`SELECT count(*) FROM runs WHERE began > 0`); n != want {
				t.Errorf("killed at %d (after %v): %d runs have begun %s, want %d", at, after, n, when, want)
			}
		}
		began("at once", 3)
		w.pass(19 * time.Minute)
		began("before the next start", 3)
		w.pass(2 * time.Minute)
		began("after the time of one start", 4)
		w.pass(20 * time.Minute)
		began("after the time of two", 5)
		w.pass(time.Minute)
		if n := w.done(); n != 5 {
			t.Errorf("killed at %d (after %v): %d runs are done, want 5", at, after, n)
		}
		w.check()
		w.stop()
		return k.writes()
	}
	play(t, 1, false)
	n := play(t, 0, false)
	for at := 1; at <= n; at++ {
		play(t, at, true) // what is stored then is the same as before the next one
	}
}

// A lower limit stops nothing and lets nobody begin until enough places are free. Without a limit all go on.
func TestLimitLoweredAndRemoved(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	gate := make(chan struct{})
	w.limited("w", rules{Limit: &WorkflowLimit{AtOnce: 3}}, func(c *C) (any, error) {
		return c.Run("a", func() (any, error) { <-gate; return nil, nil })
	})
	w.up().describe()
	for range 9 {
		w.start("w", nil)
	}
	w.relimit("w", rules{Limit: &WorkflowLimit{AtOnce: 1}})
	w.describe()
	for i, want := range []int{2, 1, 1, 1} {
		gate <- struct{}{}
		w.until("the end of one", func() bool { return w.done() == i+1 })
		if n := w.has(); n != want {
			t.Errorf("%d runs have a place after the end of %d, want %d", n, i+1, want)
		}
	}
	w.relimit("w", rules{})
	w.describe()
	w.until("all others to begin", func() (all bool) { w.app.set(func() { all = len(w.app.begun) == 9 }); return all })
	close(gate)
	w.until("the end of all", func() bool { return w.done() == 9 })
	w.quiet()
	w.check()
}

// A rate that was used up does not hold back runs for longer than it says now: after a new version with a shorter time,
// and after the clock was ahead.
func TestUsedUpRateComesBack(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(w *world){
		"another rate": func(w *world) {
			w.relimit("w", rules{Rate: &WorkflowRate{Starts: 1, EveryMs: minute}})
			w.describe()
		},
		"the clock was ahead": func(w *world) { w.clock.add(-100 * 24 * time.Hour); w.e.Poke() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			w.limited("w", rules{Rate: &WorkflowRate{Starts: 1, EveryMs: 10 * day}}, func(c *C) (any, error) { return c.Run("a", says(1)) })
			if name != "another rate" {
				w.relimit("w", rules{Rate: &WorkflowRate{Starts: 1, EveryMs: minute}})
			}
			w.up().describe()
			w.wait(w.start("w", nil), Done)
			w.start("w", nil)
			w.quiet()
			if n := w.done(); n != 1 {
				t.Fatalf("%d runs are done, and the rate allows 1", n)
			}
			change(w)
			for range 3 {
				w.pass(time.Minute)
			}
			if n := w.done(); n != 2 {
				t.Errorf("%d runs are done, want 2", n)
			}
			w.check()
		})
	}
}

// A service is deleted whose run another one waited for: that one gets in its own line, and its turn.
func TestDropServiceServesOtherLines(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.app.current["svc_2"], w.app.code["dep_x"] = "dep_x", one("far", func(c *C) (any, error) { c.Sleep("nap", time.Hour); return 1, nil })
	w.limited("w", rules{Limit: &WorkflowLimit{AtOnce: 1}}, func(c *C) (any, error) {
		_, err := c.Call("x", "far", nil)
		return err != nil, nil
	})
	w.up().describe()
	if err := w.e.Refresh(prj, env, "svc_2"); err != nil {
		t.Fatal(err)
	}
	w.start("w", nil)
	w.quiet()
	if err := w.e.DropService(prj, env, "svc_2"); err != nil {
		t.Fatal(err)
	}
	w.quiet()
	w.check()
	if n := w.done(); n != 1 {
		t.Errorf("the run that waited for one of the deleted service never goes on")
	}
}

// A run starts another one of a workflow that has room for one. Whoever has to go, the others come to their end.
func TestChildTakesThePlaceOfItsParent(t *testing.T) {
	t.Parallel()
	for full, want := range map[string]string{FullReplace: "cancelled done", FullDrop: "done cancelled"} {
		for _, kind := range []string{KindCall, KindStart, KindSend} {
			t.Run(full+" "+kind, func(t *testing.T) {
				t.Parallel()
				w := newWorld(t, 0, nil)
				w.limited("w", rules{Limit: &WorkflowLimit{AtOnce: 1, WhenFull: full}}, func(c *C) (any, error) {
					if strings.Contains(string(c.req.Event.Data), "child") {
						return c.Run("a", says(1))
					}
					switch kind {
					case KindCall:
						_, _ = c.Call("x", "w", "child")
					case KindStart:
						_, _ = c.Start("x", "w", "child")
					default:
						_ = c.Send("x", "again", "", "child")
					}
					return c.Run("b", says(1))
				}, Trigger{Event: "again"})
				w.flow("top", func(c *C) (any, error) { _, err := c.Call("w", "w", "parent"); return err != nil, nil })
				w.up().describe()
				top := w.start("top", nil)
				w.wait(top, Done)
				w.quiet()
				w.check()
				var have string
				w.sql(func(q projdb.Querier) error {
					return q.QueryRowContext(context.Background(), `SELECT group_concat(status, ' ') FROM (SELECT status FROM runs WHERE name = 'w' ORDER BY depth, id)`).Scan(&have)
				})
				if have != want {
					t.Errorf("parent and child are %s, want %s", have, want)
				}
			})
		}
	}
}

// Who cancels the runs of one row of the line cancels no others: not those that only the rate counts under the same value.
func TestCancelOneRowOfTheLine(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.limited("w", rules{Limit: &WorkflowLimit{AtOnce: 1, Per: perCustomer}, Rate: &WorkflowRate{Starts: 1, EveryMs: minute, Per: "event.data.plan"}}, func(c *C) (any, error) {
		c.Sleep("s", time.Hour)
		return nil, nil
	})
	w.up().describe()
	nobody := w.start("w", map[string]string{"plan": "pro"})
	w.start("w", of("acme")) // of no plan
	w.quiet()
	l, _, err := w.e.Matching(context.Background(), prj, Filter{Envs: []string{env}, Name: "w", Per: NoKey, Action: Cancel, Limit: 10})
	if err != nil || !slices.Equal(l[env], []string{nobody}) {
		t.Errorf("the runs of no customer are %v (%v), want only %s", l[env], err, nobody)
	}
}
