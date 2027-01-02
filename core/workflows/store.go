package workflows

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robfig/cron/v3"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/projdb"
)

// File is the family of projdb files with workflows: one for each environment, so
// that a preview cannot fill, slow down or damage the file of production.
const File = "workflows"

func fileOf(env string) string { return File + "_" + env }

// durable: a result that was stored survives a power cut. An app cannot be asked for it again.
var durable = "FULL"

func init() {
	projdb.Register(projdb.Schema{Name: File, Family: true, Migrations: []string{schema1, schema2, schema3, schema4, schema5, schema6}, Options: func(*config.Resolver) projdb.FileOptions {
		return projdb.FileOptions{Synchronous: durable}
	}})
}

const schema1 = `
CREATE TABLE apps ( -- what a service said about its workflows, the last time it was asked
  service TEXT PRIMARY KEY, deployment TEXT NOT NULL, at INTEGER NOT NULL,
  sdk TEXT NOT NULL, problem TEXT NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE definitions (
  service TEXT NOT NULL, name TEXT NOT NULL,
  retries INTEGER, timeout INTEGER NOT NULL,
  PRIMARY KEY (service, name)
) STRICT, WITHOUT ROWID;
CREATE TABLE triggers (
  service TEXT NOT NULL, name TEXT NOT NULL,
  event TEXT NOT NULL, cron TEXT NOT NULL, tz TEXT NOT NULL, next INTEGER,
  run TEXT NOT NULL,          -- the last one that the schedule started
  PRIMARY KEY (service, name, event, cron, tz)
) STRICT, WITHOUT ROWID;
CREATE INDEX triggers_event ON triggers (event) WHERE event <> '';
CREATE INDEX triggers_next ON triggers (next) WHERE next IS NOT NULL;

-- What can be large is last in a row: SQLite reads everything before a column to get to it.
CREATE TABLE runs (
  id TEXT PRIMARY KEY, service TEXT NOT NULL, name TEXT NOT NULL,
  deployment TEXT NOT NULL,   -- set before it is asked for anything. '': the one that runs then
  status TEXT NOT NULL, reason TEXT NOT NULL,
  gen INTEGER NOT NULL,       -- answers to requests of an earlier one do not count any more
  key TEXT NOT NULL,
  cause TEXT NOT NULL,        -- the name of the event that started it
  after INTEGER NOT NULL,     -- events up to this one are older than the run
  parent TEXT NOT NULL, parent_pos INTEGER NOT NULL, depth INTEGER NOT NULL,
  origin TEXT NOT NULL,       -- the run this one repeats
  seq INTEGER NOT NULL,       -- steps finished
  seen INTEGER NOT NULL,      -- of them, how many the function has seen. -1: it has not run in this version yet
  steps INTEGER NOT NULL, bytes INTEGER NOT NULL,
  attempt INTEGER NOT NULL, announce INTEGER NOT NULL, due INTEGER NOT NULL,
  created INTEGER NOT NULL, began INTEGER NOT NULL, updated INTEGER NOT NULL, ended INTEGER,
  told INTEGER NOT NULL,
  retried INTEGER NOT NULL,   -- when somebody last tried it again after it had failed, which takes steps back. 0: never
  error TEXT, result BLOB,
  event TEXT NOT NULL         -- JSON of Event. Never look into it in SQL: SQLite gives up on data that is nested deep
) STRICT;
CREATE UNIQUE INDEX runs_key ON runs (service, name, key) WHERE key <> '';
CREATE INDEX runs_workflow ON runs (service, name, id);
CREATE INDEX runs_status ON runs (status, service, name);
CREATE INDEX runs_ended ON runs (ended) WHERE ended IS NOT NULL;
CREATE INDEX runs_active ON runs (updated) WHERE ended IS NULL;
CREATE INDEX runs_told ON runs (service, name, status, id) WHERE told = 0;
CREATE INDEX runs_parent ON runs (parent) WHERE parent <> '';

CREATE TABLE steps (
  run TEXT NOT NULL, pos INTEGER NOT NULL, id TEXT NOT NULL, kind TEXT NOT NULL, state TEXT NOT NULL,
  base INTEGER NOT NULL,      -- the results the function had seen when it asked for this step
  seq INTEGER NOT NULL,       -- the how-manieth to finish. 0: not finished
  attempt INTEGER NOT NULL, retries INTEGER NOT NULL, timeout INTEGER NOT NULL,
  due INTEGER,                -- the next try, the end of a sleep, the time out of a wait. NULL: nothing by itself
  detail TEXT NOT NULL,       -- JSON of Detail
  asked INTEGER NOT NULL, began INTEGER NOT NULL, ended INTEGER NOT NULL,
  taken INTEGER,              -- the event that ended it
  late INTEGER NOT NULL, error TEXT, tries TEXT, result BLOB,
  PRIMARY KEY (run, pos)
) STRICT;
CREATE UNIQUE INDEX steps_id ON steps (run, id);
CREATE INDEX steps_open ON steps (run, pos) WHERE state = 'open';

-- What there is to do and who is waited for: both follow from runs and steps, and
-- are brought in line in every transaction that changes one (tx.save).
CREATE TABLE todo (
  run TEXT NOT NULL, pos INTEGER NOT NULL, -- 0: the function itself
  lane TEXT NOT NULL,         -- the service to ask. '': Kild does it itself
  due INTEGER NOT NULL,
  PRIMARY KEY (run, pos)
) STRICT, WITHOUT ROWID;
CREATE INDEX todo_lane ON todo (lane, due);
CREATE TABLE waits (
  run TEXT NOT NULL, pos INTEGER NOT NULL, event TEXT NOT NULL, match TEXT NOT NULL,
  PRIMARY KEY (run, pos)
) STRICT, WITHOUT ROWID;
CREATE INDEX waits_event ON waits (event, match);

CREATE TABLE events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, match TEXT NOT NULL,
  id TEXT NOT NULL, at INTEGER NOT NULL,
  data BLOB                   -- NULL: the file was nearly full. No run that waits for it later gets it
) STRICT;
CREATE INDEX events_name ON events (name, seq);
CREATE INDEX events_match ON events (name, match, seq) WHERE match <> '';
CREATE INDEX events_id ON events (id);
CREATE INDEX events_at ON events (at);

CREATE TABLE pauses (owner TEXT PRIMARY KEY, reason TEXT NOT NULL, at INTEGER NOT NULL) STRICT, WITHOUT ROWID;
`

// schema2: a run that is in a version is in the lane of that version (rowLane), not in the one of its
// service. The column ended is in the index so that it answers alone.
const schema2 = `
CREATE TABLE versions ( -- the workflows of each version that has a run. definitions are those of the one that serves
  deployment TEXT NOT NULL, name TEXT NOT NULL,
  retries INTEGER, timeout INTEGER NOT NULL,
  PRIMARY KEY (deployment, name)
) STRICT, WITHOUT ROWID;
INSERT INTO versions SELECT deployment, name, retries, timeout FROM definitions JOIN apps USING (service) WHERE problem = '';
CREATE INDEX runs_version ON runs (deployment, status, updated, service, ended) WHERE ended IS NULL AND deployment <> '';
UPDATE todo SET lane = lane || '/' || (SELECT deployment FROM runs WHERE id = todo.run)
  WHERE lane <> '' AND (SELECT deployment FROM runs WHERE id = todo.run) <> '';
`

// schema3: which of the runs in progress began first says which events may still be asked for (tx.eventsUntil).
const schema3 = `CREATE INDEX runs_after ON runs (after) WHERE ended IS NULL;`

