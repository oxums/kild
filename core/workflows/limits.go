package workflows

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/oxums/kild/core/projdb"
)

// Limits (D382). How many runs of a workflow are worked on at once, and how many begin in a time, for each value
// of something in the event: for each customer.
//
// A run has a place while its app has something to do for it. It gives the place back while it sleeps, waits for
// something else or for its next try, and gets in line again after that. So a run that waits for another one of the
// same limit never blocks it, and a thousand sleeping runs block nobody
// (https://www.inngest.com/docs/guides/concurrency, https://trigger.dev/docs/queue-concurrency).
//
// Who has a place, who is in line and what is left of a rate are in the file. They change in the transaction that
// changes the run, and whoever gives a place back hands it on before that transaction ends (serve). So the count is
// exact, and after a start everybody is where they were.
//
// In the line keys take turns: each run gets a round when it gets in line, one later than the last one of its key,
// and the lowest round goes first. Five thousand runs of one customer are in five thousand rounds, and the first
// one of another customer is in the next (https://docs.hatchet.run/home/concurrency).

// WorkflowLimit is how many runs are worked on at once.
type WorkflowLimit struct {
	AtOnce   int    `json:"atOnce,omitempty" doc:"Runs at once, for each value of per."`
	Total    int    `json:"total,omitempty" doc:"Runs at once over all values of per. They take turns."`
	Per      string `json:"per,omitempty" doc:"What is counted apart, such as event.data.customer. Empty: all runs together."`
	WhenFull string `json:"whenFull,omitempty" enum:"wait,replace,drop" doc:"wait: the new run waits for its turn. replace: the oldest one is cancelled for it. drop: the new one is cancelled."`
}

// WorkflowRate is how many runs begin in a time.
type WorkflowRate struct {
	Starts   int    `json:"starts" doc:"Runs that may begin in this time. Unused ones are for later, up to this many."`
	EveryMs  int64  `json:"everyMs"`
	Per      string `json:"per,omitempty" doc:"What is counted apart, such as event.data.customer. Empty: all runs together."`
	WhenFull string `json:"whenFull,omitempty" enum:"wait,drop" doc:"wait: the new run waits for its turn. drop: it is cancelled."`
}

// What happens to a new run when the limit is reached.
const (
	FullWait    = "wait"
	FullReplace = "replace"
	FullDrop    = "drop"
)

// NoKey is the value of per for events that do not have it. They are counted together.
const NoKey = "(none)"

// rules are the limits of a workflow, as the version that serves has them. They hold for its runs in all versions.
type rules struct {
	Limit *WorkflowLimit `json:"limit,omitempty"`
	Rate  *WorkflowRate  `json:"rate,omitempty"`
}

var perOK = regexp.MustCompile(`^event\.(name|match|data(\.[\pL\pN_$-]{1,100}){0,10})$`)

func (r *rules) check(name string) error {
	per := func(what, s string) error {
		if s != "" && !perOK.MatchString(s) {
			return fmt.Errorf("the %s of workflow `%s` is per %q. Write where the value is in the event, like event.data.customer", what, name, Excerpt([]byte(s), 100))
		}
		return nil
	}
	if l := r.Limit; l != nil {
		switch {
		case l.AtOnce < 0 || l.Total < 0 || l.AtOnce == 0 && l.Total == 0 || max(l.AtOnce, l.Total) > 1_000_000:
			return fmt.Errorf("the limit of workflow `%s` needs atOnce or total, a whole number from 1 to 1000000", name)
		case l.WhenFull != "" && l.WhenFull != FullWait && l.WhenFull != FullReplace && l.WhenFull != FullDrop:
			return fmt.Errorf("whenFull in the limit of workflow `%s` is %q, and can be wait, replace or drop", name, Excerpt([]byte(l.WhenFull), 40))
		case l.Total > 0 && l.waits() == nil:
			return fmt.Errorf("the limit of workflow `%s` has a total, which only goes with whenFull: wait", name)
		}
		if err := per("limit", l.Per); err != nil {
			return err
		}
	}
	if l := r.Rate; l != nil {
		switch {
		case l.Starts < 1 || l.Starts > 1_000_000:
			return fmt.Errorf("the rate of workflow `%s` needs starts, a whole number from 1 to 1000000", name)
		case l.EveryMs < second || l.EveryMs > 30*day:
			return fmt.Errorf("the rate of workflow `%s` is for a time from 1 second to 30 days (every)", name)
		case l.WhenFull != "" && l.WhenFull != FullWait && l.WhenFull != FullDrop:
			return fmt.Errorf("whenFull in the rate of workflow `%s` is %q, and can be wait or drop", name, Excerpt([]byte(l.WhenFull), 40))
		}
		return per("rate", l.Per)
	}
	return nil
}

