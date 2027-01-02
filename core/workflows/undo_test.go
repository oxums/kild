package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shop is what steps do out there: what they did stays until it is undone, whatever Kild knows of it.
type shop struct {
	mu   sync.Mutex
	has  map[string]bool
	did  []string
	told map[string]UndoInfo // the last undo of each
}

func newShop() *shop { return &shop{has: map[string]bool{}, told: map[string]UndoInfo{}} }

func (s *shop) note(name string, has bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.did = append(s.did, name)
	s.has[strings.TrimPrefix(name, "undo ")] = has
}

// step does something, then what after says, and can be undone unless refuse says no.
func (s *shop) step(c *C, name string, after, refuse func() error) (any, error) {
	return c.Undoable(name, func() (any, error) {
		s.note(name, true)
		if after != nil {
			if err := after(); err != nil {
				return nil, err
			}
		}
		return name, nil
	}, func(u *UndoInfo) error {
		s.mu.Lock()
		s.told[name] = *u
		s.mu.Unlock()
		if refuse != nil {
			if err := refuse(); err != nil {
				return err
			}
		}
		s.note("undo "+name, false)
		return nil
	})
}

func (s *shop) all() []string { s.mu.Lock(); defer s.mu.Unlock(); return slices.Clone(s.did) }

// left is what was done and not undone.
func (s *shop) left() (l []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, has := range s.has {
		if has {
			l = append(l, name)
		}
	}
	slices.Sort(l)
	return l
}

// later is pass for an app that may not be there: what is due may have to wait for it.
func (w *world) later(d time.Duration) {
	w.t.Helper()
	w.calm()
	w.clock.add(d)
	w.e.Poke()
	w.calm()
}

func (w *world) over(id string) bool {
	return w.count(`SELECT count(*) FROM runs WHERE id = ? AND ended IS NOT NULL`, id) == 1
}

// The last step fails: everything is undone in reverse, the failed one too, which is told that nobody knows what it did.
// An undo that fails for good stops the run. Continue goes on with exactly that one and the rest, and nothing is undone
// twice. Who cancels instead is told what is left.
func TestUndoStopsAndGoesOn(t *testing.T) {
	t.Parallel()
	for _, then := range []string{Resume, Cancel} {
		w := newWorld(t, 0, map[string]any{"workflows.undo.retries": 1})
		s := newShop()
		var broken atomic.Bool
		broken.Store(true)
		w.flow("w", func(c *C) (any, error) {
			if _, err := s.step(c, "seat", nil, nil); err != nil {
				return nil, err
			}
			if _, err := s.step(c, "hotel", nil, func() error {
				if broken.Load() {
					return errors.New("the hotel does not answer")
				}
				return nil
			}); err != nil {
				return nil, err
			}
			return s.step(c, "card", func() error { return final{errors.New("declined")} }, nil)
		})
		w.up().describe()
		id := w.start("w", nil)
		w.pass(time.Hour) // the second try of the undo
		d := w.wait(id, Stopped)
		if u := s.told["card"]; !u.Uncertain || u.Result != nil || u.Error == nil || u.Error.Message != "declined" {
			t.Errorf("the undo of the step that failed was told %+v", u)
		}
		if u := s.told["hotel"]; u.Uncertain || string(u.Result) != `"hotel"` {
			t.Errorf("the undo of a step that is done was told %+v", u)
		}
		if got := s.left(); !slices.Equal(got, []string{"hotel", "seat"}) || !strings.Contains(d.Reason, "`hotel`, `seat`") {
			t.Errorf("left is %v, and the run says %q", got, d.Reason)
		}
		w.check()
		broken.Store(false)
		w.act(id, Do{Action: then, By: "Kim"})
		if then == Cancel {
			if d = w.wait(id, Failed); d.Undo != "partly" || !strings.Contains(d.Reason, "`hotel`, `seat`") || d.Error == nil || d.Error.Message != "declined" {
				t.Errorf("cancelled: %s %q %+v", d.Undo, d.Reason, d.Error)
			}
			w.stop()
			continue
		}
		if d = w.wait(id, Failed); d.Undo != "done" || d.Error.Message != "declined" {
			t.Errorf("continued: %s %+v", d.Undo, d.Error)
		}
		if got := s.all(); !slices.Equal(got, []string{"seat", "hotel", "card", "undo card", "undo hotel", "undo seat"}) {
			t.Errorf("it did %v", got)
		}
		w.check()
		w.stop()
	}
}