// schema4: limits of workflows (limits.go). Only runs of a workflow that has some are in turns, until they are over.
const schema4 = `
ALTER TABLE definitions ADD COLUMN limits TEXT NOT NULL DEFAULT ''; -- JSON of rules
CREATE TABLE turns (
  run TEXT PRIMARY KEY, service TEXT NOT NULL, name TEXT NOT NULL,
  key TEXT NOT NULL, rate TEXT NOT NULL, -- what the limit and the rate count it under, from when it got here
  state TEXT NOT NULL,        -- has, waits or rests
  fresh INTEGER NOT NULL,     -- it has not begun, so the rate counts it
  round INTEGER NOT NULL,     -- the order in line
  at INTEGER NOT NULL         -- waits: since. has: since
) STRICT, WITHOUT ROWID;
CREATE INDEX turns_next ON turns (service, name, state, round, fresh, at, run, key, rate);
CREATE INDEX turns_key ON turns (service, name, key, state, fresh, round);
CREATE TABLE buckets ( -- a rate for one key. One that is not there is full
  service TEXT NOT NULL, name TEXT NOT NULL, key TEXT NOT NULL,
  tat INTEGER NOT NULL,       -- when it is full again, in microseconds
  PRIMARY KEY (service, name, key)
) STRICT, WITHOUT ROWID;
CREATE INDEX buckets_tat ON buckets (tat);
CREATE TABLE lines ( -- workflows in which somebody gets a turn because of the time
  service TEXT NOT NULL, name TEXT NOT NULL, at INTEGER NOT NULL,
  PRIMARY KEY (service, name)
) STRICT, WITHOUT ROWID;
CREATE INDEX lines_at ON lines (at);
`

// Status of a run.
type Status string

const (
	Running   Status = "running"   // an app has something to do
	Waiting   Status = "waiting"   // for a time, an event or another run
	Paused    Status = "paused"    // by a person
	Stopped   Status = "stopped"   // cannot go on by itself
	Done      Status = "done"      //
	Failed    Status = "failed"    //
	Cancelled Status = "cancelled" //
)

// Active are the ones that are not over.
var Active = []Status{Running, Waiting, Paused, Stopped}

type run struct {
	ID, Service, Name string
	Deployment        string
	Status            Status
	Reason            string
	Gen               int
	Key               string
	Cause, Event      string
	After             int64
	Parent            string
	ParentPos, Depth  int
	Origin            string
	Seq, Seen, Steps  int
	Bytes             int64
	Attempt           int
	Announce          bool
	Due               int64
	Created, Began    int64
	Updated           int64
	Ended             sql.NullInt64
	Result            []byte
	Error             sql.NullString
	Told              bool
	Retried           int64
	Undo              string // JSON of undoing, or nothing
	Lost              bool   // a request of the function may have done a step that nobody has heard of (undo.go)

	settled bool // this transaction ended or stopped it, and has saved it
}

const runCols = `id, service, name, deployment, status, reason, gen, key, cause, event, after, parent, parent_pos, depth, origin,
  seq, seen, steps, bytes, attempt, announce, due, created, began, updated, ended, result, error, told, retried, undo, lost`

func (r *run) fields() []any {
	return []any{&r.ID, &r.Service, &r.Name, &r.Deployment, &r.Status, &r.Reason, &r.Gen, &r.Key, &r.Cause, &r.Event, &r.After, &r.Parent, &r.ParentPos, &r.Depth, &r.Origin,
		&r.Seq, &r.Seen, &r.Steps, &r.Bytes, &r.Attempt, &r.Announce, &r.Due, &r.Created, &r.Began, &r.Updated, &r.Ended, &r.Result, &r.Error, &r.Told, &r.Retried, &r.Undo, &r.Lost}
}

func (r *run) over() bool { return r.Ended.Valid }

// Detail is what a step needs besides a name.
type Detail struct {
	Until    int64  `json:"until,omitempty"` // sleep, wait: ms
	For      int64  `json:"for,omitempty"`   // the same as a length, when the code gave one
	Event    string `json:"event,omitempty"` // wait, send
	Match    string `json:"match,omitempty"`
	Workflow string `json:"workflow,omitempty"` // start, call
	Service  string `json:"service,omitempty"`
	Run      string `json:"run,omitempty"` // start, call: the one it started
	// Life is set when a retry opens a step again that was left out: its span is the one it had (StepSpan).
	Life *int64 `json:"life,omitempty"`
	Undo bool   `json:"undo,omitempty"` // run: it can be undone
	Lost bool   `json:"lost,omitempty"` // run: it may have begun, and nobody has heard of it
	Of   int    `json:"of,omitempty"`   // undo: the position of the step it takes back
}

// Try is one failed try of a step.
type Try struct {
	At         int64  `json:"at"` // ms
	Ms         int64  `json:"ms"`
	Deployment string `json:"deployment,omitempty"`
	Error      *Error `json:"error"`
}

type step struct {
	Run                 string
	Pos                 int
	ID, Kind, State     string
	Base, Seq           int
	Attempt, Retries    int
	Timeout             int64
	Due                 sql.NullInt64
	Detail              Detail
	Asked, Began, Ended int64
	Taken               sql.NullInt64
	Result              []byte
	Error               sql.NullString
	Tries               sql.NullString
	Late                bool
	detail              string
	over                int64 // when it was over, if that is not when it is stored
	told                bool  // and its end was told then
}

const stepCols = `run, pos, id, kind, state, base, seq, attempt, retries, timeout, due, detail, asked, began, ended, taken, result, error, tries, late`

func (s *step) fields() []any {
	return []any{&s.Run, &s.Pos, &s.ID, &s.Kind, &s.State, &s.Base, &s.Seq, &s.Attempt, &s.Retries, &s.Timeout, &s.Due, &s.detail, &s.Asked, &s.Began, &s.Ended, &s.Taken, &s.Result, &s.Error, &s.Tries, &s.Late}
}

func (s *step) read() error { return json.Unmarshal([]byte(s.detail), &s.Detail) }

