package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
)

// Versions that were replaced and stay for their runs (versions.go, D434). The world plays the part of
// core/deploy: replace keeps what ran, and keep lets go of what the engine does not need.

// replace puts a new version in place, and the one before stays.
func (w *world) replace(id string, code map[string]*flow) {
	w.t.Helper()
	w.app.set(func() {
		if was := w.app.current[svc]; was != "" {
			w.app.kept[was] = true
		}
		delete(w.app.kept, id)
	})
	w.deploy(id, code)
}

// keep is one look at who is still needed. It answers with those that stay.
func (w *world) keep() (stay []string) {
	w.t.Helper()
	var kept []string
	now := ""
	w.app.set(func() { kept, now = slices.Sorted(maps.Keys(w.app.kept)), w.app.current[svc] })
	var l []Version
	for _, d := range kept {
		v := Version{Service: svc, Deployment: d}
		if w.app.sameCode(d, now) {
			v.Into = now
		}
		l = append(l, v)
	}
	need, err := w.e.Keep(context.Background(), prj, env, l)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, d := range kept {
		if need[d] {
			stay = append(stay, d)
		} else {
			w.app.set(func() { delete(w.app.kept, d) })
		}
	}
	return stay
}

func (w *world) where(id string) string { w.t.Helper(); return w.get(id).DeploymentID }

// Edge case 4: a hundred runs sleep while a new version comes. They wake in their own, new ones begin in the
// new one, and the old one stays exactly as long as that takes.
func TestRunsStayOnVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.up().describe()
	const n = 100
	for range n {
		w.start("w", nil)
	}
	w.quiet()
	w.replace("dep_2", one("w", inOrder("x", "y")))
	id := w.start("w", nil)
	w.quiet()
	if d := w.where(id); d != "dep_2" || w.app.ran(id+"/x") != 1 {
		t.Errorf("a new run began in %s", d)
	}
	if l := w.keep(); !slices.Equal(l, []string{"dep_1"}) {
		t.Fatalf("while its runs sleep the versions that stay are %v", l)
	}
	w.pass(30 * 24 * time.Hour) // much longer than workflows.versions.max_age
	for range 5 {
		w.pass(time.Minute) // they do not all wake in one moment
	}
	w.wait(id, Done)
	for in, want := range map[string]int{"dep_1": n, "dep_2": 1} {
		if got := w.count(`SELECT count(*) FROM runs WHERE status = 'done' AND deployment = ?`, in); got != want {
			t.Errorf("%d runs ended in %s, want %d", got, in, want)
		}
	}
	for step, times := range w.app.all() {
		if times != 1 {
			t.Errorf("%s ran %d times", step, times)
		}
	}
	if l := w.keep(); len(l) != 0 {
		t.Errorf("nobody needs %v any more", l)
	}
	w.check()
}

