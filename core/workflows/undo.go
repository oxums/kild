package workflows

// Undo: a step may come with a function that takes back what it did. When its run fails for good, or somebody
// cancels it and asks for that, the finished steps are undone, the last one first. Only then the run is over.
//
// Each undo is a step of its own: kind undo, named like the step with "#undo" behind, which no name in the code
// can be. The app finds the function by going through the code up to that step, as for any other one. A step that
// may have done something without saying so (its answer got lost, it failed halfway) is undone too, and its
// function is told that nobody knows.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/oxums/kild/core/projdb"
)

// KindUndo takes back another step (Detail.Of).
const (
	KindUndo   = "undo"
	undoSuffix = "#undo"
)

// schema6: undo of a run (JSON of undoing). Empty: nothing of it was undone. lost: a request of its function may have
// done a step that Kild has not heard of. The next answer names it, if there is one.
const schema6 = `
ALTER TABLE runs ADD COLUMN undo TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN lost INTEGER NOT NULL DEFAULT 0;
`

// unheard notes what was on its way when Kild was stopped, before anything else is written: nobody has heard what came
// of it. What only waited is noted too, since that looks the same, and its undo is told that nobody knows.
func (t *tx) unheard() error {
	const asked = `(SELECT run FROM todo WHERE lane <> '' UNION SELECT id FROM runs WHERE status IN ('paused', 'stopped'))`
	return errors.Join(
		t.exec(`UPDATE runs SET lost = 1 WHERE id IN `+asked+` AND lost = 0 AND (deployment <> '' OR gen > 0) AND CASE WHEN undo = '' THEN announce = 0 AND seen < seq ELSE json_extract(undo, '$.look') END`),
		t.exec(`UPDATE steps SET detail = json_set(detail, '$.lost', json('true')) WHERE run IN `+asked+` AND state = 'open' AND kind = 'run' AND began = 0 AND json_extract(detail, '$.undo')`),
	)
}

// endedMidway notes that the app ended while it worked on q: that costs no try, but a step may have begun.
func (t *tx) endedMidway(it item, q sent) error {
	if it.pos > 0 {
		return t.exec(`UPDATE steps SET detail = json_set(detail, '$.lost', json('true')) WHERE run = ? AND pos = ? AND asked = ? AND state IN ('open', 'skipped') AND kind = 'run'`, it.run, it.pos, q.asked)
	}
	if q.announce {
		return nil
	}
	if t.cur != nil && t.cur.ID == it.run {
		t.cur.Lost = true
	}
	return t.exec(`UPDATE runs SET lost = 1 WHERE id = ?`, it.run)
}

// undoing is how a run ends once its steps are undone. Its error is in the run already.
type undoing struct {
	Status Status `json:"status"` // failed or cancelled
	Reason string `json:"reason,omitempty"`
	// Look: a request of the function is on its way or got no answer (run.Lost), and may have done a step that Kild has
	// not heard of. The function is asked once more, only to name it.
	Look bool `json:"look,omitempty"`
	Over bool `json:"over,omitempty"`
	Left bool `json:"left,omitempty"` // and somebody ended it before everything was undone
}

// back is what r is being undone for, or nil. What cannot be read counts as nothing: the run still has to end.
func (r *run) back() *undoing {
	var u undoing
	if r.Undo == "" || json.Unmarshal([]byte(r.Undo), &u) != nil || u.Over {
		return nil
	}
	return &u
}

func (r *run) setBack(u *undoing) {
	b, _ := json.Marshal(u) //nolint:errchkjson // texts and flags
	r.Undo = string(b)
}

// looks reports whether the function has to be asked, for what comes next or for a step nobody has heard of.
func (r *run) looks() bool {
	if u := r.back(); u != nil {
		return u.Look
	}
	return r.Seen < r.Seq
}

// alone reports whether the app could do step i of an answer right away, had it been asked to: nothing was named beside it.
func (a *Answer) alone(i int, seq int) bool {
	n := 0
	for j := range a.Steps {
		if a.Steps[j].base(seq) == a.Steps[i].base(seq) {
			n++
		}
	}
	return a.Steps[i].Kind == KindRun && n == 1
}

// flies reports whether a request is on its way, besides the one whose answer this transaction stores.
func (t *tx) flies(it item) bool {
	if t.cur != nil && t.cur.ID == it.run && t.answers == it {
		return false
	}
	t.u.mu.Lock()
	defer t.u.mu.Unlock()
	return t.u.busy[it] != nil
}

