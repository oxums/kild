package workflows

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/oxums/kild/core/projdb"
)

// A run is one trace (D490): a span for the run, under it one for each step, and under that one for each request
// that tried the step. What the app sends itself hangs under the request that it got.
//
// The ids of the first two follow from the run and the step, so whoever sends one again (a retry, a start after a
// crash) names the same span, and a request can name its parent before that is sent. Readers keep the one that
// ends last (core/telemetry/query.Merge).

// TraceID is the trace of a run.
func TraceID(run string) string { return spanHash(run, 16) }

// RootSpan is the span of a run itself.
func RootSpan(run string) string { return spanHash(run+"/", 8) }

// StepSpan is the span of a step. A retry of the run may take a step back and ask for it again: that is another span.
// One that was only left out at the end goes on in the span it had (life).
func StepSpan(run, step string, retried int64) string {
	return spanHash(run+"/"+strconv.FormatInt(retried, 10)+"/"+step, 8)
}

func (s *step) life(r *run) int64 {
	if s.Detail.Life != nil {
		return *s.Detail.Life
	}
	return r.Retried
}

func spanHash(s string, bytes int) string {
	h := sha256.Sum256([]byte("kild/workflows/" + s))
	return hex.EncodeToString(h[:bytes])
}

// What can happen to a run or a step.
const (
	RunStarted  = "run_started"
	RunBegan    = "run_began"   // its code runs for the first time
	RunResumed  = "run_resumed" // it had failed, and somebody retried it
	RunEnded    = "run_ended"
	StepEnded   = "step_ended"
	StepRetried = "step_retried" // a try failed, and another one follows
	TurnEnded   = "turn_ended"   // it waited for its turn. Only traces know of it: queries have queued_workflows
)

// Milestone is something that happened to a run or to one of its steps. It is told once it is stored, and only then.
type Milestone struct {
	Place
	What                 string
	Run, Workflow, Cause string
	Created, From, At    time.Time // when it was asked for, when it began, and when this happened
	Status               string    // of the run, or the state of the step
	Attempts             int       // tries so far
	Error                *Error
	Parent, Origin       string        // runs: the one that started it, and the one it repeats
	Steps                int           // of a run
	Slept                time.Duration // of a run: its sleeps and waits together
	Step, Kind           string
	Detail               Detail
	// For its span. TraceID is empty when there is to be none, Counts says that queries are to know of it.
	TraceID, SpanID, ParentID string
	Counts                    bool
}

// traced reports whether a run has a trace, always the same for the same run.
func (l *limits) traced(run string) bool {
	if !l.traces {
		return false
	}
	h := sha256.Sum256([]byte(run))
	return binary.BigEndian.Uint64(h[:])%100 < uint64(l.sample)
}

// mark notes what happened to a run. Nobody hears of it before the transaction is stored.
func (t *tx) mark(r *run, what string, at int64, e *Error) *Milestone {
	lim := t.u.limits()
	traced := lim.traced(r.ID) && (what == RunStarted || what == RunResumed || what == RunEnded)
	if !traced && !lim.counts {
		return nil
	}
	m := &Milestone{Place: Place{Project: t.u.project, Env: t.u.env, Service: r.Service, Deployment: r.Deployment}, What: what, Run: r.ID, Workflow: r.Name, Cause: r.Cause,
		Created: time.UnixMilli(r.Created), From: time.UnixMilli(r.Began), At: time.UnixMilli(at), Status: string(r.Status), Error: e, Parent: r.Parent, Origin: r.Origin, Steps: r.Steps, Counts: lim.counts}
	if r.Began == 0 {
		m.From = time.Time{}
	}
	if traced {
		m.TraceID, m.SpanID = TraceID(r.ID), RootSpan(r.ID)
	}
	t.marks = append(t.marks, m)
	return m
}

// KindTurn is the kind of the span of a wait for a turn, and turnName its name.
const (
	KindTurn = "turn"
	turnName = "waits for its turn"
)