// Edge case 5: which versions stay. Any with a run that goes on by itself, however old; one whose runs all
// wait for a person only for workflows.versions.max_age, and nothing of these runs is lost when it ends.
func TestWhichVersionsStay(t *testing.T) {
	t.Parallel()
	const days = 24 * time.Hour
	w := newWorld(t, 0, nil)
	w.up()
	many := 100
	long := func(c *C) (any, error) {
		if _, err := c.Run("a", says(1)); err != nil {
			return nil, err
		}
		c.Sleep("nap", 90*days)
		return c.Run("b", says(2))
	}
	id := map[string]string{}
	for name, fn := range map[string]func(c *C) (any, error){
		"sleeps": long, "paused": long, "stopped": long,
		"waits": func(c *C) (any, error) { return c.Wait("w", "never", "", 90*days), nil },
		"busy": func(c *C) (any, error) {
			return c.Run("a", func() (any, error) { return nil, errors.New("not yet") }, Asked{Retries: &many})
		},
		"failed": func(c *C) (any, error) { return nil, &stepError{e: Error{Message: "no"}} },
		"done":   func(c *C) (any, error) { return 1, nil },
	} {
		w.replace("dep_"+name, one("w", fn))
		id[name] = w.start("w", nil)
		w.quiet()
	}
	w.act(id["paused"], Do{Action: Pause, By: "Kim"})
	w.act(id["stopped"], Do{Action: Pause, By: "Kim"})
	if err := w.e.at(prj, env).write(func(x *tx) error {
		return x.exec(`UPDATE runs SET status = 'stopped' WHERE id = ?`, id["stopped"])
	}); err != nil {
		t.Fatal(err)
	}
	w.replace("dep_now", one("w", long))
	need := func(when string, want ...string) {
		t.Helper()
		var l []Version
		for _, d := range []string{"sleeps", "waits", "paused", "stopped", "failed", "done", "busy", "without runs"} {
			l = append(l, Version{Service: svc, Deployment: "dep_" + d})
		}
		got, err := w.e.Keep(context.Background(), prj, env, l)
		if err != nil {
			t.Fatal(err)
		}
		have := []string{}
		for d, yes := range got {
			if yes {
				have = append(have, strings.TrimPrefix(d, "dep_"))
			}
		}
		slices.Sort(have)
		if slices.Sort(want); !slices.Equal(have, want) {
			t.Errorf("%s: needed are %v, want %v", when, have, want)
		}
	}
	later := func(d time.Duration) { t.Helper(); w.clock.add(d); w.e.Poke(); w.calm() }
	set := func(key string, v any) {
		t.Helper()
		if err := w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	need("at first", "sleeps", "waits", "paused", "stopped", "busy")
	later(71 * time.Hour)
	w.act(id["paused"], Do{Action: Resume}) // a sign of life
	w.act(id["paused"], Do{Action: Pause, By: "Kim"})
	later(2 * time.Hour)
	need("after max_age", "sleeps", "waits", "paused", "busy")
	later(70 * time.Hour)
	need("after max_age for the other one too", "sleeps", "waits", "busy")
	set("workflows.versions.max_age", (30 * days).Milliseconds())
	need("with a longer time", "sleeps", "waits", "paused", "stopped", "busy")
	later(60 * days)
	need("much later", "sleeps", "waits", "busy")
	set("workflows.versions.keep_waiting", false)
	need("when waiting is no reason to stay", "busy")

	// The server starts with a clock that is behind. Nobody can say then what is old.
	w.stop()
	w.clock.add(-50 * days)
	w.up()
	need("with a clock that is behind", "sleeps", "waits", "paused", "stopped", "busy")
	w.stop()
	w.clock.add(50 * days)
	w.up()
	need("with the clock set right", "busy")

	// They end, and their runs stay what they were. Whoever goes on with one learns what is wrong, and can move it.
	w.app.set(func() { clear(w.app.kept) })
	for name, want := range map[string]Status{"sleeps": Waiting, "paused": Paused} {
		if d := w.get(id[name]); d.Status != want || d.DeploymentID != "dep_"+name {
			t.Errorf("after the end of its version one is %s in %s", d.Status, d.DeploymentID)
		}
	}
	w.act(id["paused"], Do{Action: Resume})
	later(30 * days)
	for _, name := range []string{"sleeps", "paused"} {
		if d := w.wait(id[name], Stopped); d.Reason != goneReason {
			t.Errorf("reason %q", d.Reason)
		}
		w.act(id[name], Do{Action: Move})
		if d := w.wait(id[name], Done); d.DeploymentID != "dep_now" || w.app.ran(id[name]+"/a") != 1 {
			t.Errorf("moved, it ended in %s, ran %v", d.DeploymentID, w.app.all())
		}
	}
	w.check()
}

// Without a run in an environment no version stays, and asking makes no file. A file that cannot be read says
// nothing, so nobody may end a version for it.
func TestNoRunsNeedNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var bad atomic.Bool
	w.wrap = func(db DB) DB {
		return &sick{DB: db, bad: func(string, bool) error {
			if bad.Load() {
				return errDisk
			}
			return nil
		}}
	}
	w.up()
	ask := func() (map[string]bool, error) {
		return w.e.Keep(context.Background(), prj, env, []Version{{Service: svc, Deployment: "dep_1"}})
	}
	if need, err := ask(); err != nil || len(need) != 0 || w.db.Exists(prj, fileOf(env)) {
		t.Errorf("an environment without a run needs %v, %v", need, err)
	}
	w.flow("w", inOrder("a", "b"))
	w.describe()
	if need, err := ask(); err != nil || len(need) != 0 {
		t.Errorf("an app without a run needs %v, %v", need, err)
	}
	w.start("w", nil)
	w.quiet()
	bad.Store(true)
	if need, err := ask(); err == nil {
		t.Errorf("a file that cannot be read needs %v", need)
	}
	bad.Store(false)
	if need, err := ask(); err != nil || !need["dep_1"] {
		t.Errorf("needed is %v, %v", need, err)
	}
	if err := w.e.DropEnvironment(prj, env); err != nil {
		t.Fatal(err)
	}
	if need, err := ask(); err != nil || len(need) != 0 {
		t.Errorf("a deleted environment needs %v, %v", need, err)
	}
}