// waits is the limit if runs wait for it, else nil.
func (l *WorkflowLimit) waits() *WorkflowLimit {
	if l == nil || l.WhenFull != "" && l.WhenFull != FullWait {
		return nil
	}
	return l
}

func (r *WorkflowRate) waits() *WorkflowRate {
	if r == nil || r.WhenFull == FullDrop {
		return nil
	}
	return r
}

func (r *rules) text() string {
	if r.Limit == nil && r.Rate == nil {
		return ""
	}
	b, _ := json.Marshal(r) // of numbers and strings
	return string(b)
}

func readRules(s string) (*rules, error) {
	if s == "" {
		return nil, nil
	}
	var r rules
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return nil, fmt.Errorf("the limits of the workflow: %w", err)
	}
	return &r, nil
}

func (l *WorkflowLimit) String() string {
	return fmt.Sprintf("%d at once%s", cmp.Or(l.AtOnce, l.Total), perText(l.Per))
}

func (r *WorkflowRate) String() string {
	return fmt.Sprintf("%d every %s%s", r.Starts, time.Duration(r.EveryMs)*time.Millisecond, perText(r.Per))
}

func perText(per string) string {
	if per == "" {
		return ""
	}
	return " per " + per
}

// keyOf is the value of per in an event. Whatever is no text, number, true or false counts as missing.
func keyOf(per string, ev *Event) string {
	var v json.RawMessage
	switch at, rest, _ := strings.Cut(strings.TrimPrefix(per, "event."), "."); {
	case per == "":
		return ""
	case at == "name":
		return ev.Name
	case at == "match":
		return cmp.Or(short(ev.Match), NoKey)
	default:
		v = bytes.TrimSpace(ev.Data)
		for rest != "" {
			at, rest, _ = strings.Cut(rest, ".")
			var in map[string]json.RawMessage
			if json.Unmarshal(v, &in) != nil {
				return NoKey
			}
			v = in[at]
		}
	}
	var s string
	switch {
	case len(v) == 0 || v[0] == '{' || v[0] == '[' || v[0] == 'n':
		return NoKey
	case v[0] != '"':
		return short(string(v))
	case json.Unmarshal(v, &s) != nil:
		return NoKey
	}
	return cmp.Or(short(s), NoKey)
}

// short keeps a key that is no name but a whole text small, and apart from others that begin the same.
func short(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 200 {
		return s
	}
	return s[:cut(s, 180)] + "…" + spanHash(s, 8)
}

func (t *tx) rules(service, name string) (*rules, error) {
	var text string
	err := t.QueryRowContext(t.ctx, `SELECT limits FROM definitions WHERE service = ? AND name = ?`, service, name).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readRules(text)
}

// ---- in line ----

// Where a run with limits is.
const (
	turnHas   = "has"   // it has a place
	turnWaits = "waits" // for its turn
	turnRests = "rests" // it needs none: it sleeps, waits for something else or is paused
)

type turn struct {
	key, rate string // the values of per
	state     string
	fresh     bool // it has not begun, so the rate counts it
	at        int64
}

