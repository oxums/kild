package workflows

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/oxums/kild/core/projdb"
)

// soon is when the loop tries again what the disk or a mistake has stopped.
const soon = 10 * time.Second

// loop does what is due in an environment. With nothing due it only looks at
// the clock from time to time, and leaves the file alone.
func (u *unit) loop() {
	defer u.e.wg.Done()
	t := time.NewTimer(0)
	defer t.Stop()
	defer u.e.places.leave(u)
	defer u.readQueues(nil)
	if u.e.o.DB.Exists(u.project, u.file) {
		if err := u.write(func(*tx) error { return nil }); err != nil { // before anything is asked: unheard
			u.trouble("opening the file", err) // the first write that works does it
		}
	}
	var next time.Time
	for poked := true; ; {
		select {
		case <-u.e.stopping:
			return
		case <-u.wake:
			poked = true
		case <-t.C:
		}
		if u.isGone() {
			return
		}
		now := u.e.o.Now().Round(0) // without Go's own clock, which nobody can set back
		back := now.UnixMilli() < u.last-minute
		if u.last = now.UnixMilli(); back {
			u.forgetTimes(now)
		}
		if poked || !next.IsZero() && !now.Before(next) || back {
			next, poked = u.safePass(now), false
			u.mu.Lock()
			u.passes++
			u.mu.Unlock()
		}
		d := SetLook.Get(u.e.o.Config, instance)
		if !next.IsZero() {
			d = min(max(next.Sub(u.e.o.Now().Round(0)), 0), d)
		}
		if u.e.o.speed > 0 {
			d = time.Duration(float64(d) / u.e.o.speed)
		}
		t.Reset(d)
	}
}

// safePass is pass, and leaves the queue for places unless it was refused one: whatever went wrong, nobody waits behind it.
func (u *unit) safePass(now time.Time) (next time.Time) {
	refused := false
	defer func() {
		if r := recover(); r != nil {
			u.e.o.Log.Error("planning workflows failed; it is tried again. This is a mistake in Kild, please report it", "project", u.project, "environment", u.env, "panic", r, "stack", string(debug.Stack()))
			next, refused = now.Add(time.Minute), false
		}
		if !refused {
			u.e.places.leave(u)
		}
	}()
	next, refused = u.pass(now)
	return next
}

type laneRow struct {
	name string // of the lane in memory
	due  int64
}

// what is what there is to do in an environment. Times are ms, not valid: never.
type what struct {
	lanes          []laneRow     // services that have something to do
	sleeps         sql.NullInt64 // the next end of a sleep, or of the time to wait for something
	times          sql.NullInt64 // the next time of a schedule
	lines          sql.NullInt64 // when a rate lets the next run begin
	old            sql.NullInt64 // when the oldest ended run or event is to be deleted
	queues         []string      // whose messages start workflows
	paused, untold bool
}

// remember takes the version of each service that ran last for the one that runs now, until the server
// says which one it is: so its runs share one limit from the start.
func (u *unit) remember(ctx context.Context, q projdb.Querier) error {
	u.mu.Lock()
	done := u.remembers
	u.mu.Unlock()
	if done {
		return nil
	}
	last := map[string]string{}
	rows, err := q.QueryContext(ctx, `SELECT service, deployment FROM apps`)
	if err := each(rows, err, func() error {
		var service, deployment string
		err := rows.Scan(&service, &deployment)
		last[service] = deployment
		return err
	}); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.remembers {
		maps.Copy(last, u.current)
		u.current, u.remembers = last, true
	}
	return nil
}

