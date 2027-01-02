package workflows

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/oxums/kild/core/projdb"
)

var (
	// ErrOff: workflows.enabled is off.
	ErrOff = errors.New("workflows are turned off on this server. An administrator can turn them on with the setting workflows.enabled")
	// ErrNotFound: there is no such run, step or workflow.
	ErrNotFound = errors.New("not found")
)

// Invalid is a request that cannot be done as it is; Conflict one that does not fit the run's state.
type (
	Invalid  struct{ Msg string }
	Conflict struct{ Msg string }
)

func (e Invalid) Error() string  { return e.Msg }
func (e Conflict) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return Invalid{fmt.Sprintf(format, a...)} }

// Input starts a workflow.
type Input struct {
	Project, Env string
	// Service has the workflow, by id or name. Empty: Self if it has it, else the only one of the environment that does.
	Service, Self string
	Name          string
	Data          json.RawMessage
	Key           string // starting twice with the same key is one run
	From          string // the run that starts it, from inside a step
	On            Event  // what starts it, without its data and time. Without a name it is a start
}

func (u *unit) checkData(data json.RawMessage) error {
	if max := u.limits().maxResult; len(data) > max {
		return invalid("The data has %s, and %s is the most (workflows.step.max_result). Store it in a bucket and send its name.", Bytes(int64(len(data))), Bytes(int64(max)))
	}
	if len(data) > 0 && !json.Valid(data) {
		return invalid("The data is not valid JSON.")
	}
	return nil
}

// Start starts a run. created is false when the key was used before: then it is that run.
func (e *Engine) Start(in Input) (id string, created bool, err error) {
	if !SetEnabled.Get(e.o.Config, instance) {
		return "", false, ErrOff
	}
	u := e.at(in.Project, in.Env)
	if err := u.checkData(in.Data); err != nil {
		return "", false, err
	}
	if tooLong(in.Key) {
		return "", false, invalid("The key has more than %d characters.", maxID)
	}
	err = u.write(func(t *tx) error {
		ev := in.On
		ev.Name, ev.Data, ev.At = cmp.Or(ev.Name, "start"), in.Data, time.UnixMilli(t.now).UTC()
		b := begin{Name: in.Name, Key: in.Key, After: -1, Event: ev}
		from, err := t.from(in.From)
		if err != nil {
			return err
		}
		if from != nil && from.Service == in.Self {
			b.Service, b.Deployment, err = t.begins(from, in.Service, in.Name, false)
		} else {
			b.Service, err = t.resolve(in.Self, in.Service, in.Name)
		}
		if err != nil {
			return err
		}
		if from != nil {
			b.Depth, b.Goes = from.Depth+1, true
			if err := u.deepest(b.Depth); err != nil {
				return err
			}
		}
		id, created, err = t.start(b)
		return err
	})
	return id, created, asked(err)
}

