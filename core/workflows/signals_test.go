package workflows

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// What the engine tells for traces and queries: every event once, each duration from the time it
// happened, and how much is in progress without what fell between two looks.

// ear keeps all of it.
type ear struct {
	mu    sync.Mutex
	marks []*Milestone
	reads []Reading
}

func (e *ear) told(what, step string) (out []*Milestone) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, m := range e.marks {
		if m.What == what && m.Step == step && m.Counts {
			out = append(out, m)
		}
	}
	return out
}

// looks ends an interval now and gives what was in progress in it.
func (e *ear) looks(w *world) []Reading {
	w.t.Helper()
	m := &w.e.at(prj, env).meter
	w.until("the file to be read again", func() bool { // not too often, and here no time passes between two looks
		m.mu.Lock()
		defer m.mu.Unlock()
		return time.Now().After(m.next)
	})
	w.e.count(context.Background(), w.clock.Now())
	e.mu.Lock()
	defer e.mu.Unlock()
	l := e.reads
	e.reads = nil
	return l
}

func reading(l []Reading, what, workflow, step string) Reading {
	for _, r := range l {
		if r.What == what && r.Workflow == workflow && r.Step == step {
			return r
		}
	}
	return Reading{}
}

// hears is up with somebody who listens. Intervals end when the test says so.
func (w *world) hears(e *ear) *world {
	w.t.Helper()
	if err := w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "workflows.metrics.interval", 3_600_000, "test"); err != nil {
		w.t.Fatal(err)
	}
	var db DB = w.db
	if w.wrap != nil {
		db = w.wrap(db)
	}
	w.e = New(Options{DB: db, Config: w.cfg, Apps: w.app, Now: w.clock.Now, speed: w.clock.speed, Log: slog.New(slog.DiscardHandler),
		Marked: func(l []*Milestone) { e.mu.Lock(); e.marks = append(e.marks, l...); e.mu.Unlock() },
		Counted: func(_, _ string, _ time.Time, l []Reading) {
			e.mu.Lock()
			e.reads = append(e.reads, l...)
			e.mu.Unlock()
		}})
	ctx, cancel := context.WithCancel(context.Background())
	w.quit, w.ended = cancel, make(chan struct{})
	go func() { w.e.Run(ctx); close(w.ended) }()
	return w
}

// shaky is a database whose every other transaction does all of its work and is then taken back.
type shaky struct {
	DB
	on atomic.Bool
	n  atomic.Int64
}

func (d *shaky) Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error {
	return d.DB.Write(ctx, project, name, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil || !d.on.Load() || d.n.Add(1)%2 == 0 {
			return err
		}
		return errDisk
	})
}

// A step that is tried again, a run that fails and is retried, transactions that are taken back, and a restart in
// between: each thing that happened is told once, and nothing that did not stay.
func TestEachEventIsToldOnce(t *testing.T) {
	t.Parallel()
	w, e := newWorld(t, fast, nil), &ear{}
	var tries, mended atomic.Int64
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.Run("flaky", func() (any, error) {
			if tries.Add(1) == 1 {
				return nil, errors.New("not yet")
			}
			return 1, nil
		}); err != nil {
			return nil, err
		}
		c.Sleep("nap", time.Minute)
		return c.Run("pay", func() (any, error) {
			if mended.Load() == 0 {
				return nil, final{errors.New("no such card")}
			}
			return 2, nil
		})
	})
	db := &shaky{}
	w.wrap = func(x DB) DB { db.DB = x; return db }
	w.hears(e).describe()
	db.on.Store(true)
	var id string
	w.until("the start", func() bool {
		var err error
		id, _, err = w.e.Start(Input{Project: prj, Env: env, Name: "w", Key: "k"})
		return err == nil
	})
	w.wait(id, Failed)
	w.stop()
	w.hears(e)
	mended.Store(1)
	w.until("the retry", func() bool { _, err := w.e.Act(prj, env, id, Do{Action: Retry}); return err == nil })
	w.wait(id, Done)
	w.stop()

	for _, x := range []struct {
		what, step string
		status     []string
	}{
		{RunStarted, "", []string{"running"}},
		{RunBegan, "", []string{"running"}},
		{StepRetried, "flaky", []string{"open"}},
		{StepEnded, "flaky", []string{"done"}},
		{StepEnded, "nap", []string{"done"}},
		{StepEnded, "pay", []string{"failed", "done"}},
		{RunEnded, "", []string{"failed", "done"}},
	} {
		var got []string
		for _, m := range e.told(x.what, x.step) {
			got = append(got, m.Status)
		}
		if !slices.Equal(got, x.status) {
			t.Errorf("%s %s: told %v, want %v", x.what, x.step, got, x.status)
		}
	}
	w.sane(e)
}