// line finds out whether a run may go on: free is false while it has to do without a place. goes: it is neither paused
// nor stopped. If it has limits, asks says whether it has something for its app, now or later, and does not wait for its turn.
func (t *tx) line(r *run, goes bool) (free, limited, asks bool, err error) {
	var text string
	var x turn
	var key, rate, state sql.NullString
	var fresh sql.NullBool
	var since sql.NullInt64
	if err := t.QueryRowContext(t.ctx, `SELECT coalesce(d.limits, ''), t.key, t.rate, t.state, t.fresh, t.at FROM (SELECT 1)
	    LEFT JOIN definitions d ON d.service = ? AND d.name = ? LEFT JOIN turns t ON t.run = ?`, r.Service, r.Name, r.ID).Scan(&text, &key, &rate, &state, &fresh, &since); err != nil {
		return false, true, false, err
	}
	if text == "" {
		if state.Valid { // it had limits, and a new version has none
			err = t.exec(`DELETE FROM turns WHERE run = ?`, r.ID)
		}
		return true, false, false, err
	}
	lim, err := readRules(text)
	if err != nil {
		return false, true, false, err
	}
	var now bool
	if err := t.QueryRowContext(t.ctx, `SELECT coalesce(max(due <= ?), 0), count(*) > 0 FROM (
	    SELECT due FROM steps WHERE run = ? AND state = 'open' AND kind IN ('run', 'undo') AND due IS NOT NULL AND ?
	    UNION ALL SELECT ? WHERE ?)`, t.now, r.ID, r.Seen >= 0 || r.back() != nil, r.Due, r.looks()).Scan(&now, &asks); err != nil {
		return false, true, false, err
	}
	now, asks = now && goes, asks && goes
	if x = (turn{key.String, rate.String, state.String, fresh.Bool, since.Int64}); !state.Valid {
		var ev Event
		if err := json.Unmarshal([]byte(r.Event), &ev); err != nil {
			return false, true, false, err
		}
		x = turn{state: turnRests, fresh: r.Began == 0}
		if lim.Limit != nil {
			x.key = keyOf(lim.Limit.Per, &ev)
		}
		if lim.Rate != nil {
			x.rate = keyOf(lim.Rate.Per, &ev)
		}
		// One that goes on already when a new version brings the limit counts from now on, and does not wait.
		if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM todo WHERE run = ? AND lane <> '')`, r.ID).Scan(&free); err != nil {
			return false, true, false, err
		}
		if free {
			x.state, x.fresh = turnHas, false
		}
		if err := t.exec(`INSERT INTO turns (run, service, name, key, rate, state, fresh, round, at) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`,
			r.ID, r.Service, r.Name, x.key, x.rate, x.state, x.fresh, t.now); err != nil {
			return false, true, false, err
		}
	}
	was := x.state
	switch {
	case !now:
		x.state = turnRests
	case was == turnHas:
	case lim.Limit.waits() == nil && (lim.Rate.waits() == nil || !x.fresh):
		x.state, x.fresh = turnHas, false
	case was != turnWaits:
		x.state, x.at = turnWaits, t.now
	}
	if was == turnHas && x.state != was || was != turnWaits && x.state == turnWaits {
		t.toServe(r.Service, r.Name)
	}
	if x.state == was {
		return was == turnHas, true, asks && was != turnWaits, nil
	}
	round := int64(0)
	if x.state == turnWaits {
		// The round after the last one of its key, also if that has its place already, and not before the one that is on. Runs that have begun have rounds
		// of their own, so that they end before new ones of their key begin.
		if err := t.QueryRowContext(t.ctx, `SELECT max(
		    coalesce((SELECT max(round) + 1 FROM turns WHERE service = ?1 AND name = ?2 AND key = ?3 AND (state = 'has' OR state = 'waits' AND fresh = ?4)), 1),
		    coalesce((SELECT max(round) FROM turns WHERE service = ?1 AND name = ?2 AND state = 'has'), (SELECT min(round) FROM turns WHERE service = ?1 AND name = ?2 AND state = 'waits'), 1))`,
			r.Service, r.Name, x.key, x.fresh).Scan(&round); err != nil {
			return false, true, false, err
		}
	}
	return x.state == turnHas, true, asks && x.state != turnWaits, t.exec(`UPDATE turns SET state = ?, fresh = ?, round = ?, at = ? WHERE run = ?`, x.state, x.fresh, round, x.at, r.ID)
}

// leave takes a run out of the line for good.
func (t *tx) leave(run string) error {
	var service, name string
	err := t.QueryRowContext(t.ctx, `DELETE FROM turns WHERE run = ? RETURNING service, name`, run).Scan(&service, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	t.toServe(service, name)
	return err
}

// toServe: somebody may get a turn in this workflow before the transaction ends.
func (t *tx) toServe(service, name string) {
	if t.lines == nil {
		t.lines = map[[2]string]struct{}{}
	}
	t.lines[[2]string{service, name}] = struct{}{}
}

// toServeAll is toServe for every workflow of a service in which somebody waits.
func (t *tx) toServeAll(service string) error {
	rows, err := t.QueryContext(t.ctx, `SELECT DISTINCT name FROM turns WHERE service = ? AND state = 'waits'`, service)
	return each(rows, err, func() error {
		var name string
		err := rows.Scan(&name)
		t.toServe(service, name)
		return err
	})
}

func (t *tx) serveAll() error {
	for len(t.lines) > 0 {
		for l := range t.lines {
			delete(t.lines, l)
			if err := t.serve(l[0], l[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

// turnBatch is how many runs get their turn in one transaction.
var turnBatch = 500

// serve gives the free places of a workflow to whoever is next.
//
// shortcut: it goes through the line until the places are gone, and past everybody whose key is full. That is up to
// workflows.limit.max_waiting rows of an index each time, some milliseconds. Keep the head of each key when lines get longer.
func (t *tx) serve(service, name string) error {
	lim, err := t.rules(service, name)
	if err != nil {
		return err
	}
	var limit WorkflowLimit
	var rate WorkflowRate
	if lim != nil {
		if l := lim.Limit.waits(); l != nil {
			limit = *l
		}
		if r := lim.Rate.waits(); r != nil {
			rate = *r
		}
	}
	held, all := map[string]int{}, 0
	key := func(per, k string) string { // as it is counted now: a new version may have dropped per
		if per == "" {
			return ""
		}
		return k
	}
	if limit.AtOnce > 0 || limit.Total > 0 {
		rows, err := t.QueryContext(t.ctx, `SELECT key, count(*) FROM turns WHERE service = ? AND name = ? AND state = 'has' GROUP BY key`, service, name)
		if err := each(rows, err, func() error {
			var k string
			var n int
			err := rows.Scan(&k, &n)
			held[key(limit.Per, k)] += n
			all += n
			return err
		}); err != nil {
			return err
		}
	}
	q, args := `SELECT run, key, rate, fresh, at, 0 FROM turns WHERE service = ? AND name = ? AND state = 'waits' ORDER BY round, fresh, at, run`, []any{service, name}
	if rate.Starts > 0 {
		q = `SELECT run, t.key, rate, fresh, at, coalesce(b.tat, 0) FROM turns t LEFT JOIN buckets b ON b.service = t.service AND b.name = t.name AND b.key = CASE WHEN ? THEN '' ELSE t.rate END
		  WHERE t.service = ? AND t.name = ? AND state = 'waits' ORDER BY round, fresh, at, run`
		args = append([]any{rate.Per == ""}, args...)
	}
	type next struct {
		run string
		at  int64
	}
	var served []next
	var later sql.NullInt64
	full := errors.New("no place is left")
	tats := map[string]int64{}
	took := map[string]bool{}
	rows, err := t.QueryContext(t.ctx, q, args...)
	if err := each(rows, err, func() error {
		var id, k, rk string
		var fresh bool
		var at, tat int64
		if err := rows.Scan(&id, &k, &rk, &fresh, &at, &tat); err != nil {
			return err
		}
		if limit.Total > 0 && all >= limit.Total {
			return full
		}
		if len(served) >= turnBatch {
			later = sql.NullInt64{Int64: t.now, Valid: true}
			return full
		}
		k, rk = key(limit.Per, k), key(rate.Per, rk)
		if limit.AtOnce > 0 && held[k] >= limit.AtOnce {
			if limit.Per == "" {
				return full
			}
			return nil
		}
		if rate.Starts > 0 && fresh {
			if _, ok := tats[rk]; !ok {
				tats[rk] = tat
			}
			n, wait := rate.take(tats[rk], t.now)
			if wait > 0 {
				if n < tats[rk] { // it was too far ahead: from now on it is not
					tats[rk], took[rk] = n, true
				}
				if ms := t.now + wait; !later.Valid || ms < later.Int64 {
					later = sql.NullInt64{Int64: ms, Valid: true}
				}
				return nil
			}
			tats[rk], took[rk] = n, true
		}
		held[k]++
		all++
		served = append(served, next{id, at})
		return nil
	}); err != nil && !errors.Is(err, full) {
		return err
	}
	for k := range took {
		if err := t.fill(service, name, k, tats[k]); err != nil {
			return err
		}
	}
	for _, x := range served {
		if err := t.exec(`UPDATE turns SET state = 'has', fresh = 0, at = ? WHERE run = ?`, t.now, x.run); err != nil {
			return err
		}
		if err := t.try(x.run, func() error {
			r, err := t.run(x.run)
			if err != nil {
				return err
			}
			if r.Attempt == 0 && r.Seen < r.Seq {
				r.Due = t.now // it goes behind those of its service that have had their turn before
			}
			t.markTurn(r, x.at)
			return t.save(r)
		}); err != nil {
			return err
		}
	}
	if !later.Valid {
		return t.exec(`DELETE FROM lines WHERE service = ? AND name = ?`, service, name)
	}
	return t.exec(`INSERT INTO lines (service, name, at) VALUES (?, ?, ?) ON CONFLICT (service, name) DO UPDATE SET at = excluded.at`, service, name, later.Int64)
}

// serveDue is for lines in which nobody gave a place back, and a rate lets somebody begin.
func (u *unit) serveDue() error {
	return u.write(func(t *tx) error {
		if held, err := t.paused(); held || err != nil {
			return err
		}
		rows, err := t.QueryContext(t.ctx, `SELECT service, name FROM lines WHERE at <= ? ORDER BY at LIMIT 100`, t.now)
		return each(rows, err, func() error {
			var service, name string
			err := rows.Scan(&service, &name)
			t.toServe(service, name)
			return err
		})
	})
}

// ---- over time ----

// take counts one start. tat is when the bucket is full again (µs), and it is what is kept of it. wait is how long
// until there is one (ms), 0 if it was taken. This is the cell rate algorithm: starts at once, then evenly.
func (r *WorkflowRate) take(tat, now int64) (next, wait int64) {
	us, all := now*1000, r.EveryMs*1000
	one := max(all/int64(r.Starts), 1)
	tat = max(min(tat, us+all), us) // later than that only when the clock was ahead, or the rate was another one
	if over := tat + one - all - us; over > 0 {
		return tat, (over + 999) / 1000
	}
	return tat + one, 0
}

func (t *tx) fill(service, name, key string, tat int64) error {
	if err := t.exec(`INSERT INTO buckets (service, name, key, tat) VALUES (?, ?, ?, ?) ON CONFLICT (service, name, key) DO UPDATE SET tat = excluded.tat`, service, name, key, tat); err != nil {
		return err
	}
	return t.exec(`DELETE FROM buckets WHERE (service, name, key) IN (SELECT service, name, key FROM buckets WHERE tat <= ? ORDER BY tat LIMIT 10)`, t.now*1000)
}

// ---- when it is full ----

// admit is asked before a new run is stored. no is the reason why it ends at once; old are the runs that have to make room.
func (t *tx) admit(b *begin) (no string, old []string, err error) {
	lim, err := t.rules(b.Service, b.Name)
	if lim == nil || err != nil {
		return "", nil, err
	}
	l, r := lim.Limit, lim.Rate
	if (l.waits() != nil || r.waits() != nil) && !b.Goes { // what a running run asks for goes on all the same, as in room
		most := t.u.limits().maxWaiting
		var n int
		if err := t.QueryRowContext(t.ctx, `SELECT count(*) FROM turns WHERE service = ? AND name = ? AND state = 'waits'`, b.Service, b.Name).Scan(&n); err != nil {
			return "", nil, err
		}
		if n >= most {
			return "", nil, refuse("line_full", "%d runs of workflow `%s` wait for their turn already, and that is the most (workflows.limit.max_waiting). Try again later, raise its limit in the code, or cancel runs nobody needs", n, b.Name)
		}
	}
	if l != nil && l.waits() == nil {
		// Here a run counts from its start to its end, also while it sleeps: a new one is in its place, or is not there.
		states, left := `('running', 'waiting')`, ``
		if l.WhenFull == FullReplace {
			states, left = `('running', 'waiting', 'paused', 'stopped')`, ` AND r.undo = ''` // one that is being undone ends by itself, and not in the middle of it
		}
		k := keyOf(l.Per, &b.Event)
		rows, err := t.QueryContext(t.ctx, `SELECT t.run FROM turns t JOIN runs r ON r.id = t.run WHERE t.service = ? AND t.name = ? AND t.key = ? AND r.status IN `+states+left+` ORDER BY t.run DESC`, b.Service, b.Name, k)
		if err := each(rows, err, func() error {
			var id string
			err := rows.Scan(&id)
			old = append(old, id)
			return err
		}); err != nil {
			return "", nil, err
		}
		if len(old) < l.AtOnce {
			old = nil
		} else if old = old[l.AtOnce-1:]; l.WhenFull == FullDrop {
			return "by its limit: " + l.String() + ofKey(l.Per, k), nil, nil
		}
	}
	if r != nil && r.waits() == nil {
		k := keyOf(r.Per, &b.Event)
		var tat int64
		if err := t.QueryRowContext(t.ctx, `SELECT coalesce((SELECT tat FROM buckets WHERE service = ? AND name = ? AND key = ?), 0)`, b.Service, b.Name, k).Scan(&tat); err != nil {
			return "", nil, err
		}
		next, wait := r.take(tat, t.now)
		if wait > 0 {
			return "by its rate: " + r.String() + ofKey(r.Per, k), nil, t.fill(b.Service, b.Name, k, next)
		}
		return "", old, t.fill(b.Service, b.Name, k, next)
	}
	return "", old, nil
}

func ofKey(per, key string) string {
	if per == "" {
		return ""
	}
	return " (" + Excerpt([]byte(key), 60) + ")"
}

// replace ends the runs that make room for a new one.
func (t *tx) replace(old []string, by *run) error {
	for _, id := range old {
		if err := t.try(id, func() error {
			r, err := t.run(id)
			if err != nil {
				return err
			}
			return t.end(r, Cancelled, "by its limit, for the newer run "+by.ID, nil)
		}); err != nil {
			return err
		}
	}
	return nil
}

// ---- who waits for whom ----

// What holds back a run that waits for its turn.
const (
	ByAtOnce = "atOnce"
	ByTotal  = "total"
	ByRate   = "rate"
)

// WorkflowTurn is why a run waits for its turn.
type WorkflowTurn struct {
	Key     string     `json:"key,omitempty" doc:"Its value of per. (none): the event does not have it."`
	Per     string     `json:"per,omitempty" doc:"Where that is in the event."`
	By      string     `json:"by,omitempty" enum:"atOnce,total,rate" doc:"What holds it back: the runs at once of its key, those of all keys, or the starts in a time. Empty: nothing, it is about to go on."`
	Most    int        `json:"most,omitempty" doc:"How many that allows."`
	EveryMs int64      `json:"everyMs,omitempty" doc:"rate: in this time."`
	Since   time.Time  `json:"since"`
	Before  int        `json:"before" doc:"Runs that are before it: of its key, or of all keys when those share the total."`
	Running []string   `json:"running" nullable:"false" doc:"Runs that have the places it waits for, at most 10."`
	NextAt  *time.Time `json:"nextAt,omitempty" doc:"rate: when the next one of its key may begin."`
}

// WorkflowLine is who waits for whom in a workflow with limits.
type WorkflowLine struct {
	Limit   *WorkflowLimit    `json:"limit,omitempty"`
	Rate    *WorkflowRate     `json:"rate,omitempty"`
	Running int               `json:"running" doc:"Runs that have a place."`
	Waiting int               `json:"waiting" doc:"Runs that wait for their turn."`
	Keys    []WorkflowLineKey `json:"keys" nullable:"false" doc:"By the value of per, those with the most waiting runs first. At most workflows.limit.keys_shown."`
	More    int               `json:"more" doc:"Values of per that are left out."`
}

// WorkflowLineKey are the runs with one value of per.
type WorkflowLineKey struct {
	Key     string     `json:"key" doc:"Empty: the limit counts all runs together. (none): their events do not have it."`
	Running int        `json:"running"`
	Waiting int        `json:"waiting"`
	By      string     `json:"by,omitempty" enum:"atOnce,total,rate" doc:"What holds back the next one."`
	Since   *time.Time `json:"since,omitempty" doc:"How long the first of them has waited."`
	NextAt  *time.Time `json:"nextAt,omitempty" doc:"rate: when the next one may begin."`
	Runs    []string   `json:"runs" nullable:"false" doc:"Runs that have a place, at most 10."`
}

// state says what holds back a key. have: places that are taken, of the key and of all.
func (r *rules) by(have, all int, fresh bool, tat, now int64) (by string, at *time.Time) {
	l, rate := r.Limit.waits(), r.Rate.waits()
	switch {
	case l != nil && l.AtOnce > 0 && have >= l.AtOnce:
		return ByAtOnce, nil
	case l != nil && l.Total > 0 && all >= l.Total:
		return ByTotal, nil
	case rate != nil && fresh:
		if _, wait := rate.take(tat, now); wait > 0 {
			return ByRate, maybe(now + wait)
		}
	}
	return "", nil
}

const shownHolders = 10

// Line says who waits for whom in a workflow of a service.
func (e *Engine) Line(ctx context.Context, project, env, service, name string) (*WorkflowLine, error) {
	out := &WorkflowLine{Keys: []WorkflowLineKey{}}
	u, now, most := e.have(project, env), e.o.Now().UnixMilli(), SetKeysShown.Get(e.o.Config, instance)
	err := u.read(ctx, func(q projdb.Querier) error {
		var text string
		if err := q.QueryRowContext(ctx, `SELECT limits FROM definitions WHERE service = ? AND name = ?`, service, name).Scan(&text); err != nil {
			return err
		}
		lim, err := readRules(text)
		if lim == nil || err != nil {
			return err
		}
		out.Limit, out.Rate = lim.Limit, lim.Rate
		col := "key"
		if lim.Limit == nil || lim.Limit.Per == "" && lim.Rate != nil && lim.Rate.Per != "" {
			col = "rate"
		}
		idx := map[string]int{}
		rows, err := q.QueryContext(ctx, `SELECT t.`+col+`, sum(state = 'has'), sum(state = 'waits'), min(CASE state WHEN 'waits' THEN at END), coalesce(max(state = 'waits' AND fresh), 0),
		    coalesce((SELECT tat FROM buckets b WHERE b.service = ?1 AND b.name = ?2 AND b.key = t.rate), 0), sum(sum(state = 'has')) OVER (), sum(sum(state = 'waits')) OVER (), count(*) OVER ()
		  FROM turns t WHERE service = ?1 AND name = ?2 AND state IN ('has', 'waits') GROUP BY 1 ORDER BY 3 DESC, 4, 1 LIMIT ?3`, service, name, most)
		if err := each(rows, err, func() error {
			k := WorkflowLineKey{Runs: []string{}}
			var since sql.NullInt64
			var fresh bool
			var tat int64
			var keys int
			if err := rows.Scan(&k.Key, &k.Running, &k.Waiting, &since, &fresh, &tat, &out.Running, &out.Waiting, &keys); err != nil {
				return err
			}
			if k.Since = maybe(since.Int64); k.Waiting > 0 {
				have := k.Running
				if lim.Limit != nil && lim.Limit.Per == "" {
					have = out.Running
				}
				k.By, k.NextAt = lim.by(have, out.Running, fresh, tat, now)
			}
			idx[k.Key], out.More = len(out.Keys), keys-len(out.Keys)-1
			out.Keys = append(out.Keys, k)
			return nil
		}); err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT `+col+`, run FROM turns WHERE service = ? AND name = ? AND state = 'has' ORDER BY at, run`, service, name)
		return each(rows, err, func() error {
			var k, id string
			err := rows.Scan(&k, &id)
			if i, ok := idx[k]; ok && len(out.Keys[i].Runs) < shownHolders {
				out.Keys[i].Runs = append(out.Keys[i].Runs, id)
			}
			return err
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: the service has no workflow named `%s` in this environment", ErrNotFound, Excerpt([]byte(name), 100))
	}
	return out, err
}