// Edge case 7: an old version does not start any more. What is due in it waits, then stops with the reason and
// does not repeat forever; what sleeps in it goes on sleeping, and the version that runs now notices nothing.
func TestHeldVersionBroken(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.flow("late", func(c *C) (any, error) { c.Sleep("nap", 48*time.Hour); return c.Run("b", says(1)) })
	w.up().describe()
	id, late := w.start("w", nil), w.start("late", nil)
	w.quiet()
	g := &versioned{fakeApp: w.app, down: map[string]error{"dep_1": &Unreached{Reason: "The service could not be started: web:1 was not found in its registry"}}}
	w.stop()
	w.apps = g
	w.up()
	w.replace("dep_2", one("w", inOrder("x")))
	w.clock.add(time.Hour)
	w.e.Poke()
	w.until("the first try", func() bool { return w.get(id).Held != "" })
	if d := w.get(id); d.Status != Running || !strings.Contains(d.Held, "web:1 was not found") {
		t.Errorf("%s, held by %q", d.Status, d.Held)
	}
	o, err := w.e.Overview(context.Background(), prj, []string{env}, 1)
	if err != nil || len(o.Versions) != 1 || o.Versions[0].DeploymentID != "dep_1" || o.Versions[0].Runs != 2 || o.Versions[0].Since == nil || !strings.Contains(o.Versions[0].Unreachable, "web:1") || o.Apps[0].Unreachable != "" {
		t.Errorf("overview %+v, %v", o, err)
	}
	if d := w.wait(w.start("w", nil), Done); d.DeploymentID != "dep_2" {
		t.Errorf("a new run ended in %s", d.DeploymentID)
	}
	for range 70 {
		w.clock.add(time.Minute)
		w.e.Poke()
		w.calm()
	}
	d := w.wait(id, Stopped)
	if !strings.HasPrefix(d.Reason, "The version of the app this run began in could not be reached for 1h0m0s (workflows.stuck.after)") || !strings.Contains(d.Reason, "web:1 was not found in its registry. Continue the run") {
		t.Errorf("reason %q", d.Reason)
	}
	if d := w.get(late); d.Status != Waiting {
		t.Errorf("the one that sleeps is %s: %s", d.Status, d.Reason)
	}
	w.until("the notice", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.told) > 0 })
	w.mu.Lock()
	if len(w.told) != 1 || w.told[0].Event != EventStuck || !slices.Equal(w.told[0].Runs, []string{id}) {
		t.Errorf("told %+v", w.told)
	}
	w.mu.Unlock()
	w.check()
	if l := w.keep(); !slices.Equal(l, []string{"dep_1"}) {
		t.Errorf("stopped runs give up their version: %v stay", l)
	}
	g.set("dep_1", nil) // somebody logged in to the registry
	w.act(id, Do{Action: Resume})
	if d := w.wait(id, Done); d.DeploymentID != "dep_1" || w.app.ran(id+"/a") != 1 || w.app.ran(id+"/b") != 1 {
		t.Errorf("it ended in %s, ran %v", d.DeploymentID, w.app.all())
	}
	w.check()
}

// A version that does not start any more, and has to wait for its turn between its tries because others are awake:
// it is given up all the same, and only the time since its first try counts.
func TestBrokenVersionWaitsForItsTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	g := &versioned{fakeApp: w.app, down: map[string]error{}}
	w.stop()
	w.apps = g
	w.up()
	w.replace("dep_2", one("w", inOrder("x")))
	waits := func(long time.Duration) {
		g.set("dep_1", &Unreached{Reason: "As many older versions of the service are awake for their runs as may be at once.", Planned: true, Again: 15 * time.Second})
		for range 4 {
			w.clock.add(long / 4)
			w.e.Poke()
			w.calm()
		}
	}
	tries := func() {
		g.set("dep_1", &Unreached{Reason: "The service could not be started: web:1 was not found in its registry"})
		w.clock.add(16 * time.Second)
		w.e.Poke()
	}
	waits(2 * time.Hour) // that alone says nothing about it
	for range 5 {
		tries()
		w.until("it was tried", func() bool { return strings.Contains(w.get(id).Held, "web:1") })
		waits(13 * time.Minute)
	}
	tries()
	if d := w.wait(id, Stopped); !strings.HasPrefix(d.Reason, "The version of the app this run began in could not be reached for 1h0m0s (workflows.stuck.after)") {
		t.Errorf("reason %q", d.Reason)
	}
	w.check()
}

// versioned is an app of which each version can be out of reach on its own.
type versioned struct {
	*fakeApp
	down map[string]error
}

func (v *versioned) set(dep string, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.down[dep] = err
}

func (v *versioned) Call(ctx context.Context, to Place, p Post) (*Raw, error) {
	v.mu.Lock()
	err := v.down[to.Deployment]
	v.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return v.fakeApp.Call(ctx, to, p)
}

// Edge case 8: a rollback to a version that is kept, and a version of the same code as the one before. Their
// runs go on in the one that serves, without being woken for it, and the kept one is needed no more.
func TestRollbackToHeld(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b", "c"))
	w.up().describe()
	first := w.start("w", nil)
	w.quiet()
	old := w.app.code["dep_1"]
	w.replace("dep_2", old) // a variable was changed: the same code
	second := w.start("w", nil)
	w.quiet()
	asked := w.app.asked()
	if l := w.keep(); len(l) != 0 || w.where(first) != "dep_2" || w.app.asked() != asked {
		t.Errorf("%v stay, the run is in %s", l, w.where(first))
	}
	w.check()
	w.replace("dep_3", one("w", inOrder("x", "y")))
	third := w.start("w", nil)
	w.pass(time.Hour)
	if a, b, c := w.where(first), w.where(second), w.where(third); a != "dep_2" || b != "dep_2" || c != "dep_3" {
		t.Errorf("the runs are in %s, %s and %s", a, b, c)
	}
	third = w.start("w", nil) // one that sleeps
	w.quiet()
	if l := w.keep(); !slices.Equal(l, []string{"dep_2"}) {
		t.Errorf("%v stay", l)
	}
	w.replace("dep_4", old) // rolled back
	if l := w.keep(); !slices.Equal(l, []string{"dep_3"}) || w.where(first) != "dep_4" {
		t.Errorf("after the rollback %v stay, and the run is in %s", l, w.where(first))
	}
	w.pass(2 * time.Hour)
	for id, dep := range map[string]string{first: "dep_4", second: "dep_4", third: "dep_3"} {
		if d := w.wait(id, Done); d.DeploymentID != dep {
			t.Errorf("a run ended in %s, want %s", d.DeploymentID, dep)
		}
	}
	for step, times := range w.app.all() {
		if times != 1 {
			t.Errorf("%s ran %d times", step, times)
		}
	}
	if l := w.keep(); len(l) != 0 {
		t.Errorf("%v stay", l)
	}
	w.check()
}