// sane: nothing that is told ends before it began, and a run that is over was told last.
func (w *world) sane(e *ear) {
	w.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, m := range e.marks {
		if !m.From.IsZero() && (m.From.Before(m.Created) || m.At.Before(m.From)) {
			w.t.Errorf("%s %s: asked for %s, began %s, happened %s", m.What, m.Step, m.Created, m.From, m.At)
		}
	}
	if n := len(e.marks); n == 0 || e.marks[n-1].What != RunEnded {
		w.t.Error("the end of the run is not the last that is told")
	}
}

// A step beside the one that failed the run ends a minute later. Somebody retries the run the next day, and the
// step keeps what it did: it took a minute, not a day.
func TestLateStepTookAsLongAsItRan(t *testing.T) {
	t.Parallel()
	w, e := newWorld(t, 0, nil), &ear{}
	in, slow := make(chan struct{}), make(chan struct{})
	var mended atomic.Bool
	w.flow("w", func(c *C) (any, error) {
		return c.All(
			func() (any, error) {
				return c.Run("slow", func() (any, error) { in <- struct{}{}; <-slow; return 1, nil })
			},
			func() (any, error) {
				return c.Run("pay", func() (any, error) {
					if mended.Load() {
						return 2, nil
					}
					<-in // the other one is at work
					return nil, final{errors.New("no such card")}
				})
			})
	})
	w.hears(e).describe()
	id := w.start("w", nil)
	w.wait(id, Failed)
	w.clock.add(time.Minute)
	close(slow)
	w.until("the slow step to end", func() bool { return w.get(id).step("slow").Late })
	w.pass(24 * time.Hour)
	mended.Store(true)
	w.act(id, Do{Action: Retry})
	w.wait(id, Done)
	l := e.told(StepEnded, "slow")
	if len(l) != 1 {
		t.Fatalf("its end is told %d times", len(l))
	}
	if took := l[0].At.Sub(l[0].From); took != time.Minute {
		t.Errorf("it ran for a minute, and its duration is %s", took)
	}
}

// Two steps side by side are one run, and two steps. Each interval has its own part of what goes on over several,
// a step between two looks is there, and what is over, or was before a restart, is in none that follows.
func TestInProgress(t *testing.T) {
	t.Parallel()
	w, e := newWorld(t, 0, nil), &ear{}
	in, x, y := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	w.flow("w", func(c *C) (any, error) {
		v, err := c.All(
			func() (any, error) { return c.Run("x", func() (any, error) { in <- struct{}{}; <-x; return 1, nil }) },
			func() (any, error) { return c.Run("y", func() (any, error) { in <- struct{}{}; <-y; return 1, nil }) })
		if err != nil {
			return nil, err
		}
		c.Sleep("nap", 24*time.Hour)
		return v, nil
	})
	w.hears(e).describe()
	e.looks(w)
	id := w.start("w", nil)
	<-in
	<-in

	w.clock.add(10 * time.Second)
	l := e.looks(w)
	if r := reading(l, ReadRuns, "w", ""); r.Most != 1 || r.Seconds != 10 {
		t.Errorf("one run for 10 s: %+v", r)
	}
	if r := reading(l, ReadSteps, "w", ""); r.Most != 2 {
		t.Errorf("two steps at once: %+v", r)
	}
	if r := reading(l, ReadWaiting, "w", ""); r.Most != 0 {
		t.Errorf("a run that is worked on waits: %+v", r)
	}

	w.clock.add(5 * time.Second)
	close(x)
	w.until("x to end", func() bool { return w.get(id).step("x").State == StepDone })
	w.clock.add(5 * time.Second)
	l = e.looks(w)
	if a, b := reading(l, ReadSteps, "w", "x"), reading(l, ReadSteps, "w", "y"); a.Seconds != 5 || b.Seconds != 10 || a.Most != 1 || b.Most != 1 {
		t.Errorf("5 s of x and 10 s of y: %+v %+v", a, b)
	}
	if r := reading(l, ReadRuns, "w", ""); r.Most != 1 || r.Seconds != 10 {
		t.Errorf("one run for 10 s more: %+v", r)
	}

	close(y)
	w.until("the nap", func() bool { return w.get(id).step("nap").State == StepOpen })
	w.quiet()
	e.looks(w) // y ended in this one
	for range 2 {
		w.clock.add(10 * time.Second)
		l = e.looks(w)
		if len(l) != 2 || reading(l, ReadSleeping, "w", "").Most != 1 || reading(l, ReadSleeping, "w", "").Seconds != 10 {
			t.Errorf("one run that sleeps, and nothing else: %+v", l)
		}
		w.stop()
		e.mu.Lock()
		e.reads = nil
		e.mu.Unlock()
		w.hears(e)
		w.quiet()
	}
}
