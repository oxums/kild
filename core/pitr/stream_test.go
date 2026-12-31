package pitr

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

const segTest = 1 << 20 // the smallest segment Postgres allows

// broken makes the destination refuse everything until the returned func runs.
func (r *rig) broken() (repair func()) {
	r.t.Helper()
	d, err := r.bk.DefaultDestination(r.ctx)
	must(r.t, err)
	good := d.Config
	file := r.t.TempDir() + "/not-a-folder"
	must(r.t, os.WriteFile(file, nil, 0o600))
	set := func(raw json.RawMessage) {
		cur, err := r.st.GetBackupDestination(r.ctx, d.ID)
		must(r.t, err)
		cur.Config = raw
		must(r.t, r.st.UpdateBackupDestination(r.ctx, cur))
	}
	raw, _ := json.Marshal(map[string]string{"path": strings.ReplaceAll(file, `\`, `/`) + "/x"})
	set(raw)
	return func() { set(good) }
}

func (r *rig) slot() (LSN, int) {
	r.pg.mu.Lock()
	defer r.pg.mu.Unlock()
	for _, s := range r.pg.slots {
		return s.restart, s.active
	}
	return 0, 0
}

func (r *rig) protected() {
	r.t.Helper()
	r.eventually("protected", func() bool { return r.status().State == StateProtected })
}

// Edge 1: the destination is down. The database keeps its log, Kild's spool
// stays small, nothing is confirmed, and everything arrives once it is back.
func TestDestinationOutageCatchesUp(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.spool.max", 16<<20)
	r.set("pitr.lag_warn", 10_000)
	r.on()
	r.protected()
	ch := r.chains()[0]
	repair := r.broken()
	r.pg.commit("in flight", 0)
	r.eventually("the outage shows", func() bool {
		r.m.Flush(r.ctx, r.env.ID, r.db, time.Now())
		return r.m.worker(r.env.ID, r.db).live(r.ctx, time.Now()).Problem != nil
	})
	held, _ := r.slot()
	for i := range 40 { // 20 MiB: more than the spool may hold
		r.pg.commit(fmt.Sprintf("outage %d", i), 512<<10)
	}
	r.eventually("the stream is closed when the spool is full", func() bool { _, n := r.slot(); return n == 0 })
	if now, _ := r.slot(); now != held {
		t.Fatalf("the slot moved from %s to %s while nothing could be uploaded", held, now)
	}
	r.pg.with(func() {
		for _, s := range r.pg.statuses {
			if s.flush > held {
				t.Errorf("confirmed %s, and only %s is archived", s.flush, held)
			}
		}
	})
	if got := getChainT(r, ch.ID); got.EndedAt != nil {
		t.Fatalf("the outage ended the archive: %s", got.EndReason)
	}
	repair()
	r.covered()
	if cs := r.chains(); len(cs) != 1 || cs[0].EndedAt != nil {
		t.Fatalf("a new archive was started: %+v", cs)
	}
	r.checkArchive(r.chains()[0])
	r.protected()
}

// A shorter interval applies to the session that runs: the archive would be
// late by the old one, and called behind for no reason.
func TestFlushIntervalChanges(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.flush_interval", 3_600_000)
	r.on()
	r.protected()
	r.pg.commit("waits for an hour", 100)
	now := time.Now()
	r.set("pitr.flush_interval", 1000)
	r.eventually("the archive moves by itself", func() bool { return r.chains()[0].CoveredAt.After(now) })
}

func getChainT(r *rig, id string) *Chain {
	r.t.Helper()
	c, err := getChain(r.ctx, r.st, id)
	must(r.t, err)
	return c
}

// Edge 1, the other end: with the destination down and the disk almost full,
// the archive is given up and the log is freed. The database wins.
func TestDiskLowFreesTheLog(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	old := r.chains()[0]
	repair := r.broken()
	r.pg.commit("lost history", 3*segTest)
	r.host.mu.Lock()
	r.host.free = 100 << 20
	r.host.mu.Unlock()
	r.eventually("the slot is gone", func() bool { return !slices.Contains(r.pg.slotList(), old.Slot) })
	c := getChainT(r, old.ID)
	if c.EndedAt == nil || c.EndCode != "disk_low" {
		t.Fatalf("chain: %+v", c)
	}
	r.eventually("no new archive while the disk is full", func() bool {
		s := r.status()
		return s.State == StateAttention && s.Problem != nil && s.Problem.Code == "disk_low"
	})
	if len(r.pg.slotList()) != 0 {
		t.Fatalf("slots left: %v", r.pg.slotList())
	}
	if r.hasNotice("pitr.gap") == nil {
		t.Fatal("nobody was told about the gap")
	}
	repair()
	r.host.mu.Lock()
	r.host.free = 1 << 40
	r.host.mu.Unlock()
	r.eventually("a new archive by itself", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != old.ID })
}

// Edge 2: the log the archive needs is gone. The old archive ends with a gap,
// a new one starts by itself, and moments before the gap stay.
func TestSlotLostStartsNewChain(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"lost", "removed", "log gone"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.on()
			r.protected()
			before := r.pg.commit("before the gap", 0)
			r.covered()
			old := r.chains()[0]
			r.shutdown() // Kild is away
			r.pg.commit("lost with the log", 3*segTest)
			r.pg.with(func() {
				switch how {
				case "lost":
					r.pg.slots[old.Slot].status = "lost"
				case "removed":
					delete(r.pg.slots, old.Slot)
				default:
					r.pg.oldest = r.pg.end().segStart(segTest)
				}
			})
			r.boot()
			r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != old.ID })
			if n := r.hasNotice("pitr.gap"); n == nil || !strings.Contains(n.Body, "can't be restored until") {
				t.Fatalf("notice: %+v", n)
			}
			r.covered()
			tl, err := r.m.Timeline(r.ctx, r.env.ID, r.db, time.Time{}, time.Time{})
			must(t, err)
			if len(tl.Windows) != 2 || len(tl.Gaps) != 1 || tl.Gaps[0].Code == "" || tl.Gaps[0].Reason == "" {
				t.Fatalf("timeline: %+v", tl)
			}
			if s := r.pg.slotList(); len(s) != 1 || s[0] == old.Slot {
				t.Fatalf("slots: %v", s)
			}
			_, c := r.restore(before.Ack)
			if want := r.pg.before(before.Ack); !slices.Equal(c.rows, want) {
				t.Fatalf("restored %q, want %q", c.rows, want)
			}
			for _, c := range r.chains() {
				if c.ID != old.ID {
					r.checkArchive(c)
				}
			}
		})
	}
}

// Edge 3: Kild dies at any point, twenty times, while the database writes.
// Nothing may be missing, and no piece may claim a moment it does not hold.
func TestPieceUploadIdempotent(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.piece.max", 1<<20)
	r.on()
	r.protected()
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				r.pg.commit(fmt.Sprintf("row %d", i), rand.IntN(20<<10))
			}
		}
	})
	for i := range 20 {
		time.Sleep(time.Duration(rand.IntN(250)) * time.Millisecond)
		if i%3 == 0 {
			r.pg.crash() // connections break too
		}
		r.shutdown()
		r.boot()
		if i%2 == 0 {
			go r.m.Flush(r.ctx, r.env.ID, r.db, time.Now())
		}
	}
	close(stop)
	writer.Wait()
	last := r.pg.commit("the last one", 0)
	r.covered()
	cs := r.chains()
	if len(cs) != 1 || cs[0].EndedAt != nil {
		t.Fatalf("twenty crashes made %d archives: %+v", len(cs), cs[len(cs)-1])
	}
	r.checkArchive(cs[0])
	_, c := r.restore(last.Ack)
	if want := r.pg.before(last.Ack); !slices.Equal(c.rows, want) {
		t.Fatalf("restored %d rows, want %d", len(c.rows), len(want))
	}
}

// Edge 9: a redeploy of the same database stops the stream cleanly and goes on.
func TestStreamSurvivesRedeploy(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	id := r.chains()[0].ID
	for i := range 3 {
		r.pg.commit(fmt.Sprintf("before stop %d", i), 5000)
		r.pg.stop()
		final := r.pg.end()
		r.pg.start()
		r.deploy(r.env, r.pg, int64(i+2))
		r.eventually("the last commit is archived", func() bool { return getChainT(r, id).End >= final })
	}
	r.pg.commit("after", 10)
	r.covered()
	cs := r.chains()
	if len(cs) != 1 || cs[0].EndedAt != nil {
		t.Fatalf("redeploys made %d archives", len(cs))
	}
	r.checkArchive(cs[0])
}

// Edge 10: a database that sleeps is not woken and not reported as behind, and
// its window reaches the moment it went to sleep.
func TestSleepingDatabase(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	last := r.pg.commit("good night", 0)
	r.asleep(true)
	time.Sleep(300 * time.Millisecond) // the end is known to within the time a question to the database takes; a real one needs longer to stop
	r.pg.stop()
	down := time.Now()
	r.eventually("asleep, and the last piece is in the archive", func() bool {
		_, ok := r.m.Covers(r.ctx, r.env.ID, r.db)
		return ok && r.status().State == StateAsleep
	})
	s := r.status()
	if s.Problem != nil || s.CoveredAt == nil || s.CoveredAt.Before(last.Ack) || s.CoveredAt.After(down.Add(500*time.Millisecond)) { // its last word is read a little after it was said
		t.Fatalf("status: %+v covered %v, stopped at %s", s, s.CoveredAt, down)
	}
	if r.hasNotice("pitr.lagging") != nil || r.hasNotice("pitr.gap") != nil {
		t.Fatal("people were told about a sleeping database")
	}
	if until, ok := r.m.Covers(r.ctx, r.env.ID, r.db); !ok || until.IsZero() {
		t.Fatal("the archive holds everything a sleeping database has, and Covers says it does not")
	}
	// Later than the stop: refused, and told which moment is the same data.
	_, err := r.m.Plan(r.ctx, r.env.ID, r.db, "", time.Now())
	if p := r.problem(err, "target_not_archived"); !strings.Contains(p.Fix, "same data") {
		t.Fatalf("fix: %s", p.Fix)
	}
	// And it is the same data.
	if _, c := r.restore(*s.CoveredAt); !slices.Contains(c.rows, "good night") {
		t.Fatalf("the last commit before it slept is missing: %q", c.rows)
	}
	r.asleep(false)
	r.pg.start()
	r.pg.commit("good morning", 0)
	r.covered()
	if len(r.chains()) != 1 {
		t.Fatal("sleeping started a new archive")
	}
}

// A server that stops ends every SQL connection first, and sends the rest of
// its log after that. The question that finds this out must not end the stream.
func TestStopEndsQuestionsFirst(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(130023, segTest))
	r.on()
	r.protected()
	last := r.pg.commit("last words", 0)
	r.asleep(true) // Covers asks whether it runs
	r.pg.with(func() { r.pg.linger = 500 * time.Millisecond })
	stopped := make(chan struct{})
	go func() { defer close(stopped); r.pg.stop() }()
	for done := false; !done; {
		r.m.Flush(r.ctx, r.env.ID, r.db, time.Now()) // asks for the position
		select {
		case <-stopped:
			done = true
		case <-time.After(20 * time.Millisecond):
		}
	}
	r.eventually("stopped, and everything is in the archive", func() bool {
		_, ok := r.m.Covers(r.ctx, r.env.ID, r.db)
		return ok && r.status().State == StateAsleep
	})
	if s := r.status(); s.CoveredAt.Before(last.Ack) {
		t.Fatalf("the window ends at %s, before the last commit at %s", s.CoveredAt, last.Ack)
	}
	r.asleep(false)
	r.pg.start()
	r.covered()
	r.checkArchive(r.chains()[0])
}

// asleep puts the database to sleep in Kild's records, or wakes it.
func (r *rig) asleep(on bool) {
	r.t.Helper()
	ds, err := r.st.ServingDeployments(r.ctx, r.env.ID)
	must(r.t, err)
	from, to := domain.DeployActive, domain.DeploySleeping
	if !on {
		from, to = to, from
	}
	_, err = r.st.TransitionDeployment(r.ctx, ds[r.db].ID, from, to, "", "")
	must(r.t, err)
}

// Edge 15: a leftover slot with our name is never read, and one held by a dead
// connection of ours is taken back.
func TestSlotNameCollision(t *testing.T) {
	t.Parallel()
	pg := newFakePG(170002, segTest)
	pg.slots["kild_pitr_old"] = &fakeSlot{restart: pg.end(), status: "reserved"} // a cloned volume's
	pg.slots["my_replica"] = &fakeSlot{restart: pg.end(), status: "reserved"}
	r := newRig(t, pg)
	var ask *AcceptError
	if err := r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}); !errors.As(err, &ask) || !slices.Equal(ask.Slots, []string{"my_replica"}) {
		t.Fatalf("the user's own slot was not asked about: %v", err)
	}
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true, Accept: true}))
	r.protected()
	slot := r.chains()[0].Slot
	if got := pg.slotList(); !slices.Equal(got, slices.Sorted(slices.Values([]string{slot, "my_replica"}))) {
		t.Fatalf("slots: %v", got)
	}
	pg.crash()
	pg.with(func() { pg.slots[slot].stuck = true })
	pg.commit("after the stuck connection", 0)
	r.covered()
	if pg.kills == 0 || len(r.chains()) != 1 {
		t.Fatalf("kills %d, archives %d", pg.kills, len(r.chains()))
	}
}

// Edges 16 and 22: another cluster, version, timeline, volume or clock is
// another run of log and gets its own archive.
func TestMajorUpgradeEndsChain(t *testing.T) {
	t.Parallel()
	for code, change := range map[string]func(r *rig){
		"upgraded":         func(r *rig) { r.pg.version = 180001 },
		"new_cluster":      func(r *rig) { r.pg.sys = "999" },
		"new_timeline":     func(r *rig) { r.pg.tli = 2 },
		"clock_moved_back": func(r *rig) { r.pg.offset = -time.Hour },
		"history_changed": func(r *rig) { // an old copy of the disk, which then wrote something else
			n := len(r.pg.wal)
			r.pg.wal[n-1] ^= 0xFF
		},
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.on()
			r.protected()
			r.pg.commit("old run", 3000)
			r.covered()
			old := r.chains()[0]
			r.pg.with(func() { r.pg.stopped = true })
			r.pg.crash()
			r.pg.with(func() { change(r) })
			r.pg.start()
			r.pg.commit("new run", 3000)
			r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != old.ID })
			c := getChainT(r, old.ID)
			if c.EndCode != code {
				t.Fatalf("ended with %q (%s), want %q", c.EndCode, c.EndReason, code)
			}
			if s := r.pg.slotList(); len(s) != 1 {
				t.Fatalf("slots: %v", s)
			}
			if n := r.chains()[1]; n.Prefix == c.Prefix {
				t.Fatal("two archives write to one place")
			}
		})
	}
}

// A database whose clock is wrong is protected all the same: only the moments
// to choose are on its clock.
func TestWrongClock(t *testing.T) {
	t.Parallel()
	for _, off := range []time.Duration{-3 * time.Hour, 3 * time.Hour} {
		t.Run(off.String(), func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.pg.offset = off
			r.on()
			r.protected()
			last := r.pg.commit("by its own clock", 0)
			until, fresh := r.m.Covers(r.ctx, r.env.ID, r.db)
			if !fresh || until.Before(last.Ack) {
				t.Fatalf("covers %s (%v), and the last commit was at %s", until, fresh, last.Ack)
			}
			_, c := r.restore(until)
			if want := r.pg.before(until); !slices.Equal(c.rows, want) {
				t.Fatalf("restored %q, want %q", c.rows, want)
			}
		})
	}
}

// Covers proves that everything is archived. The database's next answer can take
// longer, which says less about its clock, and takes nothing of that back.
func TestCoversThenASlowAnswer(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.flush_interval", 60_000) // it is asked by Covers alone
	r.on()
	r.protected()
	last := r.pg.commit("the last one", 0)
	w := r.m.worker(r.env.ID, r.db)
	w.reading.Lock() // Covers stops here, between its proof and its answer
	type answer struct {
		until time.Time
		ok    bool
	}
	said := make(chan answer, 1)
	go func() { until, ok := r.m.Covers(r.ctx, r.env.ID, r.db); said <- answer{until, ok} }()
	time.Sleep(time.Second)
	w.set(func() { slow := *w.skew - time.Hour; w.skew = &slow })
	w.reading.Unlock()
	if a := <-said; !a.ok || a.until.Before(last.Ack) {
		t.Fatalf("covers %s (%v), and the last commit was at %s", a.until, a.ok, last.Ack)
	}
}

// A clock that is ahead proves nothing before Kild has compared it with its own:
// the safety backup of a restore is not skipped.
func TestCoversBeforeTheClockIsKnown(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.pg.offset = 3 * time.Hour
	r.on()
	r.protected()
	w := r.m.worker(r.env.ID, r.db)
	r.shutdown()
	r.set("pitr.connect_timeout", 1000)
	r.m.mu.Lock() // begun again, and the database has not answered yet
	r.m.workers[confID(r.env.ID, r.db)] = &worker{m: r.m, env: w.env, res: w.res, project: w.project, phase: "streaming", chain: w.chain, bases: w.bases}
	r.m.mu.Unlock()
	r.pg.commit("nobody saw this", 0)
	if until, ok := r.m.Covers(r.ctx, r.env.ID, r.db); ok {
		t.Fatalf("covers %s, and nothing was asked since the last commit", until)
	}
}

// A connection Kild closes must end at the database too, while the session
// that made it goes on: Postgres keeps the slot of a connection it still has.
func TestClosedConnectionEndsAtTheDatabase(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*tunnel){
		"close": func(c *tunnel) { _ = c.Close() },
		"reset": func(c *tunnel) { c.reset() }, // when the container's side does not answer
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			l, err := r.bk.Live(r.ctx, r.env.ID, r.db)
			must(t, err)
			w, err := l.Workload(r.ctx)
			must(t, err)
			c, err := Dial(r.ctx, w, 5432)
			must(t, err)
			n := func() (n int) { r.pg.with(func() { n = len(r.pg.conns) }); return n }
			r.eventually("connected", func() bool { return n() == 1 })
			end(c.(*tunnel))
			for began := time.Now(); n() != 0; time.Sleep(5 * time.Millisecond) {
				if time.Since(began) > 3*time.Second { // less than Close's own reset
					t.Fatal("the database still has the connection")
				}
			}
		})
	}
}

// The window stays when a change does not name one, and the server's switch says so.
func TestSetKeepsWindow(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	day := (24 * time.Hour).Milliseconds()
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true, WindowMs: &day}))
	r.on()
	if s := r.status(); s.WindowMs != day {
		t.Fatalf("the window is %d now", s.WindowMs)
	}
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true, WindowMs: new(int64)}))
	if s := r.status(); s.WindowMs != r.m.window(r.ctx, r.config()).Milliseconds() {
		t.Fatalf("0 is not the default: %d", s.WindowMs)
	}
	r.set("pitr.enabled", false)
	if s := r.status(); s.State != StateAttention || s.Problem == nil || s.Problem.Code != "feature_off" {
		t.Fatalf("status %+v", s.LiveStatus)
	}
}

// Edge 17: off removes the slot and Kild's limit, now or as soon as the
// database runs again, and keeps what is archived.
func TestDisableDropsSlot(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	var limit setting
	r.pg.with(func() { limit = r.pg.settings["max_slot_wal_keep_size"] })
	if limit.Value == "-1" {
		t.Fatal("the kept log has no limit")
	}
	last := r.pg.commit("the last change", 0)
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{}))
	if s := r.pg.slotList(); len(s) != 0 {
		t.Fatalf("slots after turning it off: %v", s)
	}
	r.pg.with(func() { limit = r.pg.settings["max_slot_wal_keep_size"] })
	if limit.Value != "-1" {
		t.Fatalf("Kild's limit stayed: %v", limit)
	}
	if s := r.status(); s.State != StateOff || s.Enabled || s.CoveredAt == nil || s.CoveredAt.Before(last.Ack) {
		t.Fatalf("status: %+v, covered %v, last commit %s", s, s.CoveredAt, last.Ack)
	}
	// Again, with the database down when it is turned off.
	r.on()
	r.eventually("a second archive", func() bool { return r.status().State == StateProtected })
	// An older value of ours is back (an old copy of the volume): it is not the user's.
	_, err := r.m.updateConfig(r.ctx, r.env.ID, r.db, func(c *Config) { c.Keeps = append([]int64{1234}, c.Keeps...) })
	must(t, err)
	r.pg.with(func() { r.pg.settings["max_slot_wal_keep_size"] = setting{"1234", "configuration file"} })
	r.host.mu.Lock()
	r.host.hidden = true
	r.host.mu.Unlock()
	r.pg.stop()
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{}))
	if n := r.hasNotice("pitr.slot_left"); n == nil || !strings.Contains(n.Body, "pg_drop_replication_slot('kild_pitr_") {
		t.Fatalf("nobody was told that a slot is left: %+v", n)
	}
	if s := r.status(); len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "still in the database") {
		t.Fatalf("the status hides the slot: %q", s.Warnings)
	}
	if len(r.pg.slotList()) != 1 || len(r.config().DropSlots) != 1 {
		t.Fatalf("slots %v, to remove %v", r.pg.slotList(), r.config().DropSlots)
	}
	r.host.mu.Lock()
	r.host.hidden = false
	r.host.mu.Unlock()
	r.pg.start()
	r.eventually("the slot goes when the database is back", func() bool { return len(r.pg.slotList()) == 0 && len(r.config().DropSlots) == 0 })
	r.pg.with(func() {
		if v := r.pg.settings["max_slot_wal_keep_size"]; v.Value != "-1" {
			t.Errorf("Kild's limit stayed: %v", v)
		}
	})
	// The password in the variables is wrong: the slot goes through the container's own socket.
	r.on()
	r.protected()
	r.pg.with(func() {
		r.pg.refuse = func(map[string]string) *pgproto3.ErrorResponse {
			return pgErr("28P01", "password authentication failed")
		}
	})
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{}))
	if s := r.pg.slotList(); len(s) != 0 {
		t.Fatalf("slots after turning it off without a login: %v", s)
	}
}

// Edge 18: deleting the database stops its stream and keeps its archive.
func TestDeleteStopsStream(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("kept", 0)
	r.covered()
	head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(t, err)
	doc := *head.Document
	doc.Resources = map[string]*domain.Resource{r.vol: head.Document.Resources[r.vol]}
	addRevision(r, &doc)
	r.pg.crash()
	r.eventually("the worker is gone", func() bool { return r.m.worker(r.env.ID, r.db) == nil })
	c := r.chains()[0]
	if c.EndCode != "deleted" || r.config().Enabled {
		t.Fatalf("chain %q, config %+v", c.EndCode, r.config())
	}
	must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	if len(r.bases()) == 0 {
		t.Fatal("retention removed the backups of a deleted database")
	}
	// Its backups are deleted by hand: the log goes with the last one.
	for _, b := range r.bases() {
		must(t, r.bk.Delete(r.ctx, b))
	}
	must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	if len(r.chains()) != 0 {
		t.Fatal("an archive nothing can use stayed")
	}
}

// Edge 23: a base backup is offered only once the log passed its end.
func TestBaseUsableAfterEndPosition(t *testing.T) {
	t.Parallel()
	c := &Chain{ID: "a", SegmentSize: segTest, Start: 0x100000, KeepFrom: 0x100000, End: 0x200000, CoveredAt: at(10)}
	b := base("b1", "a", 0x100000, 0x200001, at(5))
	if len(basesOf(c, []*store.Backup{b})) != 0 {
		t.Fatal("a base backup was offered before its log was archived")
	}
	c.End = 0x200001
	if len(basesOf(c, []*store.Backup{b})) != 1 {
		t.Fatal("a base backup whose log is archived is not offered")
	}
	c.CoveredAt = at(4)
	if ws, _ := windows([]*Chain{c}, []*store.Backup{b}); len(ws) != 0 {
		t.Fatalf("a window that ends before it begins: %+v", ws)
	}
}

// Edge 26: many databases in one server, over the limit too.
func TestManyStreams(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.max_streams", 6)
	envs := []*domain.Environment{r.env}
	pgs := []*fakePG{r.pg}
	for i := range 5 {
		pg := newFakePG(170002, segTest)
		envs, pgs = append(envs, r.addEnv(r.env.ProjectID, fmt.Sprintf("env%d", i), pg)), append(pgs, pg)
	}
	for _, e := range envs {
		must(t, r.m.Set(r.ctx, e.ID, r.db, Change{Enabled: true}))
	}
	// One more is refused: it must not take another database's place.
	more := r.addEnv(r.env.ProjectID, "one more", newFakePG(170002, segTest))
	_ = r.problem(r.m.Set(r.ctx, more.ID, r.db, Change{Enabled: true}), "too_many_streams")
	states := func() (n, over int) {
		for _, e := range envs {
			s, err := r.m.Status(r.ctx, e.ID, r.db, false)
			must(t, err)
			switch {
			case s.State == StateProtected:
				n++
			case s.State == StateAttention && s.Problem != nil && s.Problem.Code == "too_many_streams":
				over++
			}
		}
		return n, over
	}
	r.eventually("all six", func() bool { n, _ := states(); return n == 6 })
	r.set("pitr.max_streams", 5)
	r.eventually("five protected and one told why not", func() bool { n, over := states(); return n == 5 && over == 1 })
	r.eventually("people hear that one ended", func() bool { return r.hasNotice("pitr.gap") != nil })
	r.set("pitr.max_streams", 6)
	r.eventually("all six again", func() bool { n, _ := states(); return n == 6 })
	// One that is turned off makes no noise for the others.
	r.set("pitr.enabled", false)
	r.eventually("the server's switch removes every slot", func() bool {
		for _, pg := range pgs {
			if len(pg.slotList()) != 0 {
				return false
			}
		}
		return true
	})
}

// Edge 27: other segment sizes.
func TestSegmentSize(t *testing.T) {
	t.Parallel()
	for _, seg := range []int64{1 << 20, 64 << 20} {
		t.Run(backup.HumanBytes(seg), func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(150004, seg))
			r.on()
			r.protected()
			r.pg.commit("big", 3<<20)
			last := r.pg.commit("after", 0)
			r.pg.commit("too late", 0)
			r.covered()
			c := r.chains()[0]
			if c.SegmentSize != seg || c.Start != c.Start.segStart(seg) {
				t.Fatalf("chain: %+v", c)
			}
			r.checkArchive(c)
			_, got := r.restore(last.Ack)
			if want := r.pg.before(last.Ack); !slices.Equal(got.rows, want) {
				t.Fatalf("restored %q, want %q", got.rows, want)
			}
		})
	}
}

// Edge 28: what is confirmed is never more than what is archived, an idle
// stream still answers, and "no news" says 0.
func TestKeepaliveConfirms(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("one", 100)
	r.covered()
	n := 0
	r.pg.with(func() { n = len(r.pg.statuses) })
	r.eventually("statuses without new log", func() bool { m := 0; r.pg.with(func() { m = len(r.pg.statuses) }); return m >= n+2 })
	r.eventually("the archived end is confirmed", func() bool { got, _ := r.slot(); return got == r.chains()[0].End })
	r.pg.mu.Lock()
	defer r.pg.mu.Unlock()
	zero, last := 0, LSN(0)
	for _, s := range r.pg.statuses {
		if s.flush == 0 {
			zero++
			continue
		}
		if s.flush < last || s.flush > s.end || s.flush > s.write {
			t.Fatalf("status %+v after %s", s, last)
		}
		last = s.flush
	}
	if zero == 0 {
		t.Fatal("no status without news")
	}
}

// What a flush of 0 looks like on the wire: every other client library sends
// the write position instead, which would confirm log that is not archived.
func TestStatusBytes(t *testing.T) {
	b := status(0x1_00000010, 0, pgEpoch.Add(time.Second))
	want := []byte{'r', 0, 0, 0, 1, 0, 0, 0, 0x10, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x0F, 0x42, 0x40, 0}
	if !slices.Equal(b, want) {
		t.Fatalf("got  %v\nwant %v", b, want)
	}
	if _, err := parseWAL([]byte("x")); err == nil {
		t.Fatal("an unknown message was accepted")
	}
}

// People hear once that an archive is behind, and once that it is back.
func TestLagNotices(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.lag_warn", 10_000)
	r.on()
	r.protected()
	w := r.m.worker(r.env.ID, r.db)
	count := func(kind string) (n int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, x := range r.notices {
			if x.Kind == kind {
				n++
			}
		}
		return n
	}
	late := time.Now().Add(time.Minute)
	for range 3 {
		r.m.tellLag(r.ctx, w, w.live(r.ctx, late), late)
	}
	// The manager's own look, on the real clock, may say "recovered" in between: then the next call warns again.
	if back, warned := count("pitr.recovered"), count("pitr.lagging"); warned < 1 || warned > back+1 {
		t.Fatalf("%d warnings, %d times recovered", warned, back)
	}
	r.eventually("recovered", func() bool { return count("pitr.recovered") == count("pitr.lagging") })
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.ContainsFunc(r.events, func(e domain.Event) bool {
		return e.Kind == "pitr.status" && e.Topic == domain.TopicEnv(r.env.ID) && e.SubjectID == r.db
	}) {
		t.Fatal("no live status was sent")
	}
}

// Edges 11, 12, 14: what the login refuses.
func TestPreflightReplicationRight(t *testing.T) {
	t.Parallel()
	repl := func(code, msg string) func(map[string]string) *pgproto3.ErrorResponse {
		return func(p map[string]string) *pgproto3.ErrorResponse {
			if p["replication"] == "" {
				return nil
			}
			return pgErr(code, msg)
		}
	}
	for want, refuse := range map[string]func(map[string]string) *pgproto3.ErrorResponse{
		"replication_refused":  repl("28000", `no pg_hba.conf entry for replication connection from host "127.0.0.1", user "postgres", no encryption`),
		"no_replication_right": repl("42501", "permission denied to start WAL sender"),
		"no_wal_senders":       repl("53300", "number of requested standby connections exceeds max_wal_senders"),
		"login_failed": func(map[string]string) *pgproto3.ErrorResponse {
			return pgErr("28P01", "password authentication failed")
		},
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.pg.refuse = refuse
			p := r.problem(r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}), want)
			if strings.Contains(p.Error()+p.Why+p.Fix, `"pw"`) {
				t.Fatal("the password is in the message")
			}
			if s := r.status(); s.Enabled || len(r.pg.slotList()) != 0 {
				t.Fatalf("something changed: %+v, slots %v", s, r.pg.slotList())
			}
		})
	}
}

// A database that starts for the first time takes no connections for a while. That is no error of the server.
func TestTurnedOnWhileItStarts(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	on := Change{Enabled: true}
	for what, starts := range map[string]func(){
		"nothing listens": func() { r.pg.stopped = true },
		"it says so": func() {
			r.pg.refuse = func(map[string]string) *pgproto3.ErrorResponse {
				return pgErr("57P03", "the database system is starting up")
			}
		},
		"between two asks": func() {
			r.pg.refuse = func(p map[string]string) *pgproto3.ErrorResponse {
				if p["replication"] == "" {
					return nil
				}
				return pgErr("57P03", "the database system is shutting down")
			}
		},
	} {
		r.pg.with(func() { r.pg.stopped, r.pg.refuse = false, nil; starts() })
		p := r.problem(r.m.Set(r.ctx, r.env.ID, r.db, on), "not_ready")
		if !errors.Is(p, store.ErrConflict) || (what != "nothing listens") != strings.Contains(p.Why, "Postgres says: the database system is ") || r.status().Enabled {
			t.Errorf("%s: %+v", what, p)
		}
	}
	r.pg.with(func() { r.pg.stopped, r.pg.refuse = false, nil })
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, on))
}

// A swapped-in restore runs on another volume: that is a new archive.
func TestVolumeChangeStartsNewChain(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	old := r.chains()[0]
	head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(t, err)
	doc := *head.Document
	raw, _ := json.Marshal(head.Document.Resources)
	doc.Resources = map[string]*domain.Resource{}
	must(t, json.Unmarshal(raw, &doc.Resources))
	next := domain.NewID(domain.PrefixResource)
	vol := *doc.Resources[r.vol]
	vol.Name = "pgdata-restored"
	doc.Resources[next] = &vol
	doc.Resources[r.db].Volumes[0].Volume = next
	addRevision(r, &doc)
	r.pg.crash()
	r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != old.ID })
	if c := getChainT(r, old.ID); c.EndCode != "volume_changed" || r.hasNotice("pitr.gap") != nil {
		t.Fatalf("ended with %q, notice %+v", c.EndCode, r.hasNotice("pitr.gap"))
	}
	if c := getChainT(r, r.status().ChainID); c.VolumeKey != deploy.VolumeKey(r.env.ID, next) {
		t.Fatalf("chain on %s", c.VolumeKey)
	}
}

// Something deletes objects of the archive: that is a hole, never a silent one.
func TestArchiveHoleEndsChain(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("row 0", 2000)
	r.covered()
	lost := r.pg.commit("row 1", 2000)
	r.covered()
	r.pg.commit("row 2", 2000)
	r.covered()
	old := r.chains()[0]
	r.shutdown()
	dst, _, err := r.bk.OpenDestination(r.ctx, old.DestinationID)
	must(t, err)
	ps, err := listPieces(r.ctx, dst, old)
	must(t, err)
	// Not just any piece: without the log of its own time the base backup is lost too.
	i := slices.IndexFunc(ps, func(p piece) bool { return p.Start < lost.End && p.End >= lost.End })
	must(t, dst.Delete(r.ctx, ps[i].Key))
	r.boot()
	r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != old.ID })
	if c := getChainT(r, old.ID); c.EndCode != "archive_hole" || r.hasNotice("pitr.gap") == nil {
		t.Fatalf("ended with %q", c.EndCode)
	}
	// The moments behind the hole are not offered any more, and the ones before it still are.
	_, err = r.bk.StartRestore(r.ctx, backup.RestoreRequest{SourceEnvironmentID: r.env.ID, SourceResourceID: r.db, TargetTime: &old.CoveredAt, ChainID: old.ID})
	_ = r.problem(err, "target_in_gap")
	until := getChainT(r, old.ID).until()
	if !until.Before(old.CoveredAt) || until.IsZero() {
		t.Fatalf("the window goes to %s, it went to %s", until, old.CoveredAt)
	}
	if _, c := r.restore(until); !slices.Equal(c.rows, r.pg.before(until)) {
		t.Fatalf("restored %q, want %q", c.rows, r.pg.before(until))
	}
}