func getRun(ctx context.Context, q projdb.Querier, id string) (*run, error) {
	var r run
	err := q.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id = ?`, id).Scan(r.fields()...)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func getSteps(ctx context.Context, q projdb.Querier, where string, args ...any) ([]*step, error) {
	var out []*step
	rows, err := q.QueryContext(ctx, `SELECT `+stepCols+` FROM steps WHERE `+where, args...)
	err = each(rows, err, func() error {
		var s step
		if err := rows.Scan(s.fields()...); err != nil {
			return err
		}
		if err := s.read(); err != nil {
			return fmt.Errorf("step %d of %s: %w", s.Pos, s.Run, err)
		}
		out = append(out, &s)
		return nil
	})
	return out, err
}

func getStep(ctx context.Context, q projdb.Querier, where string, args ...any) (*step, error) {
	l, err := getSteps(ctx, q, where+` LIMIT 1`, args...)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, sql.ErrNoRows
	}
	return l[0], nil
}

// tx is one transaction. Every change of a run is made by its methods and
// ends in save, so that what there is to do is stored with what was done.
type tx struct {
	*sql.Tx
	ctx     context.Context
	u       *unit
	now     int64
	changed map[string]struct{}
	cur     *run  // the run whose answer is being stored. What it does to others may come back to it
	answers item  // the request that the answer is for
	tight   bool  // there is nothing old left to delete for something new
	batch   int64 // bytes to delete at once, if less than mostBytes
	marks   []*Milestone
	held    *[]string              // runs nothing is asked for until this is stored (hold)
	lines   map[[2]string]struct{} // workflows in which somebody may get a turn (limits.go)
}

func (t *tx) exec(q string, args ...any) error {
	_, err := t.ExecContext(t.ctx, q, args...)
	return err
}

func (t *tx) run(id string) (*run, error) {
	if t.cur != nil && t.cur.ID == id {
		return t.cur, nil
	}
	return getRun(t.ctx, t, id)
}

// save writes a run, and with it what there is to do for it.
func (t *tx) save(r *run) error {
	if err := t.plan(r); err != nil {
		return err
	}
	r.Updated = t.now
	t.changed[r.ID] = struct{}{}
	return t.exec(`UPDATE runs SET deployment = ?, status = ?, reason = ?, gen = ?, seq = ?, seen = ?, steps = ?, bytes = ?, attempt = ?, announce = ?, due = ?,
	    began = ?, updated = ?, ended = ?, result = ?, error = ?, told = ?, retried = ?, undo = ?, lost = ? WHERE id = ?`,
		r.Deployment, r.Status, r.Reason, r.Gen, r.Seq, r.Seen, r.Steps, r.Bytes, r.Attempt, r.Announce, r.Due,
		r.Began, r.Updated, r.Ended, r.Result, r.Error, r.Told, r.Retried, r.Undo, r.Lost, r.ID)
}

// plan brings the rows of todo and waits in line with the run and its open steps, from which they follow.
// Until the function has run in the version the run is in, no step does: it has to ask for the same steps first.
func (t *tx) plan(r *run) error {
	if r.over() {
		if err := t.exec(`DELETE FROM todo WHERE run = ?`, r.ID); err != nil {
			return err
		}
		if err := t.leave(r.ID); err != nil {
			return err
		}
		return t.exec(`DELETE FROM waits WHERE run = ?`, r.ID)
	}
	goes := r.Status == Running || r.Status == Waiting
	free, limited, asks, err := t.line(r, goes)
	if err != nil {
		return err
	}
	// Without a place (free) nothing is asked of the app. What is due later is Kild's: then the run gets in line.
	const want = `WITH want (pos, lane, due) AS (
	    SELECT pos, CASE WHEN kind IN ('run', 'undo') AND ?7 THEN ?2 ELSE '' END, due FROM steps WHERE run = ?1 AND state = 'open' AND due IS NOT NULL AND ?3 AND (kind NOT IN ('run', 'undo') OR ?4 AND (?7 OR due > ?8))
	    UNION ALL SELECT 0, CASE WHEN ?7 THEN ?2 ELSE '' END, ?5 WHERE ?3 AND ?6 AND (?7 OR ?5 > ?8)) `
	for _, q := range []string{
		`DELETE FROM todo WHERE run = ?1 AND (pos, lane, due) NOT IN (SELECT pos, lane, due FROM want)`,
		`INSERT INTO todo (run, pos, lane, due) SELECT ?1, pos, lane, due FROM want WHERE (pos, lane, due) NOT IN (SELECT pos, lane, due FROM todo WHERE run = ?1)`,
	} {
		if err := t.exec(want+q, r.ID, rowLane(r.Service, r.Deployment), goes, r.Seen >= 0 || r.back() != nil, r.Due, r.looks(), free, t.now); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`DELETE FROM waits WHERE run = ?1 AND pos NOT IN (SELECT pos FROM steps WHERE run = ?1 AND state = 'open' AND kind = 'wait')`,
		`INSERT INTO waits (run, pos, event, match) SELECT run, pos, json_extract(detail, '$.event'), coalesce(json_extract(detail, '$.match'), '') FROM steps
		  WHERE run = ?1 AND state = 'open' AND kind = 'wait' AND pos NOT IN (SELECT pos FROM waits WHERE run = ?1)`,
	} {
		if err := t.exec(q, r.ID); err != nil {
			return err
		}
	}
	if !goes {
		return nil
	}
	if !limited {
		err = t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM todo WHERE run = ? AND lane <> '')`, r.ID).Scan(&asks)
	}
	if r.Status = Waiting; asks {
		r.Status = Running
	}
	return err
}

// try does one run's part of a transaction that is about many. A run that
// cannot be read or changed stops alone: what fn did to it is taken back, and
// the others go on.
func (t *tx) try(id string, fn func() error) error {
	if t.cur != nil && t.cur.ID == id {
		return fn() // its answer is what this transaction is about
	}
	var was run
	if t.cur != nil {
		was = *t.cur
	}
	marks := len(t.marks)
	if err := t.exec(`SAVEPOINT one`); err != nil {
		return err
	}
	err := fn()
	switch {
	case err == nil:
		return t.exec(`RELEASE one`)
	case passing(err):
		return err // it is not about this run. Everything is done again later, and SQLite may have taken it all back already
	}
	if t.cur != nil {
		*t.cur = was
	}
	t.marks = t.marks[:marks]
	if err := errors.Join(t.exec(`ROLLBACK TO one`), t.exec(`RELEASE one`)); err != nil {
		return err
	}
	return t.halt(id, err)
}

// halt stops a run that Kild cannot go on with, without reading any of it.
func (t *tx) halt(id string, why error) error {
	t.u.e.o.Log.Error("workflows: a run cannot go on; it is stopped", "project", t.u.project, "environment", t.u.env, "run", id, "err", why)
	t.changed[id] = struct{}{}
	text := Excerpt([]byte(strings.SplitN(why.Error(), "\n", 2)[0]), 300)
	if err := t.exec(`UPDATE runs SET status = ?, reason = ?, told = 0, updated = ? WHERE id = ? AND ended IS NULL`,
		Stopped, "Kild could not go on with this run: "+text+". Continue it to try again.", t.now, id); err != nil {
		return err
	}
	if err := t.leave(id); err != nil {
		return err
	}
	return t.exec(`DELETE FROM todo WHERE run = ?`, id)
}

func (t *tx) insertStep(s *step) error {
	d, err := json.Marshal(s.Detail)
	if err != nil {
		return err
	}
	return t.exec(`INSERT INTO steps (`+stepCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.Run, s.Pos, s.ID, s.Kind, s.State, s.Base, s.Seq, s.Attempt, s.Retries, s.Timeout, s.Due, string(d), s.Asked, s.Began, s.Ended, s.Taken, s.Result, s.Error, s.Tries, s.Late)
}

func (t *tx) updateStep(s *step) error {
	return t.exec(`UPDATE steps SET state = ?, seq = ?, attempt = ?, due = ?, began = ?, ended = ?, taken = ?, result = ?, error = ?, tries = ?, late = ? WHERE run = ? AND pos = ?`,
		s.State, s.Seq, s.Attempt, s.Due, s.Began, s.Ended, s.Taken, s.Result, s.Error, s.Tries, s.Late, s.Run, s.Pos)
}

// ---- starting ----

// begin is a run about to start.
type begin struct {
	Service, Name    string
	Deployment       string // the version it has to begin in. '': the one that serves then
	Event            Event
	Key              string
	Parent           string
	ParentPos, Depth int
	After            int64 // -1: only events from now on
	Origin           string
	Wait             int64 // ms before it begins
	Goes             bool  // a run that goes on asks for it, and may have what is left of the file
}

// start makes a run, or finds the one with the same key.
func (t *tx) start(b begin) (id string, created bool, err error) {
	if b.Key != "" {
		err := t.QueryRowContext(t.ctx, `SELECT id FROM runs WHERE service = ? AND name = ? AND key = ?`, b.Service, b.Name, b.Key).Scan(&id)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return id, false, err
		}
	}
	if err := t.room(); err != nil && (!b.Goes || !t.tight) {
		return "", false, err
	}
	no, old, err := t.admit(&b)
	if err != nil {
		return "", false, err
	}
	if b.After < 0 {
		if err := t.QueryRowContext(t.ctx, `SELECT coalesce(max(seq), 0) FROM sqlite_sequence WHERE name = 'events'`).Scan(&b.After); err != nil {
			return "", false, err
		}
	}
	if len(b.Event.Data) == 0 {
		b.Event.Data = json.RawMessage("null")
	}
	ev, err := json.Marshal(b.Event)
	if err != nil {
		return "", false, err
	}
	r := &run{ID: domain.NewID(PrefixRun), Service: b.Service, Name: b.Name, Deployment: b.Deployment, Status: Running, Key: b.Key, Cause: b.Event.Name, Event: string(ev), After: b.After,
		Parent: b.Parent, ParentPos: b.ParentPos, Depth: b.Depth, Origin: b.Origin, Seen: -1, Bytes: int64(len(ev)), Due: t.now + b.Wait, Created: t.now, Told: true}
	if err := t.exec(`INSERT INTO runs (`+runCols+`) VALUES `+in(32),
		r.ID, r.Service, r.Name, r.Deployment, r.Status, r.Reason, r.Gen, r.Key, r.Cause, r.Event, r.After, r.Parent, r.ParentPos, r.Depth, r.Origin,
		r.Seq, r.Seen, r.Steps, r.Bytes, r.Attempt, r.Announce, r.Due, r.Created, r.Began, r.Created, r.Ended, r.Result, r.Error, r.Told, r.Retried, r.Undo, r.Lost); err != nil {
		return "", false, err
	}
	t.mark(r, RunStarted, t.now, nil)
	if no != "" { // there is a run that says so
		return r.ID, true, t.end(r, Cancelled, no, nil)
	}
	if err := t.save(r); err != nil {
		return "", false, err
	}
	return r.ID, true, t.replace(old, r)
}