func turnSpan(run string, since int64) string { return StepSpan(run, "\x00"+KindTurn, since) }

// markTurn notes that a run has waited for its turn. Most of them do not wait at all.
func (t *tx) markTurn(r *run, since int64) {
	if since >= t.now || !t.u.limits().traced(r.ID) {
		return
	}
	t.marks = append(t.marks, &Milestone{Place: Place{Project: t.u.project, Env: t.u.env, Service: r.Service, Deployment: r.Deployment}, What: TurnEnded, Run: r.ID, Workflow: r.Name, Cause: r.Cause,
		Created: time.UnixMilli(since), From: time.UnixMilli(since), At: time.UnixMilli(t.now), Status: StepDone, Step: turnName, Kind: KindTurn,
		TraceID: TraceID(r.ID), SpanID: turnSpan(r.ID, since), ParentID: RootSpan(r.ID)})
}

// markStep notes what happened to a step.
func (t *tx) markStep(r *run, s *step, what string, e *Error) {
	lim := t.u.limits()
	traced := lim.traced(r.ID) && what == StepEnded && lim.tracesStep(s.Pos, e != nil || s.Attempt > 0)
	counts := lim.counts && s.State != StepSkipped
	if !traced && !counts {
		return
	}
	m := &Milestone{Place: Place{Project: t.u.project, Env: t.u.env, Service: r.Service, Deployment: r.Deployment}, What: what, Run: r.ID, Workflow: r.Name, Cause: r.Cause,
		Created: time.UnixMilli(s.Asked), From: time.UnixMilli(s.Asked), At: time.UnixMilli(cmp.Or(s.over, t.now)), Status: s.State, Error: e, Step: s.ID, Kind: s.Kind, Detail: s.Detail, Counts: counts}
	if s.Kind == KindRun || s.Kind == KindUndo {
		if s.Began > 0 {
			m.From = time.UnixMilli(s.Began)
		}
		if m.Attempts = s.Attempt; s.State == StepDone {
			m.Attempts++ // the one that went well is not counted as a failed one
		}
	}
	if m.Created.After(m.From) {
		m.Created = m.From // a step that ran with the function is noted when its answer comes
	}
	if traced {
		m.TraceID, m.SpanID, m.ParentID = TraceID(r.ID), StepSpan(r.ID, s.ID, s.life(r)), RootSpan(r.ID)
	}
	t.marks = append(t.marks, m)
}

// markLate notes a step that finished after its run had ended without it. It did end, whatever becomes of the run.
func (t *tx) markLate(r *run, s *step) {
	x := *s
	x.State = StepDone
	t.markStep(r, &x, StepEnded, nil)
}

// tracesStep reports whether the step at a position has a span. Past workflows.traces.max_steps only the ones that something went wrong with do.
func (l *limits) tracesStep(pos int, wrong bool) bool { return pos <= l.traceSteps || wrong }

// markSkipped notes the open steps of a run that ends without them, before their rows say so.
func (t *tx) markSkipped(r *run) error {
	if !t.u.limits().traced(r.ID) {
		return nil
	}
	rows, err := t.QueryContext(t.ctx, `SELECT pos, id, kind, attempt, asked, began, detail FROM steps WHERE run = ? AND state = 'open' AND NOT (kind = 'undo' AND error IS NOT NULL) ORDER BY pos`, r.ID)
	return each(rows, err, func() error {
		s := step{Run: r.ID, State: StepSkipped}
		if err := rows.Scan(&s.Pos, &s.ID, &s.Kind, &s.Attempt, &s.Asked, &s.Began, &s.detail); err != nil {
			return err
		}
		_ = s.read() // it only says more about the span: a run with a broken step has to end as well
		t.markStep(r, &s, StepEnded, nil)
		return nil
	})
}

