package workflows

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/oxums/kild/core/projdb"
)

// How much is in progress over time (D491).
//
// A sample now and then misses a step that begins and ends between two, and there are many of those. So nothing
// is sampled of what runs: every request is a period, and for each interval Kild writes how long all of them took
// together (the average is that over the length of the interval) and how many there were at the same moment at most.
// Nothing is carried from one interval to the next: what is not written is none, also while Kild is off.
// Runs that sleep or wait are counted once per interval: they stay as they are for long, and the file knows them.

// Reading is how much of something was in progress in an interval.
type Reading struct {
	What                    string // ReadRuns…
	Service, Workflow, Step string // without a workflow: of the service; without a step: of the workflow
	Most                    int    // at the same moment
	// Seconds adds up for what runs in a workflow, or a step: an average needs it. Only the narrowest reading of its kind has it.
	Seconds float64
}

// What a Reading is about. The states of runs leave out the ones that run.
const (
	ReadRuns     = "runs"  // an app works on them
	ReadSteps    = "steps" // the same for steps
	ReadSleeping = "sleeping"
	ReadWaiting  = "waiting" // for an event, another run, their turn, their next try or their app
	ReadQueued   = "queued"  // of those that wait: for their turn, because their workflow has a limit
	ReadPaused   = "paused"  // by a person, or with their environment
	ReadStopped  = "stopped" // until a person decides
)

// OtherSteps is the name for all steps past workflows.metrics.max_steps.
const OtherSteps = "(other)"

// work is one request while the app is at it. Only the meter touches it.
type work struct {
	service, workflow, run, step string
	retried                      int64
	from                         time.Time // when it was sent
	runs, steps                  time.Time // up to when it was counted, as a run and as a step
}

type period struct {
	service, workflow, name string // of the run or of the step
	from, to                time.Time
}

type readKey struct{ what, service, workflow, step string }

// meter counts what is in progress in an environment.
type meter struct {
	mu          sync.Mutex
	since       time.Time // the last interval ended
	open        map[*flight]*work
	runs, steps []period // over since then
	sum         map[readKey]*Reading
	names       map[[2]string]map[string]time.Time // the steps of a workflow that have a name here, and when they last ran

	stale  bool      // something changed since the runs were counted
	next   time.Time // not before this
	states []Reading // the last count
}

func (m *meter) changed() {
	m.mu.Lock()
	m.stale = true
	m.mu.Unlock()
}

func (m *meter) begin(f *flight, w *work) {
	w.runs, w.steps = w.from, w.from
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.open == nil {
		m.open = map[*flight]*work{}
	}
	m.open[f] = w // sent again: the first one did not get there
	m.stale = true
}

// name: the app says which step it does.
func (m *meter) name(f *flight, step string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.open[f]; w != nil {
		w.step = step
	}
}

// drop: a request did not get to the app, or is counted already.
func (m *meter) drop(f *flight) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.open[f] != nil {
		delete(m.open, f)
		m.stale = true
	}
}

// end: a request is over. names is workflows.metrics.max_steps.
func (m *meter) end(f *flight, step string, now time.Time, names int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.open[f]
	if w == nil {
		return
	}
	delete(m.open, f)
	m.stale = true
	if step != "" {
		w.step = step
	}
	m.take(w, now)
	if len(m.runs) >= 10_000 { // very many short ones: add them up before the interval is over
		m.sumUp(now, names)
	}
}

// sumUp adds up everything until now, with what goes on. Holds mu.
func (m *meter) sumUp(now time.Time, names int) {
	for _, w := range m.open {
		m.take(w, now)
	}
	m.limit(now, names)
	m.fold()
}

// take counts what a request did since it was last counted. Holds mu.
func (m *meter) take(w *work, now time.Time) {
	m.runs = append(m.runs, period{w.service, w.workflow, w.run, w.runs, now})
	w.runs = now
	if w.step != "" { // else it is not known yet whether a step runs at all
		m.steps = append(m.steps, period{w.service, w.workflow, w.step, w.steps, now})
		w.steps = now
	}
}

// now is what an app does for a run at this moment.
func (m *meter) now(run string) (out []work) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.open {
		if w.run == run {
			out = append(out, *w)
		}
	}
	return out
}