// InProgress reports whether a run of a service is not over: then its steps start workflows and send events, also when
// the service has Workflows off by now.
func (e *Engine) InProgress(ctx context.Context, project, env, service, run string) (yes bool, err error) {
	u := e.have(project, env)
	if u == nil || run == "" {
		return false, nil
	}
	err = u.read(ctx, func(q projdb.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = ? AND service = ? AND ended IS NULL)`, run, service).Scan(&yes)
	})
	return yes, err
}

// from is the run that starts another one or sends an event from inside a step. nil: nobody says so.
func (t *tx) from(id string) (*run, error) {
	if id == "" {
		return nil, nil
	}
	r, err := t.run(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalid("There is no run %s in this environment to start it from.", Excerpt([]byte(id), 60))
	}
	return r, err
}

// asked turns an error for the code of an app into one for whoever called the API.
func asked(err error) error {
	var no *refused
	if !errors.As(err, &no) {
		return err
	}
	if no.e.Code == "unknown_workflow" {
		return fmt.Errorf("%w: %s", ErrNotFound, no.e.Message)
	}
	return Conflict{strings.TrimSuffix(upper(no.e.Message), ".") + "."}
}

// Sent is what an event did.
type Sent struct {
	ID      string   `json:"id" doc:"The event's id."`
	Started []string `json:"started" nullable:"false" doc:"Runs it started."`
	Woken   int      `json:"woken" doc:"Runs that waited for it."`
	Again   bool     `json:"again,omitempty" doc:"An event with this name and id came before (workflows.event.keep), so nothing was done."`
}

// Send gives an event to the workflows of an environment. from is the run that sends it from inside a step, or empty.
func (e *Engine) Send(project, env string, ev Event, from string) (Sent, error) {
	if !SetEnabled.Get(e.o.Config, instance) {
		return Sent{}, ErrOff
	}
	u := e.at(project, env)
	if !eventOK.MatchString(ev.Name) {
		return Sent{}, invalid("%q is no usable name for an event: letters, digits and . _ : / -, at most 200.", Excerpt([]byte(ev.Name), 100))
	}
	if tooLong(ev.ID) || tooLong(ev.Match) {
		return Sent{}, invalid("The id and the match of an event have at most %d characters.", maxID)
	}
	if err := u.checkData(ev.Data); err != nil {
		return Sent{}, err
	}
	var h happened
	err := u.write(func(t *tx) error {
		by, err := t.from(from)
		if err == nil {
			h, err = t.event(ev, by)
		}
		return err
	})
	if h.Started == nil {
		h.Started = []string{}
	}
	return Sent(h), asked(err)
}

// ---- actions on runs ----

// Actions a person can take on a run.
const (
	Cancel = "cancel"
	Pause  = "pause"
	Resume = "resume"
	Retry  = "retry"
	Move   = "move"
	Rerun  = "rerun"
)

var past = map[string]string{Cancel: "cancelled", Pause: "paused", Resume: "continued", Retry: "retried", Move: "moved", Rerun: "run again"}

// Do is an action on runs.
type Do struct {
	Action string
	By     string // who, for the page
	Step   int    // rerun: from this step on. 0: from the start
	Undo   bool   // cancel: undo what its steps have done first
	wait   func() int64
}

// can says why an action does not fit a run, or nothing.
func (d *Do) can(r *run) string {
	switch d.Action {
	case Cancel:
		if r.over() {
			return "it is over"
		}
		if d.Undo && r.back() != nil {
			return "its steps are being undone already. Continue it if that stopped, or cancel it without undoing the rest"
		}
	case Pause:
		if r.over() || r.Status == Paused || r.Status == Stopped {
			return "it is not running"
		}
	case Resume:
		if r.Status != Paused && r.Status != Stopped {
			return "it is neither paused nor stopped"
		}
	case Retry:
		if r.Status != Failed && r.Status != Stopped {
			return "it has not failed"
		}
		if r.over() && r.Undo != "" {
			return "its steps were undone. Run it again from the start instead"
		}
	case Move:
		if r.over() {
			return "it is over. Run it again instead"
		}
	case Rerun:
		if d.Step > 0 && r.Undo != "" {
			return "its steps were undone. Run it again from the start"
		}
	default:
		return "there is no such action"
	}
	return ""
}

// Act does one thing with one run. For rerun it gives the new run's id.
func (e *Engine) Act(project, env, id string, d Do) (string, error) {
	u := e.have(project, env)
	if u == nil {
		return "", ErrNotFound
	}
	d.wait = func() int64 { return 0 }
	out := id
	err := u.write(func(t *tx) error {
		r, err := t.run(id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if why := d.can(r); why != "" {
			return Conflict{fmt.Sprintf("This run (%s) cannot be %s: %s.", r.Status, past[d.Action], why)}
		}
		out, err = t.act(r, d)
		return err
	})
	return out, asked(err)
}

// actBatch is how many runs one transaction changes.
const actBatch = 100

// ActAll does one thing with many runs of an environment, and leaves out those it does not fit. With an
// error, done is how many it did before that.
func (e *Engine) ActAll(ctx context.Context, project, env string, ids []string, d Do) (done int, err error) {
	u := e.have(project, env)
	if u == nil {
		return 0, nil
	}
	d.wait = u.spread(len(ids))
	for len(ids) > 0 && ctx.Err() == nil {
		batch := ids[:min(len(ids), actBatch)]
		ids = ids[len(batch):]
		n := 0
		if err := u.write(func(t *tx) error {
			n = 0
			for _, id := range batch {
				if err := t.try(id, func() error {
					r, err := t.run(id)
					if errors.Is(err, sql.ErrNoRows) || err == nil && d.can(r) != "" {
						return nil
					}
					if err == nil {
						_, err = t.act(r, d)
					}
					if err == nil {
						n++
					}
					return err
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return done, asked(err)
		}
		done += n
	}
	return done, ctx.Err()
}

func (t *tx) act(r *run, d Do) (string, error) {
	switch d.Action {
	case Cancel:
		switch {
		case r.back() != nil:
			return r.ID, t.undone(r, d.By, true)
		case d.Undo:
			return r.ID, t.takeBack(r, Cancelled, d.By, nil)
		}
		return r.ID, t.end(r, Cancelled, d.By, nil)
	case Pause:
		r.Status, r.Reason = Paused, d.By
	case Resume:
		t.goOn(r, d.wait())
	case Retry:
		if r.Status == Stopped {
			t.goOn(r, d.wait())
			break
		}
		return r.ID, t.retry(r, d.wait())
	case Move:
		t.move(r, d.wait())
	case Rerun:
		return t.rerun(r, d.Step, d.wait())
	}
	if d.Action != Pause {
		if err := t.undoAgain(r); err != nil {
			return "", err
		}
	}
	return r.ID, t.save(r)
}

// move lets a run go on in the version that runs now. The function is asked at once, before any of its
// steps, so that a mismatch shows now and not in a week.
func (t *tx) move(r *run, wait int64) {
	r.Deployment, r.Gen, r.Seen = "", r.Gen+1, -1
	if r.Status != Paused {
		t.goOn(r, wait)
	}
}

func (t *tx) goOn(r *run, wait int64) {
	r.Status, r.Reason, r.Told, r.Attempt, r.Due = Running, "", true, 0, t.now+wait
}

// retry goes on with a failed run at the step that failed. That step, others
// that failed after it, and whatever the function asked for once it saw the
// failure are taken back. A failure before it was dealt with by the code, and stays.
func (t *tx) retry(r *run, wait int64) error {
	var e Error
	if r.Error.Valid {
		if err := json.Unmarshal([]byte(r.Error.String), &e); err != nil {
			return err
		}
	}
	if e.Step != "" {
		var seq sql.NullInt64
		if err := t.QueryRowContext(t.ctx, `SELECT max(seq) FROM steps WHERE run = ? AND id = ? AND state = 'failed'`, r.ID, e.Step).Scan(&seq); err != nil {
			return err
		}
		if seq.Valid {
			if err := t.exec(`DELETE FROM steps WHERE run = ?1 AND (base >= ?2 OR state = 'failed' AND seq >= ?2)`, r.ID, seq.Int64); err != nil {
				return err
			}
		}
	}
	life := r.Retried
	r.Gen++
	r.Retried = t.now
	// In the version that runs now, with the fix in it: the steps are compared before anything runs.
	r.Ended, r.Error, r.Result, r.Seen, r.Deployment = sql.NullInt64{}, sql.NullString{}, nil, -1, ""
	t.goOn(r, wait)
	t.mark(r, RunResumed, t.now, nil)
	// Steps that were left out at the end are wanted again. Those that finished after it keep what they did.
	left, err := getSteps(t.ctx, t, `run = ? AND state = 'skipped' ORDER BY pos`, r.ID)
	if err != nil {
		return err
	}
	for _, s := range left {
		if s.Late {
			s.Late, s.over, s.told = false, s.Ended, true
			if err := t.finish(r, s, StepDone, s.Result, nil); err != nil {
				return err
			}
			continue
		}
		s.State, s.Ended = StepOpen, 0
		if s.Detail.Life == nil {
			s.Detail.Life = &life
			if err := t.exec(`UPDATE steps SET detail = json_set(detail, '$.life', ?) WHERE run = ? AND pos = ?`, life, r.ID, s.Pos); err != nil {
				return err
			}
		}
		switch s.Kind {
		case KindRun:
			s.Due = sql.NullInt64{Int64: t.now, Valid: true}
		case KindSleep, KindWait:
			s.Due = sql.NullInt64{Int64: s.Detail.Until, Valid: true}
		case KindCall:
			if err := t.updateStep(s); err != nil {
				return err
			}
			child, err := t.run(s.Detail.Run)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				s.over = child.Ended.Int64
			}
			switch {
			case err != nil:
				err = t.finish(r, s, StepFailed, nil, &Error{Name: "WorkflowFailed", Message: "the run it waited for was deleted"})
			case child.Status == Done:
				err = t.finish(r, s, StepDone, child.Result, nil)
			case child.over():
				err = t.finish(r, s, StepFailed, nil, &Error{Name: "WorkflowFailed", Code: string(child.Status), Message: fmt.Sprintf("workflow `%s` (%s) %s", child.Name, child.ID, child.Status)})
			}
			if err != nil {
				return err
			}
			continue
		}
		if err := t.updateStep(s); err != nil {
			return err
		}
	}
	if err := t.hear(r, 0); err != nil { // what they wait for may have come meanwhile
		return err
	}
	r.Due = t.now + wait
	if err := t.count(r); err != nil {
		return err
	}
	return t.save(r)
}

// count adds up what a run holds, after steps were taken back or copied.
func (t *tx) count(r *run) error {
	return t.QueryRowContext(t.ctx, `SELECT coalesce(max(pos), 0), coalesce(sum(length(coalesce(result, '')) + length(CAST(coalesce(error, '') AS BLOB))), 0) + ? FROM steps WHERE run = ?`, len(r.Event), r.ID).Scan(&r.Steps, &r.Bytes)
}

// rerun starts a new run with the same input that takes over what every step before step from has done.
func (t *tx) rerun(old *run, from int, wait int64) (string, error) {
	var chosen *step
	if from > 0 {
		var err error
		if chosen, err = getStep(t.ctx, t, `run = ? AND pos = ?`, old.ID, from); errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: this run has no step %d", ErrNotFound, from)
		} else if err != nil {
			return "", err
		}
	}
	var ev Event
	if err := json.Unmarshal([]byte(old.Event), &ev); err != nil {
		return "", err
	}
	id, _, err := t.start(begin{Service: old.Service, Name: old.Name, Event: ev, After: -1, Origin: old.ID, Depth: old.Depth, Wait: wait})
	if err != nil || chosen == nil {
		return id, err
	}
	if r, err := t.run(id); err != nil || r.over() { // its limit did not let it in
		return id, err
	}
	// What failed or ran out of time after the function had asked for the step begins again: the new run could end with that
	// before it comes to the step. So does what the function asked for once it had seen something that is left out.
	const left = `seq > ?3 AND (pos >= ?4 OR state = 'failed' OR kind IN ('sleep', 'wait') AND result IS NULL)`
	var first int64 // of those that are left out
	if err := t.QueryRowContext(t.ctx, `SELECT coalesce(min(seq), ?1) FROM steps WHERE run = ?2 AND `+left, math.MaxInt64, old.ID, chosen.Base, from).Scan(&first); err != nil {
		return "", err
	}
	if err := t.exec(`INSERT INTO steps (`+stepCols+`) SELECT ?1, pos, id, kind, state, base, seq, attempt, retries, timeout, due, json_remove(detail, '$.undo'), asked, began, ended, taken, result, error, tries, late
	    FROM steps WHERE run = ?2 AND seq > 0 AND NOT (`+left+`) AND base < ?5`, id, old.ID, chosen.Base, from, first); err != nil {
		return "", err
	}
	// And what was still going on when the old run ended, and has finished since: steps, and runs that it called.
	late, err := getSteps(t.ctx, t, `run = ? AND state = 'skipped' AND (late OR kind = 'call') AND pos < ? AND base < ? ORDER BY ended, pos`, old.ID, from, first)
	if err != nil {
		return "", err
	}
	r, err := t.run(id)
	if err != nil {
		return "", err
	}
	r.Seq = old.Seq // not the last one that was taken over: after Retry a step may have been asked for behind results that are gone
	for _, s := range late {
		if s.Kind == KindCall {
			called, err := t.run(s.Detail.Run)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			if err != nil || called.Status != Done {
				continue // it begins again
			}
			s.Result, s.Ended = called.Result, called.Ended.Int64
		}
		r.Seq++
		s.Run, s.State, s.Seq, s.Late, s.Detail.Undo = id, StepDone, r.Seq, false, false // the other run has done it, and may have gone well
		if err := t.insertStep(s); err != nil {
			return "", err
		}
	}
	if err := t.count(r); err != nil {
		return "", err
	}
	return id, t.save(r)
}

// ---- environments and services ----

// Who holds an environment. Both may, and its runs go on when neither does.
const (
	byPerson = "person"
	byKild   = "kild"
)

// PauseEnvironment is for Kild itself, before it replaces or copies the data of an environment. It
// holds every run, also those that start later: nothing is asked of its apps, and its schedules
// start nothing. Once it returns, no new request is on its way. Steps that are running then go on,
// and their results are kept. It also works for an environment that has no runs yet.
func (e *Engine) PauseEnvironment(project, env, reason string) error {
	return e.at(project, env).pause(byKild, reason)
}

// ResumeEnvironment is the end of PauseEnvironment: the runs go on unless a person has paused them,
// spread over workflows.catch_up.spread when they are many. Schedules begin with their next time;
// what they missed is not made up for.
func (e *Engine) ResumeEnvironment(project, env string) error { return e.resume(project, env, byKild) }

// Hold is PauseEnvironment for a person.
func (e *Engine) Hold(project, env, reason string) error {
	return e.at(project, env).pause(byPerson, reason)
}

// Release is the end of Hold. While Kild itself holds the environment that is a Conflict, unless force
// says so: after a restore that broke off, nobody else would end it.
func (e *Engine) Release(project, env string, force bool) error {
	if force {
		return e.resume(project, env, byPerson, byKild)
	}
	var reason string
	err := e.have(project, env).read(context.Background(), func(q projdb.Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT reason FROM pauses WHERE owner = ?`, byKild).Scan(&reason)
	})
	if err == nil {
		return Conflict{"Kild holds the workflows of this environment itself (" + reason + ") and lets them go on when that is done. If it has broken off, continue them with force."}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return e.resume(project, env, byPerson)
}