func (u *unit) look(ctx context.Context) (w what, err error) {
	err = u.read(ctx, func(q projdb.Querier) error {
		if err := u.remember(ctx, q); err != nil {
			return err
		}
		// One step through the index per lane, however many runs sleep.
		rows, err := q.QueryContext(ctx, `WITH RECURSIVE l (lane) AS (
		    SELECT min(lane) FROM todo UNION ALL SELECT (SELECT min(t.lane) FROM todo t WHERE t.lane > l.lane) FROM l WHERE l.lane IS NOT NULL)
		  SELECT lane, (SELECT min(due) FROM todo t WHERE t.lane = l.lane) FROM l WHERE lane IS NOT NULL`)
		if err := each(rows, err, func() error {
			var l laneRow
			if err := rows.Scan(&l.name, &l.due); err != nil {
				return err
			}
			if l.name == "" {
				w.sleeps = sql.NullInt64{Int64: l.due, Valid: true}
				return nil
			}
			service, deployment, _ := strings.Cut(l.name, "/")
			u.mu.Lock()
			l.name = u.laneName(service, deployment)
			u.mu.Unlock()
			if i := slices.IndexFunc(w.lanes, func(x laneRow) bool { return x.name == l.name }); i >= 0 {
				w.lanes[i].due = min(w.lanes[i].due, l.due)
				return nil
			}
			w.lanes = append(w.lanes, l)
			return nil
		}); err != nil {
			return err
		}
		if w.queues, err = queuesOf(ctx, q); err != nil {
			return err
		}
		var ended, at sql.NullInt64
		err = q.QueryRowContext(ctx, `SELECT (SELECT min(next) FROM triggers WHERE next IS NOT NULL), EXISTS (SELECT 1 FROM runs WHERE told = 0), EXISTS (SELECT 1 FROM pauses),
		    (SELECT min(ended) FROM runs WHERE ended IS NOT NULL), (SELECT min(at) FROM events), (SELECT min(at) FROM lines)`).Scan(&w.times, &w.untold, &w.paused, &ended, &at, &w.lines)
		lim := u.limits()
		for _, x := range []struct {
			since sql.NullInt64
			keep  time.Duration
		}{{ended, lim.retention}, {at, lim.eventKeep}} {
			if due := x.since.Int64 + x.keep.Milliseconds(); x.since.Valid && (!w.old.Valid || due < w.old.Int64) {
				w.old = sql.NullInt64{Int64: due, Valid: true}
			}
		}
		return err
	})
	return w, err
}

// pass does what is due, and says when something is due next (zero: nothing is) and whether it was refused a place.
func (u *unit) pass(now time.Time) (next time.Time, refused bool) {
	ctx := context.Background()
	sooner := func(t time.Time) {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	// when is the time of something, but not before it may be tried again.
	when := func(ms sql.NullInt64, not time.Time) time.Time {
		switch t := time.UnixMilli(ms.Int64); {
		case !ms.Valid:
			return time.Time{}
		case t.Before(not):
			return not
		default:
			return t
		}
	}
	is := func(t time.Time) bool { return !t.IsZero() && !now.Before(t) }
	if !SetEnabled.Get(u.e.o.Config, instance) {
		u.readQueues(nil)
		return next, false // a change of the setting wakes it
	}
	exists := u.e.o.DB.Exists(u.project, u.file)
	if exists {
		if err := u.clock(ctx, now); err != nil {
			u.fails("clock", "comparing what is stored with the clock", err)
			return now.Add(soon), false
		}
		u.works("clock")
	}
	sooner(u.describeDue(now))
	if !exists {
		u.readQueues(nil)
		return next, false
	}
	w, err := u.look(ctx)
	if err != nil {
		u.fails("look", "reading what is due", err)
		return now.Add(soon), false
	}
	did := false
	do := func(ms sql.NullInt64, at *time.Time, source, doing string, fn func() error) bool {
		if !is(when(ms, *at)) {
			return false
		}
		did = true
		if err := fn(); err != nil {
			u.fails(source, doing, err)
			*at = now.Add(soon)
			return false
		}
		u.works(source)
		return true
	}
	if !w.paused {
		do(w.sleeps, &u.sleepsAt, "sleeps", "going on with what was slept or waited for", u.wakeSleepers)
		do(w.times, &u.timesAt, "schedules", "starting what is scheduled", u.startScheduled)
		do(w.lines, &u.linesAt, "limits", "giving runs their turn", u.serveDue)
	}
	n := 0
	swept := do(w.old, &u.sweepAt, "sweep", "deleting old runs", func() (err error) { n, err = u.sweep(); return err })
	if did {
		if w, err = u.look(ctx); err != nil {
			u.fails("look", "reading what is due", err)
			return now.Add(soon), false
		}
	}
	u.works("look")
	if swept && (n == 0 || !is(when(w.old, u.sweepAt))) { // that was the last batch. An old event may have to stay (eventsUntil)
		u.sweepAt = now.Add(SetSweep.Get(u.e.o.Config, instance))
	}
	sooner(when(w.old, u.sweepAt))
	u.stuck(ctx, now, w)
	if w.untold {
		sooner(u.notices(ctx, now))
	}
	if w.paused {
		u.readQueues(nil)
		return next, false
	}
	u.readQueues(w.queues)
	sooner(when(w.sleeps, u.sleepsAt))
	sooner(when(w.times, u.timesAt))
	sooner(when(w.lines, u.linesAt))
	u.mu.Lock()
	flying := u.flying()
	u.mu.Unlock()
	slices.SortStableFunc(w.lanes, func(a, b laneRow) int { // with few places left, no service takes all of them
		return cmp.Or(flying[a.name]-flying[b.name], cmp.Compare(a.due, b.due))
	})
	for _, l := range w.lanes {
		at, no := u.pick(ctx, l, now)
		sooner(at)
		refused = refused || no
	}
	return next, refused
}

// forgetTimes is for when the clock was set back while Kild runs: nobody waits for the times of the clock before.
func (u *unit) forgetTimes(now time.Time) {
	u.fits, u.back = false, true
	u.sweepAt, u.sleepsAt, u.timesAt, u.linesAt, u.noticeAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}, time.Time{}
	u.mu.Lock()
	defer u.mu.Unlock()
	clear(u.saidAt)
	for _, a := range u.asks {
		a.at = time.Time{}
	}
	for _, l := range u.lanes {
		l.until = time.Time{}
		if l.since.After(now) {
			l.since = now
		}
		for _, x := range l.later {
			x.at = time.Time{}
		}
	}
}

