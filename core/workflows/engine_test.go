package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oxums/kild/core/projdb"
)

// everything uses every kind of step, with a retry, branches side by side and three other workflows.
func everything(w *world) {
	var n atomic.Int64
	once := func() (any, error) { return n.Add(1), nil } // another value every time it runs
	var broke atomic.Bool
	w.flow("all", func(c *C) (any, error) {
		a, err := c.Run("a", once)
		if err != nil {
			return nil, err
		}
		c.Sleep("nap", 2*time.Second)
		b, err := c.All(
			func() (any, error) { return c.Run("b1", once) },
			func() (any, error) {
				return c.Run("b2", func() (any, error) {
					if !broke.Swap(true) {
						return nil, errors.New("not yet")
					}
					return once()
				})
			},
			func() (any, error) { c.Sleep("b3 nap", time.Second); return c.Run("b3", once) },
		)
		if err != nil {
			return nil, err
		}
		side, err := c.Start("side", "side", "x")
		if err != nil {
			return nil, err
		}
		child, err := c.Call("child", "child", 1)
		if err != nil {
			return nil, err
		}
		if err := c.Send("tell", "told", "", c.req.Run.ID); err != nil {
			return nil, err
		}
		ev := c.Wait("reply", "reply", c.req.Run.ID, 1000*time.Hour)
		if ev == nil {
			return nil, errors.New("no reply came")
		}
		return []any{a, b, side, child, ev.Data}, nil
	})
	w.flow("side", func(c *C) (any, error) { return c.Run("only", once) })
	w.flow("child", func(c *C) (any, error) {
		if _, err := c.Run("one", once); err != nil {
			return nil, err
		}
		return c.Run("two", says(42))
	})
	w.flow("listener", func(c *C) (any, error) {
		var id string
		_ = json.Unmarshal(c.req.Event.Data, &id)
		return nil, c.Send("answer", "reply", id, "hello")
	}, Trigger{Event: "told"})
}

// Edge case 1: Kild ends before or after any of its writes, with an app that
// goes on and with one that forgets. The run finishes, nothing is started or
// sent twice, and what was stored stays as it was.
func TestKillAtEveryPoint(t *testing.T) {
	t.Parallel()
	play := func(t *testing.T, at int, after, forgets bool) (writes int) {
		w := newWorld(t, fast, map[string]any{"workflows.event.keep": 0}) // the reply waits for its run, however late that is (TestEventWaitsForItsRun)
		everything(w)
		if !forgets {
			w.app.memory = map[string]memo{}
		}
		k := &killer{at: at, after: after}
		w.wrap = func(db DB) DB { k.DB = db; return k }
		w.up()
		_ = w.e.Refresh(prj, env, svc) // the first write: without it nobody listens to the event
		begin := func() string {       // like a sender that repeats until it hears an answer
			var id string
			w.until("the start", func() bool {
				var err error
				id, _, err = w.e.Start(Input{Project: prj, Env: env, Name: "all", Key: "k"})
				return err == nil || k.isDead()
			})
			return id
		}
		id := begin()
		w.until("the end or the kill", func() bool { // the end of all four: this one may be over before those it started
			return k.isDead() || id != "" && w.count(`SELECT count(*) FROM runs WHERE ended IS NOT NULL`) == 4
		})
		stored := map[string]string{}
		results := func() map[string]string {
			out := map[string]string{}
			if w.db.Exists(prj, fileOf(env)) {
				w.sql(func(q projdb.Querier) error {
					rows, err := q.QueryContext(context.Background(), `SELECT run || '/' || id, state || coalesce(CAST(result AS TEXT), '') || coalesce(error, '') FROM steps WHERE state IN ('done', 'failed')`)
					var a, b string
					return each(rows, err, func() error { err := rows.Scan(&a, &b); out[a] = b; return err })
				})
			}
			return out
		}
		if k.spare() {
			w.stop()
			stored = results()
			w.wrap = nil
			w.up().describe()
			id = begin()
		}
		d := w.wait(id, Done)
		w.quiet()
		w.check()
		for _, name := range []string{"all", "side", "child", "listener"} {
			if n := w.count(`SELECT count(*) FROM runs WHERE name = ?`, name); n != 1 {
				t.Errorf("%d runs of %s, want 1", n, name)
			}
		}
		if n := w.count(`SELECT count(*) FROM runs WHERE status <> 'done'`); n != 0 {
			t.Errorf("%d runs are not done", n)
		}
		now := results()
		for step, was := range stored {
			if now[step] != was {
				t.Errorf("the stored result of %s was %s and is %s", step, was, now[step])
			}
		}
		var res []json.RawMessage
		if err := json.Unmarshal(d.Result, &res); err != nil || len(res) != 5 || string(res[3]) != "42" || string(res[4]) != `"hello"` || string(res[0]) != string(d.step("a").Result) {
			t.Errorf("result %s", d.Result)
		}
		again := 0
		for step, n := range w.app.all() {
			if n == 0 {
				t.Errorf("%s never ran", step)
			}
			again += n - 1
		}
		if !forgets && again > 0 {
			t.Errorf("%d steps ran twice, although the app remembered them: %v", again, w.app.all())
		}
		if again > 3 { // no more than ran at once
			t.Errorf("%d steps ran twice: %v", again, w.app.all())
		}
		return k.writes()
	}
	n := play(t, 0, false, false)
	if n < 20 {
		t.Fatalf("only %d writes: the test does not see them", n)
	}
	for at := 1; at <= n; at++ {
		for i, kind := range []string{"before, app goes on", "after, app goes on", "before, app forgets", "after, app forgets"} {
			t.Run(fmt.Sprintf("write %d, %s", at, kind), func(t *testing.T) {
				t.Parallel()
				play(t, at, i%2 == 1, i >= 2)
			})
		}
	}
}

// Edge case 2: the app ends while a step runs. The first loss belongs to nobody, so the step is
// named before the next try, and what kills the app fails as a step, not as the whole run.
func TestAppDiesInStep(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	var died atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.Run("fine", says(1)); err != nil {
			return nil, err
		}
		if _, err := c.Run("kills", func() (any, error) { died.Store(true); return nil, nil }); err != nil {
			return c.Run("instead", says("other way"))
		}
		return "never", nil
	})
	w.app.lost = func(*Request) error {
		if died.Swap(false) {
			return errors.New("EOF")
		}
		return nil
	}
	w.up().describe()
	d := w.wait(w.start("w", nil), Done)
	if string(d.Result) != `"other way"` {
		t.Errorf("result %s", d.Result)
	}
	s := d.step("kills")
	if s.State != StepFailed || s.Error.Name != "NoAnswer" || len(s.Tries) != 6 {
		t.Errorf("the step: %+v", s)
	}
	if n := w.app.ran(d.ID + "/fine"); n != 1 {
		t.Errorf("the step before it ran %d times", n)
	}
	w.check()
}

// Edge case 3: the answer is lost, and the step runs again with the same key.
func TestStepKeyStable(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	w.flow("w", func(c *C) (any, error) {
		return c.All(func() (any, error) { return c.Run("pay", says(1)) }, func() (any, error) { return c.Run("mail", says(1)) })
	})
	var mu sync.Mutex
	var keys []string
	w.app.lost = func(req *Request) error {
		if req.Step != "pay" {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		if keys = append(keys, fmt.Sprintf("%s/%s", req.Run.ID, req.Step)); len(keys) < 3 {
			return errors.New("connection reset")
		}
		return nil
	}
	w.up().describe()
	id := w.start("w", nil)
	w.wait(id, Done)
	if want := []string{id + "/pay", id + "/pay", id + "/pay"}; !slices.Equal(keys, want) {
		t.Errorf("keys %v, want %v", keys, want)
	}
	if n := w.app.ran(id + "/mail"); n != 1 {
		t.Errorf("the other step ran %d times", n)
	}
}

func ref[T any](v T) *T { return &v }

func one(name string, fn func(c *C) (any, error)) map[string]*flow {
	return map[string]*flow{name: {fn: fn}}
}

func inOrder(names ...string) func(c *C) (any, error) {
	return func(c *C) (any, error) {
		for i, n := range names {
			if i > 0 {
				c.Sleep("nap "+n, time.Hour)
			}
			if _, err := c.Run(n, says(n)); err != nil {
				return nil, err
			}
		}
		return "done", nil
	}
}

// Edge case 9: a run that was moved meets other steps. It stops, says where, and goes on when the code is back.
func TestMovedRunMismatch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b", "c"))
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	w.deploy("dep_2", one("w", inOrder("a", "x", "c")))
	w.pass(2 * time.Hour)
	d := w.wait(id, Stopped)
	if !strings.Contains(d.Reason, "does not run any more") || w.app.ran(id+"/b")+w.app.ran(id+"/x") != 0 {
		t.Fatalf("a run moved to other code by itself: %s %v", d.Reason, w.app.all())
	}
	w.act(id, Do{Action: Move})
	d = w.wait(id, Stopped)
	if want := "Step 2 was `nap b` and is now `nap x`."; !strings.HasPrefix(d.Reason, want) {
		t.Errorf("reason %q, want %q", d.Reason, want)
	}
	w.deploy("dep_3", one("w", inOrder("a", "b", "c", "d")))
	w.act(id, Do{Action: Move})
	w.pass(time.Second)
	w.pass(2 * time.Hour)
	w.pass(2 * time.Hour)
	d = w.wait(id, Done)
	if n := w.app.ran(id + "/a"); n != 1 || d.DeploymentID != "dep_3" {
		t.Errorf("the first step ran %d times, and the run ended in %s", n, d.DeploymentID)
	}
	w.check()
}

// A rollback or a changed variable makes a new deployment of the same code: runs go on in it by
// themselves, and one that had stopped in between goes on when somebody continues it.
func TestSameCodeGoesOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b", "c"))
	w.up().describe()
	old := w.app.code["dep_1"]
	id, late := w.start("w", nil), w.start("w", nil)
	w.quiet()
	w.deploy("dep_2", old) // a variable was changed
	w.pass(2 * time.Hour)
	if d := w.get(id); d.Status != Waiting || d.DeploymentID != "dep_2" || w.app.ran(id+"/b") != 1 {
		t.Fatalf("after a changed variable: %s in %s: %s", d.Status, d.DeploymentID, d.Reason)
	}
	w.deploy("dep_3", one("w", inOrder("x")))
	w.pass(2 * time.Hour)
	if d := w.wait(id, Stopped); d.Reason != goneReason {
		t.Fatalf("reason %q", d.Reason)
	}
	w.act(id, Do{Action: Resume})
	w.quiet()
	if d := w.get(id); d.Status != Stopped {
		t.Fatalf("continued while its version is still gone, it is %s", d.Status)
	}
	w.deploy("dep_4", old) // rolled back
	for _, id := range []string{id, late} {
		w.act(id, Do{Action: Resume})
	}
	w.pass(2 * time.Hour)
	w.pass(2 * time.Hour)
	for _, id := range []string{id, late} {
		if d := w.wait(id, Done); d.DeploymentID != "dep_4" || w.app.ran(id+"/a") != 1 || w.app.ran(id+"/c") != 1 {
			t.Errorf("ended in %s, steps %v", d.DeploymentID, w.app.all())
		}
	}
	w.check()
}

// With on_gone move, and always with a volume, a run goes on in the new version by itself.
func TestGoneVersionMoves(t *testing.T) {
	t.Parallel()
	for _, volume := range []bool{false, true} {
		set := map[string]any{}
		if !volume {
			set["workflows.versions.on_gone"] = "move"
		}
		w := newWorld(t, 0, set)
		w.app.moves = volume
		w.flow("w", inOrder("a", "b"))
		w.up().describe()
		id := w.start("w", nil)
		w.quiet()
		w.deploy("dep_2", one("w", inOrder("a", "b")))
		w.pass(2 * time.Hour)
		if d := w.wait(id, Done); d.DeploymentID != "dep_2" || w.app.ran(id+"/a") != 1 {
			t.Errorf("volume %v: ended in %s, steps %v", volume, d.DeploymentID, w.app.all())
		}
	}
}

// Edge case 10: fifty steps side by side, one fails for good. No more than the limit run at once,
// every other one ran once, and a retry repeats only the failed one.
func TestParallelOneFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, map[string]any{"workflows.service.concurrency": 7})
	var mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		var fns []func() (any, error)
		for i := range 50 {
			fns = append(fns, func() (any, error) {
				return c.Run(fmt.Sprintf("s%d", i), func() (any, error) {
					time.Sleep(2 * time.Millisecond)
					if i == 23 && !mended.Load() {
						return nil, final{errors.New("no such card")}
					}
					return i, nil
				})
			})
		}
		l, err := c.All(fns...)
		return len(l), err
	})
	w.up().describe()
	id := w.start("w", nil)
	d := w.wait(id, Failed)
	if d.Error.Step != "s23" || d.Error.Message != "no such card" {
		t.Errorf("error %+v", d.Error)
	}
	w.quiet()
	mended.Store(true)
	w.act(id, Do{Action: Retry})
	if d = w.wait(id, Done); string(d.Result) != "50" {
		t.Errorf("result %s", d.Result)
	}
	for i := range 50 {
		if n := w.app.ran(fmt.Sprintf("%s/s%d", id, i)); n != 1 {
			t.Errorf("step %d ran %d times", i, n)
		}
	}
	if n := w.app.peak(); n > 7 {
		t.Errorf("%d requests at once, and 7 is the limit", n)
	}
	w.check()
}

// What the code did because it saw the failure is taken back with it, and the page says which steps that are before somebody retries.
func TestRetryTakesBackTheCleanUp(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.Run("reserve", says(1)); err != nil {
			return nil, err
		}
		_, err := c.Run("charge", func() (any, error) {
			if !mended.Load() {
				return nil, final{errors.New("card declined")}
			}
			return 1, nil
		})
		if err != nil {
			_, _ = c.Run("give back", says(1))
			return nil, err
		}
		return c.Run("ship", says("sent"))
	})
	w.up().describe()
	id := w.start("w", nil)
	if d := w.wait(id, Failed); !slices.Equal(d.Repeats, []string{"give back"}) {
		t.Fatalf("a retry repeats %v", d.Repeats)
	}
	mended.Store(true)
	w.act(id, Do{Action: Retry})
	d := w.wait(id, Done)
	if string(d.Result) != `"sent"` || w.app.ran(id+"/reserve") != 1 || w.app.ran(id+"/charge") != 1 || w.app.ran(id+"/give back") != 1 || len(d.Timeline) != 3 || len(d.Repeats) != 0 {
		t.Errorf("%+v, ran %v", d, w.app.all())
	}
	w.check()
}