func (u *unit) pause(owner, reason string) error {
	if err := u.write(func(t *tx) error {
		t.changed[""] = struct{}{}
		return t.exec(`INSERT INTO pauses (owner, reason, at) VALUES (?, ?, ?) ON CONFLICT (owner) DO UPDATE SET reason = excluded.reason`, owner, reason, t.now)
	}); err != nil {
		return err
	}
	// Requests that are being sent now were made before the pause was stored. All others see it.
	u.mu.Lock()
	var sending []chan struct{}
	for _, f := range u.busy {
		if f.sent != nil {
			sending = append(sending, f.sent)
		}
	}
	u.mu.Unlock()
	limit := SetSend.Get(u.e.o.Config, instance)
	most := time.NewTimer(limit + time.Second) // none takes longer
	defer most.Stop()
	for _, sent := range sending {
		select {
		case <-sent:
		case <-most.C:
			return Conflict{"The workflows of this environment are paused, but a request that was sent before may still begin a step: its app has not taken it within " + limit.String() + " (workflows.send.timeout). Try again in a moment."}
		}
	}
	return nil
}

func (e *Engine) resume(project, env string, owners ...string) error {
	u := e.have(project, env)
	if u == nil {
		return nil
	}
	return u.write(func(t *tx) error {
		res, err := t.ExecContext(t.ctx, `DELETE FROM pauses WHERE owner IN `+in(len(owners)), args(owners)...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		t.changed[""] = struct{}{}
		if held, err := t.paused(); held || err != nil {
			return err
		}
		if err := t.replan(true); err != nil {
			return err
		}
		due, err := items(t.ctx, t, `SELECT run, pos FROM todo WHERE lane <> '' AND due <= ?`, t.now)
		if err != nil || !u.crowd(len(due)) {
			return err
		}
		spread := u.spread(len(due))
		for _, it := range due {
			at := t.now + spread()
			q, args := `UPDATE steps SET due = ? WHERE run = ? AND pos = ?`, []any{at, it.run, it.pos}
			if it.pos == 0 {
				q, args = `UPDATE runs SET due = ? WHERE id = ?`, args[:2]
			}
			if err := t.exec(q, args...); err != nil {
				return err
			}
			if err := t.exec(`UPDATE todo SET due = ? WHERE run = ? AND pos = ?`, at, it.run, it.pos); err != nil {
				return err
			}
		}
		return nil
	})
}

// Off is told that Workflows was turned off for a service: its schedules and events start nothing any more.
func (e *Engine) Off(project, env, service string) error {
	u := e.have(project, env)
	if u == nil {
		return nil
	}
	u.forget(service)
	if !e.o.DB.Exists(project, u.file) {
		return nil
	}
	return u.write(func(t *tx) error { return t.forget(service) })
}

func (t *tx) forget(service string) error {
	for _, table := range []string{"definitions", "triggers", "apps"} {
		res, err := t.ExecContext(t.ctx, `DELETE FROM `+table+` WHERE service = ?`, service)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			t.changed[""] = struct{}{}
		}
	}
	if err := t.toServeAll(service); err != nil { // without a definition there is no limit
		return err
	}
	return t.dropVersions()
}