// fold adds up the periods. Holds mu.
func (m *meter) fold() {
	type group struct{ service, workflow, name string }
	if m.sum == nil {
		m.sum = map[readKey]*Reading{}
	}
	add := func(what string, k group, l []period, seconds bool) {
		sum, most := overlap(l)
		if most == 0 {
			return
		}
		key := readKey{what, k.service, k.workflow, k.name}
		r := m.sum[key]
		if r == nil {
			r = &Reading{What: what, Service: k.service, Workflow: k.workflow, Step: k.name}
			m.sum[key] = r
		}
		if r.Most = max(r.Most, most); seconds {
			r.Seconds += sum.Seconds()
		}
	}
	by := func(l []period, key func(p period) group) map[group][]period {
		out := map[group][]period{}
		for _, p := range l {
			out[key(p)] = append(out[key(p)], p)
		}
		return out
	}
	full := func(p period) group { return group{p.service, p.workflow, p.name} }
	flow := func(p period) group { return group{p.service, p.workflow, ""} }
	service := func(p period) group { return group{p.service, "", ""} }
	// Steps side by side are one run.
	var runs []period
	for _, l := range by(m.runs, full) {
		runs = append(runs, union(l)...)
	}
	for k, l := range by(runs, flow) {
		add(ReadRuns, k, l, true)
	}
	for k, l := range by(runs, service) {
		add(ReadRuns, k, l, false)
	}
	for k, l := range by(m.steps, full) {
		add(ReadSteps, k, l, true)
	}
	for k, l := range by(m.steps, flow) {
		add(ReadSteps, k, l, false)
	}
	for k, l := range by(m.steps, service) {
		add(ReadSteps, k, l, false)
	}
	m.runs, m.steps = m.runs[:0], m.steps[:0]
}

// union joins the periods of one run that touch or overlap.
func union(l []period) (out []period) {
	slices.SortFunc(l, func(a, b period) int { return a.from.Compare(b.from) })
	for _, p := range l {
		if n := len(out); n > 0 && !p.from.After(out[n-1].to) {
			if p.to.After(out[n-1].to) {
				out[n-1].to = p.to
			}
			continue
		}
		out = append(out, p)
	}
	return out
}

// overlap is how long periods are together, and how many there are at the same moment at most.
func overlap(l []period) (sum time.Duration, most int) {
	from, to := make([]time.Time, len(l)), make([]time.Time, len(l))
	for i, p := range l {
		if p.to.Before(p.from) {
			p.to = p.from // the clock was set back
		}
		from[i], to[i] = p.from, p.to
		sum += p.to.Sub(p.from)
	}
	slices.SortFunc(from, time.Time.Compare)
	slices.SortFunc(to, time.Time.Compare)
	over := 0
	for i, t := range from {
		for over < i && !to[over].After(t) {
			over++
		}
		most = max(most, i+1-over)
	}
	return sum, most
}

// limit gives steps past the most names of a workflow one name together. Holds mu.
func (m *meter) limit(now time.Time, most int) {
	for i := range m.steps {
		p := &m.steps[i]
		k := [2]string{p.service, p.workflow}
		l := m.names[k]
		if l == nil {
			if m.names == nil {
				m.names = map[[2]string]map[string]time.Time{}
			}
			l = map[string]time.Time{}
			m.names[k] = l
		}
		if _, known := l[p.name]; !known && len(l) >= most {
			p.name = OtherSteps
			continue
		}
		l[p.name] = now
	}
}

// read ends the interval.
func (m *meter) read(now time.Time, names int) (l []Reading, length time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sumUp(now, names)
	for k, l := range m.names { // of a workflow that is gone too
		maps.DeleteFunc(l, func(_ string, at time.Time) bool { return now.Sub(at) > time.Hour })
		if len(l) == 0 {
			delete(m.names, k)
		}
	}
	for _, r := range m.sum {
		l = append(l, *r)
	}
	clear(m.sum)
	length = max(now.Sub(m.since), 0)
	m.since = now
	return l, length
}

// ---- all environments ----

// measure tells how much is in progress until ctx ends.
func (e *Engine) measure(ctx context.Context) {
	for {
		// By the clock, so that each stretch of a graph has as many of them as the next one.
		now, every := time.Now(), SetCountEvery.Get(e.o.Config, instance)
		t := time.NewTimer(now.Truncate(every).Add(every).Sub(now))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		e.count(ctx, e.o.Now())
	}
}

