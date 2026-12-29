package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
)

// What one project, environment, service or run does must not hold up another.

// begin starts a run in another project or environment.
func (w *world) begin(project, env, name, data string) string {
	w.t.Helper()
	id, _, err := w.e.Start(Input{Project: project, Env: env, Name: name, Data: []byte(data)})
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) isIn(project, env, id string, st Status) func() bool {
	return func() bool {
		d, err := w.e.Detail(context.Background(), project, env, id)
		return err == nil && d.Status == st
	}
}

// Projects take turns, whatever one of them has to do.
func TestPlacesTakeTurns(t *testing.T) {
	t.Parallel()
	place := func(project string) *unit { return &unit{project: project, wake: make(chan struct{}, 1)} }
	woken := func(u *unit) bool {
		select {
		case <-u.wake:
			return true
		default:
			return false
		}
	}
	s := places{held: map[string]int{}}
	a, b := place("a"), place("b")
	for range 2 {
		if !s.take(a, 2, 0) {
			t.Fatal("two places were free")
		}
	}
	if s.take(a, 2, 0) || s.take(b, 2, 0) {
		t.Fatal("no place was free")
	}
	got, has := "", []*unit{a, a}
	for range 6 { // both want more than there is, all the time
		s.give(has[0])
		has = has[1:]
		for _, u := range []*unit{a, b} {
			for woken(u) && s.take(u, 2, 0) {
				got, has = got+u.project, append(has, u)
				s.take(u, 2, 0)
			}
		}
	}
	if got != "bababa" {
		t.Errorf("turns %s", got)
	}

	// The last ones are for projects that have none, also when another one of the project's environments asks.
	s = places{held: map[string]int{}}
	n := 0
	for s.take(a, 10, 20) {
		n++
	}
	if n != 8 || s.take(place("a"), 10, 20) {
		t.Errorf("one project has %d of 10 places", n)
	}
	if !s.take(b, 10, 20) || s.take(b, 10, 20) || !s.take(place("c"), 10, 20) || s.take(place("d"), 10, 20) {
		t.Error("the places that are kept are not for one project after the other")
	}

	// Who does not want its place any more, for whatever reason, holds up nobody.
	s = places{held: map[string]int{}}
	c := place("c")
	s.take(a, 1, 0)
	s.take(b, 1, 0)
	s.take(c, 1, 0)
	s.give(a)
	if !woken(b) || woken(c) {
		t.Fatal("it was the turn of b")
	}
	if s.leave(b); !woken(c) || !s.take(c, 1, 0) {
		t.Error("nobody told c that it is its turn")
	}

	// Memory is given in turn too: small requests do not pass a large one for ever.
	m := newMemory()
	free := m.hold(1, 10)
	order := make(chan int64, 2)
	for i, n := range []int64{10, 1} {
		go func() { f := m.hold(n, 10); order <- n; f() }()
		for asked := uint64(0); asked != uint64(i+2); time.Sleep(time.Millisecond) {
			m.mu.Lock()
			asked = m.turns
			m.mu.Unlock()
		}
	}
	free()
	free() // twice is once
	if a, b := <-order, <-order; a != 10 || b != 1 {
		t.Errorf("the memory went to %d, then %d", a, b)
	}
}

// A project whose turn it is and whose file cannot be read, is gone, or makes Kild fail: the next one gets the place.
func TestUnreadableFileHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"disk", "gone", "mistake"} {
		w := newWorld(t, 0, map[string]any{"workflows.workers": 1})
		var broken atomic.Bool
		w.wrap = func(db DB) DB {
			return &sick{DB: db, gone: func(project string) bool { return project == "prj_b" && how == "gone" && broken.Load() },
				bad: func(project string, _ bool) error {
					switch {
					case project != "prj_b" || !broken.Load():
						return nil
					case how == "mistake":
						panic("a mistake")
					}
					return errDisk
				}}
		}
		gate, in := make(chan struct{}), make(chan struct{}, 1)
		w.flow("long", func(c *C) (any, error) {
			return c.Run("x", func() (any, error) { in <- struct{}{}; <-gate; return 1, nil })
		})
		w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
		w.up().describe()
		for _, p := range []string{"prj_b", "prj_c"} {
			if err := w.e.Refresh(p, env, svc); err != nil {
				t.Fatal(err)
			}
		}
		w.start("long", nil)
		<-in
		waits := func(n int) func() bool {
			return func() bool { w.e.places.mu.Lock(); defer w.e.places.mu.Unlock(); return len(w.e.places.queue) == n }
		}
		w.begin("prj_b", env, "w", "1")
		w.until("the second project to wait for a place", waits(1))
		id := w.begin("prj_c", env, "w", "1")
		w.until("the third project to wait for a place", waits(2))
		broken.Store(true)
		close(gate)
		w.until(how+": the run of the third project", w.isIn("prj_c", env, id, Done))
		w.stop()
	}
}