// Edge case 11: the event comes before the run waits for it. And one that came before the run began does not count.
func TestEventBeforeWait(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	gate := make(chan struct{})
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.Run("slow", func() (any, error) { <-gate; return 1, nil }); err != nil {
			return nil, err
		}
		a := c.Wait("first", "ping", "me", time.Hour)
		b := c.Wait("second", "ping", "", time.Hour)
		return []any{a.Data, b.Data}, nil
	})
	w.up().describe()
	w.send("ping", "me", "too old")
	id := w.start("w", nil)
	w.until("the step", func() bool { return w.get(id).Busy })
	w.send("ping", "you", "other")
	w.send("ping", "me", "mine")
	close(gate)
	if d := w.wait(id, Done); string(d.Result) != `["mine","other"]` {
		t.Errorf("result %s", d.Result)
	}
	w.check()
}

func TestEventOnlySinceStart(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) { return c.Wait("x", "go", "", time.Hour), nil }, Trigger{Event: "go"})
	w.up().describe()
	w.start("w", nil) // so that events are kept with their data
	id := w.send("go", "", 1).Started[0]
	w.quiet()
	if d := w.get(id); d.Status != Waiting {
		t.Fatalf("the event that started the run also ended its wait: %s", d.Result)
	}
	if s := w.send("go", "", 2); s.Woken != 1 { // the first run took the first one
		t.Errorf("woke %d", s.Woken)
	}
	w.quiet()
	if d := w.wait(id, Done); !strings.Contains(string(d.Result), `"data":2`) {
		t.Errorf("result %s", d.Result)
	}
	// The time an event is kept ends.
	late := w.start("w", nil)
	w.quiet()
	w.pass(10 * time.Minute)
	if d := w.get(late); d.Status != Waiting {
		t.Errorf("run %s", d.Status)
	}
	w.check()
}

// Edge case 69: a run is late, or its code has other things to do first. An event that came since the run began counts when
// the run asks for it, however long ago that was. It stays in the file for as long as such a run is in progress.
func TestEventWaitsForItsRun(t *testing.T) {
	t.Parallel()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	day := func(w *world) { // passes, with other events, and what is old is deleted
		for range 3 {
			w.clock.add(8 * time.Hour)
			w.send("other", "", nil)
			w.calm()
		}
	}
	gone := func(t *testing.T, w *world) { // nobody can ask for them any more
		t.Helper()
		w.pass(20 * time.Minute)
		if n := w.count(`SELECT count(*) FROM events`); n != 0 {
			t.Errorf("%d events are left", n)
		}
		w.check()
	}
	for _, c := range []struct {
		name string
		late func(w *world, id string)
	}{
		{"its app is away", func(w *world, _ string) { day(w) }},
		{"Kild is off", func(w *world, _ string) { w.stop(); w.clock.add(24 * time.Hour); w.up().describe(); day(w) }},
		{"its environment is paused", func(w *world, _ string) {
			ok(w.e.PauseEnvironment(prj, env, "a restore"))
			day(w)
			ok(w.e.ResumeEnvironment(prj, env))
		}},
		{"somebody pauses it", func(w *world, id string) {
			w.act(id, Do{Action: Pause})
			day(w)
			w.act(id, Do{Action: Resume})
		}},
		{"its version is gone, and somebody moves it", func(w *world, id string) {
			w.deploy("dep_2", maps.Clone(w.app.code["dep_1"]))
			w.wait(id, Stopped)
			day(w)
			w.act(id, Do{Action: Move})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			var away atomic.Bool
			w.app.down = func(req *Request) error {
				if away.Load() && req.Run != nil {
					return &Unreached{Reason: "It is starting."}
				}
				return nil
			}
			w.flow("w", func(c *C) (any, error) {
				if _, err := c.Run("open the checkout", func() (any, error) { away.Store(true); return 1, nil }); err != nil {
					return nil, err
				}
				if ev := c.Wait("payment", "paid", "7", time.Hour); ev != nil {
					return ev.Data, nil
				}
				return "nobody paid", nil
			})
			w.up().describe()
			id := w.start("w", nil)
			w.until("the step", func() bool { return w.get(id).StepsDone == 1 })
			w.calm()
			if s := w.send("paid", "7", "thanks"); s.Woken != 0 {
				t.Fatalf("the run waited already: %+v", s)
			}
			c.late(w, id)
			away.Store(false)
			w.describe()
			w.pass(2 * time.Hour)
			if d := w.wait(id, Done); string(d.Result) != `"thanks"` {
				t.Errorf("result %s", d.Result)
			}
			gone(t, w)
		})
	}

	w := newWorld(t, 0, nil)
	w.flow("signup", func(c *C) (any, error) {
		c.Sleep("wait a day", 24*time.Hour)
		if ev := c.Wait("reply", "replied", "7", 72*time.Hour); ev != nil {
			return ev.Data, nil
		}
		return "remind", nil
	})
	w.flow("inbox", func(c *C) (any, error) {
		var got []string
		for range 3 {
			ev := c.Wait("next", "message", "7", 72*time.Hour)
			if ev == nil {
				return got, nil
			}
			got = append(got, string(ev.Data))
			c.Sleep("think", time.Hour)
		}
		return got, nil
	})
	w.up().describe()
	signup, inbox := w.start("signup", nil), w.start("inbox", nil)
	w.quiet()
	w.send("replied", "7", "yes")
	for i := range 3 {
		w.send("message", "7", i)
	}
	w.quiet()
	w.clock.add(10 * time.Minute)
	w.calm()
	u := w.e.at(prj, env)
	passes := func() int { u.mu.Lock(); defer u.mu.Unlock(); return u.passes }
	was := passes()
	time.Sleep(20 * time.Millisecond)
	if n := passes() - was; n > 5 {
		t.Errorf("Kild looked %d times within 20 ms for events that it keeps", n)
	}
	day(w)
	w.quiet()
	if d := w.wait(signup, Done); string(d.Result) != `"yes"` {
		t.Errorf("the reply that came during the sleep: %s", d.Result)
	}
	day(w)
	w.pass(80 * time.Hour)
	if d := w.wait(inbox, Done); string(d.Result) != `["0","1","2"]` {
		t.Errorf("three messages at once: %s", d.Result)
	}
	gone(t, w)
}

// Edge case 70: a wait has lost its race, and the code waits for the same event again. Of the open waits of a run the one
// that was asked for last hears it, and of those that were asked for together the first.
func TestNewestWaitHearsIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	race := func(fns ...func() *Event) (won *Event) {
		for _, fn := range fns {
			ends(func() {
				if ev := fn(); won == nil {
					won = ev
				}
			})
		}
		if won == nil {
			panic(suspended{})
		}
		return won
	}
	w.flow("approve-twice", func(c *C) (any, error) {
		var got []string
		for range 2 {
			got = append(got, race(func() *Event { return c.Wait("yes", "yes", "7", time.Hour) }, func() *Event { return c.Wait("no", "no", "7", time.Hour) }).Name)
		}
		return got, nil
	})
	w.flow("vote", func(c *C) (any, error) {
		return c.All(func() (any, error) { return c.Wait("first", "vote", "", time.Hour).Data, nil }, func() (any, error) { return c.Wait("second", "vote", "", time.Hour).Data, nil })
	})
	w.flow("self", func(c *C) (any, error) { // it asks first and sends then, in one answer
		return c.All(func() (any, error) { return c.Wait("told", "self", "", time.Hour) != nil, nil }, func() (any, error) { return nil, c.Send("tell", "self", "", nil) })
	})
	w.up().describe()
	if d := w.wait(w.start("self", nil), Done); string(d.Result) != "[true,null]" {
		t.Errorf("a run that waits for its own event: %s", d.Result)
	}
	approve, vote := w.start("approve-twice", nil), w.start("vote", nil)
	w.quiet()
	for _, answer := range []string{"yes", "no"} {
		w.send(answer, "7", nil)
		w.quiet()
	}
	if d := w.wait(approve, Done); string(d.Result) != `["yes","no"]` {
		t.Errorf("answers %s", d.Result)
	}
	for i := range 2 {
		w.send("vote", "", i)
	}
	if d := w.wait(vote, Done); string(d.Result) != "[0,1]" {
		t.Errorf("votes %s", d.Result)
	}
	w.check()
}

// Edge case 71: a run fails while a wait that lost its race and a newer one for the same event are open. Whether the
// event comes before Retry or after it, the newer one hears it.
func TestRetryHearsTheNewestWait(t *testing.T) {
	t.Parallel()
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprint("before Retry ", before), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			var mended atomic.Bool
			w.flow("w", func(c *C) (any, error) {
				first := ends(func() { c.Wait("a", "answer", "", 200*time.Hour) })
				if !ends(func() { c.Sleep("a day", 24*time.Hour) }) {
					if first {
						return "a", nil
					}
					panic(suspended{})
				}
				got, err := c.All(func() (any, error) { return c.Wait("b", "answer", "", 48*time.Hour) != nil, nil }, func() (any, error) {
					return c.Run("remind", func() (any, error) {
						if !mended.Load() {
							return nil, final{errors.New("the mail server is away")}
						}
						return 1, nil
					})
				})
				return got, err
			})
			w.up().describe()
			id := w.start("w", nil)
			w.pass(24*time.Hour + time.Second)
			w.wait(id, Failed)
			if before {
				w.send("answer", "", "yes")
			}
			mended.Store(true)
			w.act(id, Do{Action: Retry})
			w.quiet()
			if !before {
				w.send("answer", "", "yes")
			}
			if d := w.wait(id, Done); string(d.Result) != "[true,1]" {
				t.Errorf("the answer came, and the run says %s", d.Result)
			}
			w.check()
		})
	}
}

// Edge case 72: one answer names a wait that has lost its race and the next one for the same event, because the
// run was done again from there. The next one hears it.
func TestRerunHearsTheNewestWait(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("remind", func(c *C) (any, error) {
		for i := range 3 {
			answered := ends(func() { c.Wait("answer", "answer", "", 0) })
			if ends(func() { c.Sleep("a day", 24*time.Hour) }) {
				if _, err := c.Run("remind", says(i)); err != nil {
					return nil, err
				}
				continue
			}
			if !answered {
				panic(suspended{})
			}
			return i, nil
		}
		return "nothing", nil
	})
	w.up().describe()
	old := w.start("remind", nil)
	w.pass(24*time.Hour + time.Second)
	id := w.act(old, Do{Action: Rerun, Step: w.get(old).step("answer#2").Position})
	w.quiet()
	if s := w.send("answer", "", "yes"); s.Woken != 2 {
		t.Errorf("woke %d", s.Woken)
	}
	for _, id := range []string{old, id} {
		w.pass(100 * time.Hour)
		if d := w.wait(id, Done); string(d.Result) != "1" {
			t.Errorf("the answer came in round 1, and the run says %s", d.Result)
		}
	}
	w.check()
}

// Edge case 72: the same after an outage in which two sleeps ended. The event comes when both waits are there, or
// before the app is back, so that they are named after it.
func TestOutageHearsTheNewestWait(t *testing.T) {
	t.Parallel()
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprint("before the app is back ", before), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			var away atomic.Bool
			w.app.down = func(req *Request) error {
				if away.Load() && req.Run != nil {
					return &Unreached{Reason: "It is starting."}
				}
				return nil
			}
			w.flow("w", func(c *C) (any, error) {
				first := ends(func() { c.Sleep("first", 50*time.Minute); c.Wait("a", "answer", "", 0) })
				if !ends(func() { c.Sleep("limit", time.Hour) }) {
					if first {
						return "a", nil
					}
					panic(suspended{})
				}
				return c.Wait("b", "answer", "", 24*time.Hour) != nil, nil
			})
			w.up().describe()
			id := w.start("w", nil)
			w.quiet()
			w.stop()
			w.clock.add(70 * time.Minute)
			away.Store(before)
			w.up()
			w.calm()
			w.send("answer", "", "yes")
			away.Store(false)
			w.describe()
			w.pass(2 * time.Minute)
			w.pass(25 * time.Hour)
			if d := w.wait(id, Done); string(d.Result) != "true" {
				t.Errorf("the answer came, and the run says %s", d.Result)
			}
			w.check()
		})
	}
}

// Edge case 73: an event is delivered again after workflows.event.keep, as webhooks are. A run hears it once,
// whether it waits just then or asks later. Another run hears the second one.
func TestSameEventCountsOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) {
		var got []string
		for range 3 {
			if ev := c.Wait("paid", "paid", "", 24*time.Hour); ev != nil {
				got = append(got, ev.ID)
			}
			c.Sleep("a month", 24*time.Hour)
		}
		return got, nil
	})
	w.flow("late", func(c *C) (any, error) { return c.Wait("paid", "paid", "", 100*time.Hour).ID, nil })
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	again := func(woken int) {
		t.Helper()
		w.pass(time.Hour)
		if s, err := w.e.Send(prj, env, Event{ID: "evt_1", Name: "paid"}, ""); err != nil || s.Again || s.Woken != woken {
			t.Errorf("%+v %v, want %d woken", s, err, woken)
		}
		w.quiet()
	}
	again(1)
	again(0)
	w.pass(24 * time.Hour)
	late := w.start("late", nil)
	w.quiet()
	again(1)
	if d := w.wait(late, Done); string(d.Result) != `"evt_1"` {
		t.Errorf("the other run: %s", d.Result)
	}
	for range 5 {
		w.pass(24 * time.Hour)
	}
	if d := w.wait(id, Done); string(d.Result) != `["evt_1"]` {
		t.Errorf("one payment, and the run heard %s", d.Result)
	}
	w.check()
}

// Edge case 83: a shop gives everything that happens to an order the number of the order as its id. Those are different events,
// whether they come together or a day apart, and whether the run waits already or asks later.
func TestIdWithAnotherName(t *testing.T) {
	t.Parallel()
	for _, apart := range []time.Duration{0, 24 * time.Hour} {
		for _, later := range []time.Duration{0, 48 * time.Hour} {
			t.Run(fmt.Sprint(apart, " ", later), func(t *testing.T) {
				t.Parallel()
				w := newWorld(t, 0, nil)
				w.flow("w", func(c *C) (any, error) {
					paid := c.Wait("paid", "order.paid", "", 0)
					if later > 0 {
						c.Sleep("later", later)
					}
					shipped := c.Wait("shipped", "order.shipped", "", 100*time.Hour)
					return []bool{paid != nil, shipped != nil}, nil
				})
				w.up().describe()
				id := w.start("w", nil)
				w.quiet()
				for _, name := range []string{"order.paid", "order.shipped"} {
					if s, err := w.e.Send(prj, env, Event{ID: "order-7", Name: name}, ""); err != nil || s.Again {
						t.Fatalf("%s: %+v %v", name, s, err)
					}
					if s, err := w.e.Send(prj, env, Event{ID: "order-7", Name: name}, ""); err != nil || !s.Again {
						t.Fatalf("%s again: %+v %v", name, s, err)
					}
					w.pass(apart)
				}
				w.pass(later)
				w.pass(100 * time.Hour)
				if d := w.wait(id, Done); string(d.Result) != "[true,true]" {
					t.Errorf("the run heard %s", d.Result)
				}
				w.check()
			})
		}
	}
}