// Kild ends before or after each of its writes while a run is undone. Nothing stays, the order is the reverse, and
// nothing is undone twice but what was being undone at that moment.
func TestKillWhileUndoing(t *testing.T) {
	t.Parallel()
	play := func(t *testing.T, at int, after bool) int {
		w := newWorld(t, fast, nil)
		s := newShop()
		var once atomic.Bool
		w.flow("kid", func(c *C) (any, error) {
			if _, err := s.step(c, "kid's", nil, nil); err != nil {
				return nil, err
			}
			c.Sleep("long", 8000*time.Hour)
			return nil, nil
		})
		w.flow("w", func(c *C) (any, error) {
			if _, err := s.step(c, "a", nil, nil); err != nil {
				return nil, err
			}
			return c.All(
				func() (any, error) {
					return s.step(c, "b", nil, func() error {
						if !once.Swap(true) {
							return errors.New("not yet")
						}
						return nil
					})
				},
				func() (any, error) { return c.Call("call", "kid", nil) },
			)
		})
		k := &killer{after: after}
		w.wrap = func(db DB) DB { k.DB = db; return k }
		w.up().describe()
		id := w.start("w", nil)
		w.until("all steps to be done", func() bool { return w.count(`SELECT count(*) FROM steps WHERE kind = 'run' AND state = 'done'`) == 3 })
		w.calm()
		k.mu.Lock()
		from := k.n
		if at > 0 {
			k.at = from + at
		}
		k.mu.Unlock()
		_, err := w.e.Act(prj, env, id, Do{Action: Cancel, By: "Kim", Undo: true})
		w.until("the end or the kill", func() bool { return k.isDead() || w.over(id) })
		if k.spare() {
			w.stop()
			w.wrap = nil
			w.up().describe()
			if err != nil && w.count(`SELECT count(*) FROM runs WHERE undo <> ''`) == 0 { // nobody heard of it: they try again
				w.act(id, Do{Action: Cancel, By: "Kim", Undo: true})
			}
		}
		if d := w.wait(id, Cancelled); d.Undo != "done" || d.Reason != "Kim" {
			t.Errorf("undo %q, reason %q", d.Undo, d.Reason)
		}
		w.quiet()
		w.check()
		if l := s.left(); len(l) > 0 {
			t.Errorf("not undone: %v, of %v", l, s.all())
		}
		var order []string
		for _, x := range s.all() {
			if strings.HasPrefix(x, "undo ") && x != "undo kid's" && !slices.Contains(order, x) {
				order = append(order, x)
			}
		}
		if !slices.Equal(order, []string{"undo b", "undo a"}) {
			t.Errorf("undone in the order %v", s.all())
		}
		if n := len(s.all()); n > 7 {
			t.Errorf("more than one was done twice: %v", s.all())
		}
		return k.writes() - from
	}
	n := play(t, 0, false)
	if n < 4 {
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

// road is what goes wrong between Kild and the app.
type road struct {
	lost    atomic.Int64 // so many answers from now on
	trouble atomic.Bool
}

// The app charged the card, and Kild never heard of it, in all the ways that can happen. Somebody cancels the run with
// undo, or it fails: the charge is undone all the same, or the run says that it may be left. Nothing else would.
func TestUndoFindsWhatNobodyHeardOf(t *testing.T) {
	t.Parallel()
	type situation struct {
		name   string
		beside bool // the card is charged beside another step, so Kild asked for it by name
		fails  bool // nobody has to cancel it any more
		half   bool // the charge goes through, and the step fails all the same
		lose   func(w *world, way *road, gate chan struct{}, id string)
	}
	idle := func(w *world, id string) { w.until("the request to end", func() bool { return !w.get(id).Busy }) }
	restarted := func(w *world, way *road, gate chan struct{}, id string) {
		w.app.set(func() {
			w.app.current[svc], w.app.ended["dep_1"] = "", "The service was restarted while it did the step."
		})
		close(gate)
		idle(w, id)
		way.lost.Store(0)
	}
	for _, x := range []situation{
		{name: "its answer got lost, and the next try is later", lose: func(w *world, way *road, gate chan struct{}, id string) {
			close(gate)
			idle(w, id)
			if w.get(id).Attempt != 1 {
				w.t.Error("no answer got lost")
			}
			way.lost.Store(0)
		}},
		{name: "the service was restarted, and is not back yet", lose: restarted},
		{name: "the service was restarted during a step of its own", beside: true, lose: restarted},
		{name: "the server was restarted, and the service is not back yet", lose: func(w *world, way *road, gate chan struct{}, _ string) {
			go func() { time.Sleep(20 * time.Millisecond); close(gate) }() // the app goes on, and its answer reaches nobody
			w.stop()
			way.lost.Store(0)
			w.app.set(func() { w.app.current[svc] = "" })
			w.clock.add(time.Minute)
			w.up()
			w.calm()
		}},
		{name: "the run was moved, then the server was restarted, and the service is not back yet", lose: func(w *world, way *road, gate chan struct{}, id string) {
			w.act(id, Do{Action: Move})
			go func() { time.Sleep(20 * time.Millisecond); close(gate) }()
			w.stop()
			way.lost.Store(0)
			w.app.set(func() { w.app.current[svc] = "" })
			w.clock.add(time.Minute)
			w.up()
			w.calm()
		}},
		{name: "the run was moved after the cancel, and the old version says that the step failed", fails: true, half: true, lose: func(w *world, way *road, gate chan struct{}, id string) {
			way.lost.Store(0)
			w.act(id, Do{Action: Cancel, By: "Kim", Undo: true})
			w.act(id, Do{Action: Move})
			close(gate)
		}},
		{name: "no try got an answer", fails: true, lose: func(w *world, way *road, gate chan struct{}, id string) {
			close(gate)
			for range 30 {
				w.later(2 * time.Hour)
				if w.count(`SELECT count(*) FROM runs WHERE undo <> '' OR ended IS NOT NULL`) > 0 {
					break
				}
			}
			way.lost.Store(0)
		}},
		{name: "its answer gets lost after the cancel, and the code fails when it is asked once more", fails: true, lose: func(w *world, way *road, gate chan struct{}, id string) {
			w.act(id, Do{Action: Cancel, By: "Kim", Undo: true})
			way.lost.Store(1)
			way.trouble.Store(true)
			close(gate)
		}},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, map[string]any{"workflows.shutdown.timeout": 0, "workflows.step.retries": 2})
			s := newShop()
			gate, in := make(chan struct{}), make(chan struct{}, 10)
			var way road
			w.app.lost = func(*Request) error {
				if way.lost.Add(-1) >= 0 {
					return errors.New("EOF")
				}
				return nil
			}
			w.flow("w", func(c *C) (any, error) {
				if _, err := s.step(c, "seat", nil, nil); err != nil {
					return nil, err
				}
				if way.trouble.Swap(false) {
					return nil, errors.New("the code between the steps fails this once")
				}
				card := func() (any, error) {
					return s.step(c, "card", func() error {
						in <- struct{}{}
						<-gate
						if x.half {
							return errors.New("it took too long")
						}
						return nil
					}, nil)
				}
				if x.beside {
					return c.All(card, func() (any, error) { c.Sleep("nap", 1000*time.Hour); return nil, nil })
				}
				if _, err := card(); err != nil {
					return nil, err
				}
				c.Sleep("nap", 1000*time.Hour)
				return nil, nil
			})
			w.up().describe()
			id := w.start("w", nil)
			<-in
			way.lost.Store(1 << 40)
			x.lose(w, &way, gate, id)
			if !x.fails {
				w.act(id, Do{Action: Cancel, By: "Kim", Undo: true})
			}
			w.app.set(func() { w.app.current[svc] = "dep_1" })
			w.e.Deployed(prj, env, svc, "dep_1")
			for range 20 {
				if w.over(id) {
					break
				}
				w.later(2 * time.Hour)
			}
			d := w.get(id)
			if d.EndedAt == nil {
				t.Fatalf("it never ended: %+v", d)
			}
			if l := s.left(); len(l) > 0 && !strings.Contains(d.Reason, "not undone") {
				t.Errorf("%v stays, and the run says undo %q, reason %q. It did %v", l, d.Undo, d.Reason, s.all())
			}
			w.check()
		})
	}
}