// One project has long steps for all places there are. The first run of another one begins at once.
func TestLongStepsLeavePlaces(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.workers": 10, "workflows.service.concurrency": 100})
	gate := make(chan struct{})
	var running atomic.Int64
	w.flow("long", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { running.Add(1); <-gate; return 1, nil })
	})
	w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	if err := w.e.Refresh("prj_2", env, svc); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 20 {
		ids = append(ids, w.start("long", nil))
	}
	w.until("eight long steps", func() bool { return running.Load() == 8 })
	id := w.begin("prj_2", env, "w", "1")
	w.until("the run of the other project", w.isIn("prj_2", env, id, Done))
	if n := running.Load(); n != 8 {
		t.Errorf("%d long steps have begun, and 8 is their share", n)
	}
	close(gate)
	for _, id := range ids {
		w.wait(id, Done)
	}
	w.quiet()
	w.nothingTaken()
}

// Requests with much data wait for memory. Small ones pass, and what an app has taken does not count any more, however long it works.
func TestLargeRequestsHoldUpNoSmall(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.memory": 16 << 20, "workflows.step.max_result": 8 << 20})
	gate, sent := make(chan struct{}), make(chan struct{})
	var sending, running atomic.Int64
	g := &gated{fakeApp: w.app}
	w.apps = g
	work := func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { running.Add(1); <-gate; return 1, nil })
	}
	w.flow("large", work)
	w.flow("small", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	g.set(nil, func(req *Request) {
		if req.Workflow == "large" {
			sending.Add(1)
			<-sent
		}
	})
	var ids []string
	for range 4 {
		ids = append(ids, w.begin(prj, env, "large", `"`+strings.Repeat("x", 5<<20)+`"`))
	}
	w.until("one of them to be sent", func() bool { return sending.Load() == 1 })
	w.wait(w.start("small", 1), Done)
	if n := sending.Load(); n != 1 {
		t.Errorf("%d large requests were in memory at once", n)
	}
	close(sent)
	w.until("all of them to work", func() bool { return running.Load() == 4 })
	w.noMemory()
	close(gate)
	for _, id := range ids {
		w.wait(id, Done)
	}
	w.quiet()
	w.nothingTaken()
}