// canUndo are the steps that are to be undone: those that did something, or may have. One that is open here is on its way.
const canUndo = `run = ?1 AND kind = 'run' AND json_extract(detail, '$.undo') AND (state IN ('open', 'done', 'failed') OR late OR began > 0 OR json_extract(detail, '$.lost'))
  AND NOT EXISTS (SELECT 1 FROM steps u WHERE u.run = ?1 AND u.id = steps.id || '` + undoSuffix + `')`

// Undoable counts those of these runs that have steps to undo, and those that are at it already.
func (e *Engine) Undoable(ctx context.Context, project, env string, ids []string) (can, going int, err error) {
	u := e.have(project, env)
	if u == nil {
		return 0, 0, nil
	}
	at, asked := []string{}, []string{} // the app does such a step right away, and only its answer will tell; it was asked for a step
	u.mu.Lock()
	for it, f := range u.busy {
		if it.pos > 0 {
			asked = append(asked, it.run)
		} else if f.undo {
			at = append(at, it.run)
		}
	}
	u.mu.Unlock()
	list := func(l []string) string {
		b, _ := json.Marshal(l) //nolint:errchkjson // texts
		return string(b)
	}
	err = u.read(ctx, func(q projdb.Querier) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE undo = '' AND (lost AND ended IS NULL OR id IN (SELECT value FROM json_each(?2)) OR EXISTS (SELECT 1 FROM steps
		    WHERE run = runs.id AND kind = 'run' AND json_extract(detail, '$.undo') AND (state IN ('done', 'failed') OR began > 0 OR json_extract(detail, '$.lost') OR state = 'open' AND run IN (SELECT value FROM json_each(?3)))))),
		    count(*) FILTER (WHERE undo <> '' AND ended IS NULL) FROM runs WHERE id IN (SELECT value FROM json_each(?1))`, list(ids), list(at), list(asked)).Scan(&can, &going)
	})
	return can, going, err
}

// takeBack ends a run after its steps are undone.
func (t *tx) takeBack(r *run, st Status, reason string, e *Error) error {
	if r.over() || r.back() != nil {
		return nil // it is at it already, and ends as it was going to
	}
	t.hold(r.ID)
	look := r.Lost || t.flies(item{r.ID, 0})
	open, err := getSteps(t.ctx, t, `run = ? AND state = 'open' ORDER BY pos`, r.ID)
	if err != nil {
		return err
	}
	flying, stays := false, false // a step that can be undone is still at it; a run that this one waits for undoes its own
	for _, s := range open {
		switch {
		case s.Kind == KindRun && t.flies(item{r.ID, s.Pos}): // and it is not asked for again (unasked)
			flying = flying || s.Detail.Undo
			continue
		}
		due := s.Due
		s.State, s.Ended, s.Due = StepSkipped, t.now, sql.NullInt64{}
		if err := t.updateStep(s); err != nil { // before the run it waits for, which would else tell r that it has ended
			return err
		}
		if s.Kind == KindCall && st == Cancelled {
			child, err := t.run(s.Detail.Run)
			if err == nil {
				err = t.takeBack(child, Cancelled, "the run that waited for it was cancelled", nil)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && !child.over() { // it undoes its own steps first, and says when that is done
				stays = true
				s.State, s.Ended, s.Due = StepOpen, 0, due
				if err := t.updateStep(s); err != nil {
					return err
				}
				continue
			}
		}
		t.markStep(r, s, StepEnded, nil)
	}
	if !flying && !stays && !look {
		var any bool
		if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM steps WHERE `+canUndo+`)`, r.ID).Scan(&any); err != nil {
			return err
		}
		if !any {
			return t.end(r, st, reason, e)
		}
	}
	r.Error = sql.NullString{} // it may be of an earlier try
	if e != nil {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		r.Error = sql.NullString{String: string(b), Valid: true}
	}
	r.setBack(&undoing{Status: st, Reason: reason, Look: look})
	r.Told, r.Attempt, r.Announce, r.Due = true, 0, true, t.now
	if st == Cancelled || r.Status != Paused { // who has paused it says when it goes on, also with this
		r.Status, r.Reason = Running, ""
	}
	return t.undoNext(r)
}

// hold keeps requests of a run from being made until this transaction is stored: they would be made from what the run was
// before it. One that is on its way already is busy (flies), since pick says so before build looks here.
func (t *tx) hold(run string) {
	t.u.mu.Lock()
	t.u.holds[run]++
	t.u.mu.Unlock()
	*t.held = append(*t.held, run)
}