// heldUp is a database whose next write waits once before it is stored, as one does behind a slow disk or in a cancel of many runs.
type heldUp struct {
	DB
	wait atomic.Pointer[func()]
}

func (d *heldUp) Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error {
	return d.DB.Write(ctx, project, name, func(tx *sql.Tx) error {
		err := fn(tx)
		if wait := d.wait.Swap(nil); wait != nil {
			(*wait)()
		}
		return err
	})
}

// While the cancel of a run is being stored, the engine still reads the run as it was, and begins what is due. Either
// that is not asked any more, or it is undone, too: nobody would hear of it else.
func TestCancelMeetsARequest(t *testing.T) {
	t.Parallel()
	for _, beside := range []bool{false, true} { // the function does the step right away, or Kild asks for it, and it fails halfway
		t.Run(fmt.Sprintf("beside another one %v", beside), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			s := newShop()
			d := &heldUp{}
			w.wrap = func(db DB) DB { d.DB = db; return d }
			in := make(chan struct{}, 10)
			w.flow("w", func(c *C) (any, error) {
				if _, err := s.step(c, "seat", nil, nil); err != nil {
					return nil, err
				}
				card := func() (any, error) {
					return s.step(c, "card", func() error {
						in <- struct{}{}
						if beside {
							return errors.New("it took too long")
						}
						return nil
					}, nil)
				}
				if !beside {
					return card()
				}
				return c.All(card, func() (any, error) { c.Sleep("nap", 1000*time.Hour); return nil, nil })
			})
			w.app.down = func(req *Request) error {
				if req.Type == "step" || !beside && len(req.Steps) == 1 {
					return &Unreached{Reason: "It does not answer."}
				}
				return nil
			}
			w.up().describe()
			id := w.start("w", nil)
			w.until("the seat, and the card to be due", func() bool { return w.count(`SELECT count(*) FROM steps`) == map[bool]int{false: 1, true: 3}[beside] })
			w.calm()
			w.app.set(func() { w.app.down = nil })
			held, on, done := make(chan struct{}), make(chan struct{}), make(chan error)
			wait := func() { close(held); <-on }
			d.wait.Store(&wait)
			go func() { _, err := w.e.Act(prj, env, id, Do{Action: Cancel, By: "Kim", Undo: true}); done <- err }()
			<-held
			w.clock.add(time.Hour) // the app can be reached again
			u := w.e.at(prj, env)
			state := func() (n int, busy bool) { u.mu.Lock(); defer u.mu.Unlock(); return u.passes, len(u.busy) > 0 }
			was, _ := state()
			w.until("the request to begin, or to be given up", func() bool {
				u.poke()
				now, busy := state()
				return len(in) > 0 || now >= was+3 && !busy
			})
			close(on)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for range 10 {
				if w.over(id) {
					break
				}
				w.later(time.Hour)
			}
			r := w.wait(id, Cancelled)
			if l := s.left(); len(l) > 0 && !strings.Contains(r.Reason, "not undone") {
				t.Errorf("%v stays, and the run says undo %q, reason %q. It did %v", l, r.Undo, r.Reason, s.all())
			}
			w.calm()
			w.check()
		})
	}
}