// The request for a function stays in memory until its step has ended. Small ones do not count once they are sent, so long steps
// of functions hold up nobody.
func TestLongFunctionsLeaveMemory(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.memory": 16 << 20, "workflows.service.concurrency": 30})
	w.apps = isolates{w.app}
	gate := make(chan struct{})
	var running atomic.Int64
	w.flow("long", func(c *C) (any, error) {
		return c.Run("x", func() (any, error) { running.Add(1); <-gate; return 1, nil })
	})
	w.flow("tiny", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	var ids []string
	for range 25 { // each counts 208 KiB until it is sent, and there are 4 MiB for small ones
		ids = append(ids, w.begin(prj, env, "long", `"`+strings.Repeat("x", 104<<10)+`"`))
	}
	w.until("all of them to work", func() bool { return running.Load() == 25 })
	w.wait(w.start("tiny", 1), Done)
	close(gate)
	for _, id := range ids {
		w.wait(id, Done)
	}
	w.quiet()
	w.nothingTaken()
}

// The disk fails at one read, whichever. The run is asked a little later and not stopped.
func TestPassingReadErrorStopsNothing(t *testing.T) {
	t.Parallel()
	for at := range int64(12) {
		w := newWorld(t, fast, nil)
		var n atomic.Int64
		n.Store(-1 << 40)
		w.wrap = func(db DB) DB {
			return &sick{DB: db, bad: func(_ string, write bool) error {
				if !write && n.Add(1) == at+1 {
					return errDisk
				}
				return nil
			}}
		}
		w.flow("w", func(c *C) (any, error) {
			return c.All(func() (any, error) { return c.Run("a", says(1)) }, func() (any, error) { return c.Run("b", says(1)) })
		})
		w.up().describe()
		w.quiet()
		n.Store(0)
		id := w.start("w", nil)
		var st string
		w.until("the end of the run", func() bool {
			w.sql(func(q projdb.Querier) error {
				return q.QueryRowContext(context.Background(), `SELECT status || ' ' || reason || attempt FROM runs WHERE id = ?`, id).Scan(&st)
			})
			return !strings.HasPrefix(st, "running") && !strings.HasPrefix(st, "waiting")
		})
		if st != "done 0" {
			t.Errorf("read %d failed, and the run is %s", at+1, st)
		}
		w.check()
		w.stop()
	}
}

// Once PauseEnvironment has returned, nothing begins: neither what had its place already and waited for the app to
// wake, nor what was being sent.
func TestNothingBeginsAfterPause(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	g := &gated{fakeApp: w.app}
	w.apps = g
	w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	in, gate := make(chan struct{}, 1), make(chan struct{})
	g.set(func() { in <- struct{}{}; <-gate }, nil)
	id := w.start("w", nil)
	<-in
	asked := w.app.asked()
	if err := w.e.PauseEnvironment(prj, env, "a restore"); err != nil {
		t.Fatal(err)
	}
	close(gate)
	w.quiet()
	if n := w.app.asked() - asked; n != 0 || w.get(id).DeploymentID != "" {
		t.Errorf("%d requests came after the pause", n)
	}
	// A pass that had read before the pause what is due may want the run once more.
	if err := w.e.at(prj, env).do(item{run: id}, &flight{}); err != nil || len(in) > 0 {
		t.Errorf("the app was woken after the pause (%v)", err)
	}
	g.set(nil, nil)
	if err := w.e.ResumeEnvironment(prj, env); err != nil {
		t.Fatal(err)
	}
	w.wait(id, Done)

	send := make(chan struct{})
	g.set(nil, func(*Request) { in <- struct{}{}; <-send })
	id = w.start("w", nil)
	<-in
	paused := make(chan error, 1)
	go func() { paused <- w.e.PauseEnvironment(prj, env, "a restore") }()
	w.until("the pause", func() bool { return w.count(`SELECT count(*) FROM pauses`) == 1 })
	select {
	case err := <-paused:
		close(send)
		t.Fatalf("the pause did not wait for a request that was on its way (%v)", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(send)
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
	w.quiet()
	if d := w.get(id); d.step("x").State != StepDone {
		t.Errorf("what had begun is not stored: %+v", d.Timeline)
	}
	w.check()
}

// An environment that was paused goes on with everything over the spread, not with one part of it at once.
func TestResumeSpreads(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"workflows.workers": 5, "workflows.catch_up.spread": 30 * second})
	w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	if err := w.e.PauseEnvironment(prj, env, "a restore"); err != nil {
		t.Fatal(err)
	}
	const n = 90
	var ids []string
	for range n {
		ids = append(ids, w.start("w", nil))
	}
	if err := w.e.ResumeEnvironment(prj, env); err != nil {
		t.Fatal(err)
	}
	now := w.clock.Now().UnixMilli()
	first := w.count(`SELECT count(*) FROM todo WHERE due <= ?`, now+10_000)
	if last := int64(w.count(`SELECT max(due) FROM todo`)) - now; first < n/8 || first > n*6/10 || last < 25_000 || last > 30_000 { // a third, give or take chance
		t.Errorf("%d of %d come in the first ten seconds, and the last after %d ms", first, n, last)
	}
	w.check()
	w.pass(30 * time.Second)
	for _, id := range ids {
		w.wait(id, Done)
	}
}

// A run has to go on although the file is nearly full and there is nothing old left to delete: what it starts and
// sends passes the line. New runs from outside do not.
func TestRunningRunsPassTheLine(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 4 << 20, "workflows.store.refuse_at": 50})
	w.flow("w", func(c *C) (any, error) {
		c.Wait("go", "go", "", time.Hour)
		if _, err := c.Start("side", "side", 1); err != nil {
			return nil, err
		}
		v, err := c.Call("child", "child", 1)
		if err != nil {
			return nil, err
		}
		if err := c.Send("tell", "told", "", "news"); err != nil {
			return nil, err
		}
		ev := c.Wait("late", "late", "", time.Hour)
		return []any{v, ev != nil}, nil
	})
	w.flow("side", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.flow("child", func(c *C) (any, error) { return c.Run("x", says(42)) })
	w.flow("listener", func(c *C) (any, error) { return c.Run("heard", says(1)) }, Trigger{Event: "told"})
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 1000*time.Hour); return nil, nil })
	w.up().describe()
	id := w.start("w", nil)
	w.quiet()
	big := `"` + strings.Repeat("x", 200<<10) + `"`
	n := 0
	for ; n < 100; n++ {
		if _, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "nap", Data: []byte(big)}); errors.Is(err, ErrNearlyFull) {
			if !strings.Contains(err.Error(), "raise projdb.file.max_bytes") {
				t.Errorf("the refusal does not say what to do: %v", err)
			}
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if n < 5 || n == 100 {
		t.Fatalf("refused after %d runs", n)
	}
	if _, err := w.e.Send(prj, env, Event{Name: "told"}, ""); !errors.Is(err, ErrNearlyFull) {
		t.Errorf("an event from outside that starts a run: %v", err)
	}
	if _, err := w.e.Send(prj, env, Event{Name: "late", Data: []byte(big)}, ""); !errors.Is(err, ErrNearlyFull) || !strings.Contains(err.Error(), "no event is kept") {
		t.Errorf("an event that nobody waits for yet, and that there is no room for: %v", err)
	}
	if s := w.send("go", "", big); s.Woken != 1 {
		t.Errorf("woke %d", s.Woken)
	}
	w.until("the second wait", func() bool { return w.get(id).step("late").State == StepOpen })
	w.quiet()
	ran := map[string]int{}
	for step := range w.app.all() {
		ran[step[strings.Index(step, "/")+1:]]++
	}
	if ran["x"] != 2 || ran["heard"] != 1 {
		t.Errorf("the runs it started and told did %v", w.app.all())
	}
	w.pass(2 * time.Hour)
	if d := w.wait(id, Done); string(d.Result) != "[42,false]" {
		t.Errorf("result %s", d.Result)
	}
	w.check()
}