// clock makes what is stored fit a clock that was set back. After a start, something that is later than now
// means that the clock was ahead before, or that it is behind now, as on a machine that has no battery for it and
// has not asked for the time yet. Nobody can tell which, and in the second case nothing here may be changed or
// done: so the clock is given some time to become right.
func (u *unit) clock(ctx context.Context, now time.Time) error {
	if u.fits {
		return nil
	}
	if !u.back {
		later := false
		if err := u.read(ctx, func(q projdb.Querier) (err error) {
			later, err = ahead(ctx, q, now.UnixMilli())
			return err
		}); err != nil {
			return err
		}
		if later {
			if u.doubt.IsZero() {
				u.doubt = u.e.o.Now()
			}
			if left := SetClockWait.Get(u.e.o.Config, instance) - u.e.o.Now().Sub(u.doubt); left > 0 {
				return fmt.Errorf("the clock of this server says %s, and that is before the last thing these workflows did. They wait, so that nothing is done too early or twice. If the clock is wrong, set it right (`timedatectl set-ntp true` on most systems), and they go on at once. If it is right, they go on by themselves at %s (workflows.clock.wait)",
					now.UTC().Format("2 January 2006 15:04 MST"), now.Add(left).UTC().Format("15:04 MST"))
			}
		}
		u.back = later
	}
	if u.back {
		if err := u.write((*tx).setBack); err != nil {
			return err
		}
	}
	u.fits, u.back, u.doubt = true, false, time.Time{}
	return nil
}

// ---- what needs no app ----

// wakeBatch is how many sleeping runs one transaction wakes.
var wakeBatch = 500