// The app answers nothing until the run has failed, and then says at which step it was. Who retries the run gets that
// step done: it never had its tries, and the code is not told that it failed.
func TestRetryAfterNoAnswer(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.step.retries": 1})
	w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	w.app.set(func() { w.app.lost = func(*Request) error { return errors.New("EOF") } })
	id := w.start("w", nil)
	w.calm()
	w.later(time.Hour)
	w.app.set(func() { w.app.lost = nil })
	w.later(time.Hour)
	w.wait(id, Failed)
	w.act(id, Do{Action: Retry})
	w.wait(id, Done)
	w.check()
}

// Somebody cancels a run with undo while the app cannot be reached, or is not awake yet. What was not begun before that
// is not begun after it: they cancelled it so that the mail is not sent.
func TestCancelWithUndoBeginsNothing(t *testing.T) {
	t.Parallel()
	for _, asleep := range []bool{false, true} {
		t.Run(fmt.Sprintf("asleep %v", asleep), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			s := newShop()
			w.flow("w", func(c *C) (any, error) {
				if _, err := s.step(c, "seat", nil, nil); err != nil {
					return nil, err
				}
				c.Sleep("nap", time.Hour)
				return c.All(
					func() (any, error) { return s.step(c, "card", nil, nil) },
					func() (any, error) {
						return c.Run("mail", func() (any, error) { s.note("mail", true); return nil, nil })
					},
				)
			})
			g := &gated{fakeApp: w.app}
			w.apps = g
			wait, in := make(chan struct{}), make(chan struct{}, 10)
			w.up().describe()
			id := w.start("w", nil)
			w.quiet()
			// The function has named both steps, and neither has reached the app.
			g.fakeApp.set(func() {
				w.app.down = func(req *Request) error {
					if req.Type == "step" {
						in <- struct{}{}
						<-wait
						if !asleep {
							return &Unreached{Reason: "It does not answer."}
						}
					}
					return nil
				}
			})
			if asleep {
				g.set(func() {
					if w.count(`SELECT count(*) FROM steps WHERE id = 'card' AND state = 'open'`) == 1 {
						in <- struct{}{}
						<-wait
					}
				}, nil)
			}
			w.clock.add(2 * time.Hour)
			w.e.Poke()
			<-in
			<-in // both, or the other one may still reach the app
			w.act(id, Do{Action: Cancel, By: "Kim", Undo: true})
			w.app.set(func() {
				w.app.down = func(req *Request) error { return nil }
			})
			close(wait)
			for range 10 {
				if w.over(id) {
					break
				}
				w.later(time.Hour)
			}
			w.wait(id, Cancelled)
			if got := s.all(); slices.Contains(got, "card") || slices.Contains(got, "mail") || len(s.left()) > 0 {
				t.Errorf("after the cancel it did %v", got)
			}
			w.check()
		})
	}
}

