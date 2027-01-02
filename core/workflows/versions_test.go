package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// What runs right away in the first request belongs to a version already, although nothing of it is stored
// yet: when its answer is lost or Kild dies, another version is not asked as if nothing had happened.
func TestFirstStepBindsTheRun(t *testing.T) {
	t.Parallel()
	for _, dies := range []bool{false, true} {
		w := newWorld(t, 0, map[string]any{"workflows.shutdown.timeout": 0})
		gate, in := make(chan struct{}), make(chan struct{}, 1)
		w.flow("w", func(c *C) (any, error) {
			return c.Run("charge", func() (any, error) { in <- struct{}{}; <-gate; return 1, nil })
		})
		w.app.lost = func(req *Request) error {
			if req.Run != nil {
				return errors.New("EOF")
			}
			return nil
		}
		w.app.ended["dep_1"] = "The version of the app that did the step was replaced."
		w.up().describe()
		id := w.start("w", nil)
		<-in
		if d := w.get(id); d.DeploymentID != "dep_1" {
			t.Errorf("while its first step runs, the run is in %q", d.DeploymentID)
		}
		next := one("w", inOrder("charge the card"))
		if dies {
			go func() { time.Sleep(20 * time.Millisecond); close(gate) }()
			w.stop()
			w.app.set(func() { w.app.code["dep_2"], w.app.current[svc] = next, "dep_2" })
			w.up()
		} else {
			w.deploy("dep_2", next)
			close(gate)
			w.calm()
			w.clock.add(2 * time.Second) // it could not be reached, and is asked again
			w.e.Poke()
		}
		if d := w.wait(id, Stopped); d.Reason != goneReason || w.app.ran(id+"/charge the card") != 0 || w.app.ran(id+"/charge") != 1 {
			t.Errorf("Kild died %v: %s, ran %v", dies, d.Reason, w.app.all())
		}
		w.check()
		w.app.set(func() { w.app.lost = nil })
		w.act(id, Do{Action: Move}) // a person says that it is all right
		if d := w.wait(id, Done); d.DeploymentID != "dep_2" {
			t.Errorf("it ended in %s", d.DeploymentID)
		}
		w.stop()
	}
}

// Nothing of a run has happened in a version that did not get its request, or answered that it does not have
// the workflow. So it is not tied to that version, and begins in the one that comes next.
func TestUnansweredVersionBindsNothing(t *testing.T) {
	t.Parallel()
	page := &Raw{Status: 404, Header: http.Header{"Content-Type": {"text/html"}}, Body: []byte("Not Found")}
	for name, set := range map[string]func(a *fakeApp){
		"not reached": func(a *fakeApp) {
			a.down = func(*Request) error { return &Unreached{Reason: "The service is starting."} }
		},
		"no handler":  func(a *fakeApp) { a.raw = func(*Request) *Raw { return page } },
		"no workflow": func(a *fakeApp) { a.code["dep_1"] = one("other", says2(1)) },
	} {
		w := newWorld(t, 0, nil)
		w.flow("w", inOrder("a"))
		w.up().describe()
		w.app.set(func() { set(w.app) })
		id := w.start("w", nil)
		w.until("the first request", func() bool {
			d := w.get(id)
			return !d.Busy && (d.Held != "" || d.Status == Stopped)
		})
		if d := w.get(id); d.DeploymentID != "" || d.Attempt != 0 {
			t.Errorf("%s: it is in %q after %d tries", name, d.DeploymentID, d.Attempt)
		}
		w.app.set(func() { w.app.down, w.app.raw = nil, nil })
		w.deploy("dep_2", one("w", inOrder("x")))
		if name == "no workflow" {
			if d := w.get(id); !strings.Contains(d.Reason, "no workflow named `w`. It has `other`.") {
				t.Errorf("reason %q", d.Reason)
			}
			w.act(id, Do{Action: Resume})
		}
		if d := w.wait(id, Done); d.DeploymentID != "dep_2" || w.app.ran(id+"/x") != 1 {
			t.Errorf("%s: it ended in %s, ran %v", name, d.DeploymentID, w.app.all())
		}
		w.check()
		w.stop()
	}
}

// The replica that was to get the first request is gone, and the environment is paused before the request is made
// again. Nothing of the run has happened, so it is not tied to that version either.
func TestPausedBeforeItIsSentAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	g := &gated{fakeApp: w.app}
	w.apps = g
	w.flow("w", inOrder("a"))
	w.up().describe()
	g.twice = func() {
		if err := w.e.PauseEnvironment(prj, env, "a restore"); err != nil {
			t.Error(err)
		}
	}
	id := w.start("w", nil)
	w.until("the pause", func() bool { return strings.Contains(w.get(id).Held, "a restore") })
	w.calm()
	if d := w.get(id); d.DeploymentID != "" {
		t.Errorf("it is in %s, where nothing of it ran", d.DeploymentID)
	}
	g.mu.Lock()
	g.twice = nil
	g.mu.Unlock()
	w.deploy("dep_2", one("w", inOrder("x")))
	if err := w.e.ResumeEnvironment(prj, env); err != nil {
		t.Fatal(err)
	}
	if d := w.wait(id, Done); d.DeploymentID != "dep_2" || w.app.ran(id+"/x") != 1 {
		t.Errorf("it ended in %s, ran %v", d.DeploymentID, w.app.all())
	}
	w.check()
}