// turnView says why a run waits for its turn, or nil if it does not.
func turnView(ctx context.Context, q projdb.Querier, r *run, now int64) (*WorkflowTurn, error) {
	var text, key, rate string
	var fresh bool
	var round, since, tat int64
	err := q.QueryRowContext(ctx, `SELECT d.limits, t.key, t.rate, fresh, round, at, coalesce((SELECT tat FROM buckets b WHERE b.service = t.service AND b.name = t.name AND b.key = t.rate), 0)
	    FROM turns t JOIN definitions d ON d.service = t.service AND d.name = t.name WHERE t.run = ? AND t.state = 'waits'`, r.ID).Scan(&text, &key, &rate, &fresh, &round, &since, &tat)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lim, err := readRules(text)
	if lim == nil || err != nil {
		return nil, err
	}
	out := &WorkflowTurn{Since: at(since), Running: []string{}}
	var have, all int
	if err := q.QueryRowContext(ctx, `SELECT coalesce(sum(key = ?), 0), count(*) FROM turns WHERE service = ? AND name = ? AND state = 'has'`, key, r.Service, r.Name).Scan(&have, &all); err != nil {
		return nil, err
	}
	out.By, out.NextAt = lim.by(have, all, fresh, tat, now)
	where, arg := `key = ?`, key
	switch l := lim.Limit.waits(); {
	case out.By == ByRate:
		out.Key, out.Per, out.Most, out.EveryMs = rate, lim.Rate.Per, lim.Rate.Starts, lim.Rate.EveryMs
		where, arg = `rate = ?`, rate
	case l == nil:
	case out.By == ByTotal:
		out.Key, out.Per, out.Most = key, l.Per, l.Total
		where, arg = `? <> ''`, "all"
	default:
		out.Key, out.Per, out.Most = key, l.Per, l.AtOnce
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM turns WHERE service = ? AND name = ? AND state = 'waits' AND `+where+` AND (round, fresh, at, run) < (?, ?, ?, ?)`,
		r.Service, r.Name, arg, round, fresh, since, r.ID).Scan(&out.Before); err != nil || out.By == ByRate {
		return out, err
	}
	rows, err := q.QueryContext(ctx, `SELECT run FROM turns WHERE service = ? AND name = ? AND state = 'has' AND `+where+` ORDER BY at, run LIMIT ?`, r.Service, r.Name, arg, shownHolders)
	return out, each(rows, err, func() error {
		var id string
		err := rows.Scan(&id)
		out.Running = append(out.Running, id)
		return err
	})
}