// Edge case 12: the event and the timeout at the same moment. Exactly one wins, and both ends agree which.
func TestWaitRace(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) {
		if ev := c.Wait("x", "go", "", time.Hour); ev != nil {
			return "event", nil
		}
		return "timeout", nil
	})
	w.up().describe()
	won := map[string]int{}
	for range 40 {
		id := w.start("w", nil)
		w.quiet()
		w.clock.add(time.Hour)
		var s Sent
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); s = w.send("go", "", 1) }()
		go func() { defer wg.Done(); w.e.Poke() }()
		wg.Wait()
		d := w.wait(id, Done)
		if want := map[bool]string{true: `"event"`, false: `"timeout"`}[s.Woken == 1]; string(d.Result) != want {
			t.Fatalf("the event woke %d and the run says %s", s.Woken, d.Result)
		}
		won[string(d.Result)]++
	}
	t.Log(won)
	if n := w.count(`SELECT count(*) FROM waits`); n != 0 {
		t.Errorf("%d waits are left", n)
	}
	w.check()
}

func TestSecondEventChangesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) {
		ev := c.Wait("x", "go", "", time.Hour)
		c.Sleep("nap", time.Hour)
		return ev.Data, nil
	})
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	if s := w.send("go", "", 1); s.Woken != 1 {
		t.Fatalf("woke %d", s.Woken)
	}
	if s := w.send("go", "", 2); s.Woken != 0 {
		t.Errorf("the second event woke %d", s.Woken)
	}
	w.pass(2 * time.Hour)
	if d := w.wait(id, Done); string(d.Result) != "1" {
		t.Errorf("result %s", d.Result)
	}
	// The same event twice, by its id.
	a, err := w.e.Send(prj, env, Event{Name: "go", ID: "evt-1"}, "")
	if err != nil || a.Again {
		t.Fatalf("%+v %v", a, err)
	}
	if b, err := w.e.Send(prj, env, Event{Name: "go", ID: "evt-1"}, ""); err != nil || !b.Again {
		t.Errorf("the same id counted twice: %+v %v", b, err)
	}
}

func TestTimedOutWaitIsGone(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) {
		ev := c.Wait("x", "go", "", time.Hour)
		c.Sleep("nap", time.Hour)
		return ev == nil, nil
	})
	w.up().describe()
	id := w.start("w", nil)
	w.pass(time.Hour)
	if s := w.send("go", "", 1); s.Woken != 0 {
		t.Errorf("an event after the timeout woke %d", s.Woken)
	}
	w.pass(time.Hour)
	if d := w.wait(id, Done); string(d.Result) != "true" {
		t.Errorf("result %s", d.Result)
	}
}

// Edge case 13: the clock is a day ahead for a while. What was planned then does not wait a day longer. After a
// start the clock may as well be the one that is wrong now, so everything waits for a while before it is believed.
func TestClockJump(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		w := newWorld(t, 0, nil)
		var bad atomic.Bool
		w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 30*time.Minute); return 1, nil })
		w.flow("retry", func(c *C) (any, error) {
			return c.Run("x", func() (any, error) {
				if bad.Load() {
					return nil, errors.New("no")
				}
				return 1, nil
			})
		})
		w.flow("hourly", says2(1), Trigger{Cron: "0 * * * *"})
		w.up().describe()
		w.pass(24 * time.Hour) // wrong
		sleeps := w.start("nap", nil)
		bad.Store(true)
		again := w.start("retry", nil)
		w.quiet()
		bad.Store(false)
		runs := w.count(`SELECT count(*) FROM runs WHERE name = 'hourly'`)
		if restart {
			w.stop()
		}
		w.clock.add(-24 * time.Hour)
		if restart {
			w.up().calm()
			if d := w.get(again); d.Status != Running || !strings.Contains(d.Held, "is before the last thing these workflows did") {
				t.Errorf("the run is %s, held by %q", d.Status, d.Held)
			}
			w.clock.add(5 * time.Minute)
		}
		w.e.Poke()
		w.wait(again, Done)
		if d := w.get(sleeps); d.Status != Waiting || d.NextAt.Sub(w.clock.Now()) > 30*time.Minute {
			t.Errorf("restart %v: the sleep ends in %s", restart, d.NextAt.Sub(w.clock.Now()))
		}
		w.pass(30 * time.Minute)
		w.wait(sleeps, Done)
		w.pass(31 * time.Minute)
		if n := w.count(`SELECT count(*) FROM runs WHERE name = 'hourly'`); n != runs+1 {
			t.Errorf("restart %v: %d runs of the schedule, want %d", restart, n, runs+1)
		}
		w.check()
	}
}

// Edge case 13, the other way round: the machine has no battery for its clock, which is hours behind when Kild
// starts, until it has asked for the time. Nothing is done or changed before, and then everything comes once and in time.
func TestClockBehindAtStart(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil) // at 10:00
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 24*time.Hour); return 1, nil })
	w.flow("daily", says2(1), Trigger{Cron: "0 9 * * *"})
	w.up().describe()
	w.pass(24 * time.Hour)
	id := w.start("nap", nil)
	w.quiet()
	ends := *w.get(id).NextAt
	w.stop()
	w.clock.add(-2 * time.Hour)
	asked := w.app.asked()
	w.up()
	meanwhile := w.start("nap", nil)
	w.calm()
	if d := w.get(id); !d.NextAt.Equal(ends) || !strings.Contains(d.Held, "workflows.clock.wait") {
		t.Errorf("the sleep ends at %s instead of %s, held by %q", d.NextAt, ends, d.Held)
	}
	if n := w.app.asked() - asked; n != 0 {
		t.Errorf("%d requests before the clock was right", n)
	}
	w.clock.add(2*time.Hour + time.Minute)
	w.e.Poke()
	w.quiet()
	if o, err := w.e.Overview(context.Background(), prj, []string{env}, 1); err != nil || len(o.Problems) != 0 {
		t.Errorf("problems with the right clock: %+v %v", o.Problems, err)
	}
	if d := w.get(id); d.Status != Waiting || !d.NextAt.Equal(ends) {
		t.Errorf("the run is %s, and its sleep ends at %s instead of %s", d.Status, d.NextAt, ends)
	}
	w.wait(meanwhile, Waiting)
	if n := w.count(`SELECT count(*) FROM runs WHERE name = 'daily'`); n != 1 {
		t.Errorf("%d runs for one day of the schedule", n)
	}
	w.pass(24 * time.Hour)
	w.wait(id, Done)
	w.wait(meanwhile, Done)
	w.check()
}

// Edge case 74: an event that comes while the clock is behind is no old one once the clock is right. The run that
// began before gets it.
func TestEventWhileClockIsBehind(t *testing.T) {
	t.Parallel()
	for _, behind := range []time.Duration{2 * time.Hour, 40 * 24 * time.Hour} {
		t.Run(behind.String(), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			w.flow("w", func(c *C) (any, error) {
				c.Sleep("nap", 5*time.Hour)
				return c.Wait("paid", "paid", "", time.Hour) != nil, nil
			})
			w.up().describe()
			id := w.start("w", nil)
			w.quiet()
			w.send("other", "", nil)
			w.stop()
			w.clock.add(-behind)
			w.up()
			w.send("paid", "", "7 euros")
			w.calm()
			w.clock.add(behind + 10*time.Minute)
			w.e.Poke()
			w.quiet()
			w.pass(20 * time.Minute) // the next look for what is old
			w.pass(6 * time.Hour)
			if d := w.wait(id, Done); string(d.Result) != "true" {
				t.Errorf("the payment came while the run was in progress, and it says %s", d.Result)
			}
			w.check()
		})
	}
}

// What could not be reached while the clock was hours ahead is asked again as soon as the clock is right, and not hours later.
func TestUnreachableWhileClockAhead(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a"))
	w.up().describe()
	w.quiet()
	w.clock.add(2 * time.Hour)
	w.app.set(func() {
		w.app.down = func(*Request) error { return &Unreached{Reason: "It is starting."} }
		w.app.code["dep_2"], w.app.current[svc] = one("w", inOrder("a")), "dep_2"
	})
	id := w.start("w", nil)
	w.e.Deployed(prj, env, svc, "dep_2")
	list := func() WorkflowApp {
		o, err := w.e.Overview(context.Background(), prj, []string{env}, 1)
		if err != nil || len(o.Apps) != 1 {
			t.Fatalf("%+v %v", o.Apps, err)
		}
		return o.Apps[0]
	}
	w.until("both to be refused", func() bool { return w.get(id).Held != "" && !w.get(id).Busy && list().Problem != "" })
	w.app.set(func() { w.app.down = nil })
	w.clock.add(-2 * time.Hour)
	w.e.Poke()
	w.wait(id, Done)
	w.until("the workflows of the new version", func() bool { a := list(); return a.DeploymentID == "dep_2" && a.Problem == "" })
	w.check()
}

func says2(v any) func(c *C) (any, error) { return func(*C) (any, error) { return v, nil } }