// A run that changes its version is compared with the new code before any of its open steps runs there.
func TestMoveComparesFirst(t *testing.T) {
	t.Parallel()
	branches := func(a, b string, ok *atomic.Bool) func(c *C) (any, error) {
		return func(c *C) (any, error) {
			_, err := c.All(func() (any, error) {
				return c.Run(a, func() (any, error) {
					if !ok.Load() {
						return nil, errors.New("not yet")
					}
					return 1, nil
				})
			}, func() (any, error) { c.Sleep(b, 24*time.Hour); return nil, nil })
			return nil, err
		}
	}
	for _, how := range []string{"a person", "on_gone", "a volume"} {
		w := newWorld(t, 0, map[string]any{"workflows.versions.on_gone": map[bool]string{true: "move", false: "stop"}[how == "on_gone"]})
		w.app.moves = how == "a volume"
		var ok atomic.Bool
		w.flow("w", branches("a", "nap", &ok))
		w.up().describe()
		id := w.start("w", nil)
		w.quiet() // a has failed once and comes again
		ok.Store(true)
		w.deploy("dep_2", one("w", branches("a", "another nap", &ok)))
		if how == "a person" {
			w.act(id, Do{Action: Move})
		}
		w.pass(time.Minute)
		if d := w.wait(id, Stopped); !strings.HasPrefix(d.Reason, "Step 2 was `nap` and is now `another nap`.") || w.app.ran(id+"/a") != 0 {
			t.Errorf("%s: %s, ran %v", how, d.Reason, w.app.all())
		}
		w.deploy("dep_3", one("w", branches("a", "nap", &ok)))
		w.act(id, Do{Action: Move})
		w.pass(time.Minute)
		if n := w.app.ran(id + "/a"); n != 1 {
			t.Errorf("%s: in code that fits, the step ran %d times", how, n)
		}
		w.pass(25 * time.Hour)
		w.wait(id, Done)
		w.check()
		w.stop()
	}
}

// The usual reason to retry is a fix in the code, so a failed run goes on in the version that runs now. The app
// learns when it was retried: what it remembers of a step from before does not count any more.
func TestRetryTakesTheNewVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.app.memory = map[string]memo{}
	code := func(second func() (any, error)) func(c *C) (any, error) {
		return func(c *C) (any, error) {
			if _, err := c.Run("a", says(1)); err != nil {
				return nil, err
			}
			return c.Run("b", second)
		}
	}
	w.flow("w", code(func() (any, error) { return nil, final{errors.New("a mistake")} }))
	w.up().describe()
	id := w.start("w", nil)
	w.wait(id, Failed)
	w.deploy("dep_2", one("w", code(says("mended"))))
	var retried atomic.Int64
	w.app.set(func() {
		w.app.raw = func(req *Request) *Raw {
			if req.Run != nil && req.Run.RetriedAt != nil {
				retried.Store(req.Run.RetriedAt.UnixMilli())
			}
			return nil
		}
	})
	w.act(id, Do{Action: Retry})
	if d := w.wait(id, Done); d.DeploymentID != "dep_2" || string(d.Result) != `"mended"` || w.app.ran(id+"/a") != 1 {
		t.Errorf("it ended in %s with %s, ran %v", d.DeploymentID, d.Result, w.app.all())
	}
	if at := retried.Load(); at != w.clock.Now().UnixMilli() {
		t.Errorf("the app was told that it was retried at %d", at)
	}
	w.check()

	// And in one whose code asks for something else it stops before anything runs.
	w.deploy("dep_3", one("w", code(func() (any, error) { return nil, final{errors.New("a mistake")} })))
	id = w.start("w", nil)
	w.wait(id, Failed)
	w.deploy("dep_4", one("w", inOrder("x")))
	w.act(id, Do{Action: Retry})
	if d := w.wait(id, Stopped); !strings.HasPrefix(d.Reason, "Step 1 was `a` and is now `x`.") || w.app.ran(id+"/x") != 0 {
		t.Errorf("%s, ran %v", d.Reason, w.app.all())
	}
	w.check()
}