// The file is full. Sleeps end, waits run out and schedules start all the same: ended runs make room, and the page says so.
func TestTimeGoesOnWhenFull(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 4 << 20, "workflows.store.refuse_at": 100})
	big := strings.Repeat("x", 100<<10)
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 10*time.Hour); return big[:5000], nil })
	w.flow("old", func(c *C) (any, error) { return big, nil })
	w.flow("daily", says2(1), Trigger{Cron: "0 */8 * * *"})
	w.up().describe()
	const n = 400
	for range n {
		w.start("nap", nil)
	}
	w.quiet()
	for range 60 {
		w.wait(w.start("old", nil), Done)
	}
	if left := w.count(`SELECT count(*) FROM runs WHERE name = 'old'`); left == 60 || left == 0 {
		t.Fatalf("%d of 60 old runs are left: the file was not full", left)
	}
	w.pass(11 * time.Hour)
	w.pass(time.Minute)
	if waits := w.count(`SELECT count(*) FROM runs WHERE name = 'nap' AND ended IS NULL`); waits != 0 {
		t.Errorf("%d of %d runs still sleep", waits, n)
	}
	if n := w.count(`SELECT count(*) FROM runs WHERE name = 'daily'`); n != 1 {
		t.Errorf("%d runs of the schedule", n)
	}
	o, err := w.e.Overview(context.Background(), prj, []string{env}, 1)
	if err != nil || len(o.Problems) != 1 || !strings.Contains(o.Problems[0].Problem, "the oldest ended runs and events were deleted before workflows.retention. Raise projdb.file.max_bytes") {
		t.Errorf("the page says %+v %v", o.Problems, err)
	}
	w.check()
}