// Edge case 14: Kild was off for two days and very many runs are due. They go on over the spread, a few at a time.
func TestCatchUpSpread(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.workers": 40})
	w.flow("w", func(c *C) (any, error) { c.Sleep("nap", time.Hour); return 1, nil })
	w.up().describe()
	const n = 150 // three batches (fake_test.go), each larger than there are places
	if err := w.e.at(prj, env).write(func(t *tx) error {
		for range n {
			id, _, err := t.start(begin{Service: svc, Name: "w", Event: Event{Name: "start"}, After: -1})
			if err != nil {
				return err
			}
			r, err := t.run(id)
			if err != nil {
				return err
			}
			if err := t.answered(r, sent{deployment: "dep_1"}, &Answer{Status: 206, Steps: []Asked{{ID: "nap", Kind: KindSleep, Ms: 3_600_000}}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w.stop()
	w.clock.add(48 * time.Hour)
	w.app.set(func() { w.app.calls, w.app.most = 0, 0 })
	w.up()
	w.until("the sleeps to end", func() bool { return w.count(`SELECT count(*) FROM steps WHERE state = 'open'`) == 0 })
	w.quiet()
	now := w.clock.Now().UnixMilli()
	left := w.count(`SELECT count(*) FROM todo`)
	first, last := int64(w.count(`SELECT min(due) FROM todo`))-now, int64(w.count(`SELECT max(due) FROM todo`))-now
	if left < n*9/10 || first > 5000 || last < 25_000 || last > 30_000 {
		t.Errorf("%d runs are left, due in %d to %d ms, want them spread over 30 s", left, first, last)
	}
	w.pass(3 * time.Second) // about 15 of them
	if w.app.asked() == 0 || w.app.peak() > 10 {
		t.Errorf("%d requests, %d at once", w.app.asked(), w.app.peak())
	}
	if done := w.count(`SELECT count(*) FROM runs WHERE status = 'done'`); done+w.count(`SELECT count(*) FROM todo`) != n {
		t.Errorf("%d are done and %d are left, of %d", done, w.count(`SELECT count(*) FROM todo`), n)
	}
}

// An app that cannot be reached costs no try, one request at a time looks for it, and a deployment ends the wait.
func TestUnreachableCostsNoTry(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) { return c.Run("a", says(1)) })
	w.up().describe()
	var asked atomic.Int64
	w.app.set(func() {
		w.app.down = func(*Request) error { asked.Add(1); return &Unreached{Reason: "The service is starting."} }
	})
	var ids []string
	for range 30 {
		ids = append(ids, w.start("w", nil))
	}
	calm := func() bool {
		u := w.e.at(prj, env)
		u.mu.Lock()
		defer u.mu.Unlock()
		l := u.lanes[svc]
		return len(u.busy) == 0 && l != nil && l.fails > 0
	}
	w.until("the first try", calm)
	if n := asked.Load(); n > 10 {
		t.Errorf("%d requests at once", n)
	}
	for i := range 20 {
		before := asked.Load()
		w.clock.add(61 * time.Second)
		w.e.Poke()
		w.until("another try", func() bool { return asked.Load() > before && calm() })
		if n := asked.Load() - before; n != 1 {
			t.Errorf("round %d: %d requests to see whether the app is back", i, n)
		}
	}
	d := w.get(ids[0])
	if d.Status != Running || d.Attempt != 0 || d.Held != "The service is starting." {
		t.Errorf("%s, %d tries, held %q", d.Status, d.Attempt, d.Held)
	}
	w.app.set(func() { w.app.down = nil })
	w.e.Deployed(prj, env, svc, "dep_1") // no time has to pass
	for _, id := range ids {
		if d := w.wait(id, Done); len(d.step("a").Tries) != 0 {
			t.Errorf("tries %v", d.step("a").Tries)
		}
	}
	w.check()
}

// One request that is always refused does not stand in the way of the others.
func TestRefusedOneGoesToTheBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, map[string]any{"workflows.service.concurrency": 1})
	w.flow("w", func(c *C) (any, error) { return c.Run("a", says(1)) })
	w.up().describe()
	bad := ""
	w.app.set(func() {
		w.app.down = func(req *Request) error {
			if req.Run != nil && (bad == "" || req.Run.ID == bad) {
				bad = req.Run.ID
				return &Unreached{Reason: "busy"}
			}
			return nil
		}
	})
	first := w.start("w", nil)
	var ids []string
	for range 20 {
		ids = append(ids, w.start("w", nil))
	}
	for _, id := range ids {
		w.wait(id, Done)
	}
	if d := w.get(first); d.Status != Running {
		t.Errorf("the refused run is %s", d.Status)
	}
}

// A schedule that came due while Kild was off starts one run, wherever Kild dies, and has its next time.
func TestScheduleSurvivesOutage(t *testing.T) {
	t.Parallel()
	for at := 0; at < 6; at++ {
		for _, after := range []bool{false, true} {
			w := newWorld(t, 0, nil)
			w.flow("w", says2(1), Trigger{Cron: "0 3 * * *", Timezone: "Europe/Berlin"})
			w.up().describe()
			w.quiet()
			w.stop()
			w.clock.add(5 * 24 * time.Hour)
			if at > 0 {
				k := &killer{at: at, after: after}
				w.wrap = func(db DB) DB { k.DB = db; return k }
				w.up()
				time.Sleep(20 * time.Millisecond)
				w.stop()
				w.wrap = nil
			}
			w.up()
			w.until("the run", func() bool { return w.count(`SELECT count(*) FROM runs WHERE status = 'done'`) > 0 })
			w.quiet()
			if n := w.count(`SELECT count(*) FROM runs`); n != 1 {
				t.Errorf("killed at %d: %d runs, want 1", at, n)
			}
			next := time.UnixMilli(int64(w.count(`SELECT next FROM triggers`))).UTC()
			if d := next.Sub(w.clock.Now()); d <= 0 || d > 24*time.Hour || next.Hour() != 2 {
				t.Errorf("next at %s", next)
			}
			w.pass(24 * time.Hour)
			if n := w.count(`SELECT count(*) FROM runs`); n != 2 {
				t.Errorf("%d runs a day later, want 2", n)
			}
			w.stop()
		}
	}
}

// A step was running when Kild was cut off. After the start it is asked for at once, and an app that has the result gives it.
func TestKildRestartDuringStep(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.shutdown.timeout": 0})
	w.app.memory = map[string]memo{}
	gate, in := make(chan struct{}), make(chan struct{}, 10)
	w.flow("w", func(c *C) (any, error) {
		return c.Run("long", func() (any, error) { in <- struct{}{}; <-gate; return "result", nil })
	})
	w.up().describe()
	id := w.start("w", nil)
	<-in
	go func() { time.Sleep(20 * time.Millisecond); close(gate) }()
	w.stop()
	w.until("the app to finish", func() bool { return w.app.ran(id+"/long") == 1 })
	w.up() // the clock stands still: nothing has to run out first
	d := w.wait(id, Done)
	if string(d.Result) != `"result"` || w.app.ran(id+"/long") != 1 || w.app.began(id+"/long") != 1 {
		t.Errorf("result %s, ran %v", d.Result, w.app.all())
	}
	w.check()
}

// A run that cannot be read stops alone.
func TestBadRunHarmsNoOther(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"))
	w.up().describe()
	bad, good := w.start("w", nil), w.start("w", nil)
	w.quiet()
	if err := w.db.Write(context.Background(), prj, fileOf(env), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE steps SET error = '{broken' WHERE run = ? AND id = 'a'`, bad)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	w.pass(2 * time.Hour)
	w.wait(good, Done)
	stopped := func(id string) {
		t.Helper()
		w.sql(func(q projdb.Querier) error {
			var st, reason string
			err := q.QueryRowContext(context.Background(), `SELECT status, reason FROM runs WHERE id = ?`, id).Scan(&st, &reason)
			if st != string(Stopped) || !strings.Contains(reason, "Kild could not go on") {
				t.Errorf("the broken run is %s: %s", st, reason)
			}
			return err
		})
	}
	stopped(bad)

	// The same for one that sleeps and one that waits for an event.
	w.flow("wait", func(c *C) (any, error) { return c.Wait("reply", "go", "", 24*time.Hour), nil })
	w.describe()
	pair := func(flow string) (bad, good string) {
		bad, good = w.start(flow, nil), w.start(flow, nil)
		w.quiet()
		if err := w.db.Write(context.Background(), prj, fileOf(env), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE steps SET detail = '{broken' WHERE run = ? AND state = 'open'`, bad)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return bad, good
	}
	bad, good = pair("w")
	w.pass(2 * time.Hour)
	w.wait(good, Done)
	stopped(bad)
	bad, good = pair("wait")
	if s := w.send("go", "", 1); s.Woken != 1 {
		t.Errorf("%d runs heard the event", s.Woken)
	}
	w.wait(good, Done)
	stopped(bad)

	// And for actions on many. What needs nothing of the broken part does both.
	both := func(a string, want int) {
		t.Helper()
		if n, err := w.e.ActAll(context.Background(), prj, env, []string{bad, good}, Do{Action: a}); n != want || err != nil {
			t.Errorf("%s of a broken run and a good one: %d changed, %v, want %d", a, n, err, want)
		}
	}
	bad, good = pair("wait")
	both(Pause, 2)
	w.wait(good, Paused)
	both(Resume, 2)
	w.pass(25 * time.Hour)
	w.wait(good, Done)
	stopped(bad)
	bad, good = pair("wait")
	both(Cancel, 2)
	w.wait(good, Cancelled)
	w.flow("fails", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, final{errors.New("no such card")} })
	})
	w.describe()
	bad, good = w.start("fails", nil), w.start("fails", nil)
	w.wait(bad, Failed)
	w.wait(good, Failed)
	if err := w.db.Write(context.Background(), prj, fileOf(env), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE runs SET error = '{broken' WHERE id = ?`, bad)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	both(Retry, 1)
	w.until("the good one to try again", func() bool { return w.app.began(good+"/x") == 2 })
	w.quiet()
	if n := w.app.began(bad + "/x"); n != 1 {
		t.Errorf("the broken one was tried again, and nobody knows from where: %d", n)
	}
}

// Whoever is to hear of a failed run hears of it, also when Kild ends just then.
func TestEndIsToldAfterCrash(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, map[string]any{"workflows.notify.interval": 7 * day})
	w.flow("w", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, final{errors.New("no such card")} })
	})
	var k *killer
	w.wrap = func(db DB) DB { k = &killer{DB: db}; return k }
	w.up().describe()
	told := func() []Notice { w.mu.Lock(); defer w.mu.Unlock(); return slices.Clone(w.told) }
	w.wait(w.start("w", nil), Failed)
	w.until("the first notice", func() bool { return len(told()) == 1 })
	w.wait(w.start("w", nil), Failed)
	w.quiet()
	if n := w.count(`SELECT count(*) FROM runs WHERE told = 0`); n != 1 || len(told()) != 1 {
		t.Fatalf("%d notices wait for the interval, and %d were told", n, len(told()))
	}
	k.mu.Lock()
	k.dead = true
	k.mu.Unlock()
	w.stop()
	w.wrap = nil
	w.up()
	w.until("the second notice, after the start", func() bool { return len(told()) == 2 })
	if n := told()[1]; n.Event != EventFailed || n.Workflow != "w" || n.Count != 1 || n.Reason != "no such card" {
		t.Errorf("%+v", n)
	}
}

// Edge case 17: a hundred starts with the same key are one run.
func TestStartIsRepeatable(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) { return c.Run("a", says(1)) })
	w.up().describe()
	var wg sync.WaitGroup
	var made atomic.Int64
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, created, err := w.e.Start(Input{Project: prj, Env: env, Name: "w", Key: "order-1"}); err != nil {
				t.Error(err)
			} else if created {
				made.Add(1)
			}
		}()
	}
	wg.Wait()
	w.start("w", nil)
	if n := w.count(`SELECT count(*) FROM runs`); n != 2 || made.Load() != 1 {
		t.Errorf("%d runs, %d made, want 2 and 1", n, made.Load())
	}
	if _, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "nope"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown workflow: %v", err)
	}
}

// Edge case 18: cancel while a step runs. Its answer changes nothing, and the row says that it finished later.
func TestCancelDuringStep(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	w.flow("w", func(c *C) (any, error) {
		return c.All(
			func() (any, error) { return c.Call("child", "nap", nil) },
			func() (any, error) {
				return c.Run("long", func() (any, error) { in <- struct{}{}; <-gate; return 7, nil })
			},
		)
	})
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", time.Hour); return 1, nil })
	w.up().describe()
	id := w.start("w", nil)
	<-in
	w.act(id, Do{Action: Cancel, By: "Kim"})
	d := w.wait(id, Cancelled)
	if d.Reason != "Kim" || w.get(d.step("child").RunID).Status != Cancelled {
		t.Errorf("reason %q, the child is %s", d.Reason, w.get(d.step("child").RunID).Status)
	}
	close(gate)
	w.until("the step to end", func() bool { return w.get(id).step("long").Late })
	d = w.get(id)
	if s := d.step("long"); d.Status != Cancelled || s.State != StepSkipped || string(s.Result) != "7" {
		t.Errorf("the run is %s, the step %+v", d.Status, s)
	}
	var no Conflict
	if _, err := w.e.Act(prj, env, id, Do{Action: Cancel}); !errors.As(err, &no) || !strings.Contains(err.Error(), "it is over") {
		t.Errorf("the second cancel: %v", err)
	}
	w.check()
}

// The app does a step right away, while nobody has stored that there is one. The page names it all the same.
// Its run is moved or cancelled meanwhile: what the step gave is kept, and it does not run again.
func TestRunChangesDuringStep(t *testing.T) {
	t.Parallel()
	for _, action := range []string{Move, Cancel, Pause} {
		w := newWorld(t, 0, nil)
		gate, in := make(chan struct{}), make(chan struct{}, 1)
		code := func(c *C) (any, error) {
			v, err := c.Run("charge", func() (any, error) { in <- struct{}{}; <-gate; return 7, nil })
			if err != nil {
				return nil, err
			}
			c.Sleep("nap", time.Hour)
			return v, nil
		}
		w.flow("w", code)
		w.up().describe()
		id := w.start("w", nil)
		<-in
		d := w.get(id)
		if s := d.step("charge"); !d.Busy || !s.Busy || s.State != StepOpen || s.Position != 1 || d.Now != "charge" || d.Steps != 0 {
			t.Errorf("%s: while it runs: %+v", action, d)
		}
		if l, err := w.e.Runs(context.Background(), prj, Filter{Envs: []string{env}, Limit: 1}); err != nil || len(l) != 1 || l[0].Now != "charge" {
			t.Errorf("%s: in the list: %+v %v", action, l, err)
		}
		if action == Move {
			w.deploy("dep_2", one("w", code))
		}
		w.act(id, Do{Action: action})
		close(gate)
		w.quiet()
		if d = w.get(id); len(d.Timeline) == 0 || string(d.Timeline[0].Result) != "7" || d.Timeline[0].Busy || d.Timeline[0].Late != (action == Cancel) {
			t.Errorf("%s: after it: %+v", action, d.Timeline)
		}
		if action == Pause {
			if d.Status != Paused || len(d.Timeline) != 1 {
				t.Errorf("a paused run went on: %s %+v", d.Status, d.Timeline)
			}
			w.act(id, Do{Action: Resume})
		}
		if action != Cancel {
			w.pass(2 * time.Hour)
			if d = w.wait(id, Done); string(d.Result) != "7" {
				t.Errorf("%s: it ended with %s", action, d.Result)
			}
		} else if d.Status != Cancelled || d.step("charge").State != StepSkipped {
			t.Errorf("cancelled: %s %+v", d.Status, d.Timeline)
		}
		if n := w.app.began(id + "/charge"); n != 1 {
			t.Errorf("%s: the step ran %d times", action, n)
		}
		w.check()
		w.stop()
	}
}

// An event ends the run its sender waits for, because it gets too large with it. So one transaction changes the sender twice.
func TestEventComesBackToItsSender(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.run.max_state": 1 << 20})
	big := strings.Repeat("x", 600<<10)
	w.flow("child", func(c *C) (any, error) { c.Wait("go", "go", "", time.Hour); return "ok", nil })
	w.flow("w", func(c *C) (any, error) {
		return c.All(
			func() (any, error) {
				if _, err := c.Call("child", "child", big); err != nil {
					return err.Error(), nil
				}
				return "ok", nil
			},
			func() (any, error) { c.Sleep("nap", time.Minute); return "sent", c.Send("tell", "go", "", big) },
		)
	})
	w.up().describe()
	id := w.start("w", nil)
	w.pass(2 * time.Minute)
	d := w.wait(id, Done)
	if !strings.Contains(string(d.Result), "workflows.run.max_state") || !strings.HasSuffix(string(d.Result), `"sent"]`) {
		t.Errorf("the result is %s", d.Result)
	}
	w.check()
}

func TestCancelWhileWaitingForRetry(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, errors.New("no") })
	})
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	w.act(id, Do{Action: Cancel})
	calls := w.app.asked()
	w.pass(24 * time.Hour)
	if w.app.asked() != calls || w.count(`SELECT count(*) FROM todo`) != 0 {
		t.Errorf("a cancelled run was asked for again")
	}
	w.check()
}

// Edge case 19: a workflow that starts itself, by name or through an event, comes to an end.
func TestSelfStarting(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, map[string]any{"workflows.depth.max": 5})
	w.flow("self", func(c *C) (any, error) { return c.Start("again", "self", nil) })
	w.flow("echo", func(c *C) (any, error) { return nil, c.Send("again", "echo", "", nil) }, Trigger{Event: "echo"})
	w.up().describe()
	w.start("self", nil)
	w.send("echo", "", nil)
	w.until("both to end", func() bool { return w.count(`SELECT count(*) FROM runs WHERE status = 'failed'`) == 2 })
	w.quiet()
	if n := w.count(`SELECT count(*) FROM runs`); n != 12 {
		t.Errorf("%d runs, want 6 of each", n)
	}
	if n := w.count(`SELECT count(*) FROM runs WHERE error LIKE '%workflows.depth.max%'`); n != 2 {
		t.Errorf("%d say why", n)
	}
	var deepest string // an event that starts nothing may come from there all the same
	w.sql(func(q projdb.Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT id FROM runs WHERE depth = 5 LIMIT 1`).Scan(&deepest)
	})
	if _, err := w.e.Send(prj, env, Event{Name: "nobody.cares"}, deepest); err != nil {
		t.Errorf("an event that starts nothing: %v", err)
	}
	if _, err := w.e.Send(prj, env, Event{Name: "echo"}, deepest); !errors.As(err, new(Conflict)) {
		t.Errorf("an event that starts another one: %v", err)
	}
	w.check()
}