// Somebody else ends or cancels what is around a run while that one is being undone, and its undo waits for its next try.
// It is undone to its end, or says what is left.
func TestUndoIsNotCutShort(t *testing.T) {
	t.Parallel()
	for _, by := range []string{"its caller is cancelled with undo", "a newer run takes its place"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, nil)
			s := newShop()
			var n atomic.Int64
			kid := func(c *C) (any, error) {
				if string(c.req.Event.Data) == `"new"` {
					return nil, nil
				}
				if _, err := s.step(c, "seat", nil, func() error {
					if n.Add(1) == 1 {
						return errors.New("not yet")
					}
					return nil
				}); err != nil {
					return nil, err
				}
				return c.Run("card", func() (any, error) { return nil, final{errors.New("declined")} })
			}
			var r rules
			if by == "a newer run takes its place" {
				r.Limit = &WorkflowLimit{AtOnce: 1, WhenFull: FullReplace}
			}
			w.limited("kid", r, kid)
			w.flow("w", func(c *C) (any, error) { return c.Call("call", "kid", nil) })
			w.up().describe()
			id := w.start("w", nil)
			w.until("the first try of the undo", func() bool { return n.Load() == 1 })
			w.quiet()
			if r.Limit != nil {
				w.start("kid", "new")
			} else {
				w.act(id, Do{Action: Cancel, By: "Kim", Undo: true})
			}
			for range 10 {
				w.later(time.Hour)
			}
			d := w.get(w.get(id).step("call").RunID)
			if d.EndedAt == nil || !w.over(id) {
				t.Fatalf("they never ended: %s, %+v", w.get(id).Status, d)
			}
			if l := s.left(); len(l) > 0 && !strings.Contains(d.Reason, "not undone") {
				t.Errorf("%v stays, and its run says %s, undo %q, reason %q, error %v", l, d.Status, d.Undo, d.Reason, d.Error)
			}
			w.check()
		})
	}
}

// The app does a step right away and only then hears that the run has too many. It was done, so it is undone.
func TestOneStepTooManyIsUndone(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.run.max_steps": 2})
	s := newShop()
	w.flow("w", func(c *C) (any, error) {
		for _, name := range []string{"a", "b", "c"} {
			if _, err := s.step(c, name, nil, nil); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	w.up().describe()
	d := w.wait(w.start("w", nil), Failed)
	if l := s.left(); len(l) > 0 && !strings.Contains(d.Reason, "not undone") {
		t.Errorf("%v stays, and the run says undo %q, reason %q. It did %v", l, d.Undo, d.Reason, s.all())
	}
	w.check()
}