// The file is full of history and of events that a run in progress may still ask for. The oldest goes first, whatever
// it is: neither pushes the other out, and the run finds what came lately.
func TestFullFileKeepsTheNewest(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 4 << 20})
	big := strings.Repeat("x", 100<<10)
	w.flow("early", func(c *C) (any, error) {
		c.Sleep("most of a month", 29*24*time.Hour)
		return c.Wait("news", "news", "20", time.Hour) != nil, nil
	})
	w.flow("daily", func(c *C) (any, error) { return big, nil })
	w.up().describe()
	early := w.start("early", nil)
	w.quiet()
	for day := range 28 {
		w.pass(24 * time.Hour)
		w.wait(w.start("daily", nil), Done)
		w.send("news", fmt.Sprint(day), big)
	}
	runs, events := w.count(`SELECT count(*) FROM runs WHERE ended IS NOT NULL`), w.count(`SELECT count(*) FROM events`)
	if runs < 10 || runs > 25 || events < 10 || events > 25 || max(runs, events)-min(runs, events) > 2 {
		t.Errorf("of 28 days there are %d runs and %d events left", runs, events)
	}
	if o, err := w.e.Overview(context.Background(), prj, []string{env}, 1); err != nil || len(o.Problems) != 1 || !strings.Contains(o.Problems[0].Problem, "the oldest ended runs and events were deleted") {
		t.Errorf("the page says %+v %v", o.Problems, err)
	}
	w.pass(25 * time.Hour)
	if d := w.wait(early, Done); string(d.Result) != "true" {
		t.Errorf("the news of day 20: %s", d.Result)
	}
	w.check()
}

// Edge case 75: runs in progress alone are above the line. What is refused all the same costs none of the events that they
// may still ask for, and a run that sends something else does not either.
func TestNoRoomKeepsEvents(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 4 << 20})
	w.flow("asker", func(c *C) (any, error) {
		c.Sleep("first", 3*time.Hour)
		return c.Wait("done", "done", "", time.Hour) != nil, nil
	})
	w.flow("teller", func(c *C) (any, error) { c.Sleep("a bit", time.Hour); return nil, c.Send("tell", "done", "", "news") })
	w.flow("chatter", func(c *C) (any, error) { c.Sleep("longer", 2*time.Hour); return nil, c.Send("noise", "noise", "", 1) })
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 1000*time.Hour); return nil, nil })
	w.up().describe()
	asker := w.start("asker", nil)
	w.start("teller", nil)
	w.start("chatter", nil)
	w.quiet()
	big := []byte(`"` + strings.Repeat("x", 100<<10) + `"`)
	refused := func(data []byte) error {
		_, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "nap", Data: data})
		return err
	}
	for n := 0; refused(big) == nil; n++ {
		if n == 100 {
			t.Fatal("never full")
		}
	}
	w.quiet()
	w.pass(time.Hour + time.Second)
	if err := refused(nil); !errors.Is(err, ErrNearlyFull) {
		t.Errorf("a start: %v", err)
	}
	if _, err := w.e.Send(prj, env, Event{Name: "else"}, ""); !errors.Is(err, ErrNearlyFull) {
		t.Errorf("an event from outside: %v", err)
	}
	w.pass(time.Hour)
	w.pass(time.Hour)
	if d := w.wait(asker, Done); string(d.Result) != "true" {
		t.Errorf("another run told it, and it says %s", d.Result)
	}
	w.check()
}