// Edge case 21: the file is full. Runs that are over make room for those that go on and for new ones. Once
// there are none, new runs are refused with what to do, and those in progress still get to their end.
func TestStoreFull(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 3 << 20})
	big := strings.Repeat("x", 200<<10)
	w.flow("early", func(c *C) (any, error) {
		for i := range 4 {
			c.Sleep(fmt.Sprintf("nap %d", i), time.Hour)
			if _, err := c.Run(fmt.Sprintf("s%d", i), says(big)); err != nil {
				return nil, err
			}
		}
		return "done", nil
	})
	w.flow("filler", func(c *C) (any, error) { _, err := c.Run("s", says(big)); return nil, err })
	w.flow("stays", func(c *C) (any, error) {
		_, err := c.Run("s", says(big))
		c.Wait("go", "go", "", 24*time.Hour)
		return "done", err
	})
	w.up().describe()
	early, first := w.start("early", nil), w.start("filler", nil)
	w.wait(first, Done)
	for range 20 { // 4 MB of history for a file of 3
		w.wait(w.start("filler", nil), Done)
	}
	if _, err := w.e.Detail(context.Background(), prj, env, first); !errors.Is(err, ErrNotFound) {
		t.Errorf("the run that ended first made no room: %v", err)
	}
	if o, err := w.e.Overview(context.Background(), prj, []string{env}, 1); err != nil || len(o.Problems) != 1 || !strings.Contains(o.Problems[0].Problem, "workflows.retention") {
		t.Errorf("nobody is told that history was deleted: %+v %v", o.Problems, err)
	}
	// A run that is there already takes no room.
	last, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "filler", Key: "last"})
	if err != nil {
		t.Fatal(err)
	}
	w.wait(last, Done)
	over := func() int { return w.count(`SELECT count(*) FROM runs WHERE ended IS NOT NULL`) }
	was := over()
	if id, created, err := w.e.Start(Input{Project: prj, Env: env, Name: "filler", Key: "last"}); err != nil || created || id != last || over() != was {
		t.Errorf("the same key gave %s (new: %v) instead of %s, and deleted %d runs: %v", id, created, last, was-over(), err)
	}
	for range 5 {
		w.pass(time.Hour)
	}
	if d := w.wait(early, Done); w.app.ran(d.ID+"/s3") != 1 {
		t.Errorf("steps %v", w.app.all())
	}

	var stay []string
	for len(stay) < 100 {
		id, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "stays"})
		if errors.Is(err, ErrNearlyFull) {
			if !strings.Contains(err.Error(), "projdb.file.max_bytes") {
				t.Errorf("the refusal does not say what to do: %v", err)
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		w.wait(id, Waiting)
		stay = append(stay, id)
	}
	if n := len(stay); n < 5 || n == 100 {
		t.Fatalf("refused after %d runs", n)
	}
	if s := w.send("go", "", nil); s.Woken != len(stay) {
		t.Errorf("%d of %d runs heard the event", s.Woken, len(stay))
	}
	for _, id := range stay {
		w.wait(id, Done)
	}
	w.check()
}

// The disk fails for a while. The result of a step is kept and stored later, and the step does not run again.
func TestResultThatCannotBeStored(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var bad atomic.Int64
	w.wrap = func(db DB) DB {
		return &sick{DB: db, bad: func(_ string, write bool) error {
			if write && bad.Load() > 0 {
				bad.Add(-1)
				return errDisk
			}
			return nil
		}}
	}
	w.flow("w", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { bad.Store(4); return "kept", nil })
	})
	w.up().describe()
	id := w.start("w", nil)
	if d := w.wait(id, Done); string(d.Result) != `"kept"` || w.app.began(id+"/x") != 1 {
		t.Errorf("result %s, began %d times", d.Result, w.app.began(id+"/x"))
	}
	if bad.Load() != 0 {
		t.Error("the disk never failed")
	}
}

// A project whose results cannot be stored, because the disk is full, keeps its places and its memory from nobody.
// Its history stays, since deleting it does not help.
func TestFullProjectHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.workers": 1})
	disk := &noRoom{}
	w.wrap = func(db DB) DB { disk.DB = db; return disk }
	w.flow("w", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) {
			if string(c.req.Event.Data) == "1" {
				disk.full.Store(true)
			}
			return "kept", nil
		})
	})
	w.up().describe()
	old := w.start("w", 0)
	w.wait(old, Done)
	if err := w.e.Refresh("prj_2", env, svc); err != nil {
		t.Fatal(err)
	}
	id := w.start("w", 1)
	w.until("a result that cannot be stored", func() bool {
		o, err := w.e.Overview(context.Background(), prj, []string{env}, 1)
		return err == nil && len(o.Problems) == 1 && strings.Contains(o.Problems[0].Problem, "the disk holding prj_1 is full")
	})
	other, _, err := w.e.Start(Input{Project: "prj_2", Env: env, Name: "w", Data: []byte("2")})
	if err != nil {
		t.Fatal(err)
	}
	w.until("the run of the other project", func() bool {
		d, err := w.e.Detail(context.Background(), "prj_2", env, other)
		return err == nil && d.Status == Done
	})
	if d := w.get(id); !strings.Contains(d.Held, "is full") {
		t.Errorf("the run says that it is held by %q", d.Held)
	}
	disk.full.Store(false)
	if d := w.wait(id, Done); string(d.Result) != `"kept"` || w.app.began(id+"/x") != 1 {
		t.Errorf("result %s, began %d times", d.Result, w.app.began(id+"/x"))
	}
	w.get(old) // it is there
	w.quiet()
	w.nothingTaken()
	if o, err := w.e.Overview(context.Background(), prj, []string{env}, 1); err != nil || len(o.Problems) != 0 {
		t.Errorf("problems afterwards: %+v %v", o.Problems, err)
	}
}

// A service is deleted, or its Workflows turned off, while it is asked which it has: its answer brings nothing back.
func TestAnswerAfterDelete(t *testing.T) {
	t.Parallel()
	for name, drop := range map[string]func(e *Engine) error{
		"service":     func(e *Engine) error { return e.DropService(prj, env, svc) },
		"environment": func(e *Engine) error { return e.DropEnvironment(prj, env) },
		"off":         func(e *Engine) error { return e.Off(prj, env, svc) },
	} {
		w := newWorld(t, 0, nil)
		w.flow("w", says2(1), Trigger{Cron: "@hourly"})
		in, out := make(chan struct{}), make(chan struct{})
		w.app.raw = func(*Request) *Raw { in <- struct{}{}; <-out; return nil }
		w.up().e.Deployed(prj, env, svc, "dep_1")
		<-in
		if err := drop(w.e); err != nil {
			t.Fatal(err)
		}
		close(out)
		w.stop() // when the answer was taken in
		if l, err := w.e.Services(context.Background(), prj, env); err != nil || len(l) != 0 {
			t.Errorf("%s: known afterwards: %v %v", name, l, err)
		}
		if name == "environment" && w.db.Exists(prj, fileOf(env)) {
			t.Error("the file of a deleted environment is there again")
		}
	}
}

// What is asked again is asked under the same key, so that it reaches the same replica. Steps side by side have keys of their own.
func TestSameWorkSameKey(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	keys := map[string][]string{}
	w.apps = keyed{w.app, func(req *Request, key string) {
		if req.Run != nil {
			w.app.set(func() {
				k := req.Type + " " + req.Step
				keys[k] = append(keys[k], strings.Replace(key, req.Run.ID, "run", 1))
			})
		}
	}}
	var lose atomic.Bool
	lose.Store(true)
	w.app.lost = func(req *Request) error {
		if req.Run != nil && lose.Swap(false) {
			return errors.New("EOF")
		}
		return nil
	}
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.Run("alone", says(1)); err != nil {
			return nil, err
		}
		return c.All(func() (any, error) { return c.Run("b", says(1)) }, func() (any, error) { return c.Run("c", says(1)) })
	})
	w.up().describe()
	w.wait(w.start("w", nil), Done)
	for k, want := range map[string]string{"run ": "run", "step alone": "run", "step b": "run/b", "step c": "run/c"} {
		if len(keys[k]) == 0 || slices.ContainsFunc(keys[k], func(s string) bool { return s != want }) {
			t.Errorf("%s has the keys %q, want %q", k, keys[k], want)
		}
	}
}

type keyed struct {
	Apps
	saw func(req *Request, key string)
}

func (k keyed) Call(ctx context.Context, to Place, p Post) (*Raw, error) {
	open := p.Open
	p.Open = func() (http.Header, *Body, error) {
		h, b, err := open()
		if err != nil {
			return h, b, err
		}
		var req Request
		if err := json.Unmarshal(b.Bytes(), &req); err != nil {
			return nil, nil, err
		}
		k.saw(&req, p.Key)
		return h, b, nil
	}
	return k.Apps.Call(ctx, to, p)
}

// A step that failed for good gives the same error every time the function runs again.
func TestFailedStepComesBackTheSame(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var said []string
	w.flow("w", func(c *C) (any, error) {
		_, err := c.Run("x", func() (any, error) { return nil, final{errors.New("no such card")} })
		said = append(said, fmt.Sprint(err))
		c.Sleep("nap", time.Hour)
		return c.Run("undo", says("undone"))
	})
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	w.stop()
	w.up()
	w.pass(time.Hour)
	if d := w.wait(id, Done); string(d.Result) != `"undone"` || w.app.began(id+"/x") != 1 {
		t.Errorf("result %s, began %d times", d.Result, w.app.began(id+"/x"))
	}
	for _, s := range said {
		if s != "no such card" {
			t.Errorf("the function saw %v", said)
		}
	}
}

// An app that says "goes on" and names nothing, or something else that is no SDK, ends in an error and not in a loop.
func TestAnswerWithoutProgress(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	w.flow("w", says2(1))
	w.up().describe()
	w.quiet()
	w.app.set(func() {
		w.app.calls, w.app.raw = 0, func(req *Request) *Raw {
			return &Raw{Status: 206, Header: http.Header{Mark: {"1"}}, Body: []byte(`{"status":206}`)}
		}
	})
	if d := w.wait(w.start("w", nil), Failed); d.Error.Code != "no_progress" || w.app.asked() != 6 {
		t.Errorf("%+v after %d requests", d.Error, w.app.asked())
	}
}

func TestNotAWorkflowAnswer(t *testing.T) {
	t.Parallel()
	html := http.Header{"Content-Type": {"text/html"}}
	for _, x := range []struct {
		raw   Raw
		tries bool // it uses up tries
		say   string
	}{
		{Raw{200, html, []byte("<!doctype html><title>Shop</title>")}, false, "No workflow handler answers at /.kild/workflows (status 200: <!doctype html><title>Shop</title>)"},
		{Raw{404, html, []byte("Cannot POST /.kild/workflows")}, false, "for every method and before any catch-all route"},
		{Raw{503, http.Header{"Retry-After": {"7"}}, nil}, false, "asked to come back later"},
		{Raw{401, http.Header{Mark: {"1"}}, []byte(`{"status":401,"error":{"code":"no_key","message":"x"}}`)}, false, "started before Workflows was turned on"},
		{Raw{500, html, []byte("Internal\nServer Error")}, true, "failed before the workflow began (status 500: Internal Server Error)"},
		{Raw{413, html, nil}, true, "Raise the body limit"},
		{Raw{200, http.Header{Mark: {"1"}}, []byte(`   {"status":2`)}, true, "is not complete"},
	} {
		_, err := x.raw.read()
		var no *Unreached
		if errors.As(err, &no) == x.tries || !strings.Contains(fmt.Sprint(err), x.say) {
			t.Errorf("status %d: %v", x.raw.Status, err)
		}
		if x.raw.Status == 503 && no.Again != 7*time.Second {
			t.Errorf("come back after %s", no.Again)
		}
	}
	a, err := (&Raw{202, http.Header{Mark: {"1"}}, []byte("     {\"status\":200,\"result\":1}")}).read()
	if err != nil || a.Status != 200 {
		t.Errorf("a slow answer: %+v %v", a, err)
	}
}

// What a step may not do is said to the step, once, and does not run it again.
func TestLimits(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, map[string]any{"workflows.step.max_result": 2048, "workflows.run.max_steps": 5, "workflows.run.max_state": 1 << 20, "workflows.step.max_error": 300})
	w.flow("large", func(c *C) (any, error) { return c.Run("x", says(strings.Repeat("x", 3000))) })
	w.flow("many", func(c *C) (any, error) {
		for i := range 10 {
			if _, err := c.Run(fmt.Sprint(i), says(i)); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	w.flow("long", func(c *C) (any, error) { c.Sleep("x", 9000*time.Hour); return nil, nil })
	w.flow("whole", func(c *C) (any, error) { _, err := c.Run("x", says(1)); return strings.Repeat("x", 3000), err })
	w.flow("lonely", func(c *C) (any, error) { return c.Call("x", "nobody", nil) })
	w.flow("stray", func(c *C) (any, error) {
		return c.step("x", Asked{Kind: KindStart, Workflow: "large", Service: "nope"}, nil)
	})
	w.flow("loud", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, final{errors.New(strings.Repeat("é", 3000))} })
	})
	w.up().describe()
	for name, say := range map[string]string{
		"large":  "the result of step `x` has 2.9 KiB, and 2 KiB is the most (workflows.step.max_result). The step has run and is not repeated",
		"whole":  "the result of the workflow has 2.9 KiB, and 2 KiB is the most (workflows.step.max_result). It has run to its end and is not repeated",
		"stray":  "the service `nope` has no workflow named `large` in this environment",
		"many":   "more than 5 steps (workflows.run.max_steps)",
		"long":   "(workflows.sleep.max)",
		"lonely": "there is no workflow named",
		"loud":   strings.Repeat("é", 150) + "…",
	} {
		id := w.start(name, nil)
		if d := w.wait(id, Failed); !strings.Contains(d.Error.Message, say) || w.app.began(id+"/x") > 1 {
			t.Errorf("%s: %+v, began %d times", name, d.Error, w.app.began(id+"/x"))
		}
	}
	if _, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "large", Data: json.RawMessage(`"` + strings.Repeat("x", 3000) + `"`)}); err == nil || !strings.Contains(err.Error(), "bucket") {
		t.Errorf("a start with too much data: %v", err)
	}
	w.check()
}

// A workflow that another one waits for: its result, its error, and that it was cancelled.
func TestCall(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	w.flow("good", func(c *C) (any, error) { return c.Run("x", says("good")) })
	w.flow("bad", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, final{errors.New("broken")} })
	})
	w.flow("nap", func(c *C) (any, error) { c.Sleep("x", 1000*time.Hour); return nil, nil })
	w.flow("w", func(c *C) (any, error) {
		a, err := c.Call("a", "good", nil)
		if err != nil {
			return nil, err
		}
		_, b := c.Call("b", "bad", nil)
		_, d := c.Call("d", "nap", nil)
		return []string{string(a), fmt.Sprint(b), fmt.Sprint(d)}, nil
	})
	w.up().describe()
	id := w.start("w", nil)
	w.until("the third call", func() bool { return w.get(id).step("d").RunID != "" })
	w.act(w.get(id).step("d").RunID, Do{Action: Cancel, By: "Kim"})
	d := w.wait(id, Done)
	if s := string(d.Result); !strings.Contains(s, `\"good\"`) || !strings.Contains(s, "broken") || !strings.Contains(s, "the run was cancelled: Kim") {
		t.Errorf("result %s", s)
	}
	w.quiet()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.told) != 0 {
		t.Errorf("a failure that the waiting run dealt with was told: %+v", w.told)
	}
	w.check()
}