// The run is stopped while its function is asked, by the answer for another step. What the function asks for
// then is stored and counted all the same, so that continuing it goes on from there.
func TestStoppedWhileAsked(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	asked, stopped := make(chan struct{}), make(chan struct{})
	var over atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		return c.All(
			func() (any, error) {
				if _, err := c.Run("a", says(1)); err != nil {
					return nil, err
				}
				return c.Run("a2", says(2))
			},
			func() (any, error) { return c.Run("b", says(3)) },
		)
	})
	w.app.raw = func(req *Request) *Raw {
		switch {
		case over.Load():
		case req.Type == "run" && len(req.Steps) > 0: // a is done, and b is not
			close(asked)
			<-stopped
		case req.Step == "b":
			<-asked
			b, _ := json.Marshal(Answer{Status: 409, Mismatch: &Mismatch{Position: 2, Was: "b", Is: "c"}})
			return &Raw{Status: 409, Header: http.Header{Mark: {"1"}}, Body: b}
		}
		return nil
	}
	w.up().describe()
	id := w.start("w", nil)
	w.wait(id, Stopped)
	over.Store(true)
	close(stopped)
	w.until("the answer to the function", func() bool { return !w.get(id).Busy })
	if d := w.get(id); d.Status != Stopped || !strings.HasPrefix(d.Reason, "Step 2 was `b` and is now `c`.") || len(d.Timeline) != 3 || d.Steps != 3 {
		t.Fatalf("%s: %s, it has %d steps and counts %d", d.Status, d.Reason, len(d.Timeline), d.Steps)
	}
	w.check()
	w.act(id, Do{Action: Resume})
	d := w.wait(id, Done)
	for _, s := range []string{"a", "a2", "b"} {
		if n := w.app.ran(id + "/" + s); n != 1 {
			t.Errorf("%s ran %d times", s, n)
		}
	}
	if string(d.Result) != "[2,3]" {
		t.Errorf("result %s", d.Result)
	}
	w.check()
}

// A step that ends because somebody pauses the service, or because a new version takes its place, costs no try.
// One whose app ended by itself does.
func TestEndedOnPurposeCostsNoTry(t *testing.T) {
	t.Parallel()
	for _, why := range []string{"The service is paused.", ""} {
		w := newWorld(t, 0, map[string]any{"workflows.step.retries": 0})
		gate, in := make(chan struct{}), make(chan struct{}, 2)
		w.flow("w", func(c *C) (any, error) {
			return c.Run("x", func() (any, error) { in <- struct{}{}; <-gate; return 1, nil })
		})
		var cut atomic.Bool
		w.app.lost = func(req *Request) error {
			if cut.Swap(false) {
				return errors.New("connection reset by peer")
			}
			return nil
		}
		w.up().describe()
		id := w.start("w", nil)
		<-in
		cut.Store(true)
		w.app.set(func() { w.app.current[svc], w.app.ended["dep_1"] = "", why })
		close(gate)
		if why == "" {
			// The lost answer was of the function itself, so nobody knows which step it was: the app is asked once
			// more, only to name it, because that step may have to be undone. Then the run has failed.
			w.calm()
			if w.app.ran(id+"/x") != 1 {
				t.Error("the step ran again")
			}
			w.app.set(func() { w.app.current[svc] = "dep_1" })
			w.clock.add(time.Hour)
			w.e.Poke()
			if d := w.wait(id, Failed); d.Error.Name != "NoAnswer" || !strings.Contains(d.Error.Message, "connection reset by peer") {
				t.Errorf("error %+v", d.Error)
			}
			w.stop()
			continue
		}
		w.until("the end of the request", func() bool { return !w.get(id).Busy })
		if d := w.get(id); d.Status != Running || d.Attempt != 0 || d.Held != why {
			t.Errorf("paused: %s after %d tries, held by %q", d.Status, d.Attempt, d.Held)
		}
		w.app.set(func() { w.app.current[svc] = "dep_1" })
		w.e.Deployed(prj, env, svc, "dep_1")
		if d := w.wait(id, Done); len(d.step("x").Tries) != 0 {
			t.Errorf("tries %+v", d.step("x").Tries)
		}
		w.check()
		w.stop()
	}
}