// PrefixRun is the beginning of a run's id.
const PrefixRun = "run"

// refused is an error for the code that asked: the step fails with it, and nothing else does.
type refused struct{ e Error }

func (r *refused) Error() string { return r.e.Message }

func refuse(code, format string, a ...any) *refused {
	return &refused{Error{Name: "WorkflowError", Code: code, Message: fmt.Sprintf(format, a...)}}
}

// ErrNearlyFull: new runs, and events that nobody waits for yet, have to wait until there is room.
var ErrNearlyFull = errors.New("the workflow file of this environment is nearly full")

// room is for what is new: above the line of workflows.store.refuse_at the runs that go on need
// what is left. Its error makes unit.write delete what is old and try again; if there is nothing
// left to delete, t.tight is set, and what a running run asks for goes on all the same.
func (t *tx) room() error {
	used, line, most, err := t.used()
	if err != nil {
		return err
	}
	if most > 0 && used >= line {
		return fmt.Errorf("%w (%d %%): its running and waiting runs need the rest, so no new one starts and no event is kept for later. Cancel runs nobody needs, or raise projdb.file.max_bytes", ErrNearlyFull, used*100/most)
	}
	return nil
}

// used is how much of the file holds something, the line above which nothing new begins, and the most the file may have, in bytes.
func (t *tx) used() (used, line, most int64, err error) { return usedOf(t.ctx, t, t.u.e.o.Config) }

func usedOf(ctx context.Context, q projdb.Querier, cfg *config.Resolver) (used, line, most int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT (page_count - freelist_count) * page_size, max_page_count * page_size FROM pragma_page_count, pragma_freelist_count, pragma_max_page_count, pragma_page_size`).Scan(&used, &most)
	return used, most / 100 * int64(SetRefuseAt.Get(cfg, instance)), most, err
}

// resolve finds the service that has a workflow: the named one, else the
// asking service itself, else the only one of the environment that has it.
func (t *tx) resolve(self, service, name string) (string, error) {
	var ids []string
	rows, err := t.QueryContext(t.ctx, `SELECT service FROM definitions WHERE name = ?`, name)
	if err := each(rows, err, func() error {
		var id string
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}); err != nil {
		return "", err
	}
	switch to := t.u.serviceID(service); {
	case service != "" && slices.Contains(ids, to):
		return to, nil
	case service != "":
		return "", refuse("unknown_workflow", "the service `%s` has no workflow named `%s` in this environment. Check both names: a workflow appears when its service was deployed with Workflows turned on", Excerpt([]byte(service), 100), name)
	case slices.Contains(ids, self):
		return self, nil
	case len(ids) == 1:
		return ids[0], nil
	case len(ids) > 1:
		return "", refuse("ambiguous", "%d services of this environment have a workflow named `%s`. Say which one: { service: \"…\" }", len(ids), name)
	}
	return "", refuse("unknown_workflow", "there is no workflow named `%s` here. It appears when a service that has it was deployed with Workflows turned on", name)
}

// begins is the service and the version in which a workflow begins that the code of run r asks for. One that the run
// waits for is part of what its code does, so it begins in the version of the run. One that goes its own way begins in
// the version that serves, as long as that has it
// (https://trigger.dev/docs/versioning, https://docs.temporal.io/worker-versioning).
// Before the list of a version has come, the code that asks is believed.
func (t *tx) begins(r *run, service, name string, waits bool) (in, deployment string, err error) {
	own, listed, serves := false, true, false
	if service == "" || t.u.serviceID(service) == r.Service {
		if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM versions WHERE deployment = ?1 AND name = ?2), EXISTS (SELECT 1 FROM versions WHERE deployment = ?1), EXISTS (SELECT 1 FROM definitions WHERE service = ?3 AND name = ?2)`,
			r.Deployment, name, r.Service).Scan(&own, &listed, &serves); err != nil {
			return "", "", err
		}
	}
	if own && !serves || waits && (own || serves && !listed) {
		return r.Service, r.Deployment, nil
	}
	in, err = t.resolve(r.Service, service, name)
	var no *refused
	if !listed && errors.As(err, &no) && no.e.Code == "unknown_workflow" {
		return r.Service, r.Deployment, nil
	}
	return in, "", err
}

// child starts the workflow that a step asks for.
func (t *tx) child(r *run, s *step, a *Asked) (string, error) {
	if err := t.u.deepest(r.Depth + 1); err != nil {
		return "", err
	}
	b := begin{Name: a.Workflow, Parent: r.ID, ParentPos: s.Pos, Depth: r.Depth + 1, After: -1, Goes: true,
		Event: Event{Name: "start", Data: a.Data, At: time.UnixMilli(t.now).UTC()}}
	if a.Kind == KindStart {
		b.Key = a.Key
	}
	var err error
	if b.Service, b.Deployment, err = t.begins(r, a.Service, a.Workflow, a.Kind == KindCall); err != nil {
		return "", err
	}
	id, _, err := t.start(b)
	return id, err
}

// deepest ends a workflow that starts itself, on whatever way.
func (u *unit) deepest(depth int) error {
	if max := SetMaxDepth.Get(u.e.o.Config, instance); depth > max {
		return refuse("too_deep", "%d workflows have started each other in a row, and this is the most (workflows.depth.max). Does this one start itself, or does an event it sends?", max)
	}
	return nil
}

// ---- events ----

// happened is what an event did.
type happened struct {
	ID      string
	Started []string
	Woken   int
	Again   bool // the same one came before, and nothing was done
}

// waiting finds the waits that an event may end. In a run with several, the one that was asked for last comes first: an
// earlier one may have lost its race, and the event would be gone without anybody hearing of it
// (https://github.com/microsoft/durabletask-dotnet/issues/508). The same event (name and id) that came before counts, too:
// a run that took it then does not hear it again.
const waiting = `SELECT w.run, w.pos FROM waits w JOIN steps s ON s.run = w.run AND s.pos = w.pos WHERE w.event = ?1 AND w.match IN ('', ?2)
  AND NOT EXISTS (SELECT 1 FROM events e CROSS JOIN steps t WHERE e.id = ?3 AND e.name = ?1 AND e.seq < ?4 AND t.run = w.run AND t.taken = e.seq) ORDER BY w.run, s.base DESC, w.pos`