// The way in for a restore of an environment: everything is held, nothing is lost, and it goes on.
func TestPauseEnvironment(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	w.flow("busy", func(c *C) (any, error) {
		if _, err := c.Run("long", func() (any, error) { in <- struct{}{}; <-gate; return 1, nil }); err != nil {
			return nil, err
		}
		return c.Run("next", says(2))
	})
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", time.Hour); return 1, nil })
	w.flow("hourly", says2(1), Trigger{Cron: "@hourly"})
	w.up()
	if err := w.e.PauseEnvironment(prj, "env_new", "a copy"); err != nil { // before it has any runs
		t.Fatal(err)
	}
	w.describe()
	busy, nap := w.start("busy", nil), w.start("nap", nil)
	<-in
	w.until("the sleep", func() bool { return w.get(nap).Status == Waiting })
	if err := w.e.PauseEnvironment(prj, env, "Restoring to yesterday"); err != nil {
		t.Fatal(err)
	}
	close(gate)
	w.pass(5 * time.Hour)
	later := w.start("nap", nil)
	w.pass(time.Minute)
	d := w.get(busy)
	if d.step("long").State != StepDone || w.app.began(busy+"/next") != 0 || w.get(nap).Status != Waiting || len(w.get(later).Timeline) != 0 || w.count(`SELECT count(*) FROM runs WHERE name = 'hourly'`) != 0 {
		t.Errorf("a paused environment went on: %+v", d)
	}
	if !strings.Contains(d.Held, "Restoring to yesterday") {
		t.Errorf("held: %q", d.Held)
	}
	w.check()
	if err := w.e.ResumeEnvironment(prj, env); err != nil {
		t.Fatal(err)
	}
	w.wait(busy, Done)
	w.wait(nap, Done)
	w.quiet()
	if n := w.count(`SELECT count(*) FROM runs WHERE name = 'hourly'`); n != 0 {
		t.Errorf("%d runs for the hours of the pause", n)
	}
	w.pass(time.Hour)
	if n := w.count(`SELECT count(*) FROM runs WHERE name = 'hourly'`); n != 1 {
		t.Errorf("%d runs in the hour after it, want 1", n)
	}
	w.wait(later, Done)
	paused := func(envs ...string) []PausedEnv {
		t.Helper()
		o, err := w.e.Overview(context.Background(), prj, envs, 5)
		if err != nil {
			t.Fatal(err)
		}
		return o.Paused
	}
	if l := paused(env, "env_new"); len(l) != 1 || l[0].EnvironmentID != "env_new" || !l[0].ByKild {
		t.Errorf("paused: %+v", l)
	}
	w.check()

	// A person has paused it too: the end of the restore does not end that, and the other way round.
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(w.e.Hold(prj, env, "Kim"))
	ok(w.e.PauseEnvironment(prj, env, "Restoring to yesterday"))
	nap = w.start("nap", nil)
	if l := paused(env); len(l) != 1 || !l[0].ByKild || l[0].Reason != "Restoring to yesterday" {
		t.Errorf("paused by both: %+v", l)
	}
	if err := w.e.Release(prj, env, false); !errors.As(err, new(Conflict)) || !strings.Contains(err.Error(), "Restoring to yesterday") {
		t.Errorf("continued during a restore: %v", err)
	}
	ok(w.e.ResumeEnvironment(prj, env))
	w.pass(time.Minute)
	if l := paused(env); len(l) != 1 || l[0].ByKild || l[0].Reason != "Kim" || w.app.asked() == 0 || len(w.get(nap).Timeline) != 0 {
		t.Errorf("after the restore: %+v, and the run has %+v", l, w.get(nap).Timeline)
	}
	ok(w.e.Release(prj, env, false))
	w.pass(time.Hour)
	w.wait(nap, Done)
	ok(w.e.PauseEnvironment(prj, env, "a restore that broke off"))
	ok(w.e.Release(prj, env, true))
	if l := paused(env); len(l) != 0 {
		t.Errorf("still held after force: %+v", l)
	}
	w.check()
}

// Run again from a step: a new run with the results before it.
func TestRerun(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b", "c"))
	w.up().describe()
	id := w.start("w", 1)
	w.pass(time.Hour)
	w.pass(time.Hour)
	w.wait(id, Done)
	again, err := w.e.Act(prj, env, id, Do{Action: Rerun, Step: w.get(id).step("b").Position})
	if err != nil {
		t.Fatal(err)
	}
	w.quiet()
	d := w.get(again)
	if again == id || w.app.ran(again+"/a") != 0 || w.app.ran(again+"/b") != 1 || !d.step("a").TakenOver || d.step("b").TakenOver || d.OriginID != id || string(d.Input) != "1" {
		t.Errorf("%+v, ran %v", d, w.app.all())
	}
	w.pass(time.Hour)
	w.wait(again, Done)
	whole, err := w.e.Act(prj, env, id, Do{Action: Rerun})
	if err != nil {
		t.Fatal(err)
	}
	w.quiet()
	if w.app.ran(whole+"/a") != 1 {
		t.Errorf("from the start: %v", w.app.all())
	}
	if _, err := w.e.Act(prj, env, id, Do{Action: Rerun, Step: 99}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a step that is not there: %v", err)
	}
	w.check()
}

// Edge case 77: a run fails while a later step still runs. Run again from that one takes over what the steps before it
// did, also what the function had not seen when it asked for it, and not the failure that ended the run.
func TestRerunKeepsWhatWasBefore(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	began, failed := make(chan struct{}), make(chan struct{})
	var mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		id := c.req.Run.ID
		return c.All(func() (any, error) {
			if _, err := c.Run("a1", says(1)); err != nil {
				return nil, err
			}
			return c.Run("a2", func() (any, error) {
				if !mended.Load() {
					close(began)
					<-failed
				}
				return 2, nil
			})
		}, func() (any, error) {
			return c.Run("b1", func() (any, error) { <-began; return 3, nil })
		}, func() (any, error) {
			return c.Run("c1", func() (any, error) {
				if mended.Load() {
					return 4, nil
				}
				w.until("b1 to be stored", func() bool { return w.get(id).step("b1").State == StepDone })
				return nil, final{errors.New("no")}
			})
		})
	})
	w.up().describe()
	id := w.start("w", nil)
	d := w.wait(id, Failed)
	mended.Store(true)
	close(failed)
	w.quiet()
	for _, x := range []struct {
		from string
		ran  map[string]int
	}{
		{"a2", map[string]int{"a1": 0, "b1": 0, "c1": 1, "a2": 1}},
		{"c1", map[string]int{"a1": 0, "b1": 0, "c1": 1, "a2": 1}},
		{"b1", map[string]int{"a1": 0, "b1": 1, "c1": 1, "a2": 1}},
	} {
		again := w.act(id, Do{Action: Rerun, Step: d.step(x.from).Position})
		if d := w.wait(again, Done); string(d.Result) != "[2,3,4]" {
			t.Errorf("from %s: result %s", x.from, d.Result)
		}
		for step, n := range x.ran {
			if got := w.app.ran(again + "/" + step); got != n {
				t.Errorf("from %s: %s ran %d times, want %d", x.from, step, got, n)
			}
		}
	}
	w.check()
}

// Edge case 80: a step takes so long that the workflow gives up. Somebody mends the cause and runs it again from that step:
// the time begins anew, or it would be over at once.
func TestRerunAfterTheLimit(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		work := ends(func() {
			_, _ = c.Run("a", says(1))
			_, _ = c.Run("x", func() (any, error) {
				if !mended.Load() {
					return nil, errors.New("the mail server is away")
				}
				return 2, nil
			}, Asked{Retries: ref(1000)})
		})
		late := ends(func() { c.Sleep("limit", time.Hour) })
		switch { // whichever came first, as the SDK hands them out
		case work && (!late || c.have["x"].Seq < c.have["limit"].Seq):
			return "sent", nil
		case late:
			return "too late", nil
		}
		panic(suspended{})
	})
	w.up().describe()
	id := w.start("w", nil)
	w.pass(time.Hour + time.Second)
	d := w.wait(id, Done)
	if string(d.Result) != `"too late"` {
		t.Fatalf("%s", d.Result)
	}
	mended.Store(true)
	again := w.act(id, Do{Action: Rerun, Step: d.step("x").Position})
	if d := w.wait(again, Done); string(d.Result) != `"sent"` || !d.step("a").TakenOver || w.app.ran(again+"/a") != 0 {
		t.Errorf("run again from x: %s, a is taken over: %v", d.Result, d.step("a").TakenOver)
	}
	w.check()
}

// Edge case 81: of steps side by side one fails. The others end in any order, one of them only after the run. Run again from
// one of them, it takes over what all before that one did, and nothing of those behind it.
func TestRerunOfFanOut(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var mended atomic.Bool
	over := make(chan struct{})
	w.flow("w", func(c *C) (any, error) {
		id := c.req.Run.ID
		one := func(name string, first func() error) func() (any, error) {
			return func() (any, error) {
				return c.Run(name, func() (any, error) {
					if !mended.Load() {
						if err := first(); err != nil {
							return nil, err
						}
					}
					return name, nil
				})
			}
		}
		after := func(name string) {
			w.until(name+" to be stored", func() bool { return w.get(id).step(name).State == StepDone })
		}
		return c.All(
			one("a", func() error { <-over; return nil }),
			one("b", func() error { after("d"); return nil }),
			one("c", func() error {
				after("b")
				w.until("a to be at work", func() bool { return w.app.began(id+"/a") > 0 })
				return final{errors.New("no")}
			}),
			one("d", func() error { return nil }),
		)
	})
	w.up().describe()
	id := w.start("w", nil)
	d := w.wait(id, Failed)
	close(over)
	w.until("the late one to be stored", func() bool { return w.get(id).step("a").Late })
	w.pass(time.Second)
	mended.Store(true)
	for from, want := range map[string]string{"a": "abcd", "b": "bcd", "c": "cd", "d": "cd"} {
		again := w.act(id, Do{Action: Rerun, Step: d.step(from).Position})
		d := w.wait(again, Done)
		ran := ""
		for _, name := range []string{"a", "b", "c", "d"} {
			n := w.app.ran(again + "/" + name)
			if n > 0 {
				ran += name
			}
			if d.step(name).TakenOver != (n == 0) {
				t.Errorf("from %s: %s ran %d times, and is taken over: %v", from, name, n, d.step(name).TakenOver)
			}
		}
		if ran != want || string(d.Result) != `["a","b","c","d"]` {
			t.Errorf("from %s: %s ran, want %s. Result %s", from, ran, want, d.Result)
		}
	}
	w.check()
}

// Edge case 82: the code had dealt with a failure, and another step was retried. Run again from that one, the first one is
// tried anew, so what the code did instead of it is not taken over: it would not ask for that.
func TestRerunAfterRetry(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var retried, mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		id := c.req.Run.ID
		return c.All(func() (any, error) {
			return c.Run("x", func() (any, error) {
				if retried.Load() {
					return "x", nil
				}
				w.until("the other branch", func() bool { s := w.get(id).step("instead"); return s != nil && s.State == StepDone })
				return nil, final{errors.New("no")}
			})
		}, func() (any, error) {
			if v, err := c.Run("a", func() (any, error) {
				if mended.Load() {
					return "a", nil
				}
				return nil, final{errors.New("no")}
			}); err == nil {
				return v, nil
			}
			return c.Run("instead", says("instead"))
		})
	})
	w.up().describe()
	id := w.start("w", nil)
	w.wait(id, Failed)
	retried.Store(true)
	w.act(id, Do{Action: Retry})
	d := w.wait(id, Done)
	if string(d.Result) != `["x","instead"]` || d.step("x").Position <= d.step("instead").Position {
		t.Fatalf("%s, %+v", d.Result, d.Timeline)
	}
	mended.Store(true)
	again := w.act(id, Do{Action: Rerun, Step: d.step("x").Position})
	if d := w.wait(again, Done); string(d.Result) != `["x","a"]` {
		t.Errorf("%s", d.Result)
	}
	w.check()
}

// Edge case 84: two steps fail at the same moment, somebody tries again, and one of them ends only after the run has failed once
// more. It was asked for behind results that Retry took back, so in a new run it has to come behind all numbers of the old one.
func TestRerunTakesLateAfterRetry(t *testing.T) {
	t.Parallel()
	for _, then := range []string{Rerun, Retry} {
		t.Run(then, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			var stage atomic.Int64
			slow := []chan struct{}{make(chan struct{}), make(chan struct{})}
			in := make(chan struct{}) // z fails when the other one is at work, and not before that
			no := final{errors.New("no")}
			w.flow("w", func(c *C) (any, error) {
				if _, err := c.Run("a", says(1)); err != nil {
					return nil, err
				}
				v, err := c.All(func() (any, error) {
					if _, err := c.Run("x", func() (any, error) {
						switch stage.Load() {
						case 0:
							return nil, no
						case 1:
							in <- struct{}{}
							<-slow[0]
						}
						return 2, nil
					}); err != nil {
						return nil, err
					}
					return c.Run("x2", func() (any, error) {
						if stage.Load() == 2 {
							in <- struct{}{}
							<-slow[1]
						}
						return 3, nil
					})
				}, func() (any, error) {
					return c.Run("z", func() (any, error) {
						switch stage.Load() {
						case 1, 2:
							<-in
						case 3:
							return 4, nil
						}
						return nil, no
					})
				})
				if err != nil && stage.Load() == 0 { // both are stored before the function says so
					w.until("both failures", func() bool { return w.count(`SELECT count(*) FROM steps WHERE state = 'failed'`) == 2 })
				}
				return v, err
			})
			w.up().describe()
			id := w.start("w", nil)
			w.wait(id, Failed)
			w.quiet()
			stage.Store(1)
			w.act(id, Do{Action: Retry})
			d := w.wait(id, Failed)
			close(slow[0])
			w.until("x to end", func() bool { return w.get(id).step("x").Late })
			w.pass(time.Second)
			stage.Store(2)
			again := w.act(id, Do{Action: Rerun, Step: d.step("z").Position})
			d = w.wait(again, Failed)
			close(slow[1])
			w.until("x2 to end", func() bool { return w.get(again).step("x2").Late })
			w.pass(time.Second)
			w.check()
			stage.Store(3)
			last := w.act(again, Do{Action: then, Step: d.step("z").Position})
			if d := w.wait(last, Done); string(d.Result) != "[3,4]" {
				t.Errorf("%s", d.Result)
			}
			if x, x2 := w.app.ran(again+"/x")+w.app.ran(last+"/x"), w.app.ran(again+"/x2"); x != 0 || x2 != 1 || then == Rerun && w.app.ran(last+"/x2") != 0 {
				t.Errorf("a finished step ran again: x %d times, x2 %d times", x, x2)
			}
			w.check()
		})
	}
}