// The runs of a version whose code runs elsewhere now are all taken there when the first of them is asked,
// also if nobody looked in between.
func TestSameCodeTakesAll(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.flow("late", func(c *C) (any, error) { c.Sleep("nap", 48*time.Hour); return c.Run("b", says(1)) })
	w.up().describe()
	id, late := w.start("w", nil), w.start("late", nil)
	w.quiet()
	w.deploy("dep_2", w.app.code["dep_1"])
	w.pass(time.Hour)
	w.wait(id, Done)
	if d := w.get(late); d.DeploymentID != "dep_2" || d.Status != Waiting {
		t.Errorf("the other one is %s in %s", d.Status, d.DeploymentID)
	}
	w.check()
}

// Edge case 60: a new version gives its workflows other tries, times or names. A run of the old one keeps what its own
// code says. What it waits for runs in its version too. What it only starts begins in the new one, as long as that has it.
func TestOldVersionHasItsOwnWorkflows(t *testing.T) {
	t.Parallel()
	for how, x := range map[string]struct {
		order, ship, called, note, archive string
		back                               bool
	}{
		"changed":     {order: "order", ship: "ship", called: "dep_1", note: "dep_2", archive: "dep_1"},
		"renamed":     {order: "order-2", ship: "ship-2", called: "dep_1", note: "dep_2", archive: "dep_1"},
		"rolled back": {order: "order-2", ship: "ship-2", called: "dep_3", note: "dep_3", archive: "dep_3", back: true},
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			many, none, tried := 8, 0, 0
			long := (30 * time.Minute).Milliseconds()
			old := map[string]*flow{
				"order": {retries: &many, timeout: long, fn: func(c *C) (any, error) {
					c.Sleep("nap", 24*time.Hour)
					if _, err := c.Run("pay", func() (any, error) {
						if tried++; tried <= many {
							return nil, errors.New("the bank is closed")
						}
						return "paid", nil
					}); err != nil {
						return nil, err
					}
					for _, n := range []string{"note", "archive"} {
						if _, err := c.Start("start "+n, n, nil); err != nil {
							return nil, err
						}
					}
					return c.Call("ship it", "ship", nil)
				}},
				"ship": {fn: says2("by hand")}, "note": {fn: says2("on paper")}, "archive": {fn: says2("in a box")},
			}
			var limits sync.Map
			w.app.set(func() {
				w.app.code["dep_1"] = old
				w.app.raw = func(req *Request) *Raw {
					if req.Workflow == "order" {
						limits.Store(req.TimeoutMs, true)
					}
					return nil
				}
			})
			w.up().describe()
			id := w.start("order", nil)
			w.quiet()
			w.replace("dep_2", map[string]*flow{x.order: {retries: &none, timeout: 1000, fn: says2("at once")}, x.ship: {fn: says2("by drone")}, "note": {fn: says2("on a screen")}})
			if x.back { // to the same program, and nobody has asked it yet for its workflows
				w.app.set(func() { w.app.code["dep_3"], w.app.current[svc] = old, "dep_3" })
				if l := w.keep(); len(l) != 0 || w.where(id) != "dep_3" {
					t.Fatalf("%v stay, and the run is in %s", l, w.where(id))
				}
			}
			w.pass(24 * time.Hour)
			for range 3 * many {
				w.pass(10 * time.Minute)
			}
			d := w.wait(id, Done)
			if s := d.step("pay"); string(d.Result) != `"by hand"` || s.Retries != many || s.TimeoutMs != long || d.DeploymentID != x.called {
				t.Errorf("it gave %s in %s, with %d tries of %d ms for its step", d.Result, d.DeploymentID, s.Retries, s.TimeoutMs)
			}
			limits.Range(func(ms, _ any) bool {
				if ms != long {
					t.Errorf("its function was given %v ms", ms)
				}
				return true
			})
			for step, in := range map[string]string{"ship it": x.called, "start note": x.note, "start archive": x.archive} {
				if r := w.wait(d.step(step).RunID, Done); r.DeploymentID != in {
					t.Errorf("%s: it ran in %s, want %s", step, r.DeploymentID, in)
				}
			}
			w.check()
			w.replace("dep_4", one("order", says2(1)))
			if n := w.count(`SELECT count(*) FROM versions WHERE deployment <> 'dep_4'`); n != 0 {
				t.Errorf("%d workflows of versions that are over are still known", n)
			}
		})
	}
}