// Edge case 76: many requests come to the line at the same moment. What one of them has to delete is enough for all.
func TestBurstDeletesOneSlice(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 32 << 20})
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 1000*time.Hour); return nil, nil })
	w.up().describe()
	w.start("nap", nil)
	w.quiet()
	month, total := (29 * 24 * time.Hour).Milliseconds(), 0
	if err := w.e.at(prj, env).write(func(t *tx) error {
		for total = 0; t.room() == nil; total++ {
			if err := t.exec(`INSERT INTO events (name, match, id, at, data) VALUES ('kept', '', ?, 0, zeroblob(3000))`, fmt.Sprint("e", total)); err != nil {
				return err
			}
		}
		return t.exec(`UPDATE events SET at = ? + seq * ?`, t.now-month, month/int64(total))
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.e.Send(prj, env, Event{Name: "new"}, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if left := w.count(`SELECT count(*) FROM events WHERE name = 'kept'`); left < total*97/100 {
		t.Errorf("%d of %d events are left", left, total)
	}
	w.check()
}

// Edge case 79: a transaction begins under the line and goes over it itself. It makes its own room then, and nobody else will.
func TestRoomForItself(t *testing.T) {
	t.Parallel()
	big := json.RawMessage(`"` + strings.Repeat("x", 100<<10) + `"`)
	nap := func(c *C) (any, error) { c.Sleep("nap", 1000*time.Hour); return nil, nil }
	for _, x := range []struct {
		name  string
		flows func(w *world)
		first string // is started before the file is at the line
		do    func(w *world, first string)
	}{
		{"an event that starts a run", func(w *world) { w.flow("job", nap, Trigger{Event: "order"}) }, "nap", func(w *world, _ string) {
			if s, err := w.e.Send(prj, env, Event{Name: "order", Data: big}, ""); err != nil || len(s.Started) != 1 {
				w.t.Errorf("%+v %v", s, err)
			}
		}},
		{"an answer that starts two", func(w *world) {
			w.flow("starter", func(c *C) (any, error) {
				c.Sleep("first", time.Hour)
				return c.All(func() (any, error) { return c.Start("s1", "nap", big) }, func() (any, error) { return c.Start("s2", "nap", big) })
			})
		}, "starter", func(w *world, first string) {
			w.pass(time.Hour + time.Second)
			w.wait(first, Done)
		}},
		{"schedules at the same minute", func(w *world) {
			for i := range 40 {
				w.flow(fmt.Sprint("tick", i), nap, Trigger{Cron: "0 * * * *"})
			}
		}, "nap", func(w *world, _ string) {
			w.pass(time.Hour)
			if n := w.count(`SELECT count(*) FROM runs WHERE cause = 'schedule'`); n != 40 {
				w.t.Errorf("%d of 40 have started", n)
			}
		}},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 4 << 20})
			var left atomic.Int64
			left.Store(math.MaxInt64)
			w.wrap = func(db DB) DB {
				return &sick{DB: db, bad: func(_ string, write bool) error {
					if !write || left.Add(-1) != 0 {
						return nil
					}
					t.Error("it goes round and round") // until this makes room, so that the test ends
					return w.db.Write(context.Background(), prj, fileOf(env), func(x *sql.Tx) error { _, err := x.Exec(`DELETE FROM events`); return err })
				}}
			}
			w.flow("nap", nap)
			x.flows(w)
			w.up().describe()
			first := w.start(x.first, nil)
			w.quiet()
			month, total := (29 * 24 * time.Hour).Milliseconds(), 0
			if err := w.e.at(prj, env).write(func(t *tx) error {
				for total = 0; ; total++ {
					if used, line, _, err := t.used(); err != nil || used+4096 >= line { // one more page would reach it
						return err
					}
					if err := t.exec(`INSERT INTO events (name, match, id, at, data) VALUES ('kept', '', ?, ?, zeroblob(3000))`, fmt.Sprint("e", total), t.now-month+int64(total)*month/3000); err != nil {
						return err
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			left.Store(2000)
			x.do(w, first)
			if n := w.count(`SELECT count(*) FROM events WHERE name = 'kept'`); n == total || n < total*8/10 {
				t.Errorf("%d of %d events are left", n, total)
			}
			w.check()
		})
	}
}

// However low the line is: ended runs make room for new ones.
func TestLowLine(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 4 << 20, "workflows.store.refuse_at": 20})
	w.flow("w", func(c *C) (any, error) { return strings.Repeat("x", 100<<10), nil })
	w.up().describe()
	for range 20 {
		w.wait(w.start("w", nil), Done)
	}
	w.check()
}

// Whatever a preview does to its own file, production keeps its history, starts runs and stores results.
func TestEnvironmentsShareNoFile(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"projdb.file.max_bytes": 4 << 20})
	w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.flow("nap", func(c *C) (any, error) { c.Sleep("nap", 1000*time.Hour); return nil, nil })
	w.up().describe()
	if err := w.e.Refresh(prj, "env_preview", svc); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 10 {
		ids = append(ids, w.start("w", nil))
	}
	for _, id := range ids {
		w.wait(id, Done)
	}
	big := `"` + strings.Repeat("x", 100<<10) + `"`
	w.begin(prj, "env_preview", "nap", "1")
	for i := range 80 {
		if _, err := w.e.Send(prj, "env_preview", Event{Name: "noise", Data: []byte(big)}, ""); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	var refused error
	for range 80 {
		if _, _, refused = w.e.Start(Input{Project: prj, Env: "env_preview", Name: "nap", Data: []byte(big)}); refused != nil {
			break
		}
	}
	if !errors.Is(refused, ErrNearlyFull) {
		t.Errorf("the preview is not full: %v", refused)
	}
	w.wait(w.start("w", nil), Done)
	if n := w.count(`SELECT count(*) FROM runs`); n != 11 {
		t.Errorf("%d of 11 runs of production are left", n)
	}
	if l := w.e.Environments(prj); !slices.Equal(l, []string{env, "env_preview"}) {
		t.Errorf("environments %v", l)
	}
	if err := w.db.Delete(context.Background(), prj, fileOf("env_preview")); err != nil { // as when it was damaged and moved aside
		t.Fatal(err)
	}
	w.wait(w.start("w", nil), Done)
	w.check()
}