// Ten long steps are cut off by a deployment. As soon as the new version begins to answer the first of them,
// the others go on too, and do not wait until that one is done.
func TestAllGoOnAtTheFirstSignOfLife(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.service.concurrency": 10})
	old, now := make(chan struct{}), make(chan struct{})
	gate := old
	var running atomic.Int64
	w.flow("w", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) {
			var mine chan struct{}
			c.app.set(func() { mine = gate })
			running.Add(1)
			defer running.Add(-1)
			<-mine
			return 1, nil
		})
	})
	w.app.ended["dep_1"] = "The version of the app that did the step was replaced."
	var cut atomic.Bool // the connections of the old version
	w.app.lost = func(req *Request) error {
		if req.Run != nil && cut.Load() {
			return errors.New("EOF")
		}
		return nil
	}
	w.up().describe()
	var ids []string
	for range 10 {
		ids = append(ids, w.start("w", nil))
	}
	w.until("ten steps", func() bool { return running.Load() == 10 })
	code := w.app.code["dep_1"]
	w.app.set(func() { gate = now })
	w.deploy("dep_2", code)
	cut.Store(true)
	close(old)
	w.calm()
	cut.Store(false)
	w.clock.add(3 * time.Second)
	w.e.Poke()
	w.until("all ten to run again, none of them done", func() bool { return running.Load() == 10 })
	close(now)
	for _, id := range ids {
		if d := w.wait(id, Done); len(d.step("x").Tries) != 0 || d.DeploymentID != "dep_2" {
			t.Errorf("in %s after %+v", d.DeploymentID, d.step("x").Tries)
		}
	}
	w.check()
}

// The app is asked for a step and says that it is a new one. That is a mistake of the SDK, uses up tries and ends.
func TestStepAnsweredAsNew(t *testing.T) {
	t.Parallel()
	w := newWorld(t, fast, map[string]any{"workflows.step.retries": 2})
	w.flow("w", func(c *C) (any, error) {
		return c.All(func() (any, error) { return c.Run("a", says(1)) }, func() (any, error) { return c.Run("b", says(1)) })
	})
	var asked atomic.Int64
	w.app.raw = func(req *Request) *Raw {
		if req.Step != "a" {
			return nil
		}
		asked.Add(1)
		return &Raw{Status: 206, Header: http.Header{Mark: {"1"}}, Body: []byte(`{"status":206,"steps":[{"id":"a","kind":"run","state":"new"}]}`)}
	}
	w.up().describe()
	if d := w.wait(w.start("w", nil), Failed); d.Error.Code != "no_progress" || d.Error.Step != "a" || asked.Load() != 3 {
		t.Errorf("%+v after %d requests", d.Error, asked.Load())
	}
	w.check()
}

// What a run waits for comes while it has failed. After Retry it has it, if that is not longer ago than events are kept.
func TestRetryHearsWhatCame(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		return c.All(
			func() (any, error) {
				if ev := c.Wait("reply", "reply", "7", 24*time.Hour); ev != nil {
					return ev.Data, nil
				}
				return "nothing", nil
			},
			func() (any, error) {
				return c.Run("pay", func() (any, error) {
					if !mended.Load() {
						return nil, final{errors.New("card declined")}
					}
					return 1, nil
				})
			},
		)
	})
	w.up().describe()
	heard, late := w.start("w", nil), w.start("w", nil)
	w.wait(heard, Failed)
	w.wait(late, Failed)
	if s := w.send("reply", "7", "hello"); s.Woken != 0 {
		t.Errorf("failed runs heard the event: %+v", s)
	}
	mended.Store(true)
	w.act(heard, Do{Action: Retry})
	if d := w.wait(heard, Done); string(d.Result) != `["hello",1]` {
		t.Errorf("result %s", d.Result)
	}
	w.pass(6 * time.Minute) // longer than workflows.event.keep
	w.act(late, Do{Action: Retry})
	w.pass(24 * time.Hour)
	if d := w.wait(late, Done); string(d.Result) != `["nothing",1]` {
		t.Errorf("an event that was forgotten: %s", d.Result)
	}
	w.check()
}

// After Retry the numbers of the steps have holes. The step that runs right now gets the next one, and no other has it.
func TestNumberOfTheRunningStep(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	var mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.All(
			func() (any, error) {
				return c.Run("a", func() (any, error) {
					if !mended.Load() {
						return nil, final{errors.New("no")}
					}
					return 1, nil
				})
			},
			func() (any, error) { return c.Run("b", says(1)) },
		); err != nil {
			return nil, err
		}
		return c.Run("last", func() (any, error) { in <- struct{}{}; <-gate; return 1, nil })
	})
	w.up().describe()
	id := w.start("w", nil)
	w.wait(id, Failed)
	mended.Store(true)
	w.act(id, Do{Action: Retry})
	<-in
	d := w.get(id)
	seen := map[int]string{}
	for _, s := range d.Timeline {
		if seen[s.Position] != "" {
			t.Errorf("%s and %s are both number %d", seen[s.Position], s.Name, s.Position)
		}
		seen[s.Position] = s.Name
	}
	close(gate)
	d2 := w.wait(id, Done)
	if d.step("last").Position != d2.step("last").Position {
		t.Errorf("number %d while it ran, and %d afterwards", d.step("last").Position, d2.step("last").Position)
	}
	if _, s, err := w.e.Step(context.Background(), prj, env, id, d.step("last").Position); err != nil || s.Name != "last" {
		t.Errorf("under its number there is %q: %v", s.Name, err)
	}
	w.check()
}