// Edge case 60: Kild has refused the list of a version, or does not have it yet. What a run of it calls begins in it all
// the same, and what it starts too, unless the version that serves has that. Its own tries count.
func TestVersionWithoutList(t *testing.T) {
	t.Parallel()
	for how, note := range map[string]string{"not asked yet": "dep_2", "refused": "dep_3"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			w.flow("order", inOrder("a"))
			w.up().describe()
			ship, none := &flow{fn: says2("by hand")}, 0
			w.app.set(func() {
				w.app.current[svc] = "dep_2"
				w.app.code["dep_2"] = map[string]*flow{"ship": ship, "note": {fn: says2("on paper")}, "archive": {fn: says2("in a box")}, "order": {retries: &none, fn: func(c *C) (any, error) {
					c.Sleep("nap", time.Hour)
					if _, err := c.Run("pay", says(1)); err != nil {
						return nil, err
					}
					for _, n := range []string{"note", "archive"} {
						if _, err := c.Start("start "+n, n, nil); err != nil {
							return nil, err
						}
					}
					return c.Call("ship it", "ship", nil)
				}}}
			})
			id := w.start("order", nil)
			w.quiet()
			if how == "refused" {
				w.app.set(func() { ship.on = []Trigger{{Cron: "now and then"}} })
				if err := w.e.Refresh(prj, env, svc); err == nil {
					t.Fatal("this is no schedule")
				}
				w.replace("dep_3", map[string]*flow{"order": {fn: says2("at once")}, "ship": {fn: says2("by drone")}, "note": {fn: says2("on a screen")}})
			}
			w.pass(time.Hour)
			d := w.wait(id, Done)
			if n := d.step("pay").Retries; string(d.Result) != `"by hand"` || how == "refused" && n != none {
				t.Errorf("it gave %s, with %d tries more for its step", d.Result, n)
			}
			for step, in := range map[string]string{"ship it": "dep_2", "start note": note, "start archive": "dep_2"} {
				if r := w.wait(d.step(step).RunID, Done); r.DeploymentID != in {
					t.Errorf("%s: it ran in %s, want %s", step, r.DeploymentID, in)
				}
			}
			w.check()
		})
	}
}

// An old version with slow steps takes no place of the one that serves, and has its own limit.
func TestOldVersionTakesNoPlace(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.service.concurrency": 2})
	gate := make(chan struct{})
	var running, most atomic.Int64
	w.flow("slow", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) {
			n := running.Add(1)
			defer running.Add(-1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			<-gate
			return 1, nil
		})
	})
	w.up().describe()
	var l []string
	for range 2 {
		l = append(l, w.start("slow", nil))
	}
	w.until("both places taken", func() bool { return running.Load() == 2 })
	w.replace("dep_2", one("quick", inOrder("a")))
	for range 5 {
		if d := w.wait(w.start("quick", nil), Done); d.DeploymentID != "dep_2" {
			t.Errorf("it ended in %s", d.DeploymentID)
		}
	}
	close(gate)
	for _, id := range l {
		if d := w.wait(id, Done); d.DeploymentID != "dep_1" {
			t.Errorf("a slow one ended in %s", d.DeploymentID)
		}
	}
	if most.Load() != 2 {
		t.Errorf("%d at once in the old version", most.Load())
	}
	w.check()
}

// Kild starts again and does not know yet which version serves. The runs of the last one and those that are in
// none share one limit from the first moment.
func TestOneLimitFromTheStart(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.service.concurrency": 1, "workflows.shutdown.timeout": 0})
	w.flow("w", inOrder("a", "b"))
	w.up().describe()
	bound := w.start("w", nil)
	w.quiet()
	w.app.set(func() {
		w.app.down = func(req *Request) error {
			if req.Run != nil {
				return &Unreached{Reason: "The service is starting."}
			}
			return nil
		}
	})
	fresh := w.start("w", nil)
	w.calm()
	w.stop()
	w.clock.add(2 * time.Hour) // both are due
	w.app.set(func() {
		w.app.down, w.app.most = nil, 0
		w.app.raw = func(*Request) *Raw { time.Sleep(20 * time.Millisecond); return nil } // long enough to meet another one
	})
	w.up()
	w.wait(bound, Done)
	w.quiet()
	w.pass(2 * time.Hour)
	w.wait(fresh, Done)
	if n := w.app.peak(); n != 1 {
		t.Errorf("%d requests at once, and 1 is allowed", n)
	}
	w.check()
}

// An app that sleeps on a schedule, or a version that waits for its turn, is no trouble: nobody is told, nothing
// stops, and the run says why it waits.
func TestPlannedWaitIsNoTrouble(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	g := &versioned{fakeApp: w.app, down: map[string]error{}}
	w.stop()
	w.apps = g
	w.up()
	w.replace("dep_2", one("w", inOrder("x")))
	g.set("dep_1", &Unreached{Reason: "As many older versions of the service are awake for their runs as may be at once.", Planned: true, Again: 15 * time.Second})
	g.set("dep_2", &Unreached{Reason: "It sleeps on a schedule.", Planned: true})
	now := w.start("w", nil)
	for range 10 {
		w.clock.add(time.Hour)
		w.e.Poke()
		w.calm()
	}
	for id, why := range map[string]string{id: "older versions", now: "on a schedule"} {
		if d := w.get(id); d.Status != Running || !strings.Contains(d.Held, why) {
			t.Errorf("%s, held by %q", d.Status, d.Held)
		}
	}
	o, err := w.e.Overview(context.Background(), prj, []string{env}, 1)
	if err != nil || o.Apps[0].Unreachable == "" || o.Apps[0].Since != nil || o.Apps[0].Again == nil || o.Versions[0].Since != nil {
		t.Errorf("overview %+v, %v", o, err)
	}
	w.mu.Lock()
	if len(w.told) != 0 {
		t.Errorf("people were told %+v", w.told)
	}
	w.mu.Unlock()
	g.set("dep_1", nil)
	w.clock.add(16 * time.Second) // it asks for its turn when it was told to, however often it was refused
	w.e.Poke()
	a := w.wait(id, Done)
	g.set("dep_2", nil)
	w.clock.add(2 * time.Minute)
	w.e.Poke()
	if b := w.wait(now, Done); a.DeploymentID != "dep_1" || b.DeploymentID != "dep_2" {
		t.Errorf("they ended in %s and %s", a.DeploymentID, b.DeploymentID)
	}
	w.check()
}