// letGo is the end of hold.
func (u *unit) letGo(runs []string) {
	if len(runs) == 0 {
		return
	}
	defer u.poke() // pick has passed them over
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, id := range runs {
		if u.holds[id]--; u.holds[id] <= 0 {
			delete(u.holds, id)
		}
	}
}

// unasked drops a step that did not reach the app before its run was to be undone: nothing new begins after that.
func (t *tx) unasked(it item) error {
	r, err := t.run(it.run)
	if err == nil && r.back() != nil && !r.over() {
		var s *step
		if s, err = getStep(t.ctx, t, `run = ? AND pos = ? AND kind = 'run' AND state = 'open'`, it.run, it.pos); err == nil {
			s.State, s.Ended, s.Due = StepSkipped, t.now, sql.NullInt64{}
			if err = t.updateStep(s); err == nil {
				t.markStep(r, s, StepEnded, nil)
				return t.undoNext(r)
			}
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// undoNext goes on with undoing r when nothing of it is on its way: with the next step, or with the end.
func (t *tx) undoNext(r *run) error {
	r.settled = true
	u := r.back()
	if u == nil || r.over() {
		return nil
	}
	var busy bool
	if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM steps WHERE run = ? AND state = 'open')`, r.ID).Scan(&busy); err != nil {
		return err
	}
	if busy || u.Look {
		return t.save(r)
	}
	s, err := getStep(t.ctx, t, canUndo+` ORDER BY pos DESC`, r.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return t.undone(r, "", false)
	}
	if err != nil {
		return err
	}
	r.Steps++
	x := &step{Run: r.ID, Pos: r.Steps, ID: s.ID + undoSuffix, Kind: KindUndo, State: StepOpen, Base: s.Base, Asked: t.now, Due: sql.NullInt64{Int64: t.now, Valid: true},
		Retries: SetUndoRetries.Get(t.u.e.o.Config, t.u.e.o.Chain(t.u.project, t.u.env)), Timeout: s.Timeout, Detail: Detail{Of: s.Pos}}
	if err := t.insertStep(x); err != nil {
		return err
	}
	return t.save(r)
}

// undone ends the run. early: somebody (by, if that is known) ended it before everything was undone.
func (t *tx) undone(r *run, by string, early bool) error {
	u := r.back()
	var did bool
	if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM steps WHERE run = ? AND kind = 'undo')`, r.ID).Scan(&did); err != nil {
		return err
	}
	reason := u.Reason
	if early {
		left, err := t.notUndone(r)
		if err != nil {
			return err
		}
		reason = by
		if u.Left = left != ""; u.Left {
			if by == "" {
				by = "ended"
			} else {
				by += ","
			}
			reason = by + " with these steps not undone: " + left
		}
	}
	var e *Error
	if r.Error.Valid {
		e = &Error{}
		if err := json.Unmarshal([]byte(r.Error.String), e); err != nil {
			return err
		}
	}
	if u.Over = true; did {
		r.setBack(u)
	} else {
		r.Undo = "" // there was nothing to undo, and it can be retried
	}
	r.settled = false
	return t.end(r, u.Status, reason, e)
}

// notUndone names the steps that are still to be undone, the one that is at it first.
func (t *tx) notUndone(r *run) (string, error) {
	var l []string
	rows, err := t.QueryContext(t.ctx, `SELECT replace(id, '`+undoSuffix+`', '') FROM steps WHERE run = ?1 AND kind = 'undo' AND state = 'open' UNION ALL
	    SELECT * FROM (SELECT id FROM steps WHERE `+canUndo+` ORDER BY pos DESC)`, r.ID)
	err = each(rows, err, func() error {
		var id string
		err := rows.Scan(&id)
		l = append(l, "`"+id+"`")
		return err
	})
	if n := len(l); n > 10 {
		l = append(l[:10], fmt.Sprintf("and %d more", n-10))
	}
	if u := r.back(); u != nil && u.Look {
		l = append(l, "perhaps one that was being done and that Kild has not heard of")
	}
	return strings.Join(l, ", "), err
}

// undoFailed stops the run: what is left needs a person. The step stays open, so that Continue goes on with it.
func (t *tx) undoFailed(r *run, s *step, e *Error) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	s.Error, s.Due = sql.NullString{String: string(b), Valid: true}, sql.NullInt64{}
	r.Bytes += int64(len(b))
	if err := t.updateStep(s); err != nil {
		return err
	}
	x := *s
	x.State = StepFailed
	t.markStep(r, &x, StepEnded, e)
	left, err := t.notUndone(r)
	if err != nil {
		return err
	}
	return t.stop(r, fmt.Sprintf("Undoing step `%s` failed: %s. Not undone: %s. Continue the run to try again, or move it to the current version if the fix is there. Cancel it to leave them as they are.",
		strings.TrimSuffix(s.ID, undoSuffix), strings.TrimSuffix(Excerpt([]byte(e.Error()), 300), "."), left))
}