// slept is how long a run slept and waited, by its steps.
func (t *tx) slept(run string) (d time.Duration, err error) {
	var ms int64
	err = t.QueryRowContext(t.ctx, `SELECT coalesce(sum(max(ended - asked, 0)), 0) FROM steps WHERE run = ? AND kind IN ('sleep', 'wait') AND ended > 0`, run).Scan(&ms)
	return time.Duration(ms) * time.Millisecond, err
}

// ---- what a trace does not know yet ----

// Progress is where a run is now: for a trace whose run is not over, or whose end got lost.
type Progress struct {
	Status  Status
	Created time.Time
	Ended   time.Time // zero: it is not over
	Error   *Error
	Open    []OpenStep // only when one run is asked for
}

// OpenStep is a step that is not over, with the span it will have.
type OpenStep struct {
	SpanID   string
	ID, Kind string
	From     time.Time
	Attempts int // that failed
	Runs     bool
}

// Progress reads where runs of an environment are, all of them in one go. Runs that are not there any more are left out.
func (e *Engine) Progress(ctx context.Context, project, env string, runs ...string) (map[string]*Progress, error) {
	out := map[string]*Progress{}
	u := e.have(project, env)
	if u == nil || len(runs) == 0 {
		return out, nil
	}
	err := u.read(ctx, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT id, status, created, coalesce(ended, 0), coalesce(error, '') FROM runs WHERE id IN `+in(len(runs)), args(runs)...)
		if err := each(rows, err, func() error {
			var id, fail string
			var created, ended int64
			p := &Progress{}
			if err := rows.Scan(&id, &p.Status, &created, &ended, &fail); err != nil {
				return err
			}
			p.Created = time.UnixMilli(created)
			if ended > 0 {
				p.Ended = time.UnixMilli(ended)
			}
			if p.Status == Failed && fail != "" {
				p.Error = &Error{}
				if err := json.Unmarshal([]byte(fail), p.Error); err != nil {
					return err
				}
			}
			out[id] = p
			return nil
		}); err != nil || len(runs) > 1 || out[runs[0]] == nil || !out[runs[0]].Ended.IsZero() {
			return err
		}
		id := runs[0]
		var since int64
		if err := q.QueryRowContext(ctx, `SELECT at FROM turns WHERE run = ? AND state = 'waits'`, id).Scan(&since); err == nil {
			out[id].Open = append(out[id].Open, OpenStep{SpanID: turnSpan(id, since), ID: turnName, Kind: KindTurn, From: time.UnixMilli(since)})
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT id, kind, attempt, asked, began, coalesce(json_extract(detail, '$.life'), (SELECT retried FROM runs r WHERE r.id = s.run)) FROM steps s WHERE run = ? AND state = 'open' ORDER BY pos LIMIT ?`, id, u.limits().traceSteps)
		return each(rows, err, func() error {
			var s OpenStep
			var asked, began, retried int64
			if err := rows.Scan(&s.ID, &s.Kind, &s.Attempts, &asked, &began, &retried); err != nil {
				return err
			}
			if s.From = time.UnixMilli(asked); began > 0 {
				s.From = time.UnixMilli(began)
			}
			s.SpanID = StepSpan(id, s.ID, retried)
			out[id].Open = append(out[id].Open, s)
			return nil
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil || len(runs) > 1 || out[runs[0]] == nil || !out[runs[0]].Ended.IsZero() {
		return out, err
	}
	// The steps an app does right now: a function begins them before Kild has heard of them.
	p := out[runs[0]]
	for _, w := range u.meter.now(runs[0]) {
		known := w.step == ""
		for i := range p.Open {
			if p.Open[i].ID == w.step {
				p.Open[i].Runs, known = true, true
			}
		}
		if !known {
			p.Open = append(p.Open, OpenStep{SpanID: StepSpan(runs[0], w.step, w.retried), ID: w.step, Kind: KindRun, From: w.from, Runs: true})
		}
	}
	return out, nil
}