// Edge case 85: a run has failed, and the workflow it called goes on by itself and ends. Retry and Run again both take its
// result, so that the customer pays once.
func TestCalledRunEndsLater(t *testing.T) {
	t.Parallel()
	for _, how := range []string{Retry, Rerun} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			var mended atomic.Bool
			goOn := make(chan struct{})
			w.flow("charge", func(c *C) (any, error) {
				return c.Run("pay", func() (any, error) { <-goOn; return "paid", nil })
			})
			w.flow("order", func(c *C) (any, error) {
				return c.All(func() (any, error) { return c.Call("charge", "charge", nil) }, func() (any, error) {
					return c.Run("x", func() (any, error) {
						if !mended.Load() {
							return nil, final{errors.New("no")}
						}
						return 1, nil
					})
				})
			})
			w.up().describe()
			id := w.start("order", nil)
			d := w.wait(id, Failed)
			close(goOn)
			w.wait(d.step("charge").RunID, Done)
			w.pass(time.Second)
			mended.Store(true)
			id = w.act(id, Do{Action: how, Step: d.step("x").Position})
			if d := w.wait(id, Done); string(d.Result) != `["paid",1]` {
				t.Errorf("%s", d.Result)
			}
			if n := w.count(`SELECT count(*) FROM runs WHERE name = 'charge'`); n != 1 {
				t.Errorf("the customer paid %d times", n)
			}
			w.check()
		})
	}
}

// A service is deleted. Whoever waited for one of its runs goes on with an error, and nothing of it is left.
func TestDropService(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.app.current["svc_2"], w.app.code["dep_x"] = "dep_x", one("far", func(c *C) (any, error) { c.Sleep("nap", time.Hour); return 1, nil })
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.Call("x", "far", nil); err != nil {
			return err.Error(), nil
		}
		return nil, nil
	})
	w.up().describe()
	if err := w.e.Refresh(prj, env, "svc_2"); err != nil {
		t.Fatal(err)
	}
	id := w.start("w", nil)
	w.quiet()
	ctx := context.Background()
	if n, err := w.e.ActiveRuns(ctx, prj); err != nil || n[svc] != 1 || n["svc_2"] != 1 || n[env] != 2 || n[prj] != 2 {
		t.Errorf("active runs %v %v", n, err)
	}
	if l, err := w.e.Services(ctx, prj, env); err != nil || !slices.Equal(l, []string{svc, "svc_2"}) || !w.e.Knows(ctx, prj, env, "svc_2") {
		t.Errorf("services %v %v", l, err)
	}
	if l := w.e.Environments(prj); !slices.Equal(l, []string{env}) {
		t.Errorf("environments %v", l)
	}
	if err := w.e.DropService(prj, env, "svc_2"); err != nil {
		t.Fatal(err)
	}
	if d := w.wait(id, Done); !strings.Contains(string(d.Result), "its service was deleted") {
		t.Errorf("result %s", d.Result)
	}
	if n := w.count(`SELECT (SELECT count(*) FROM runs WHERE service = 'svc_2') + (SELECT count(*) FROM apps WHERE service = 'svc_2') + (SELECT count(*) FROM definitions WHERE service = 'svc_2')`); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	if l, err := w.e.Services(ctx, prj, env); err != nil || !slices.Equal(l, []string{svc}) || w.e.Knows(ctx, prj, env, "svc_2") {
		t.Errorf("services afterwards %v %v", l, err)
	}
	w.check()
	if err := w.e.DropEnvironment(prj, env); err != nil {
		t.Fatal(err)
	}
	if w.db.Exists(prj, fileOf(env)) || len(w.e.Environments(prj)) != 0 {
		t.Error("the environment still has its file")
	}
	if _, err := w.e.Detail(ctx, prj, env, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("a run of a deleted environment: %v", err)
	}
}

// Old runs go, runs in progress stay however old they are.
func TestRetention(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("quick", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 100*24*time.Hour); return 1, nil })
	w.up().describe()
	old, nap := w.start("quick", nil), w.start("nap", nil)
	w.send("go", "", 1) // the sleeping run may ask for it
	events := func() int { return w.count(`SELECT count(*) FROM events`) }
	w.pass(29 * 24 * time.Hour)
	if n := events(); n != 1 {
		t.Errorf("%d events after 29 days, want 1", n)
	}
	young := w.start("quick", nil)
	w.pass(48 * time.Hour)
	if n := events(); n != 0 {
		t.Errorf("%d events after 31 days", n)
	}
	if _, err := w.e.Detail(context.Background(), prj, env, old); !errors.Is(err, ErrNotFound) {
		t.Errorf("the old run: %v", err)
	}
	if n := w.count(`SELECT count(*) FROM steps WHERE run = ?`, old); n != 0 {
		t.Errorf("%d steps are left of it", n)
	}
	w.get(young)
	if d := w.get(nap); d.Status != Waiting {
		t.Errorf("the sleeping run is %s", d.Status)
	}
}

// Failures of one workflow are told together, and not more often than workflows.notify.interval.
func TestNotices(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, final{errors.New("no")} })
	})
	w.up().describe()
	w.wait(w.start("w", nil), Failed)
	for range 5 {
		w.wait(w.start("w", nil), Failed)
	}
	w.quiet()
	told := func() []Notice { w.mu.Lock(); defer w.mu.Unlock(); return slices.Clone(w.told) }
	first := told()
	w.pass(11 * time.Minute)
	all := told()
	sum := 0
	for _, n := range all {
		sum += n.Count
	}
	if len(first) != 1 || len(all) != 2 || sum != 6 {
		t.Errorf("told %+v and then %+v", first, all)
	}
	// An app that is away for long.
	w.app.set(func() {
		w.app.down = func(*Request) error { return &Unreached{Reason: "It is not running."} }
	})
	w.start("w", nil)
	away := func() bool {
		o, _ := w.e.Overview(context.Background(), prj, []string{env}, 1)
		return o.Apps[0].Unreachable != ""
	}
	hour := func() {
		for range 70 {
			w.clock.add(time.Minute)
			w.e.Poke()
			time.Sleep(time.Millisecond)
		}
	}
	w.until("the app is away", away)
	if err := w.e.PauseEnvironment(prj, env, "a restore"); err != nil {
		t.Fatal(err)
	}
	hour()
	w.quiet()
	if l := told(); len(l) != 2 || away() {
		t.Errorf("paused on purpose, and told %+v", l[2:])
	}
	if err := w.e.ResumeEnvironment(prj, env); err != nil {
		t.Fatal(err)
	}
	w.until("the app is still away", away)
	hour()
	w.until("the notice", func() bool { return len(told()) == 3 })
	if n := told()[2]; n.Event != EventStuck || n.Service != svc || n.Reason != "It is not running." {
		t.Errorf("%+v", n)
	}
}

// A run that fails while people are told about another one is told as well, also when it is the older one.
func TestFailsWhileOthersAreTold(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	end := make(chan struct{})
	var waits atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		_, err := c.Run("x", func() (any, error) { return nil, final{errors.New("no")} })
		if string(c.req.Event.Data) == `"old"` { // the last request of it is under way while people are told about the other one
			waits.Store(true)
			<-end
		}
		return nil, err
	})
	var old string
	w.telling = sync.OnceFunc(func() {
		close(end)
		for stop := time.Now().Add(20 * time.Second); w.get(old).Status != Failed && time.Now().Before(stop); time.Sleep(time.Millisecond) {
		}
	})
	w.up().describe()
	old = w.start("w", "old")
	w.until("the older one to be nearly over", waits.Load)
	young := w.start("w", "young")
	w.wait(old, Failed)
	w.pass(11 * time.Minute)
	var ids []string
	for _, n := range w.told {
		ids = append(ids, n.Runs...)
	}
	if !slices.Equal(ids, []string{young, old}) {
		t.Errorf("told about %v, want %s and then %s", ids, young, old)
	}
}

// Data that is nested deeper than SQLite's JSON functions can read (1000) is data like any other.
func TestDeepData(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	deep := json.RawMessage(strings.Repeat("[", 1500) + strings.Repeat("]", 1500))
	w.flow("w", func(c *C) (any, error) {
		ev := c.Wait("wait", "more", "", 1000*time.Hour)
		if _, err := c.Run("x", says(ev.Data)); err != nil {
			return nil, err
		}
		return c.Call("y", "z", deep)
	}, Trigger{Event: "come"})
	w.flow("z", func(c *C) (any, error) { return c.req.Event.Data, nil })
	w.up().describe()
	ids := append(w.send("come", "", deep).Started, w.start("w", deep))
	w.quiet()
	w.send("more", "", deep)
	for i, id := range ids {
		if d := w.wait(id, Done); !bytes.Equal(d.Input, deep) || !bytes.Equal(d.Result, deep) || d.Event != []string{"come", "start"}[i] {
			t.Errorf("run %d was started by %q with %.50s and ended with %.50s", i, d.Event, d.Input, d.Result)
		}
	}
	if l, err := w.e.Runs(context.Background(), prj, Filter{Envs: []string{env}, Limit: 10}); err != nil || len(l) != 4 {
		t.Errorf("%d runs in the list: %v", len(l), err)
	}
	w.check()
}

// Whoever pauses an environment to replace its data is told when a step may begin all the same.
func TestPauseThatIsNotSure(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.send.timeout": second})
	g := &gated{fakeApp: w.app}
	w.apps = g
	w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	sending, taken := make(chan struct{}), make(chan struct{})
	once := sync.OnceFunc(func() { close(sending); <-taken })
	g.set(nil, func(*Request) { once() })
	id := w.start("w", nil)
	<-sending
	if err := w.e.PauseEnvironment(prj, env, "a restore"); !errors.As(err, new(Conflict)) || !strings.Contains(err.Error(), "workflows.send.timeout") {
		t.Errorf("a request is still on its way, and the pause says %v", err)
	}
	close(taken)
	if err := w.e.PauseEnvironment(prj, env, "a restore"); err != nil {
		t.Error(err)
	}
	w.quiet()
	if w.app.began(id+"/x") != 1 {
		t.Errorf("it began %d times", w.app.began(id+"/x"))
	}
}

// explainer asks SQLite how it finds everything that is read.
type explainer struct {
	DB
	mu    sync.Mutex
	plans map[string]string // query → how
}

type explained struct {
	projdb.Querier
	x *explainer
}

func (x *explainer) Snapshot(ctx context.Context, project, name string, fn func(q projdb.Querier) error) error {
	return x.DB.Snapshot(ctx, project, name, func(q projdb.Querier) error { return fn(explained{q, x}) })
}

func (e explained) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	e.x.explain(ctx, e.Querier, query, args)
	return e.Querier.QueryContext(ctx, query, args...)
}

func (e explained) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	e.x.explain(ctx, e.Querier, query, args)
	return e.Querier.QueryRowContext(ctx, query, args...)
}

func (x *explainer) explain(ctx context.Context, q projdb.Querier, query string, args []any) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, ok := x.plans[query]; ok {
		return
	}
	var how []string
	rows, err := q.QueryContext(ctx, `EXPLAIN QUERY PLAN `+query, args...)
	_ = each(rows, err, func() error {
		var a, b, c int
		var s string
		err := rows.Scan(&a, &b, &c, &s)
		how = append(how, s)
		return err
	})
	x.plans[query] = strings.Join(how, "\n")
}

