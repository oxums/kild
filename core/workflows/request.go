package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/projdb"
	"github.com/oxums/kild/core/webhooks/outbound"
)

// flight is a request on its way.
type flight struct {
	at                  time.Time
	service, deployment string        // where the run is. Without a deployment it is in none yet
	step                string        // the app was asked to go on, and says that it does this step
	undo                bool          // and that its code can undo it
	sent                chan struct{} // closed when the app has the whole request, or will never get it. nil: it is not even made
}

// lane is a service, as far as its requests go: the version that runs now. One that was replaced and still
// has runs has a lane of its own, with its own limit, so that neither holds up the other. A lane is there
// while there is something to do.
type lane struct {
	// While the app cannot be reached, one request at a time finds out whether it is back.
	fails   int
	probe   *flight
	since   time.Time
	until   time.Time
	reason  string
	planned bool // it is meant to be so
	old     bool // a version that was replaced and kept does not start
	told    bool
	// Items that were refused or could not be read. The others go first.
	later map[item]*refusal
}

type refusal struct {
	n  int
	at time.Time
}

// rowLane is a lane in the file: of a version, or of a service for runs that are in none yet.
func rowLane(service, deployment string) string {
	if deployment == "" {
		return service
	}
	return service + "/" + deployment
}

// laneName is the lane in memory: the one of the service is also the one of the version that runs now. Holds mu.
func (u *unit) laneName(service, deployment string) string {
	if deployment == u.current[service] {
		return service
	}
	return rowLane(service, deployment)
}

// lane finds a lane by its name. Holds mu.
func (u *unit) lane(name string) *lane {
	l := u.lanes[name]
	if l == nil {
		l = &lane{later: map[item]*refusal{}}
		u.lanes[name] = l
	}
	return l
}

// laneOf is the lane a request is in. Holds mu.
func (u *unit) laneOf(f *flight) *lane { return u.lane(u.laneName(f.service, f.deployment)) }

// flying counts the requests on their way by lane. Holds mu.
func (u *unit) flying() map[string]int {
	n := map[string]int{}
	for _, f := range u.busy {
		n[u.laneName(f.service, f.deployment)]++
	}
	return n
}