// A schedule whose service is away for days makes one run that waits, not one for every hour. If somebody pauses
// that run, it is about the run and not about the schedule.
func TestScheduleWaitsForItsRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", says2(1), Trigger{Cron: "@hourly"})
	w.up().describe()
	w.app.set(func() { w.app.current[svc] = "" })
	runs := func() int { return w.count(`SELECT count(*) FROM runs`) }
	hours := func(n int) {
		for range n {
			next := int64(w.count(`SELECT next FROM triggers`))
			w.clock.add(time.Hour)
			w.e.Poke()
			w.until("the next hour", func() bool { return int64(w.count(`SELECT next FROM triggers`)) > next })
		}
	}
	hours(72)
	if n := runs(); n != 1 {
		t.Errorf("%d runs wait", n)
	}
	l, err := w.e.Runs(context.Background(), prj, Filter{Envs: []string{env}, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	w.act(l[0].ID, Do{Action: Pause})
	hours(3)
	if n := runs(); n != 2 {
		t.Errorf("%d runs after the first was paused", n)
	}
	w.app.set(func() { w.app.current[svc] = "dep_1" })
	w.e.Deployed(prj, env, svc, "dep_1")
	w.quiet()
	w.pass(time.Hour)
	if n, done := runs(), w.count(`SELECT count(*) FROM runs WHERE status = 'done'`); n != 3 || done != 2 {
		t.Errorf("%d runs after it is back, and %d are done", n, done)
	}
	w.check()
}

// The clock was a year ahead when the schedule was stored, and nothing else is there that shows it.
func TestScheduleFromAWrongClock(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		w := newWorld(t, 0, nil)
		w.flow("w", says2(1), Trigger{Cron: "@hourly"})
		w.clock.add(365 * 24 * time.Hour)
		w.up().describe()
		w.quiet()
		if restart {
			w.stop()
		}
		w.clock.add(-365 * 24 * time.Hour)
		if restart {
			w.up().calm()
			w.clock.add(5 * time.Minute) // workflows.clock.wait
		}
		w.e.Poke()
		w.quiet()
		if d := time.UnixMilli(int64(w.count(`SELECT next FROM triggers`))).Sub(w.clock.Now()); d <= 0 || d > time.Hour {
			t.Errorf("restart %v: the next run is in %s", restart, d)
		}
		w.pass(time.Hour)
		if n := w.count(`SELECT count(*) FROM runs WHERE status = 'done'`); n != 1 {
			t.Errorf("restart %v: %d runs in the next hour", restart, n)
		}
		w.stop()
	}
}

// A setting that was changed holds at once, whoever reads it at that moment.
func TestSettingTakesEffect(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.up()
	u := w.e.at(prj, env)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					u.limits()
				}
			}
		}()
	}
	wrong := 0
	for i := range 500 {
		if err := w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "workflows.service.concurrency", 1+i%50, "test"); err != nil {
			t.Fatal(err)
		}
		if u.limits().concurrency != 1+i%50 {
			wrong++
		}
	}
	close(done)
	wg.Wait()
	if wrong > 0 {
		t.Errorf("%d of 500 changes had no effect", wrong)
	}
}