// However many runs and events a file has: what the engine reads at every pass and for every request comes from an
// index, and an answer writes what it is about and not every open step of its run.
func TestCostsStaySmall(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, nil)
	x := &explainer{plans: map[string]string{}}
	w.wrap = func(db DB) DB { x.DB = db; return x }
	everything(w)
	w.flow("bad", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, final{errors.New("no")} })
	}, Trigger{Cron: "@hourly"})
	const n = 200
	w.flow("wide", func(c *C) (any, error) {
		var l []func() (any, error)
		for i := range n {
			l = append(l, func() (any, error) { return c.Wait(fmt.Sprint(i), "go", fmt.Sprint(i), 1000*time.Hour), nil })
		}
		return c.All(l...)
	})
	w.up().describe()
	w.wait(w.start("bad", nil), Failed)
	w.wait(w.start("all", nil), Done)
	w.until("somebody to be told", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.told) > 0 })
	w.quiet()
	x.mu.Lock()
	told := 0
	for q, how := range x.plans {
		for s := range strings.SplitSeq(how, "\n") {
			if f := strings.Fields(s); len(f) > 1 && f[0] == "SCAN" && slices.Contains([]string{"runs", "steps", "events", "todo", "t", "waits"}, f[1]) && !strings.Contains(s, "INDEX") {
				t.Errorf("reads a whole table: %s\n%s", s, q)
			}
		}
		if strings.Contains(q, "told = 0") {
			if told++; !strings.Contains(how, "runs_told") {
				t.Errorf("looks for those to tell among all: %s\n%s", how, q)
			}
		}
	}
	if x.mu.Unlock(); told < 3 {
		t.Errorf("only %d queries about whom to tell were seen: has their text changed?", told)
	}

	written := func() (n int) {
		if err := w.e.at(prj, env).write(func(t *tx) error { return t.QueryRowContext(t.ctx, `SELECT total_changes()`).Scan(&n) }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	wide := w.start("wide", nil)
	w.until("all to wait", func() bool { return w.count(`SELECT count(*) FROM waits WHERE run = ?`, wide) == n })
	w.quiet()
	was := written()
	w.send("go", "7", nil)
	w.until("the function to have seen it", func() bool { return w.count(`SELECT count(*) FROM runs WHERE id = ? AND seen = 1`, wide) == 1 })
	if k := written() - was; k > 30 {
		t.Errorf("one event for a run with %d open steps changed %d rows", n, k)
	}
}

// Whatever people, events, deployments, broken connections and time do in whatever order: what is planned is
// what the runs say, a result that was stored stays as it is, and no run is forgotten.
func TestPlanMatchesState(t *testing.T) {
	t.Parallel()
	for seed := range uint64(10) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rnd := rand.New(rand.NewPCG(seed, 1))
			w := newWorld(t, 0, map[string]any{"workflows.versions.on_gone": []string{"stop", "move"}[seed%2], "workflows.step.retries": 1, "workflows.shutdown.timeout": 0})
			limits := func() (r rules) { // the last seeds have some, which come, change and go with each version
				if seed >= 6 && rnd.IntN(4) > 0 {
					r.Limit = &WorkflowLimit{AtOnce: 1 + rnd.IntN(2)}
					if rnd.IntN(2) == 0 {
						r.Rate = &WorkflowRate{Starts: 1 + rnd.IntN(3), EveryMs: 30 * minute}
					}
				}
				return r
			}
			var flips, luck atomic.Int64
			unsure := func() (any, error) {
				n := flips.Add(1)
				if n%3 == 0 {
					return nil, errors.New("this time not")
				}
				return n, nil // another one every time it runs
			}
			w.app.lost = func(req *Request) error {
				if req.Run != nil && luck.Add(1)%7 == 0 {
					return errors.New("EOF")
				}
				return nil
			}
			w.app.down = func(req *Request) error {
				if req.Run != nil && luck.Add(1)%11 == 0 {
					return &Unreached{Reason: "busy"}
				}
				return nil
			}
			stored := map[string]string{}
			kept := func() {
				t.Helper()
				w.sql(func(q projdb.Querier) error {
					rows, err := q.QueryContext(context.Background(), `SELECT run || '/' || id || ' of ' || asked, CAST(result AS TEXT) FROM steps WHERE kind = 'run' AND state = 'done'`)
					var step, now string
					return each(rows, err, func() error {
						err := rows.Scan(&step, &now)
						if was := stored[step]; was != "" && was != now {
							t.Errorf("the stored result of %s was %s and is %s", step, was, now)
						}
						stored[step] = now
						return err
					})
				})
				w.check()
			}
			out := newShop()           // what steps did out there, whatever Kild heard of it
			plain := map[string]bool{} // cancelled without undo
			undoable := func(c *C, name string) (any, error) {
				k := c.req.Run.ID + "/" + name
				return c.Undoable(name, func() (any, error) { out.note(k, true); return unsure() }, func(*UndoInfo) error {
					_, err := unsure()
					if err == nil {
						out.note("undo "+k, false)
					}
					return err
				})
			}
			code := func(c *C) (any, error) {
				for _, name := range []string{"a", "a2"} { // the app does both right away
					if _, err := undoable(c, name); err != nil {
						return nil, err
					}
				}
				if _, err := c.All(
					func() (any, error) { return undoable(c, "b") },
					func() (any, error) { return c.Wait("w", "go", "", 3*time.Hour), nil },
					func() (any, error) { c.Sleep("s", 2*time.Hour); return undoable(c, "c") },
					func() (any, error) { return c.Call("k", "kid", nil) },
				); err != nil {
					return nil, err
				}
				return c.Run("d", unsure)
			}
			kid := func(c *C) (any, error) {
				if _, err := undoable(c, "y"); err != nil {
					return nil, err
				}
				c.Sleep("s", time.Hour)
				return c.Run("x", unsure)
			}
			w.limited("w", limits(), code)
			w.limited("kid", limits(), kid)
			w.up().describe()
			ids := func() []string {
				l, _, err := w.e.Matching(context.Background(), prj, Filter{Envs: []string{env}, Limit: 1000})
				if err != nil {
					t.Fatal(err)
				}
				return l[env]
			}
			for i := range 120 {
				switch n := rnd.IntN(12); {
				case n < 2:
					w.start("w", nil)
				case n == 2:
					w.send("go", "", 1)
				case n < 5:
					w.clock.add(time.Duration(rnd.IntN(90)) * time.Minute)
					w.e.Poke()
				case n == 5 && i%3 == 0:
					next := map[string]*flow{"w": {fn: code, rules: limits()}, "kid": {fn: kid, rules: limits()}}
					if rnd.IntN(2) == 0 {
						w.app.set(func() { next = w.app.code[w.app.current[svc]] })
					}
					w.app.set(func() {
						if i%2 == 0 { // else the old one goes on with what it does
							w.app.ended[w.app.current[svc]] = "The version of the app that did the step was replaced."
						}
					})
					if id := fmt.Sprintf("dep_%d", i+2); rnd.IntN(3) == 0 {
						w.deploy(id, next)
					} else {
						w.replace(id, next)
					}
				case n == 8 && i%3 == 0:
					w.keep()
				case n == 7 && i%3 == 0:
					if err := []func() error{
						func() error { return w.e.PauseEnvironment(prj, env, "a restore") },
						func() error { return w.e.ResumeEnvironment(prj, env) },
						func() error { return w.e.Hold(prj, env, "Kim") },
						func() error { return w.e.Release(prj, env, true) },
						func() error { return w.e.Release(prj, env, true) },
					}[rnd.IntN(5)](); err != nil {
						t.Fatal(err)
					}
				case n == 6 && i%4 == 0:
					w.stop()
					w.up()
				default:
					l := ids()
					if len(l) == 0 {
						continue
					}
					a := []string{Cancel, Pause, Resume, Resume, Retry, Retry, Move, Rerun}[rnd.IntN(8)]
					id := l[rnd.IntN(len(l))]
					if a == Retry { // it may take back a step, and the clock may stand still until that is asked for again
						maps.DeleteFunc(stored, func(step, _ string) bool { return strings.HasPrefix(step, id) })
					}
					d := Do{Action: a, Step: rnd.IntN(3), Undo: rnd.IntN(2) == 0}
					_, err := w.e.Act(prj, env, id, d)
					plain[id] = plain[id] || err == nil && a == Cancel && !d.Undo
					var no Conflict
					if err != nil && !errors.As(err, &no) && !errors.Is(err, ErrNotFound) {
						t.Fatal(err)
					}
				}
				if i%10 == 0 {
					w.calm()
					kept()
				}
			}
			// And everybody who may go on gets to an end.
			w.app.set(func() { w.app.lost, w.app.down = nil, nil })
			w.keep()
			if err := w.e.Release(prj, env, true); err != nil {
				t.Fatal(err)
			}
			w.describe()
			w.clock.add(time.Minute) // an old version that was busy a moment ago is asked again by then
			w.e.Poke()
			for range 60 {
				w.quiet()
				if _, err := w.e.ActAll(context.Background(), prj, env, ids(), Do{Action: Resume}); err != nil {
					t.Fatal(err)
				}
				if _, err := w.e.ActAll(context.Background(), prj, env, ids(), Do{Action: Move}); err != nil {
					t.Fatal(err)
				}
				w.pass(4 * time.Hour)
				if w.count(`SELECT count(*) FROM runs WHERE ended IS NULL`) == 0 {
					break
				}
			}
			kept()
			w.nothingTaken()
			if n := w.count(`SELECT count(*) FROM runs WHERE ended IS NULL`); n != 0 {
				t.Errorf("%d of %d runs never ended", n, len(ids()))
			}
			if l := w.list(`SELECT r.id || ' ' || r.status || ' ' || r.undo || ' ' || coalesce(r.reason, '') || ' ' || (SELECT group_concat(pos || ' ' || id || ' ' || state || ' seq ' || seq || ' late ' || late || ' began ' || began || ' ended ' || ended || ' ' || detail, '; ') FROM steps WHERE run = r.id)
			    FROM runs r WHERE json_extract(nullif(undo, ''), '$.over') AND NOT coalesce(json_extract(undo, '$.left'), 0) AND EXISTS (
			    SELECT 1 FROM steps s WHERE s.run = r.id AND json_extract(s.detail, '$.undo') AND s.state IN ('done', 'failed') AND NOT EXISTS (
			        SELECT 1 FROM steps u WHERE u.run = r.id AND u.kind = 'undo' AND u.state = 'done' AND json_extract(u.detail, '$.of') = s.pos))`); len(l) > 0 {
				t.Errorf("they are undone, and a step of theirs is not: %v", l)
			}
			if n := w.count(`SELECT count(*) FROM steps a JOIN steps b ON b.run = a.run AND b.kind = 'undo' AND b.pos > a.pos AND json_extract(b.detail, '$.of') > json_extract(a.detail, '$.of') WHERE a.kind = 'undo'`); n != 0 {
				t.Errorf("%d steps were undone before a later one", n)
			}
			for _, k := range out.left() {
				id, step, _ := strings.Cut(k, "/")
				if d := w.get(id); d.EndedAt != nil && d.Status != Done && !plain[id] && (d.Undo != "" || !plain[d.ParentID]) && !strings.Contains(d.Reason, "not undone") {
					t.Errorf("%s of %s was done and stays, and nobody is told: %s, undo %q, reason %q, %+v", step, id, d.Status, d.Undo, d.Reason, d.Timeline)
				}
			}
			t.Logf("%d runs were undone, %d of them not to the end", w.count(`SELECT count(*) FROM runs WHERE undo <> ''`), w.count(`SELECT count(*) FROM runs WHERE json_extract(nullif(undo, ''), '$.left')`))
		})
	}
}

// An answer that takes long names the step first, and that is heard before the rest comes.
func TestAnswerInParts(t *testing.T) {
	t.Parallel()
	r, app := io.Pipe()
	heard := make(chan string, 1)
	go func() {
		_, _ = app.Write([]byte(" {\"doing\":\"load \\\"it\\\""))
		_, _ = app.Write([]byte("\"}\n "))
		if s := <-heard; s != `load "it"` {
			t.Errorf("heard %q", s)
		}
		_, _ = app.Write([]byte(" {\"status\":200,\n\"result\":[1]}\n"))
		_ = app.Close()
	}()
	b, err := ReadBody(r, 100, func(step string, _ bool) { heard <- step })
	if err != nil {
		t.Fatal(err)
	}
	mark := http.Header{Mark: {"1"}}
	if a, err := (&Raw{Status: 202, Header: mark, Body: b}).read(); err != nil || a.Status != 200 || string(a.Result) != "[1]" {
		t.Errorf("read %+v %v", a, err)
	}
	for body, want := range map[string]string{
		`{"status":200,"result":"{\"doing\":\"x\"}\n"}`: `"{\"doing\":\"x\"}\n"`,
		"{\"doing\":3}\n":       "not complete",
		"{\"doing\":\"x\"}\n  ": "not complete",
		"  ":                    "not complete",
	} {
		b, err := ReadBody(strings.NewReader(body), 100, func(step string, _ bool) {
			if step != "x" {
				t.Errorf("%s: heard %q", body, step)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		a, err := (&Raw{Status: 202, Header: mark, Body: b}).read()
		if got := fmt.Sprint(err); err == nil && string(a.Result) != want || err != nil && !strings.Contains(got, want) {
			t.Errorf("%s: %+v %v", body, a, err)
		}
	}
	if _, err := ReadBody(strings.NewReader(strings.Repeat("x", 101)), 100, nil); err == nil || !strings.Contains(err.Error(), "larger than 100 bytes") {
		t.Errorf("too large: %v", err)
	}
}

// What the pages ask for.
func TestLists(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", inOrder("a", "b"), Trigger{Event: "go"}, Trigger{Cron: "0 3 * * *"})
	w.flow("bad", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { return nil, final{errors.New("no")} })
	})
	w.up().describe()
	ctx := context.Background()
	id := w.start("w", map[string]int{"n": 1})
	bad := w.start("bad", nil)
	w.quiet()
	o, err := w.e.Overview(ctx, prj, []string{env}, 5)
	if err != nil || len(o.Workflows) != 2 || len(o.Apps) != 1 || o.Apps[0].SDK != "fake/1" {
		t.Fatalf("%+v %v", o, err)
	}
	if x := o.Workflows[1]; x.Name != "w" || x.Counts.Waiting != 1 || len(x.Last) != 1 || x.Last[0].ID != id || x.Events[0] != "go" || x.Schedules[0].Next == nil {
		t.Errorf("%+v", x)
	}
	if o, err := w.e.Overview(ctx, prj, nil, 5); err != nil || len(o.Workflows)+len(o.Apps) != 0 {
		t.Errorf("someone without an environment sees %+v %v", o, err)
	}
	for _, x := range []struct {
		f    Filter
		want []string
	}{
		{Filter{Envs: []string{env}}, []string{bad, id}},
		{Filter{Envs: []string{"env_other"}}, nil},
		{Filter{Envs: nil}, nil},
		{Filter{Envs: []string{env}, Name: "w"}, []string{id}},
		{Filter{Envs: []string{env}, Status: []Status{Failed}}, []string{bad}},
		{Filter{Envs: []string{env}, Q: id[:len(id)-2]}, []string{id}},
		{Filter{Envs: []string{env}, Q: id[len(id)-6:]}, []string{id}},
		{Filter{Envs: []string{env}, Q: id[len(id)-3:]}, nil},
		{Filter{Envs: []string{env}, Before: bad}, []string{id}},
		{Filter{Envs: []string{env}, IDs: []string{bad, "run_none"}}, []string{bad}},
		{Filter{Envs: []string{env}, IDs: []string{}}, nil},
		{Filter{Envs: []string{env}, Action: Retry}, []string{bad}},
		{Filter{Envs: []string{env}, Action: Retry, Status: []Status{Waiting}}, nil},
	} {
		x.f.Limit = 10
		l, err := w.e.Runs(ctx, prj, x.f)
		var got []string
		for _, r := range l {
			got = append(got, r.ID)
		}
		if err != nil || !slices.Equal(got, x.want) {
			t.Errorf("%+v: %v %v, want %v", x.f, got, err, x.want)
		}
	}
	l, _ := w.e.Runs(ctx, prj, Filter{Envs: []string{env}, Name: "w", Limit: 1})
	if r := l[0]; r.Now != "nap b" || r.NextAt == nil || r.Steps != 2 || r.StepsDone != 1 || r.Event != "start" {
		t.Errorf("%+v", r)
	}
	ev, s, err := w.e.Step(ctx, prj, env, id, 0)
	if err != nil || string(ev.Data) != `{"n":1}` {
		t.Errorf("%s %+v %v", ev.Data, s, err)
	}
	if _, s, err := w.e.Step(ctx, prj, env, id, 1); err != nil || string(s.Result) != `"a"` {
		t.Errorf("%+v %v", s, err)
	}
	for range 2 { // the second time it is remembered
		if e, sv, err := w.e.EnvOf(ctx, prj, []string{"env_other", env}, id); err != nil || e != env || sv != svc {
			t.Errorf("%s %s %v", e, sv, err)
		}
		if _, _, err := w.e.EnvOf(ctx, prj, []string{"env_other"}, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("found for somebody who may not see its environment: %v", err)
		}
	}
	if w.db.Exists(prj, fileOf("env_other")) {
		t.Error("looking into an environment without workflows made a file")
	}
}