// A version that was just replaced takes no new work until its last steps are done, for minutes perhaps, and Kild
// asks it less and less often. Once it has come to rest its runs go on at once, whatever the time of the next try.
func TestRestedVersionGoesOnAtOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	g := &versioned{fakeApp: w.app, down: map[string]error{}}
	w.stop()
	w.apps = g
	w.up()
	w.replace("dep_2", one("w", inOrder("x")))
	g.set("dep_1", &Unreached{Reason: "It comes to its end.", Planned: true})
	for range 10 {
		w.clock.add(10 * time.Minute)
		w.e.Poke()
		w.calm()
	}
	g.set("dep_1", nil)
	w.e.Poke()
	w.calm()
	if d := w.get(id); d.Status != Running || d.Held == "" {
		t.Fatalf("%s, held by %q: it was asked before its time", d.Status, d.Held)
	}
	w.e.Rested(prj, env, svc, "dep_9") // another one
	w.e.Rested(prj, env, "svc_9", "dep_1")
	w.e.Rested(prj, "env_9", svc, "dep_1")
	w.calm()
	if d := w.get(id); d.Status != Running {
		t.Fatalf("it is %s after another version came to rest", d.Status)
	}
	w.e.Rested(prj, env, svc, "dep_1")
	if d := w.wait(id, Done); d.DeploymentID != "dep_1" {
		t.Errorf("it ended in %s", d.DeploymentID)
	}
	w.check()
}

// What a page says about old versions, and how to take all runs of one along so that it can end.
func TestOldVersionsAtAGlance(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.up().describe()
	a, b := w.start("w", nil), w.start("w", nil)
	w.quiet()
	w.replace("dep_2", one("w", inOrder("a", "b", "c")))
	c := w.start("w", nil)
	w.quiet()
	see := func() []WorkflowOldVersion {
		t.Helper()
		o, err := w.e.Overview(context.Background(), prj, []string{env}, 1)
		if err != nil {
			t.Fatal(err)
		}
		return o.Versions
	}
	if l := see(); len(l) != 1 || l[0].DeploymentID != "dep_1" || l[0].ServiceID != svc || l[0].Runs != 2 || l[0].Undecided != 0 || l[0].EndsAt != nil {
		t.Errorf("%+v", l)
	}
	w.act(a, Do{Action: Pause, By: "Kim"})
	if l := see(); l[0].Undecided != 1 || l[0].EndsAt != nil {
		t.Errorf("one still goes on by itself: %+v", l)
	}
	w.clock.add(time.Minute)
	w.act(b, Do{Action: Pause, By: "Kim"})
	if l := see(); l[0].Undecided != 2 || l[0].EndsAt == nil || !l[0].EndsAt.Equal(w.clock.Now().Add(72*time.Hour)) {
		t.Errorf("both wait for a person: %+v", l)
	}
	f := Filter{Envs: []string{env}, Deployment: "dep_1", Limit: 100, Action: Move}
	got, _, err := w.e.Matching(context.Background(), prj, f)
	if err != nil || len(got[env]) != 2 || slices.Contains(got[env], c) {
		t.Fatalf("in the old version are %v, %v", got, err)
	}
	if _, err := w.e.ActAll(context.Background(), prj, env, got[env], Do{Action: Move}); err != nil {
		t.Fatal(err)
	}
	if l := w.keep(); len(l) != 0 {
		t.Errorf("all its runs moved, and %v stay", l)
	}
	for _, id := range []string{a, b} {
		if w.get(id).Status == Paused {
			w.act(id, Do{Action: Resume})
		}
	}
	w.pass(3 * time.Hour)
	w.pass(3 * time.Hour)
	for _, id := range []string{a, b, c} {
		if d := w.wait(id, Done); d.DeploymentID != "dep_2" || w.app.ran(id+"/a") != 1 || w.app.ran(id+"/c") != 1 {
			t.Errorf("it ended in %s, ran %v", d.DeploymentID, w.app.all())
		}
	}
	if l := see(); len(l) != 0 {
		t.Errorf("nothing is in progress, and there is %+v", l)
	}
	w.check()
}