func (e *Engine) count(ctx context.Context, now time.Time) {
	defer func() { // a graph is not worth the runs
		if r := recover(); r != nil {
			e.o.Log.Error("counting what workflows do went wrong. This is a mistake in Kild, please report it", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	e.mu.Lock()
	l := make([]*unit, 0, len(e.units))
	for _, u := range e.units {
		l = append(l, u)
	}
	e.mu.Unlock()
	for _, u := range l {
		lim := u.limits()
		out, length := u.meter.read(now, lim.countSteps)
		if !lim.counts {
			continue
		}
		if ctx.Err() == nil {
			out = append(out, u.states(ctx, length)...)
		}
		if len(out) > 0 && !u.isGone() {
			e.o.Counted(u.project, u.env, now, out)
		}
	}
}

// states counts the runs that are in progress and do not run. Their file is only read when something in it has
// changed, and less often when that takes long.
func (u *unit) states(ctx context.Context, length time.Duration) []Reading {
	m := &u.meter
	began := time.Now()
	m.mu.Lock()
	again := m.stale && !began.Before(m.next)
	m.stale = m.stale && !again
	l := m.states
	m.mu.Unlock()
	if again {
		var err error
		if l, err = u.count(ctx); err != nil {
			u.trouble("counting the runs in progress", err)
			m.changed()
			return nil
		}
		m.mu.Lock()
		m.states, m.next = l, time.Now().Add(50*time.Since(began))
		m.mu.Unlock()
	}
	out := make([]Reading, len(l))
	for i, r := range l {
		if out[i] = r; r.Workflow != "" {
			out[i].Seconds = float64(r.Most) * length.Seconds()
		}
	}
	return out
}

// count reads the states of the runs, by workflow and by service.
func (u *unit) count(ctx context.Context) ([]Reading, error) {
	sum := map[readKey]int{}
	u.mu.Lock()
	busy := map[string]bool{}
	for it, f := range u.busy {
		if f.sent != nil {
			busy[it.run] = true
		}
	}
	u.mu.Unlock()
	add := func(what, service, workflow string, n int) {
		sum[readKey{what, service, workflow, ""}] += n
		sum[readKey{what, service, "", ""}] += n
	}
	err := u.read(ctx, func(q projdb.Querier) error {
		var held bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pauses)`).Scan(&held); err != nil {
			return err
		}
		what := func(status Status, sleeps bool) string {
			switch {
			case status == Stopped:
				return ReadStopped
			case status == Paused || held:
				return ReadPaused
			case sleeps:
				return ReadSleeping
			}
			return ReadWaiting
		}
		// A run that sleeps and waits for something else beside it waits.
		const sleeps = `(status = 'waiting' AND NOT EXISTS (SELECT 1 FROM steps s WHERE s.run = runs.id AND s.state = 'open' AND s.kind <> 'sleep')
		    AND EXISTS (SELECT 1 FROM steps s WHERE s.run = runs.id AND s.state = 'open'))`
		rows, err := q.QueryContext(ctx, `SELECT service, name, status, `+sleeps+`, count(*) FROM runs WHERE ended IS NULL GROUP BY 1, 2, 3, 4`)
		if err := each(rows, err, func() error {
			var service, name string
			var status Status
			var asleep bool
			var n int
			err := rows.Scan(&service, &name, &status, &asleep, &n)
			add(what(status, asleep), service, name, n)
			return err
		}); err != nil {
			return err
		}
		if !held {
			rows, err = q.QueryContext(ctx, `SELECT service, name, count(*) FROM turns WHERE state = 'waits' GROUP BY 1, 2`)
			if err := each(rows, err, func() error {
				var service, name string
				var n int
				err := rows.Scan(&service, &name, &n)
				add(ReadQueued, service, name, n)
				return err
			}); err != nil {
				return err
			}
		}
		if len(busy) == 0 {
			return nil
		}
		ids := make([]string, 0, len(busy))
		for id := range busy {
			ids = append(ids, id)
		}
		// The ones an app is at are counted as running, and nowhere else.
		rows, err = q.QueryContext(ctx, `SELECT service, name, status, `+sleeps+`, count(*) FROM runs WHERE ended IS NULL AND id IN `+in(len(ids))+` GROUP BY 1, 2, 3, 4`, args(ids)...)
		return each(rows, err, func() error {
			var service, name string
			var status Status
			var asleep bool
			var n int
			err := rows.Scan(&service, &name, &status, &asleep, &n)
			add(what(status, asleep), service, name, -n)
			return err
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Reading
	for k, n := range sum {
		if n > 0 {
			out = append(out, Reading{What: k.what, Service: k.service, Workflow: k.workflow, Most: n})
		}
	}
	slices.SortFunc(out, func(a, b Reading) int {
		return cmp.Or(cmp.Compare(a.What, b.What), cmp.Compare(a.Service, b.Service), cmp.Compare(a.Workflow, b.Workflow))
	})
	return out, nil
}