// event gives an event to whoever waits for it or starts with it, and keeps it for the runs in progress
// that will wait for it later. from is the run that sends it, or nil.
//
// shortcut: all of it is one transaction. Split it when one event ends more than some ten thousand waits.
func (t *tx) event(ev Event, from *run) (h happened, err error) {
	if ev.ID == "" {
		ev.ID = domain.NewID("wev")
	} else {
		var again bool
		if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE id = ? AND name = ? AND at > ?)`, ev.ID, ev.Name, t.now-t.u.limits().eventKeep.Milliseconds()).Scan(&again); err != nil {
			return h, err
		}
		if again {
			return happened{ID: ev.ID, Again: true}, nil
		}
	}
	h.ID = ev.ID
	if len(ev.Data) == 0 {
		ev.Data = json.RawMessage("null")
	}
	ev.At = time.UnixMilli(t.now).UTC()
	type at struct{ a, b string }
	list := func(q string, args ...any) (l []at, err error) {
		rows, err := t.QueryContext(t.ctx, q, args...)
		err = each(rows, err, func() error {
			var x at
			err := rows.Scan(&x.a, &x.b)
			l = append(l, x)
			return err
		})
		return l, err
	}
	starts, err := list(`SELECT service, name FROM triggers WHERE event = ? ORDER BY service, name`, ev.Name)
	if err != nil {
		return h, err
	}
	depth := 0
	if len(starts) > 0 && from != nil {
		depth = from.Depth + 1
		if err := t.u.deepest(depth); err != nil {
			return h, err
		}
	}
	var data any = []byte(ev.Data)
	full := t.room()
	if full != nil {
		if !t.tight || from == nil && len(starts) > 0 {
			return h, full
		}
		if from == nil {
			data = nil // whoever waits for it now gets it, and nobody later
		}
	}
	// Not before what happened here last: after a power cut the clock may be behind, and once it is right this would be an old one.
	res, err := t.ExecContext(t.ctx, `INSERT INTO events (name, match, id, at, data) VALUES (?, ?, ?,
	    max(?, coalesce((SELECT max(at) FROM events), 0), coalesce((SELECT max(updated) FROM runs WHERE ended IS NULL), 0)), ?)`, ev.Name, ev.Match, ev.ID, t.now, data)
	if err != nil {
		return h, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return h, err
	}
	until, err := t.eventsUntil()
	if err != nil {
		return h, err
	}
	if err := t.exec(`DELETE FROM events WHERE seq IN (SELECT seq FROM events WHERE at <= ? ORDER BY at LIMIT 10)`, until); err != nil {
		return h, err
	}
	waits, err := list(waiting, ev.Name, ev.Match, ev.ID, seq)
	if err != nil {
		return h, err
	}
	if data == nil && len(waits) == 0 {
		return h, full // it would reach nobody, and who sends it has to know
	}
	last, spread := "", t.u.spread(len(waits)+len(starts))
	for _, w := range waits {
		if w.a == last {
			continue // an event counts once per run
		}
		last = w.a
		if err := t.try(w.a, func() error {
			r, err := t.run(w.a)
			if err != nil {
				return err
			}
			s, err := getStep(t.ctx, t, `run = ? AND pos = ?`, w.a, w.b)
			if err != nil {
				return err
			}
			if err := t.took(r, s, ev, seq); err != nil {
				return err
			}
			if r.Attempt == 0 {
				r.Due = t.now + spread()
			}
			if r != t.cur { // the sender's own run is saved with its answer
				if err := t.save(r); err != nil {
					return err
				}
			}
			h.Woken++
			return nil
		}); err != nil {
			return h, err
		}
	}
	for _, x := range starts {
		id, _, err := t.start(begin{Service: x.a, Name: x.b, Event: ev, Depth: depth, After: seq, Wait: spread(), Goes: from != nil})
		if err != nil {
			return h, err
		}
		h.Started = append(h.Started, id)
	}
	return h, nil
}

// took ends a wait with an event.
func (t *tx) took(r *run, s *step, ev Event, seq int64) error {
	res, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	s.Taken = sql.NullInt64{Int64: seq, Valid: true}
	return t.finish(r, s, StepDone, res, nil)
}

// eventsUntil is up to when events are over. Those that came since the first run in progress began stay as long as
// ended runs do, because it may still ask for them.
func (t *tx) eventsUntil() (int64, error) {
	lim := t.u.limits()
	until := t.now - lim.eventKeep.Milliseconds()
	var first sql.NullInt64 // when the oldest of them came
	err := t.QueryRowContext(t.ctx, `SELECT (SELECT at FROM events WHERE seq > (SELECT min(after) FROM runs WHERE ended IS NULL) ORDER BY seq LIMIT 1)`).Scan(&first)
	if first.Valid { // less what the clock may have gone back since then (ahead)
		until = max(min(until, first.Int64-minute), t.now-max(lim.eventKeep, lim.retention).Milliseconds())
	}
	return until, err
}

// kept ends a wait with an event that came before it, if there is one. It counts however long ago it came, once for
// every run that began before it: the app was away, or the code had something else to do first.
func (t *tx) kept(r *run, s *step) error {
	var ev Event
	var seq, at int64
	var data []byte
	where, args := `name = ? AND seq > ? AND data IS NOT NULL`, []any{s.Detail.Event, r.After}
	if s.Detail.Match != "" {
		where, args = where+` AND match = ? AND match <> ''`, append(args, s.Detail.Match) // the second is for the index
	}
	err := t.QueryRowContext(t.ctx, `SELECT seq, name, match, id, at, data FROM events
	    WHERE `+where+` AND id NOT IN (SELECT e.id FROM steps s JOIN events e ON e.seq = s.taken WHERE s.run = ? AND e.name = ?) ORDER BY seq LIMIT 1`, append(args, r.ID, s.Detail.Event)...).
		Scan(&seq, &ev.Name, &ev.Match, &ev.ID, &at, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ev.Data, ev.At = data, time.UnixMilli(at).UTC()
	return t.took(r, s, ev, seq)
}

// hear gives the events that are kept to the open waits of a run behind step pos, the one that was asked for last first (waiting).
func (t *tx) hear(r *run, pos int) error {
	waits, err := getSteps(t.ctx, t, `run = ? AND pos > ? AND state = 'open' AND kind = 'wait' ORDER BY base DESC, pos`, r.ID, pos)
	for _, s := range waits {
		if err != nil || r.settled {
			break
		}
		err = t.kept(r, s)
	}
	return err
}

// ---- answers ----

// sent is what a request was built from.
type sent struct {
	gen        int
	seq        int // the results it carried
	deployment string
	bound      bool // this request bound the run to the deployment, and nothing has run in it before
	at         int64
	retried    int64 // of the run
	announce   bool  // the function was only to name its next step
	asked      int64 // when its step was asked for: a step that was taken back and asked for again is another one
}

// base is how many results the code had when it asked for the step, of the seq that the request carried.
func (a *Asked) base(seq int) int {
	if a.Seen == nil {
		return seq
	}
	return min(seq, max(0, *a.Seen))
}

// ask stores a step the function asked for, and does what Kild does itself. What a wait may have missed: hear.
func (t *tx) ask(r *run, q sent, a *Asked) error {
	lim := t.u.limits()
	tooMany := false
	s, err := getStep(t.ctx, t, `run = ? AND id = ?`, r.ID, a.ID)
	switch {
	case err == nil:
		if s.Kind != a.Kind {
			return t.stop(r, upper((&Mismatch{Position: s.Pos, Was: s.ID + " (" + s.Kind + ")", Is: a.ID + " (" + a.Kind + ")"}).String())+". "+mismatchHelp)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	default:
		tooMany = r.Steps >= lim.maxSteps && r.back() == nil
		if tooMany && (a.Kind != KindRun || a.State != StepDone && a.State != StepFailed) { // else the app has done it already, and it may have to be undone
			return t.fail(r, tooManySteps(lim))
		}
		s = &step{Run: r.ID, Pos: r.Steps + 1, ID: a.ID, Kind: a.Kind, State: StepOpen, Base: a.base(q.seq), Asked: t.now, Detail: Detail{Event: a.Event, Match: a.Match, Workflow: a.Workflow, Service: a.Service}}
		due := func(ms int64) { s.Due = sql.NullInt64{Int64: ms, Valid: true} }
		switch a.Kind {
		case KindRun:
			due(t.now)
			s.Detail.Undo = a.Undo
			s.Retries, s.Timeout = t.u.tries(t.ctx, t, r, a)
		case KindSleep, KindWait:
			s.Detail.For = a.Ms
			if a.Kind == KindWait {
				if s.Detail.For = a.TimeoutMs; a.TimeoutMs <= 0 {
					s.Detail.For = lim.maxSleep.Milliseconds()
				}
			}
			until := t.now + s.Detail.For
			if a.Kind == KindSleep && a.Until != nil {
				until, s.Detail.For = a.Until.UnixMilli(), 0
			}
			if until-t.now > lim.maxSleep.Milliseconds() {
				return t.fail(r, &Error{Name: "WorkflowError", Code: "sleeps_too_long", Step: a.ID,
					Message: fmt.Sprintf("step `%s` waits until %s, and %s is the most (workflows.sleep.max)", a.ID, time.UnixMilli(until).UTC().Format("2 January 2006"), lim.maxSleep)})
			}
			s.Detail.Until = until
			due(until)
		}
		r.Steps++
		if err := t.insertStep(s); err != nil {
			return err
		}
		switch a.Kind {
		case KindSleep:
			if s.Due.Int64 <= t.now {
				return t.finish(r, s, StepDone, nil, nil)
			}
		case KindStart, KindCall:
			id, err := t.child(r, s, a)
			if err != nil {
				return t.refused(r, s, err)
			}
			s.Detail.Run = id
			if err := t.exec(`UPDATE steps SET detail = json_set(detail, '$.run', ?) WHERE run = ? AND pos = ?`, id, r.ID, s.Pos); err != nil {
				return err
			}
			if r.settled {
				return nil // what it started took its place (Limit)
			}
			if a.Kind == KindStart {
				return t.finishJSON(r, s, map[string]string{"id": id})
			}
			child, err := t.run(id)
			if err == nil && child.over() { // it was not let in
				return t.finish(r, s, StepFailed, nil, child.failure(nil))
			}
			return err
		case KindSend:
			h, err := t.event(Event{ID: a.Key, Name: a.Event, Match: a.Match, Data: a.Data}, r)
			if err != nil {
				return t.refused(r, s, err)
			}
			if r.settled {
				return nil
			}
			return t.finishJSON(r, s, map[string]string{"id": h.ID})
		}
	}
	if s.Kind != KindRun || s.State != StepOpen {
		return nil // named again
	}
	if err := t.worked(r, s, q, a); err != nil || !tooMany || r.settled {
		return err
	}
	return t.fail(r, tooManySteps(lim))
}

func tooManySteps(lim *limits) *Error {
	return &Error{Name: "WorkflowError", Code: "too_many_steps",
		Message: fmt.Sprintf("this run asks for more than %d steps (workflows.run.max_steps). Split the work into several workflows that this one starts", lim.maxSteps)}
}

// refused fails a step that Kild cannot do. An error that is not about the code (no room) is given on.
func (t *tx) refused(r *run, s *step, err error) error {
	var no *refused
	if !errors.As(err, &no) {
		return err
	}
	return t.finish(r, s, StepFailed, nil, &no.e)
}

// worked stores what came of a try of a step of the kind run.
func (t *tx) worked(r *run, s *step, q sent, a *Asked) error {
	if a.State != StepDone && a.State != StepFailed {
		return nil
	}
	if s.Began == 0 {
		s.Began = q.at
	}
	if a.State == StepDone && s.Kind == KindUndo {
		return t.finish(r, s, StepDone, nil, nil) // what it returns is of no use to anybody
	}
	if a.State == StepDone {
		if max := t.u.limits().maxResult; len(a.Result) > max {
			return t.finish(r, s, StepFailed, nil, tooLarge("the result of step `"+a.ID+"`", "The step has run", len(a.Result), max))
		}
		return t.finish(r, s, StepDone, a.Result, nil)
	}
	e := a.Error
	if e == nil {
		e = &Error{Message: "the step failed and gave no reason"}
	}
	e.shorten(SetMaxError.Get(t.u.e.o.Config, instance))
	var tries []Try
	if s.Tries.Valid {
		if err := json.Unmarshal([]byte(s.Tries.String), &tries); err != nil {
			return err
		}
	}
	tries = append(tries, Try{At: q.at, Ms: t.now - q.at, Deployment: q.deployment, Error: e})
	if n := SetKeepTries.Get(t.u.e.o.Config, instance); len(tries) > n {
		tries = tries[len(tries)-n:]
	}
	b, err := json.Marshal(tries)
	if err != nil {
		return err
	}
	s.Tries = sql.NullString{String: string(b), Valid: true}
	s.Attempt++
	switch over := a.Final || s.Attempt > s.Retries; {
	case over && s.Kind == KindUndo:
		return t.undoFailed(r, s, e)
	case over || s.Kind == KindRun && r.back() != nil: // nobody waits for it any more
		return t.finish(r, s, StepFailed, nil, e)
	}
	s.Due = sql.NullInt64{Int64: t.now + t.u.limits().wait(s.Attempt, a.RetryAfterMs), Valid: true}
	t.markStep(r, s, StepRetried, e)
	return t.updateStep(s)
}

func tooLarge(what, did string, n, max int) *Error {
	return &Error{Name: "WorkflowError", Code: "too_large",
		Message: fmt.Sprintf("%s has %s, and %s is the most (workflows.step.max_result). %s and is not repeated. Store the data in a bucket and return its name", what, Bytes(int64(n)), Bytes(int64(max)), did)}
}

func (t *tx) finishJSON(r *run, s *step, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return t.finish(r, s, StepDone, b, nil)
}

// finish gives a step its result, once. The function goes on with it.
func (t *tx) finish(r *run, s *step, state string, result []byte, e *Error) error {
	r.Seq++
	s.State, s.Seq, s.Result, s.Ended, s.Due = state, r.Seq, result, cmp.Or(s.over, t.now), sql.NullInt64{}
	s.Error = sql.NullString{}
	r.Bytes += int64(len(result))
	if e != nil {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		s.Error = sql.NullString{String: string(b), Valid: true}
		r.Bytes += int64(len(b))
	}
	if r.Attempt == 0 { // else the function waits for its next try
		r.Due = t.now
	}
	if err := t.updateStep(s); err != nil {
		return err
	}
	if !s.told {
		t.markStep(r, s, StepEnded, e)
	}
	if max := t.u.limits().maxState; r.Bytes > int64(max) && !r.over() && r.back() == nil {
		return t.fail(r, &Error{Name: "WorkflowError", Code: "run_too_large", Step: s.ID,
			Message: fmt.Sprintf("the input and the results of this run have more than %s together (workflows.run.max_state). Store the data in a bucket and return its name from the steps", Bytes(int64(max)))})
	}
	return nil
}

const mismatchHelp = "The code of the workflow has changed since this run began. Deploy the version it began with, or run it again from a step before the change."

// answered applies the answer to a request for the function itself. An error
// it returns is about storing; what the app did wrong is stored.
func (t *tx) answered(r *run, q sent, a *Answer) error {
	if r.over() || r.Gen != q.gen {
		return t.ran(r, q, a)
	}
	if r.Began == 0 {
		r.Began = q.at
		t.mark(r, RunBegan, q.at, nil)
	}
	switch a.Status {
	case 200:
		if max := t.u.limits().maxResult; len(a.Result) > max {
			return t.fail(r, tooLarge("the result of the workflow", "It has run to its end", len(a.Result), max))
		}
		r.Result = a.Result
		return t.end(r, Done, "", nil)
	case 206:
		steps, seq := r.Steps, r.Seq
		for i := range a.Steps {
			x := &a.Steps[i]
			if err := x.check(t.u.limits().maxResult); errors.Is(err, errUnknownKind) {
				return t.stop(r, upper(err.Error())+".")
			} else if err != nil {
				return t.fail(r, &Error{Name: "WorkflowError", Code: "bad_step", Message: err.Error(), Step: x.ID})
			}
			if err := t.ask(r, q, x); err != nil {
				return err
			}
			if r.settled {
				return nil // this answer ended or stopped it. If something else has stopped it, the steps count all the same
			}
			if r.Lost && a.alone(i, q.seq) { // this may be the one that an earlier request did
				if err := t.exec(`UPDATE steps SET detail = json_set(detail, '$.lost', json('true')) WHERE run = ? AND id = ? AND state = 'open' AND began = 0`, r.ID, x.ID); err != nil {
					return err
				}
			}
		}
		if err := t.hear(r, steps); err != nil || r.settled {
			return err
		}
		if steps == r.Steps && seq == r.Seq && q.seq == r.Seq {
			var open int
			if err := t.QueryRowContext(t.ctx, `SELECT count(*) FROM steps WHERE run = ? AND state = 'open'`, r.ID).Scan(&open); err != nil {
				return err
			}
			if open == 0 {
				return t.tried(r, q, &Error{Name: "WorkflowError", Code: "no_progress", Message: "the app answered that the run goes on, and named no step. Update the Workflows SDK in the app"}, 0)
			}
		}
		r.Seen, r.Attempt, r.Announce, r.Error, r.Lost = q.seq, 0, false, sql.NullString{}, false
		return t.save(r)
	case 404:
		have := make([]string, 0, len(a.Workflows))
		for _, d := range a.Workflows {
			have = append(have, "`"+Excerpt([]byte(d.Name), 100)+"`")
		}
		s := "It has none."
		if len(have) > 0 {
			s = "It has " + strings.Join(have, ", ") + "."
		}
		r.release(q)
		return t.stop(r, fmt.Sprintf("The running version of the app has no workflow named `%s`. %s Deploy a version that has it, then continue this run.", r.Name, s))
	case 400:
		msg := "It gave no reason."
		if a.Error != nil {
			msg = a.Error.Message
		}
		r.release(q)
		return t.stop(r, "The app did not understand Kild's request: "+msg+" Use a version of the Workflows SDK and of Kild that belong together, then continue this run.")
	case 409:
		if a.Mismatch == nil {
			a.Mismatch = &Mismatch{Was: "?"}
		}
		r.release(q)
		return t.stop(r, upper(a.Mismatch.String())+". "+mismatchHelp)
	}
	e := a.Error
	if e == nil {
		e = &Error{Message: fmt.Sprintf("the app answered with status %d and gave no reason", a.Status)}
	}
	if a.Status == 422 {
		return t.fail(r, e)
	}
	return t.tried(r, q, e, a.RetryAfterMs)
}

// release: the request bound the run to its deployment, and the answer says that nothing of the run was done there.
func (r *run) release(q sent) {
	if q.bound {
		r.Deployment = ""
	}
}

// ran keeps what the app did for a request that does not count any more, because the run ended or was
// moved meanwhile: the step it did right away. Whoever goes on with the run does not do it again.
func (t *tx) ran(r *run, q sent, a *Answer) error {
	max := t.u.limits().maxResult
	for i := range a.Steps {
		x := &a.Steps[i]
		if x.Kind == KindRun && x.State == StepFailed && !r.over() {
			r.Lost = true // it may have done half of it
		}
		if x.Kind != KindRun || x.State != StepDone || len(x.Result) > max || x.check(max) != nil {
			continue
		}
		if !r.over() {
			if err := t.ask(r, q, x); err != nil {
				return err
			}
			continue
		}
		if _, err := getStep(t.ctx, t, `run = ? AND id = ?`, r.ID, x.ID); !errors.Is(err, sql.ErrNoRows) {
			return err // it is there already
		}
		r.Steps++
		s := &step{Run: r.ID, Pos: r.Steps, ID: x.ID, Kind: x.Kind, State: StepSkipped, Base: x.base(q.seq), Asked: q.at, Began: q.at, Ended: t.now, Result: x.Result, Late: true}
		s.Retries, s.Timeout = t.u.tries(t.ctx, t, r, x)
		if err := t.insertStep(s); err != nil {
			return err
		}
		t.markLate(r, s)
	}
	return t.save(r)
}

// tried counts a failed try of the function itself.
func (t *tx) tried(r *run, q sent, e *Error, after int64) error {
	retries, _ := t.u.tries(t.ctx, t, r, nil)
	if r.Attempt++; r.Attempt > retries {
		e.shorten(SetMaxError.Get(t.u.e.o.Config, instance))
		return t.takeBack(r, Failed, "", e)
	}
	e.shorten(SetMaxError.Get(t.u.e.o.Config, instance))
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	r.Error = sql.NullString{String: string(b), Valid: true}
	r.Announce, r.Due = true, t.now+t.u.limits().wait(r.Attempt, after)
	r.release(q)
	return t.save(r)
}

// answeredStep applies the answer to a request for one step.
func (t *tx) answeredStep(r *run, pos int, q sent, a *Answer) error {
	s, err := getStep(t.ctx, t, `run = ? AND pos = ?`, r.ID, pos)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // taken back meanwhile
	}
	if err != nil {
		return err
	}
	var x *Asked
	for i := range a.Steps {
		if a.Steps[i].ID == s.ID {
			x = &a.Steps[i]
		}
	}
	if s.Asked != q.asked {
		return nil
	}
	if s.State == StepSkipped && x != nil && x.State == StepDone && len(x.Result) <= t.u.limits().maxResult {
		// It finished after the end of the run. The run stays as it is; if someone retries it, the step is not repeated.
		s.Late, s.Ended, s.Result = true, t.now, x.Result
		if s.Began == 0 {
			s.Began = q.at
		}
		t.changed[r.ID] = struct{}{}
		t.markLate(r, s)
		if err := t.updateStep(s); err != nil || r.back() == nil {
			return err
		}
		r.Bytes += int64(len(x.Result)) // a run that is being undone is not over, and undoes this step too
		return t.undoNext(r)
	}
	if s.State != StepOpen || r.over() {
		return nil
	}
	switch {
	case a.Status == 409, a.Status == 404, a.Status == 400:
		return t.answered(r, q, a) // stops the run
	case x == nil || x.State != StepDone && x.State != StepFailed:
		e := a.Error
		if e == nil {
			e = &Error{Name: "WorkflowError", Code: "no_progress", Message: "the app was asked for this step and answered with something else. Update the Workflows SDK in the app"}
		}
		x = &Asked{ID: s.ID, Kind: s.Kind, State: StepFailed, Error: e, Final: a.Status == 422, RetryAfterMs: a.RetryAfterMs}
	}
	if err := t.worked(r, s, q, x); err != nil {
		return err
	}
	if r.settled {
		return nil // too large with this result
	}
	if r.back() != nil {
		return t.undoNext(r)
	}
	return t.save(r) // also if it was moved meanwhile: what the step did counts
}

// ---- ends ----

func (t *tx) fail(r *run, e *Error) error {
	if r.back() != nil {
		return nil // it has failed already
	}
	e.shorten(SetMaxError.Get(t.u.e.o.Config, instance))
	return t.takeBack(r, Failed, "", e)
}

// end ends a run without undoing anything (takeBack), and tells the run that waits for it.
func (t *tx) end(r *run, st Status, reason string, e *Error) error {
	if r.over() {
		return nil
	}
	if r.back() != nil {
		return t.undone(r, reason, true)
	}
	r.settled = true
	r.Status, r.Reason, r.Ended, r.Error = st, reason, sql.NullInt64{Int64: t.now, Valid: true}, sql.NullString{}
	if e != nil {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		r.Error = sql.NullString{String: string(b), Valid: true}
	}
	r.Told = st != Failed
	parent, s, err := t.waiter(r)
	if err != nil {
		return err
	}
	if parent != nil {
		r.Told = true // the run that waits for it has the error now
	}
	calls, err := getSteps(t.ctx, t, `run = ? AND state = 'open' AND kind = 'call'`, r.ID)
	if err != nil {
		return err
	}
	if err := t.markSkipped(r); err != nil {
		return err
	}
	if err := t.exec(`UPDATE steps SET state = CASE WHEN kind = 'undo' AND error IS NOT NULL THEN 'failed' ELSE 'skipped' END, due = NULL, ended = ? WHERE run = ? AND state = 'open'`, t.now, r.ID); err != nil {
		return err
	}
	if m := t.mark(r, RunEnded, t.now, e); m != nil {
		if m.Slept, err = t.slept(r.ID); err != nil {
			return err
		}
	}
	if err := t.save(r); err != nil {
		return err
	}
	if parent != nil {
		state, result := StepDone, r.Result
		if st != Done {
			state, result, e = StepFailed, nil, r.failure(e)
			e.shorten(SetMaxError.Get(t.u.e.o.Config, instance))
		}
		if err := t.finish(parent, s, state, result, e); err != nil {
			return err
		}
		if parent.back() != nil {
			if err := t.undoNext(parent); err != nil {
				return err
			}
		} else if !parent.settled { // it may have grown over its limit with this result
			if err := t.save(parent); err != nil {
				return err
			}
		}
	}
	if st == Cancelled {
		for _, c := range calls {
			child, err := t.run(c.Detail.Run)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err := t.end(child, Cancelled, "the run that waited for it was cancelled", nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// failure is what the run that waits for r gets when r ended without a result. e is r's own error.
func (r *run) failure(e *Error) *Error {
	if e == nil {
		e = &Error{Message: strings.TrimSuffix("the run was cancelled: "+r.Reason, ": ")}
	}
	return &Error{Name: "WorkflowFailed", Code: string(r.Status), Message: fmt.Sprintf("workflow `%s` (%s): %s", r.Name, r.ID, e.Error()), Stack: e.Stack}
}

// waiter is the run that waits for the end of r, with its step, or nil.
func (t *tx) waiter(r *run) (*run, *step, error) {
	if r.Parent == "" {
		return nil, nil, nil
	}
	s, err := getStep(t.ctx, t, `run = ? AND pos = ? AND kind = 'call' AND state = 'open'`, r.Parent, r.ParentPos)
	if errors.Is(err, sql.ErrNoRows) || err == nil && s.Detail.Run != r.ID {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	p, err := t.run(r.Parent)
	if err != nil {
		return nil, nil, err
	}
	return p, s, nil
}

// stop halts a run that cannot go on until a person decides.
func (t *tx) stop(r *run, reason string) error {
	r.settled = true
	r.Status, r.Reason, r.Told = Stopped, reason, false
	return t.save(r) // steps that still run may finish, their results are kept
}

// ---- times ----

// ahead reports whether something here was stored or planned while the clock was ahead of now.
func ahead(ctx context.Context, q projdb.Querier, now int64) (bool, error) {
	var last int64
	if err := q.QueryRowContext(ctx, `SELECT max((SELECT coalesce(max(updated), 0) FROM runs WHERE ended IS NULL), (SELECT coalesce(max(ended), 0) FROM runs WHERE ended IS NOT NULL), (SELECT coalesce(max(at), 0) FROM events))`).
		Scan(&last); err != nil || last > now+minute {
		return true, err
	}
	l, err := schedules(ctx, q)
	return slices.ContainsFunc(l, func(x planned) bool { return x.early(now).Valid }), err
}

// setBack repairs what was stored and planned while the clock was ahead. A retry
// comes now, a sleep begins again, a schedule finds its next time.
func (t *tx) setBack() error {
	for _, q := range []string{
		`UPDATE steps SET due = ?1 + json_extract(detail, '$.for'), detail = json_set(detail, '$.until', ?1 + json_extract(detail, '$.for')), asked = ?1
		  WHERE state = 'open' AND asked > ?1 AND coalesce(json_extract(detail, '$.for'), 0) > 0`,
		`UPDATE steps SET due = ?1 WHERE state = 'open' AND kind IN ('run', 'undo') AND due > ?1`,
		`UPDATE runs SET due = min(due, ?1), updated = min(updated, ?1) WHERE ended IS NULL AND max(due, updated) > ?1`,
		`UPDATE runs SET updated = min(updated, ?1), ended = ?1 WHERE ended > ?1`,
		`UPDATE events SET at = ?1 WHERE at > ?1`,
		`UPDATE lines SET at = ?1 WHERE at > ?1`,
		`UPDATE todo SET due = CASE pos WHEN 0 THEN (SELECT due FROM runs WHERE id = todo.run) ELSE (SELECT due FROM steps s WHERE s.run = todo.run AND s.pos = todo.pos) END WHERE due > ?1`,
	} {
		if err := t.exec(q, t.now); err != nil {
			return err
		}
	}
	return t.replan(false)
}

// planned is a schedule with its next time.
type planned struct {
	service, name, cron, tz, run string
	next                         sql.NullInt64
}

func schedules(ctx context.Context, q projdb.Querier) (l []planned, err error) {
	rows, err := q.QueryContext(ctx, `SELECT service, name, cron, tz, run, next FROM triggers WHERE cron <> ''`)
	err = each(rows, err, func() error {
		var x planned
		err := rows.Scan(&x.service, &x.name, &x.cron, &x.tz, &x.run, &x.next)
		l = append(l, x)
		return err
	})
	return l, err
}

// after is its next time from now on. Not valid: never.
func (x *planned) after(now int64) sql.NullInt64 {
	sc, err := schedule(x.cron, x.tz)
	if err != nil {
		return sql.NullInt64{} // it was valid when it was stored; the page shows it without a next time
	}
	return sc.after(now)
}

// early is its next time if it is planned for a later one: then the clock was ahead. One that is late stays due.
func (x *planned) early(now int64) sql.NullInt64 {
	if n := x.after(now); n.Valid && (!x.next.Valid || x.next.Int64 > n.Int64) {
		return n
	}
	return sql.NullInt64{}
}

// replan gives schedules their next time from now on: all of them, or those that would come too late.
func (t *tx) replan(all bool) error {
	l, err := schedules(t.ctx, t)
	if err != nil {
		return err
	}
	for _, x := range l {
		next := x.early(t.now)
		if all {
			next = x.after(t.now)
		}
		if next.Valid {
			if err := t.exec(`UPDATE triggers SET next = ? WHERE service = ? AND name = ? AND cron = ? AND tz = ?`, next, x.service, x.name, x.cron, x.tz); err != nil {
				return err
			}
		}
	}
	return nil
}

// wait is how long until the next try, at least what the app asked for.
func (l *limits) wait(attempt int, after int64) int64 {
	d := l.backoff
	for i := 1; i < attempt && d < l.backoffMax; i++ {
		d *= 2
	}
	ms := min(d, l.backoffMax).Milliseconds()
	// Between three quarters and all of it: failed steps do not come back together.
	ms = ms*3/4 + rand.Int64N(ms/4+1)
	return min(max(ms, after), max(l.maxSleep.Milliseconds(), ms))
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type timetable struct {
	cron.Schedule
	loc *time.Location
}

func (s timetable) after(ms int64) sql.NullInt64 {
	n := s.Next(time.UnixMilli(ms).In(s.loc))
	return sql.NullInt64{Int64: n.UnixMilli(), Valid: !n.IsZero()} // never again, like 30 February
}

// schedule reads a cron expression in a time zone, UTC without one.
func schedule(expr, tz string) (timetable, error) {
	sc, err := cronParser.Parse(strings.TrimSpace(expr))
	if err != nil {
		return timetable{}, fmt.Errorf("the schedule %q is not valid (%v). Use five fields (minute hour day month weekday), like \"*/5 * * * *\" for every five minutes, or @hourly or @daily", Excerpt([]byte(expr), 100), err)
	}
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "Local" {
		return timetable{}, fmt.Errorf("the time zone %q of the schedule %q is not known. Use a name like Europe/Berlin", Excerpt([]byte(tz), 60), Excerpt([]byte(expr), 100))
	}
	return timetable{sc, loc}, nil
}

func upper(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 || r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}