// Edge case 61: the new version has another name for a workflow, or none. It is listed as long as it has runs in the old
// one, so whoever deletes the service hears of them.
func TestOldWorkflowIsListed(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a"))
	w.flow("gone", func(c *C) (any, error) {
		if string(c.req.Event.Data) == `"bad"` {
			return c.Run("a", func() (any, error) { return nil, final{errors.New("no such card")} })
		}
		return inOrder("a", "b")(c)
	})
	w.up().describe()
	w.wait(w.start("gone", "bad"), Failed)
	id := w.start("gone", nil)
	w.quiet()
	see := func(want ...string) {
		t.Helper()
		o, err := w.e.Overview(context.Background(), prj, []string{env}, 1)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, x := range o.Workflows {
			last := "none"
			if len(x.Last) > 0 {
				last = string(x.Last[0].Status)
			}
			got = append(got, fmt.Sprintf("%s in %s, old %v: %d waiting, %d failed, last %s", x.Name, x.ServiceID, x.Old, x.Counts.Waiting, x.Counts.Failed, last))
		}
		if !slices.Equal(got, want) {
			t.Errorf("listed are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	see("gone in "+svc+", old false: 1 waiting, 1 failed, last waiting", "w in "+svc+", old false: 0 waiting, 0 failed, last none")
	w.replace("dep_2", one("w", inOrder("a")))
	see("gone in "+svc+", old true: 1 waiting, 1 failed, last waiting", "w in "+svc+", old false: 0 waiting, 0 failed, last none")
	w.pass(3 * time.Hour)
	w.wait(id, Done)
	see("w in " + svc + ", old false: 0 waiting, 0 failed, last none")
}

// damaged is a database whose file was set aside because it was damaged.
type damaged struct {
	DB
	at  time.Time
	err error
}

func (d *damaged) Damaged(string, string) (time.Time, error) { return d.at, d.err }

// Edge case 62: the file of an environment was damaged, and its owner is told how to get the runs back. All old versions
// wait for that for a while, although no run is known.
func TestDamagedFileKeepsVersions(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	d := &damaged{}
	w.wrap = func(db DB) DB { d.DB = db; return d }
	w.up()
	ask := func() (map[string]bool, error) {
		return w.e.Keep(context.Background(), prj, env, []Version{{Service: svc, Deployment: "dep_1"}, {Service: svc, Deployment: "dep_2", Into: "dep_3"}})
	}
	want := func(when string, stays bool) {
		t.Helper()
		if need, err := ask(); err != nil || need["dep_1"] != stays || need["dep_2"] {
			t.Errorf("%s: needed are %v, %v", when, need, err)
		}
	}
	want("nothing was damaged", false)
	d.at = w.clock.Now()
	w.clock.add(3*24*time.Hour - time.Minute)
	want("nearly three days later", true)
	w.clock.add(2 * time.Minute)
	want("after workflows.versions.max_age", false)
	if w.db.Exists(prj, fileOf(env)) {
		t.Error("looking has made a file")
	}
	d.err = errDisk
	if need, err := ask(); err == nil {
		t.Errorf("nobody knows whether it was damaged, and needed are %v", need)
	}
}

// Edge case 63: a step of an old version starts a workflow itself, as start() does inside of step.run. It begins in the
// version that serves when that has it, else in the one of the run. InProgress is what a service with Workflows off is
// asked for: its old runs still start and send.
func TestStartFromOldVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.app.set(func() {
		w.app.code["dep_1"] = map[string]*flow{"order": {fn: inOrder("a", "b")}, "note": {fn: says2("on paper")}, "archive": {fn: says2("in a box")}}
	})
	w.up().describe()
	id := w.start("order", nil)
	w.quiet()
	w.replace("dep_2", map[string]*flow{"note": {fn: says2("on a screen")}})
	start := func(self, name, from string) (string, error) {
		run, _, err := w.e.Start(Input{Project: prj, Env: env, Self: self, Name: name, From: from})
		return run, err
	}
	for name, want := range map[string]string{"note": "dep_2", "archive": "dep_1"} {
		run, err := start(svc, name, id)
		if err != nil {
			t.Fatal(name, err)
		}
		if d := w.wait(run, Done); d.DeploymentID != want {
			t.Errorf("%s ran in %s, want %s", name, d.DeploymentID, want)
		}
	}
	for _, x := range [][2]string{{svc, ""}, {"svc_2", id}} {
		if _, err := start(x[0], "archive", x[1]); err == nil {
			t.Errorf("%s started what only an old version has, from %q", x[0], x[1])
		}
	}
	on := func(service, run string) bool {
		t.Helper()
		yes, err := w.e.InProgress(context.Background(), prj, env, service, run)
		if err != nil {
			t.Error(err)
		}
		return yes
	}
	if !on(svc, id) || on("svc_2", id) || on(svc, "") || on(svc, "wr_none") {
		t.Errorf("in progress: %v, of another service %v, no run %v, unknown %v", on(svc, id), on("svc_2", id), on(svc, ""), on(svc, "wr_none"))
	}
	w.pass(time.Hour)
	if w.wait(id, Done); on(svc, id) {
		t.Error("a run that is done is in progress")
	}
	w.check()
}

// A file from before versions had a queue of their own: what is planned in it is found again.
func TestFileOfPartOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.flow("both", func(c *C) (any, error) {
		return c.All(func() (any, error) { return c.Run("fails", func() (any, error) { return nil, errors.New("not yet") }) }, func() (any, error) { c.Sleep("nap", time.Hour); return 1, nil })
	})
	w.up().describe()
	id, both := w.start("w", nil), w.start("both", nil)
	w.quiet()
	w.app.set(func() { w.app.down = func(*Request) error { return &Unreached{Reason: "away"} } })
	fresh := w.start("w", nil)
	w.calm()
	w.stop()
	err := w.db.Write(context.Background(), prj, fileOf(env), func(x *sql.Tx) error {
		for _, q := range []string{`UPDATE todo SET lane = '` + svc + `' WHERE lane <> ''`, `DROP INDEX runs_version`, `DROP TABLE versions`, `DROP INDEX runs_after`, `PRAGMA user_version = 1`} {
			if _, err := x.Exec(q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	file, err := w.db.Path(prj, fileOf(env))
	if err != nil {
		t.Fatal(err)
	}
	_ = w.db.Close()
	w.db = projdb.New(projdb.Options{Dir: filepath.Dir(filepath.Dir(file)), Config: w.cfg})
	w.app.set(func() { w.app.down = nil })
	if w.up(); w.count(`SELECT count(*) FROM versions WHERE deployment = 'dep_1' AND name IN ('w', 'both')`) != 2 {
		t.Error("nobody knows what the version of these runs has")
	}
	w.describe()
	w.check()
	w.pass(2 * time.Hour)
	for _, id := range []string{id, fresh} {
		w.pass(2 * time.Hour)
		w.wait(id, Done)
	}
	w.pass(24 * time.Hour)
	w.pass(24 * time.Hour)
	if d := w.wait(both, Failed); d.DeploymentID != "dep_1" {
		t.Errorf("it ended in %s", d.DeploymentID)
	}
	w.check()
}

// Kild ends before or after any of its writes while versions come and go. Afterwards every run goes on where it
// belongs, and nothing ran twice.
func TestKillWhileVersionsChange(t *testing.T) {
	t.Parallel()
	play := func(t *testing.T, at int, after bool) (writes int) {
		w := newWorld(t, 0, nil)
		w.app.memory = map[string]memo{} // like the SDK: a step that ended is not run again because Kild did not hear of it
		w.flow("w", inOrder("a", "b", "c"))
		old, now := w.app.code["dep_1"], one("w", inOrder("x", "y"))
		k := &killer{at: at, after: after}
		w.wrap = func(db DB) DB { k.DB = db; return k }
		w.up()
		// do is one thing that happens. It is done again if Kild ended in the middle.
		do := func(what string, fn func() error) {
			t.Helper()
			for {
				err := fn()
				if err == nil {
					w.until(what, func() bool {
						if k.isDead() {
							return true
						}
						u := w.e.at(prj, env)
						u.poke()
						u.mu.Lock()
						n := len(u.busy) + len(u.asks)
						u.mu.Unlock()
						return n == 0 && w.count(`SELECT count(*) FROM todo WHERE due <= ?`, w.clock.Now().UnixMilli()) == 0
					})
				}
				if !k.isDead() {
					if err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					return
				}
				w.stop()
				w.wrap = nil
				w.up()
				k = &killer{}
			}
		}
		start := func(key string) {
			t.Helper()
			do("start "+key, func() error {
				_, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "w", Key: key})
				return err
			})
		}
		version := func(id string, code map[string]*flow) {
			t.Helper()
			w.app.set(func() {
				w.app.kept[w.app.current[svc]] = true
				w.app.code[id], w.app.current[svc] = code, id
			})
			do("version "+id, func() error {
				if err := w.e.Refresh(prj, env, svc); err != nil {
					return err
				}
				w.e.Deployed(prj, env, svc, id)
				var l []Version
				w.app.set(func() {
					for d := range w.app.kept {
						l = append(l, Version{Service: svc, Deployment: d})
					}
				})
				for i := range l {
					if w.app.sameCode(l[i].Deployment, id) {
						l[i].Into = id
					}
				}
				need, err := w.e.Keep(context.Background(), prj, env, l)
				if err == nil {
					w.app.set(func() { maps.DeleteFunc(w.app.kept, func(d string, _ bool) bool { return !need[d] }) })
				}
				return err
			})
		}
		do("describe", func() error { return w.e.Refresh(prj, env, svc) })
		start("one")
		start("two")
		version("dep_2", old)
		start("three")
		version("dep_3", now)
		start("four")
		w.clock.add(time.Hour)
		do("an hour", func() error { w.e.Poke(); return nil })
		start("five")
		version("dep_4", old)
		start("six")
		for range 2 {
			w.clock.add(time.Hour)
			do("an hour", func() error { w.e.Poke(); return nil })
		}
		w.check()
		for key, dep := range map[string]string{"one": "dep_4", "two": "dep_4", "three": "dep_4", "four": "dep_3", "five": "dep_3", "six": "dep_4"} {
			var id, in, status string
			w.sql(func(q projdb.Querier) error {
				return q.QueryRowContext(context.Background(), `SELECT id, deployment, status FROM runs WHERE key = ?`, key).Scan(&id, &in, &status)
			})
			steps := map[string][]string{"dep_4": {"a", "b", "c"}, "dep_3": {"x", "y"}}[dep]
			if in != dep || status != string(Done) {
				t.Errorf("run %s is %s in %s, want it done in %s", key, status, in, dep)
			}
			for _, s := range steps {
				if n := w.app.ran(id + "/" + s); n != 1 {
					t.Errorf("step %s of run %s ran %d times", s, key, n)
				}
			}
		}
		if n := w.count(`SELECT count(*) FROM runs`); n != 6 {
			t.Errorf("%d runs, want 6", n)
		}
		return k.writes()
	}
	n := play(t, 0, false)
	if n < 30 {
		t.Fatalf("only %d writes: the test does not see them", n)
	}
	for at := 1; at <= n; at++ {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("write %d, after %v", at, after), func(t *testing.T) {
				t.Parallel()
				play(t, at, after)
			})
		}
	}
}