// DropService deletes what belongs to a service that was deleted. Runs of other services that waited for one of its runs go on with an error.
func (e *Engine) DropService(project, env, service string) error {
	u := e.have(project, env)
	if u == nil {
		return nil
	}
	u.forget(service)
	for more := e.o.DB.Exists(project, u.file); more; {
		if err := u.write(func(t *tx) error {
			if err := t.forget(service); err != nil {
				return err
			}
			ids, err := items(t.ctx, t, `SELECT id, 0 FROM runs WHERE service = ? AND ended IS NULL LIMIT ?`, service, actBatch)
			if err != nil {
				return err
			}
			for _, x := range ids {
				if err := t.try(x.run, func() error {
					r, err := t.run(x.run)
					if err != nil {
						return err
					}
					return t.end(r, Cancelled, "its service was deleted", nil)
				}); err != nil {
					return err
				}
				// One that cannot be read goes all the same.
				if err := t.exec(`UPDATE runs SET status = ?, ended = ? WHERE id = ? AND ended IS NULL`, Cancelled, t.now, x.run); err != nil {
					return err
				}
			}
			for _, table := range []string{"turns", "buckets", "lines"} {
				if err := t.exec(`DELETE FROM `+table+` WHERE service = ?`, service); err != nil {
					return err
				}
			}
			for l := range t.lines {
				if l[0] == service {
					delete(t.lines, l)
				}
			}
			n, err := t.drop(`service = ?`, service)
			if more = len(ids) > 0 || n > 0; more {
				t.changed[""] = struct{}{}
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// ActiveRuns counts the runs that are not over, by the id of the service, of the
// environment and of the project: for the question before one of them is deleted.
func (e *Engine) ActiveRuns(ctx context.Context, project string) (map[string]int, error) {
	out := map[string]int{}
	for _, u := range e.all(project) {
		err := u.read(ctx, func(q projdb.Querier) error {
			rows, err := q.QueryContext(ctx, `SELECT service, count(*) FROM runs WHERE ended IS NULL GROUP BY service`)
			return each(rows, err, func() error {
				var service string
				var n int
				err := rows.Scan(&service, &n)
				for _, id := range []string{service, u.env, project} {
					out[id] += n
				}
				return err
			})
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}
	return out, nil
}