// wakeSleepers ends sleeps that are over and waits that ran out: one batch, so that others get their turn before the next.
func (u *unit) wakeSleepers() error {
	return u.write(func(t *tx) error {
		if held, err := t.paused(); held || err != nil {
			return err
		}
		var n int
		if err := t.QueryRowContext(t.ctx, `SELECT count(*) FROM todo WHERE lane = '' AND due <= ?`, t.now).Scan(&n); err != nil {
			return err
		}
		due, err := items(t.ctx, t, `SELECT run, pos FROM todo WHERE lane = '' AND due <= ? ORDER BY due LIMIT ?`, t.now, wakeBatch)
		if err != nil {
			return err
		}
		spread := u.spread(n)
		for _, it := range due {
			if err := t.try(it.run, func() error {
				r, err := t.run(it.run)
				if err != nil {
					return err
				}
				if it.pos == 0 {
					return t.save(r) // what it has for its app is due, and it has no place yet (limits.go)
				}
				s, err := getStep(t.ctx, t, `run = ? AND pos = ?`, it.run, it.pos)
				if err != nil || r.over() { // an earlier one of this batch ended the run
					return err
				}
				if s.Kind == KindRun || s.Kind == KindUndo {
					return t.save(r)
				}
				if err := t.finish(r, s, StepDone, nil, nil); err != nil {
					return err
				}
				if r.settled {
					return nil
				}
				if r.Attempt == 0 {
					r.Due = t.now + spread()
				}
				return t.save(r)
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// paused reports whether the environment is, as of this transaction.
func (t *tx) paused() (held bool, err error) {
	err = t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM pauses)`).Scan(&held)
	return held, err
}

// startScheduled starts what is due by its schedule. However many times were missed, that is one run.
func (u *unit) startScheduled() error {
	return u.write(func(t *tx) error {
		if held, err := t.paused(); held || err != nil {
			return err
		}
		l, err := schedules(t.ctx, t)
		if err != nil {
			return err
		}
		l = slices.DeleteFunc(l, func(x planned) bool { return !x.next.Valid || x.next.Int64 > t.now })
		spread := u.spread(len(l))
		for _, x := range l {
			// While the app is away or paused, one run waits for it, and no more come. One that a person paused does not count.
			var waits bool
			if err := t.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = ? AND deployment = '' AND began = 0 AND status IN ('running', 'waiting'))`, x.run).Scan(&waits); err != nil {
				return err
			}
			if !waits {
				data, err := json.Marshal(map[string]any{"cron": x.cron, "at": time.UnixMilli(x.next.Int64).UTC()})
				if err != nil {
					return err
				}
				id, _, err := t.start(begin{Service: x.service, Name: x.name, After: -1, Wait: spread(), Event: Event{Name: "schedule", Data: data, At: time.UnixMilli(t.now).UTC()}})
				switch no := (*refused)(nil); {
				case err == nil:
					x.run = id
				case errors.As(err, &no): // its line is full: it comes again with its next time, and the others start
					u.e.o.Log.Warn("workflows: a schedule started nothing", "project", u.project, "environment", u.env, "workflow", x.name, "why", no.Error())
				default:
					return err
				}
			}
			if err := t.exec(`UPDATE triggers SET next = ?, run = ? WHERE service = ? AND name = ? AND cron = ? AND tz = ?`, x.after(t.now), x.run, x.service, x.name, x.cron, x.tz); err != nil {
				return err
			}
		}
		return nil
	})
}

func items(ctx context.Context, q projdb.Querier, query string, args ...any) (out []item, err error) {
	rows, err := q.QueryContext(ctx, query, args...)
	err = each(rows, err, func() error {
		var it item
		err := rows.Scan(&it.run, &it.pos)
		out = append(out, it)
		return err
	})
	return out, err
}

// ---- what is old ----

// One transaction deletes at most this much, so that nobody waits long for the file.
const (
	mostRuns   = 200
	mostEvents = 1000
	mostBytes  = 16 << 20
)

// oldest picks rows until they are enough for one transaction. query gives an id and a size, the oldest first.
func (t *tx) oldest(query string, args ...any) (ids []any, err error) {
	rows, err := t.QueryContext(t.ctx, query, args...)
	bytes, most := int64(0), int64(mostBytes)
	if t.batch > 0 {
		most = min(most, t.batch)
	}
	err = each(rows, err, func() error {
		var id any
		var n int64
		err := rows.Scan(&id, &n)
		if bytes += n; bytes <= most || len(ids) == 0 {
			ids = append(ids, id)
		}
		return err
	})
	return ids, err
}

// drop deletes ended runs with their steps, as many as one transaction may. which is a condition, and may name an order.
func (t *tx) drop(which string, args ...any) (int, error) {
	ids, err := t.oldest(`SELECT id, bytes + coalesce(length(result), 0) FROM runs WHERE ended IS NOT NULL AND `+which+` LIMIT ?`, append(args, mostRuns)...)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := t.exec(`DELETE FROM steps WHERE run IN `+in(len(ids)), ids...); err != nil {
		return 0, err
	}
	return len(ids), t.exec(`DELETE FROM runs WHERE id IN `+in(len(ids)), ids...)
}

func (t *tx) dropEvents(until int64) (int, error) {
	seqs, err := t.oldest(`SELECT seq, coalesce(length(data), 0) FROM events WHERE at <= ? ORDER BY at LIMIT ?`, until, mostEvents)
	if err != nil || len(seqs) == 0 {
		return 0, err
	}
	return len(seqs), t.exec(`DELETE FROM events WHERE seq IN `+in(len(seqs)), seqs...)
}

// dropOld deletes a batch of what is over its time: events nobody can wait for any more, and ended runs.
func (t *tx) dropOld() (int, error) {
	until, err := t.eventsUntil()
	if err != nil {
		return 0, err
	}
	if n, err := t.dropEvents(until); n > 0 || err != nil {
		return n, err
	}
	return t.drop(`ended <= ? ORDER BY ended`, t.now-t.u.limits().retention.Milliseconds())
}

func (u *unit) sweep() (n int, err error) {
	err = u.once(false, func(t *tx) (err error) { n, err = t.dropOld(); return err })
	return n, err
}

// helps reports whether what may be deleted is about this much. A row takes more than what it holds: it has its own
// columns, and is in indexes. With very many rows it is taken for enough without adding them up.
func (t *tx) helps(need int64) (helps bool, err error) {
	err = t.QueryRowContext(t.ctx, `SELECT count(*) = ?1 OR coalesce(sum(n), 0) >= ?2 FROM (
	    SELECT bytes + coalesce(length(result), 0) + steps * 500 + 1000 AS n FROM runs WHERE ended IS NOT NULL
	    UNION ALL SELECT coalesce(length(data), 0) + 500 FROM events LIMIT ?1)`, 10_000, need).Scan(&helps)
	return helps, err
}

// makeRoom deletes a batch, because the runs that go on need the room more: what
// is over, then before its time the oldest of the rest, be it ended runs or
// events. why is the error for want of room, again that it is not the first one of the same transaction. 0: there is
// nothing left, or it would not help.
func (u *unit) makeRoom(why error, again bool) (n int, err error) {
	early := false
	err = u.once(true, func(t *tx) (err error) {
		used, line, most, err := t.used()
		switch {
		case err != nil:
			return err
		case !errors.Is(why, ErrNearlyFull):
			if used < most/2 {
				return nil // what does not fit into half a file does not fit
			}
		case used < line && !again:
			n = 1 // others were refused at the same moment, and one of them has made room for all. Refused again, it needs more itself
			return nil
		default:
			if helps, err := t.helps(used - line); !helps || err != nil {
				return err // it would be refused all the same, and runs may still need the events
			}
		}
		t.batch = most / 100 // whoever needs more asks again
		if n, err = t.dropOld(); n > 0 || err != nil {
			return err
		}
		var first int64
		if err := t.QueryRowContext(t.ctx, `SELECT min(coalesce((SELECT min(ended) FROM runs WHERE ended IS NOT NULL), ?1), coalesce((SELECT min(at) FROM events), ?1))`, int64(math.MaxInt64)).Scan(&first); err != nil {
			return err
		}
		until := first + max(0, t.now-first)/100 // a slice of the time, so that neither goes long before the other
		runs, err := t.drop(`ended <= ? ORDER BY ended`, until)
		if err != nil {
			return err
		}
		n, err = t.dropEvents(until)
		n += runs
		early = n > 0
		return err
	})
	if err != nil {
		return 0, err
	}
	if early {
		u.mu.Lock()
		u.problems["room"] = problem{until: u.e.o.Now().Add(24 * time.Hour),
			text: "There was no room left for the runs that go on, so the oldest ended runs and events were deleted before workflows.retention. Raise projdb.file.max_bytes, or free space on the server's disk if that is full."}
		u.mu.Unlock()
		u.e.o.Log.Warn("workflows: no room left for the runs of an environment that go on; the oldest ended ones and events are deleted before workflows.retention", "project", u.project, "environment", u.env, "deleted", n)
	}
	return n, nil
}

// ---- notices ----

// notices tells people about runs that failed or stopped, once per workflow and
// interval. What was not told is in the file, so a crash loses no notice.
func (u *unit) notices(ctx context.Context, now time.Time) (next time.Time) {
	if now.Before(u.noticeAt) {
		return u.noticeAt
	}
	u.noticeAt = now.Add(time.Second)
	type group struct {
		service, name string
		status        Status
	}
	var groups []group
	if err := u.read(ctx, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT DISTINCT service, name, status FROM runs WHERE told = 0`)
		return each(rows, err, func() error {
			var g group
			err := rows.Scan(&g.service, &g.name, &g.status)
			groups = append(groups, g)
			return err
		})
	}); err != nil {
		u.trouble("reading what to tell", err)
		return now.Add(soon)
	}
	every := SetNotifyEvery.Get(u.e.o.Config, instance)
	for _, g := range groups {
		k := g.service + "/" + g.name + "/" + string(g.status)
		u.mu.Lock()
		again := u.saidAt[k].Add(every)
		wait := now.Before(again)
		if !wait {
			u.saidAt[k] = now
		}
		u.mu.Unlock()
		if wait {
			if next.IsZero() || again.Before(next) {
				next = again
			}
			continue
		}
		n := Notice{Event: EventStuck, Project: u.project, Env: u.env, Service: g.service, Workflow: g.name}
		var ids []string // exactly these are told, and none that fails meanwhile
		if err := u.read(ctx, func(q projdb.Querier) error {
			rows, err := q.QueryContext(ctx, `SELECT id FROM runs WHERE told = 0 AND service = ? AND name = ? AND status = ? ORDER BY id DESC`, g.service, g.name, g.status)
			if err := each(rows, err, func() error {
				var id string
				err := rows.Scan(&id)
				ids = append(ids, id)
				return err
			}); err != nil || len(ids) == 0 {
				return err
			}
			var e string
			if err := q.QueryRowContext(ctx, `SELECT reason, coalesce(error, '') FROM runs WHERE id = ?`, ids[0]).Scan(&n.Reason, &e); err != nil {
				return err
			}
			if g.status == Failed {
				var x Error
				if n.Event = EventFailed; json.Unmarshal([]byte(e), &x) == nil {
					n.Reason = x.Error()
				}
			}
			return nil
		}); err != nil {
			u.trouble("reading what to tell", err)
			return now.Add(soon)
		}
		if n.Count = len(ids); n.Count == 0 {
			continue // somebody went on with them meanwhile
		}
		n.Runs = slices.Clone(ids[:min(len(ids), 20)])
		u.e.o.Tell(ctx, n)
		for l := range slices.Chunk(ids, 1000) {
			if err := u.write(func(t *tx) error { return t.exec(`UPDATE runs SET told = 1 WHERE id IN `+in(len(l)), args(l)...) }); err != nil {
				u.trouble("noting what was told", err)
				break
			}
		}
	}
	return next
}

// stuck tells people about apps that could not be reached for long, and
// forgets the trouble of those nothing is asked of any more.
func (u *unit) stuck(ctx context.Context, now time.Time, w what) {
	after := SetStuckAfter.Get(u.e.o.Config, instance)
	asked := map[string]bool{}
	for _, l := range w.lanes {
		asked[l.name] = !w.paused
	}
	var l []Notice
	broken := map[string]string{}
	u.mu.Lock()
	flying := u.flying()
	for name, x := range u.lanes {
		service, _, _ := strings.Cut(name, "/")
		long := x.fails > 0 && !x.planned && now.Sub(x.since) >= after
		switch {
		case flying[name] > 0:
		case !asked[name]:
			delete(u.lanes, name)
		case long && x.old:
			broken[name] = x.reason
			delete(u.lanes, name) // whatever comes later tries again
		case long && !x.told:
			for other, y := range u.lanes { // once for the service, whatever versions its runs are in
				if of, _, _ := strings.Cut(other, "/"); of == service {
					y.told = true
				}
			}
			l = append(l, Notice{Event: EventStuck, Project: u.project, Env: u.env, Service: service, Reason: x.reason})
		}
	}
	u.mu.Unlock()
	for _, n := range l {
		u.e.o.Tell(ctx, n)
	}
	for name, why := range broken {
		if err := u.giveUp(name, why, after); err != nil {
			u.trouble("stopping the runs of a version that does not start", err)
		}
	}
}