// pick begins what is due in a lane, as much as its limits allow. It says when to look again,
// and whether there was more to do than there were places.
func (u *unit) pick(ctx context.Context, l laneRow, now time.Time) (next time.Time, refused bool) {
	most := u.limits().concurrency
	u.mu.Lock()
	ln, flying := u.lane(l.name), u.flying()[l.name]
	free, n, until := most-flying, flying+len(ln.later), ln.until
	both := []any{l.name, l.name + "/" + u.current[l.name]} // the second is for a service, and finds nothing for a version
	if ln.fails > 0 {
		if free = min(free, 1); ln.probe != nil {
			free = 0
		}
	}
	u.mu.Unlock()
	if now.Before(until) {
		return until, false
	}
	if free <= 0 {
		return next, false // the end of a request looks again
	}
	type row struct {
		item
		lane string
		due  int64
	}
	var due []row
	if err := u.read(ctx, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT run, pos, lane, due FROM todo WHERE lane = ? UNION ALL SELECT run, pos, lane, due FROM todo WHERE lane = ? ORDER BY due, run, pos LIMIT ?`, append(both, free+n+1)...)
		return each(rows, err, func() error {
			var r row
			err := rows.Scan(&r.run, &r.pos, &r.lane, &r.due)
			due = append(due, r)
			return err
		})
	}); err != nil {
		u.fails("look", "reading what is due", err)
		return now.Add(soon), false
	}
	for _, r := range due {
		u.mu.Lock()
		busy := u.busy[r.item] != nil || u.holds[r.run] > 0
		no := ln.later[r.item]
		u.mu.Unlock()
		switch {
		case busy:
			continue
		case no != nil && now.Before(no.at):
			if next.IsZero() || no.at.Before(next) {
				next = no.at
			}
			continue
		case r.due > now.UnixMilli():
			if at := time.UnixMilli(r.due); next.IsZero() || at.Before(next) {
				next = at
			}
			return next, false
		case free == 0:
			return next, false
		case !u.e.places.take(u, SetWorkers.Get(u.e.o.Config, instance), SetReserve.Get(u.e.o.Config, instance)):
			return next, true
		}
		free--
		f := &flight{at: now}
		f.service, f.deployment, _ = strings.Cut(r.lane, "/")
		u.mu.Lock()
		u.busy[r.item] = f
		if ln.fails > 0 {
			ln.probe = f
		}
		u.mu.Unlock()
		u.tell(map[string]struct{}{r.run: {}})
		u.e.wg.Add(1)
		go u.work(r.item, ln, f)
	}
	return next, false
}

// work asks the app for one thing and stores the answer.
func (u *unit) work(it item, ln *lane, f *flight) {
	defer u.e.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			u.broken(it, f, fmt.Errorf("a mistake in Kild, please report it: %v\n%s", r, debug.Stack()))
		}
		u.meter.drop(f)
		u.mu.Lock()
		delete(u.busy, it)
		if ln.probe == f {
			ln.probe = nil
		}
		u.mu.Unlock()
		u.e.places.give(u)
		u.poke()
	}()
	if err := u.do(it, f); err != nil {
		u.broken(it, f, err)
	}
}

// broken stops the one run that cannot be read, asked or stored. What is wrong with the disk is
// no reason to stop anything: it is tried again.
func (u *unit) broken(it item, f *flight, err error) {
	if errors.Is(err, ErrGone) || errors.Is(err, projdb.ErrClosed) || u.e.stops() {
		return // asked again after the start
	}
	if !passing(err) {
		if err = u.store(it, func(t *tx) error { return t.halt(it.run, err) }); err == nil {
			return
		}
	}
	u.trouble("reading or storing a run", err)
	u.mu.Lock()
	u.putOff(u.laneOf(f), it)
	u.mu.Unlock()
}

// putOff lets the others go first. Holds mu.
func (u *unit) putOff(ln *lane, it item) {
	x := ln.later[it]
	if x == nil {
		x = &refusal{}
		ln.later[it] = x
	}
	x.n++
	x.at = u.e.o.Now().Add(coolDown(x.n, SetMaxCoolDown.Get(u.e.o.Config, instance)) * 3 / 2)
}

// store writes what an app has answered. It cannot be asked for again without
// running a step twice, so it is tried until it is stored: the disk or the
// file may be full, and someone has to make room. Meanwhile its place is for
// other projects.
func (u *unit) store(it item, fn func(t *tx) error) error {
	source, wait, lent := fmt.Sprintf("%s/%d", it.run, it.pos), 100*time.Millisecond, false
	for try := 1; ; try++ {
		err := u.write(fn)
		if err == nil || errors.Is(err, ErrGone) || errors.Is(err, projdb.ErrClosed) || errors.Is(err, projdb.ErrCorrupt) || !passing(err) && try >= 5 {
			return err
		}
		if !lent {
			lent = true
			u.e.places.give(u)
			defer u.e.places.back(u)
			defer u.works(source)
		}
		u.fails(source, "storing the result of a step", err)
		select {
		case <-time.After(wait):
			wait = min(wait*2, 30*time.Second)
		case <-u.e.calls.Done():
			return err // Kild stops, and cannot wait any longer
		}
	}
}

// ---- what is asked ----

// Body is a request on its way to an app. The memory it takes is counted until it is closed.
type Body struct {
	mu      sync.Mutex
	b       []byte
	at      int
	arrived func() // may be called more than once
	free    func() // the same
	small   bool   // of memory
}

// NewBody is a request with these bytes. arrived may be nil.
func NewBody(b []byte, arrived func()) *Body { return &Body{b: b, arrived: arrived} }

// Size of the whole body.
func (b *Body) Size() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return int64(len(b.b))
}

func (b *Body) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.at >= len(b.b) {
		return 0, io.EOF
	}
	n := copy(p, b.b[b.at:])
	b.at += n
	return n, nil
}

// Bytes are for a caller that needs all of them at once, and says when they are Sent.
func (b *Body) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b
}

// Sent is for a caller of Bytes, who may keep them until the answer comes. A small request does not count
// any more then: there are never more of those than places. A large one counts until it is closed.
func (b *Body) Sent() {
	if b.small {
		b.free()
	}
}

// Arrived is for when the app has begun with it, or will never get it.
func (b *Body) Arrived() {
	if b.arrived != nil {
		b.arrived()
	}
}

// Close is Arrived, and its bytes are not in memory any more. More than once does nothing.
func (b *Body) Close() error {
	b.Arrived()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.b = nil
	if b.free != nil {
		b.free()
	}
	return nil
}

// errNothing: what was to be asked is not wanted any more. The run moved on, or its environment was paused.
var errNothing = errors.New("there is nothing to ask any more")

// unsent is an error of Kild before anything was sent. It is about storing, and not about the app.
type unsent struct{ err error }

func (e *unsent) Error() string { return e.err.Error() }
func (e *unsent) Unwrap() error { return e.err }

// head is what has to be known of a run before its app is awake. The rest is read when the request is made.
type head struct {
	service, name, deployment string
	gen, attempt              int
	bytes                     int64
	step                      string // empty: the function itself
	timeout                   int64  // ms
	key                       string // of Post
	dropped                   bool   // it is a step of a run that is being undone, and nobody wants it any more
}

func (u *unit) head(ctx context.Context, it item) (h head, err error) {
	err = u.read(ctx, func(q projdb.Querier) error {
		// During a pause it finds nothing: the app is not even woken.
		if err := q.QueryRowContext(ctx, `SELECT service, name, deployment, gen, bytes, attempt FROM runs WHERE id = ? AND NOT EXISTS (SELECT 1 FROM pauses)`, it.run).Scan(&h.service, &h.name, &h.deployment, &h.gen, &h.bytes, &h.attempt); err != nil {
			return err
		}
		h.key = it.run
		if it.pos == 0 {
			_, h.timeout = u.tries(ctx, q, &run{Service: h.service, Name: h.name, Deployment: h.deployment}, nil)
			return nil
		}
		var beside int
		err := q.QueryRowContext(ctx, `SELECT id, attempt, timeout, (SELECT count(*) FROM steps b WHERE b.run = s.run AND b.base = s.base AND b.kind = 'run'), kind = 'run' AND (SELECT undo FROM runs r WHERE r.id = s.run) <> ''
		    FROM steps s WHERE run = ? AND pos = ?`, it.run, it.pos).Scan(&h.step, &h.attempt, &h.timeout, &beside, &h.dropped)
		if beside > 1 { // steps side by side spread over the replicas. One alone may have begun together with the function
			h.key += "/" + strings.TrimSuffix(h.step, undoSuffix) // the undo goes to where the step ran: it may still run there
		}
		return err
	})
	return h, err
}

// build reads what a request needs, all of it as it is now.
func (u *unit) build(ctx context.Context, it item, h head, bound string) (req *Request, s sent, err error) {
	if !SetEnabled.Get(u.e.o.Config, instance) {
		return nil, s, errNothing
	}
	u.mu.Lock()
	held := u.holds[it.run] > 0
	u.mu.Unlock()
	if held { // before the read: what is stored in between is seen, or held
		return nil, s, errNothing
	}
	now, lim := u.e.o.Now().UnixMilli(), u.limits()
	err = u.read(ctx, func(q projdb.Querier) error {
		var due int64
		var held bool
		if err := q.QueryRowContext(ctx, `SELECT due, EXISTS (SELECT 1 FROM pauses) FROM todo WHERE run = ? AND pos = ?`, it.run, it.pos).Scan(&due, &held); err != nil {
			return err
		}
		r, err := getRun(ctx, q, it.run)
		if err != nil {
			return err
		}
		if held || due > now || r.Gen != h.gen || r.Deployment != bound {
			return errNothing
		}
		var ev Event
		if err := json.Unmarshal([]byte(r.Event), &ev); err != nil {
			return fmt.Errorf("the input of the run: %w", err)
		}
		s = sent{gen: r.Gen, seq: r.Seq, at: now, retried: r.Retried}
		req = &Request{Protocol: Protocol, Type: "run", Workflow: r.Name, Run: &RunInfo{ID: r.ID, StartedAt: at(r.Created), Parent: r.Parent, RetriedAt: maybe(r.Retried)}, Event: &ev,
			Announce: r.Announce, Attempt: r.Attempt + 1, PatienceMs: lim.patience.Milliseconds(), MaxBytes: lim.maxResult}
		var steps []*step
		undoes := 0
		if it.pos == 0 {
			s.announce = r.Announce
			req.Retries, req.TimeoutMs = u.tries(ctx, q, r, nil)
			steps, err = getSteps(ctx, q, `run = ? ORDER BY pos`, r.ID)
		} else {
			x, err := getStep(ctx, q, `run = ? AND pos = ?`, r.ID, it.pos)
			if err != nil {
				return err
			}
			s.seq, s.asked, s.retried = x.Base, x.Asked, x.life(r)
			req.Type, req.Step, req.Asked, req.Announce = "step", x.ID, x.Asked, false
			req.Attempt, req.Retries, req.TimeoutMs = x.Attempt+1, x.Retries, x.Timeout
			if x.Kind == KindRun && r.back() != nil {
				return errNothing // unasked does the rest, when this request is over
			}
			if x.Kind == KindUndo {
				of, err := getStep(ctx, q, `run = ? AND pos = ?`, r.ID, x.Detail.Of)
				if err != nil {
					return fmt.Errorf("the step that %s takes back: %w", x.ID, err)
				}
				if req.Undo, err = undoInfo(r, of); err != nil {
					return err
				}
				req.Type, x.Pos, undoes = "undo", of.Pos, of.Pos
			}
			// What the function had seen when it asked for this step, and nothing newer.
			if steps, err = getSteps(ctx, q, `run = ? AND (seq BETWEEN 1 AND ? OR pos = ?) ORDER BY pos`, r.ID, x.Base, x.Pos); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		for _, s := range steps {
			x := StepInfo{Position: s.Pos, ID: s.ID, Kind: s.Kind, State: s.State, Seq: s.Seq, Result: s.Result}
			if s.State == StepOpen {
				x.Seq = 0
			}
			if s.State == StepSkipped || s.Pos == undoes { // the function only has to get that far
				x = StepInfo{Position: s.Pos, ID: s.ID, Kind: s.Kind, State: StepOpen}
				req.Steps = append(req.Steps, x)
				continue
			}
			if s.Error.Valid {
				x.Error = &Error{}
				if err := json.Unmarshal([]byte(s.Error.String), x.Error); err != nil {
					return fmt.Errorf("the error of step %d: %w", s.Pos, err)
				}
			}
			req.Steps = append(req.Steps, x)
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = errNothing // done, taken back or deleted meanwhile
	}
	return req, s, err
}

// bind ties a run to the version that is about to be asked, before anything of it can run there:
// whatever happens next, it is not asked in another version as if nothing had been done.
func (u *unit) bind(it item, f *flight, gen int, deployment string) error {
	n := int64(0)
	err := u.write(func(t *tx) error {
		res, err := t.ExecContext(t.ctx, `UPDATE runs SET deployment = ? WHERE id = ? AND gen = ? AND deployment = ? AND ended IS NULL`, deployment, it.run, gen, f.deployment)
		if err == nil {
			n, err = res.RowsAffected()
		}
		if err != nil || n == 0 {
			return err
		}
		return t.exec(`UPDATE todo SET lane = ? WHERE run = ? AND lane <> ''`, rowLane(f.service, deployment), it.run)
	})
	if err == nil && n == 0 {
		err = errNothing
	}
	if err == nil {
		u.mu.Lock()
		f.deployment = deployment
		u.mu.Unlock()
	}
	return err
}

// do asks the app for one thing and stores the answer. An error it returns is about storing.
func (u *unit) do(it item, f *flight) error {
	ctx, apps := u.e.calls, u.e.o.Apps
	h, err := u.head(ctx, it)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // done, taken back, deleted or paused meanwhile
	}
	if err != nil {
		return err
	}
	if h.dropped {
		return u.store(it, func(t *tx) error { return t.unasked(it) })
	}
	u.mu.Lock()
	f.service, f.deployment = h.service, h.deployment // it may have changed since it was picked
	u.mu.Unlock()
	var to Place
	if h.deployment == "" {
		to, err = apps.Current(ctx, u.project, u.env, h.service)
	} else {
		to, err = apps.GoesOn(ctx, u.project, u.env, h.service, h.deployment)
	}
	switch {
	case errors.Is(err, ErrVersionGone):
		move := to.Moves || u.limits().onGone == "move"
		return u.store(it, func(t *tx) error { return t.gone(it.run, h, move) })
	case err != nil:
		u.unreached(it, f, err, false)
		return nil
	case h.deployment != "" && h.deployment != to.Deployment:
		return u.rebind(h.service, h.deployment, to.Deployment) // and all of them are asked there
	}
	var s sent
	bound := false // by this request
	c := call{what: h.name, key: h.key, timeout: h.timeout, setting: SetTimeout.Key,
		open: func() (*Request, *Body, error) {
			free, small := u.e.hold(h.bytes)
			b, done := &Body{free: free, small: small}, make(chan struct{})
			b.arrived = sync.OnceFunc(func() { close(done) })
			u.mu.Lock()
			f.sent = done // before anything is read: PauseEnvironment waits for it, or it sees the pause
			u.mu.Unlock()
			var req *Request
			var err error
			if req, s, err = u.build(ctx, it, h, f.deployment); err == nil && f.deployment == "" {
				err = u.bind(it, f, h.gen, to.Deployment)
				bound = err == nil
			}
			if err != nil {
				_ = b.Close()
				return nil, nil, &unsent{err}
			}
			s.deployment, s.bound = to.Deployment, bound
			u.meter.begin(f, &work{service: h.service, workflow: h.name, run: it.run, step: h.step, retried: s.retried, from: u.e.o.Now()})
			return req, b, nil
		},
		begun: func() { u.reached(it, f) },
		doing: func(step string, undo bool) {
			if step == "" || utf8.RuneCountInString(step) > maxStep || !utf8.ValidString(step) {
				return
			}
			u.mu.Lock()
			f.step, f.undo = step, undo
			u.mu.Unlock()
			u.meter.name(f, step)
			u.tell(map[string]struct{}{it.run: {}})
		}}
	if h.step != "" {
		c.what += ": " + h.step
	}
	span, began := Called{Place: to, Run: it.run, Workflow: h.name, Step: h.step, Attempt: h.attempt + 1}, u.e.o.Now()
	pos, lim := it.pos, u.limits()
	if lim.traces {
		span.TraceID, span.SpanID = TraceID(it.run), hex.EncodeToString(binary.BigEndian.AppendUint64(nil, rand.Uint64()|1))
		c.trace = "00-" + span.TraceID + "-" + span.SpanID + "-01"
		if !lim.traced(it.run) { // and the app is not to begin a trace of its own
			c.trace, span.SpanID = strings.TrimSuffix(c.trace, "1")+"0", ""
		}
	}
	a, err := u.call(to, &c)
	var no *Unreached
	var bad *unsent
	if bound && (errors.As(err, &no) || errors.As(err, &bad)) { // nothing of it has run there
		if err := u.bind(it, f, h.gen, ""); err != nil && !errors.Is(err, errNothing) {
			u.trouble("noting that a run has not begun", err)
		}
	}
	if errors.Is(err, errNothing) {
		return nil
	}
	if span.SpanID != "" {
		if span.Start = began; s.at > 0 {
			span.Start = time.UnixMilli(s.at)
		}
		span.End, span.Err = u.e.o.Now(), err
		span.read(a)
		if span.ParentID = RootSpan(it.run); span.Step != "" {
			span.ParentID = StepSpan(it.run, span.Step, s.retried)
		}
		defer func() { // by then it is known which step it was
			if lim.tracesStep(pos, span.Err != nil) {
				u.e.o.Called(span)
			}
		}()
	}
	if did := a.did(h.step); errors.As(err, &no) {
		u.meter.drop(f)
	} else {
		u.meter.end(f, did, u.e.o.Now(), lim.countSteps)
	}
	switch {
	case err == nil:
	case errors.As(err, &bad):
		return bad.err
	case errors.As(err, &no):
		u.unreached(it, f, no, to.Old)
		return nil
	case ctx.Err() != nil:
		return nil // Kild stops. The app goes on, and gives the result when it is asked again
	default:
		s.bound = false // something of it may have run
		why, endErr := apps.Ended(ctx, to)
		if endErr != nil {
			why = upper(endErr.Error())
		}
		if why != "" {
			err := u.store(it, func(t *tx) error { return t.endedMidway(it, s) })
			u.unreached(it, f, &Unreached{Reason: why}, to.Old)
			return err
		}
		a = &Answer{Status: 500, Error: &Error{Name: "NoAnswer", Message: err.Error()}, lost: true}
	}
	u.reached(it, f)
	return u.store(it, func(t *tx) error {
		r, err := t.run(it.run)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		t.cur, t.answers = r, it
		r.Lost = r.Lost || a.lost && it.pos == 0 && !s.announce
		if it.pos == 0 && !r.over() && r.Gen == s.gen && r.back() != nil {
			err := t.looked(r, s, a)
			pos = r.Steps
			return err
		}
		if it.pos == 0 {
			err := t.answered(r, s, a)
			pos = r.Steps // the newest one is the one it did
			return err
		}
		return t.answeredStep(r, it.pos, s, a)
	})
}

// did is the step that an app ran for a request: the one it was asked for, or the one it says it did with the function.
func (a *Answer) did(step string) string {
	if a != nil && step == "" {
		for i := range a.Steps {
			if a.Steps[i].State != "new" {
				return a.Steps[i].ID
			}
		}
	}
	return step
}

// read takes what a span shows from an answer: the step that ran, also when nobody named it, and its error.
func (c *Called) read(a *Answer) {
	c.Step = a.did(c.Step)
	if a == nil {
		return
	}
	for i := range a.Steps {
		if x := &a.Steps[i]; x.State != "new" && x.ID == c.Step {
			if x.State == StepFailed && x.Error != nil {
				c.Err = x.Error
			}
			return
		}
	}
	if a.Status >= 400 && a.Error != nil {
		c.Err = a.Error
	}
}

// call is what an app is asked.
type call struct {
	what, key, trace string
	timeout          int64                           // ms, for the work of the app
	setting          string                          // where it comes from
	open             func() (*Request, *Body, error) // the body is still empty
	begun            func()                          // may be nil
	doing            func(step string, undo bool)    // may be nil
}

// call sends a signed request. An error other than *Unreached and *unsent means that the app may have done something.
func (u *unit) call(to Place, c *call) (*Answer, error) {
	cfg := u.e.o.Config
	var body *Body
	defer func() {
		if body != nil {
			_ = body.Close() // whatever the way out was
		}
	}()
	open := func() (http.Header, *Body, error) {
		if body != nil {
			_ = body.Close()
		}
		req, made, err := c.open()
		if err != nil {
			return nil, nil, err
		}
		body = made
		req.ValidMs, req.BeatMs, req.NameMs = SetTolerance.Get(cfg, instance).Milliseconds(), SetHeartbeat.Get(cfg, instance).Milliseconds(), SetLive.Get(cfg, instance).Milliseconds()
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(req); err != nil {
			return nil, nil, &unsent{err}
		}
		h := http.Header{}
		key, err := u.e.o.Apps.Key(to)
		if err == nil {
			err = outbound.SetHeaders(h, domain.NewID("msg"), u.e.o.Now(), b.Bytes(), key)
		}
		if err != nil {
			return nil, nil, &Unreached{Reason: "The request could not be signed: " + err.Error()}
		}
		body.b = b.Bytes()
		return h, body, nil
	}
	if c.begun == nil {
		c.begun = func() {}
	}
	if c.doing == nil {
		c.doing = func(string, bool) {}
	}
	h := http.Header{"Content-Type": {"application/json"}, "User-Agent": {fmt.Sprintf("Kild-Workflows/%d", Protocol)}}
	if c.trace != "" {
		h.Set("Traceparent", c.trace)
	}
	limit := time.Duration(c.timeout) * time.Millisecond
	raw, err := u.e.o.Apps.Call(u.e.calls, to, Post{What: c.what, Key: c.key, Header: h, Open: open, Begun: c.begun, Doing: c.doing, Limit: int64(4*u.limits().maxResult) + 1<<20,
		// The app ends a step that takes too long itself, and says so. This is for one that does not.
		Timeout: limit + 2*SetHeartbeat.Get(cfg, instance)})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && !errors.As(err, new(*Unreached)) {
			return nil, fmt.Errorf("the app gave no answer within %s (%s)", limit, c.setting)
		}
		return nil, err
	}
	return raw.read()
}

// ---- unreachable apps ----

// unreached: nothing ran, so it costs no try. The whole lane waits, since the next request would not be reached either.
// old: it is a version that was replaced and is kept for its runs.
func (u *unit) unreached(it item, f *flight, err error, old bool) {
	var no *Unreached
	if !errors.As(err, &no) {
		no = &Unreached{Reason: upper(err.Error())}
	}
	now, most := u.e.o.Now(), SetMaxCoolDown.Get(u.e.o.Config, instance)
	u.mu.Lock()
	defer u.mu.Unlock()
	l := u.laneOf(f)
	l.reason, l.planned, l.old = no.Reason, no.Planned, old
	if !now.Before(l.until) { // else others of the same moment have counted already
		l.fails++
		wait := max(coolDown(l.fails, most), no.Again)
		switch {
		case no.Planned && no.Again > 0: // it waits for its turn: if it asks later it loses its place, and what was wrong at its last try still is
			wait = no.Again
		case no.Planned || l.since.IsZero():
			l.since = now
		}
		l.until = now.Add(min(wait, most))
	}
	if !no.Planned { // else it has nothing to do with this request
		u.putOff(l, it)
	}
}

// coolDown is one second, doubled for every failure in a row.
func coolDown(n int, most time.Duration) time.Duration {
	d := time.Second
	for i := 1; i < n && d < most; i++ {
		d *= 2
	}
	d = min(d, most)
	return d*3/4 + rand.N(d/4+1)
}

// reached: the app has begun to answer, so the others need not wait until it is done.
func (u *unit) reached(it item, f *flight) {
	u.mu.Lock()
	defer u.mu.Unlock()
	l := u.laneOf(f)
	delete(l.later, it)
	if l.fails > 0 {
		l.back()
		u.poke()
	}
}

// back: the app can be reached.
func (l *lane) back() { *l = lane{later: l.later} }