// undoAgain opens an undo that had failed for good, when somebody goes on with its run.
func (t *tx) undoAgain(r *run) error {
	if r.back() == nil {
		return nil
	}
	if err := t.exec(`UPDATE steps SET due = ?, attempt = 0, error = NULL WHERE run = ? AND kind = 'undo' AND state = 'open' AND due IS NULL`, r.Due, r.ID); err != nil {
		return err
	}
	return t.count(r)
}

// looked stores what the function said while its run is being undone: a step it has done, or one that it may have done.
func (t *tx) looked(r *run, q sent, a *Answer) error {
	u := r.back()
	if !u.Look {
		return nil
	}
	switch a.Status {
	case 400, 404, 409:
		return t.answered(r, q, a) // stops it. Who continues it asks again
	case 200, 206, 422: // it got to where it would do something new, and says what
	default:
		if a.lost && !q.announce {
			r.Announce, r.Due = true, t.now // this was the request that was on its way
			return t.save(r)
		}
		if !r.Lost {
			break // that request did nothing: it had only to name a step, or never got there
		}
		retries, _ := t.u.tries(t.ctx, t, r, nil)
		if r.Attempt++; r.Attempt <= retries {
			r.Due = t.now + t.u.limits().wait(r.Attempt, a.RetryAfterMs)
			return t.save(r)
		}
		if a.lost {
			var any bool
			if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM steps WHERE `+canUndo+`)`, r.ID).Scan(&any); err != nil {
				return err
			}
			if !any { // its code may have no undo at all, and somebody may wait for it: its reason says what is not known
				return t.undone(r, "", true)
			}
			left, err := t.notUndone(r)
			if err != nil {
				return err
			}
			return t.stop(r, fmt.Sprintf("Before Kild undoes this run it has to know whether the app had begun one more step, and the app gave no answer: %s. Not undone: %s. Continue the run to ask again, or cancel it to leave them as they are.",
				strings.TrimSuffix(Excerpt([]byte(a.Error.Error()), 300), "."), left))
		}
		// The code fails every time before it gets to a new step, so there is none.
	}
	for i := range a.Steps {
		x := &a.Steps[i]
		if x.Kind != KindRun || x.check(t.u.limits().maxResult) != nil {
			continue
		}
		if x.State != StepDone && x.State != StepFailed {
			if !r.Lost || !a.alone(i, q.seq) {
				continue // it only named it
			}
			// It is left out, not failed: who retries the run wants it done.
			if err := t.ask(r, q, x); err != nil || r.settled {
				return err
			}
			s, err := getStep(t.ctx, t, `run = ? AND id = ? AND state = 'open' AND began = 0`, r.ID, x.ID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err == nil {
				err = t.exec(`UPDATE steps SET detail = json_set(detail, '$.lost', json('true')) WHERE run = ? AND pos = ?`, r.ID, s.Pos)
			}
			if err == nil {
				s.State, s.Ended, s.Due = StepSkipped, t.now, sql.NullInt64{}
				err = t.updateStep(s)
			}
			if err != nil {
				return err
			}
			t.markStep(r, s, StepEnded, nil)
			continue
		}
		if err := t.ask(r, q, x); err != nil || r.settled {
			return err // or the code is another one, which has stopped it
		}
	}
	u.Look, r.Lost = false, false
	r.setBack(u)
	return t.undoNext(r)
}

// UndoInfo is what the app is told about the step that it undoes.
type UndoInfo struct {
	Result rawValue `json:"result,omitempty"`
	// Uncertain: it failed or its answer got lost, so it may have done all, a part or nothing.
	Uncertain bool   `json:"uncertain,omitempty"`
	Error     *Error `json:"error,omitempty"` // of the run. None: it was cancelled
}

// undoInfo is for a step of r.
func undoInfo(r *run, s *step) (*UndoInfo, error) {
	u := &UndoInfo{Result: s.Result, Uncertain: s.State != StepDone && !s.Late}
	if b := r.back(); b != nil && b.Status == Failed && r.Error.Valid {
		u.Error = &Error{}
		if err := json.Unmarshal([]byte(r.Error.String), u.Error); err != nil {
			return nil, err
		}
		u.Error.Stack = ""
	}
	return u, nil
}