// An event finds who waits for it through the index, however many wait for others of its name.
func TestEventFindsItsWait(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	w.flow("w", func(c *C) (any, error) {
		return c.Wait("x", "reply", strings.Trim(string(c.req.Event.Data), `"`), time.Hour).Data, nil
	})
	w.up().describe()
	seven, eight, every := w.start("w", "7"), w.start("w", "8"), w.start("w", "")
	w.quiet()
	if s := w.send("reply", "7", 1); s.Woken != 2 {
		t.Errorf("woke %d", s.Woken)
	}
	w.wait(seven, Done)
	w.wait(every, Done)
	if d := w.get(eight); d.Status != Waiting {
		t.Errorf("the run that waits for another one is %s", d.Status)
	}
	var plan []string
	w.sql(func(q projdb.Querier) error {
		rows, err := q.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+waiting, "reply", "7", "evt_1", 1)
		var a, b, c int
		var s string
		return each(rows, err, func() error { err := rows.Scan(&a, &b, &c, &s); plan = append(plan, s); return err })
	})
	for _, by := range []string{"waits_event (event=? AND match=?)", "(run=? AND pos=?)", "events_id (id=? AND rowid<?)"} {
		if !slices.ContainsFunc(plan, func(s string) bool { return strings.Contains(s, by) }) {
			t.Errorf("not by %s: %v", by, plan)
		}
	}
}

// Open pages are told which runs changed. When they are too many to name, they are told that something has.
func TestChangedRunsAreNamed(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	var mu sync.Mutex
	named, all := map[string]bool{}, 0
	w.changed = func(project, environment string, runs []string) {
		mu.Lock()
		defer mu.Unlock()
		if project != prj || environment != env {
			t.Errorf("changed in %s %s", project, environment)
		}
		if runs == nil {
			all++
		}
		for _, id := range runs {
			named[id] = true
		}
	}
	w.flow("w", func(c *C) (any, error) { return c.Run("x", says(1)) })
	w.up().describe()
	id := w.start("w", nil)
	w.wait(id, Done)
	seen := func(fn func() bool) func() bool { return func() bool { mu.Lock(); defer mu.Unlock(); return fn() } }
	w.until("the run to be named", seen(func() bool { return named[id] }))
	before := 0
	seen(func() bool { before = all; return true })()
	ids := map[string]struct{}{}
	for i := range maxTold + 1 {
		ids[fmt.Sprint(i)] = struct{}{}
	}
	w.e.at(prj, env).tell(ids)
	w.until("all to be told", seen(func() bool { return all > before }))
}

// Signs of life cost nothing, however many an app sends and however small they come.
func TestManySignsOfLife(t *testing.T) {
	t.Parallel()
	began := time.Now()
	body := strings.Repeat(" ", 1<<20) + `{"status":200,"result":1}`
	b, err := ReadBody(iotest.OneByteReader(strings.NewReader(body)), 2<<20, func(string) { t.Error("it names no step") })
	if err != nil || len(b) != len(body) {
		t.Fatalf("%d bytes: %v", len(b), err)
	}
	if took := time.Since(began); took > 10*time.Second { // it was minutes when all of them were looked at every time
		t.Errorf("took %s", took)
	}
	a, err := (&Raw{Status: 202, Header: http.Header{Mark: {"1"}}, Body: b}).read()
	if err != nil || string(a.Result) != "1" {
		t.Errorf("%+v %v", a, err)
	}
}

// Names are counted in characters, as people and the SDK do.
func TestNamesCountCharacters(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, nil)
	name := strings.Repeat("步", 200)
	w.flow("w", func(c *C) (any, error) {
		if _, err := c.Run(name, says(1)); err != nil {
			return nil, err
		}
		return c.Run(name, says(2)) // the second of the name is "…#2"
	})
	w.flow("long", func(c *C) (any, error) { return c.Run(name+"步步步步步步步步步步步步步", says(1)) })
	w.up().describe()
	if id, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "w", Key: name}); err != nil {
		t.Error(err)
	} else if d := w.wait(id, Done); string(d.Result) != "2" || d.Timeline[1].Name != name+"#2" {
		t.Errorf("result %s", d.Result)
	}
	if _, _, err := w.e.Start(Input{Project: prj, Env: env, Name: "w", Key: name + "步"}); !errors.As(err, new(Invalid)) {
		t.Errorf("a key of 201 characters: %v", err)
	}
	if d := w.wait(w.start("long", nil), Failed); d.Error.Code != "bad_step" {
		t.Errorf("a name of 213 characters: %+v", d.Error)
	}
	for in, want := range map[string]string{"élan": "Élan", "": "", "a": "A", "`x`": "`x`", "\xff": "\xff"} {
		if got := upper(in); got != want {
			t.Errorf("upper(%q) = %q, want %q", in, got, want)
		}
	}
}
