package pitr

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// The two ways this feature can hurt someone: a restore that silently misses
// data, and log that fills the database's disk. Each test here is one of them.

func (h *fakeHost) with(f func()) { h.mu.Lock(); defer h.mu.Unlock(); f() }

// failed runs a restore that must not succeed and returns its error.
func (r *rig) failed(at time.Time, code string) (*store.Restore, *store.BackupError) {
	r.t.Helper()
	rs := r.start(at)
	_ = r.bk.RunRestore(r.ctx, rs)
	rs = r.reload(rs.ID)
	if rs.State != store.RestoreFailed || rs.Error == nil || rs.Error.Code != code {
		r.t.Fatalf("want a restore that failed with %s, it is %s: %+v", code, rs.State, rs.Error)
	}
	return rs, rs.Error
}

// One commit was made while the clock was an hour ahead, and no probe saw it.
// Postgres ends its recovery at that commit; the restore must notice.
func TestClockJumpBetweenProbes(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	good := r.pg.commit("before the jump", 100)
	r.covered()
	r.pg.commit("still good", 100)
	r.covered() // now a piece says that everything until the first one's moment lies before the jump
	r.pg.with(func() { r.pg.write("an hour ahead", 100, time.Now().Add(time.Hour).UTC()) })
	last := r.pg.commit("after the jump", 100)
	r.covered()
	r.covered() // a second piece, so that the first one's moment lies before the target
	_, p := r.failed(r.status().CoveredAt.UTC(), "clock_jumped")
	if !strings.Contains(p.Fix, "or to ") || !strings.Contains(p.Why, "stamped") {
		t.Fatalf("%+v", p)
	}
	if n := len(r.chains()); n != 1 {
		t.Fatalf("%d archives", n)
	}
	rs, err := r.st.ListRestores(r.ctx, store.RestoreFilter{EnvironmentID: r.env.ID}, store.Page{Limit: 1})
	must(t, err)
	if rs.Items[0].Resumable {
		t.Fatal("trying the same again cannot help")
	}
	_, err = r.bk.Abort(r.ctx, rs.Items[0].ID)
	must(t, err)
	if _, c := r.restore(good.Ack); !slices.Contains(c.rows, "before the jump") || slices.Contains(c.rows, last.Text) {
		t.Fatalf("a moment before the jump: %q", c.rows)
	}
}

// The same, and the database writes nothing after it: no later piece says that the
// commit was made before the moment, only the archive's own record does.
func TestClockJumpThenQuiet(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("before the jump", 100)
	r.covered()
	written := make(chan struct{})
	r.pg.with(func() {
		r.pg.asked = func() {
			r.pg.write("an hour ahead", 100, time.Now().Add(time.Hour).UTC())
			r.pg.write("after the jump", 100, r.pg.now())
			r.pg.mu.Unlock()
			time.Sleep(300 * time.Millisecond) // it arrives before the answer, and goes into the piece of that
			r.pg.mu.Lock()
			close(written)
		}
	})
	r.eventually("both are written", func() bool {
		r.m.Flush(r.ctx, r.env.ID, r.db, time.Now())
		select {
		case <-written:
			return true
		default:
			return false
		}
	})
	r.covered()
	r.failed(r.status().CoveredAt.UTC(), "clock_jumped")
}

// Set back by less than the time between two probes: the second probe's clock
// is still later than the first one's.
func TestStepBackBetweenProbes(t *testing.T) {
	now := time.Now()
	first := probe{clock: now, asked: now, at: now.Add(time.Millisecond)}
	next := probe{clock: now.Add(4 * time.Second), asked: now.Add(8 * time.Second)}
	if back := next.steppedBack(first); back < 3*time.Second || back > 4*time.Second {
		t.Fatalf("a clock set back by 4 s: %s", back)
	}
	next.clock = now.Add(8 * time.Second)
	if back := next.steppedBack(first); back > 0 {
		t.Fatalf("a good clock: %s", back)
	}
	if back := next.steppedBack(probe{}); back != 0 {
		t.Fatalf("nothing to compare with: %s", back)
	}
}

// A clock that was ahead is corrected. What the archive claimed on the old
// clock about moments that are still to come must not be offered for them.
func TestWindowEndsWhereTheClockWentBack(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.with(func() { r.pg.offset = time.Hour })
	r.pg.commit("on the fast clock", 100)
	r.covered()
	old := r.chains()[0]
	r.host.with(func() {
		r.host.hook = func(s string) error {
			if s == baseScript {
				return errors.New("the next base backup is not done yet")
			}
			return nil
		}
	})
	r.pg.with(func() { r.pg.offset = 0 })
	r.eventually("the archive ends", func() bool { return getChainT(r, old.ID).EndedAt != nil })
	c := getChainT(r, old.ID)
	if c.EndCode != "clock_moved_back" || c.CoveredAt.After(time.Now()) {
		t.Fatalf("ended with %q, and claims everything until %s", c.EndCode, c.CoveredAt)
	}
	r.eventually("a new archive", func() bool { return len(r.chains()) == 2 })
	x := r.pg.commit("after the correction", 100)
	_, err := r.bk.StartRestore(r.ctx, backup.RestoreRequest{SourceEnvironmentID: r.env.ID, SourceResourceID: r.db, TargetTime: new(x.Ack.Add(time.Millisecond))})
	if err == nil {
		t.Fatal("a moment no archive holds was accepted")
	}
}

// The archive ends exactly at a segment boundary. Postgres may have removed
// the log before it, which is fine; or it is an old copy of the disk that wrote
// something else since, which must not be joined.
func TestSegmentBoundary(t *testing.T) {
	t.Parallel()
	for _, putBack := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk put back %v", putBack), func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.on()
			r.protected()
			r.pg.commit("old run", 3000)
			r.covered()
			n := 0
			r.pg.with(func() { e := r.pg.end(); n = int(e.segStart(segTest) + LSN(segTest) - e) })
			r.pg.commit("fill", n-13-5)
			r.covered()
			old := r.chains()[0]
			if old.End != old.End.segStart(segTest) {
				t.Fatalf("not at a boundary: %s", old.End)
			}
			r.eventually("it is confirmed", func() bool { at, _ := r.slot(); return at == old.End })
			r.pg.with(func() { r.pg.stopped = true })
			r.pg.crash()
			r.pg.with(func() {
				if putBack {
					r.pg.wal[len(r.pg.wal)-1] ^= 0xFF
					r.pg.slots[old.Slot].restart = old.End - 1000 // the slot is as old as the disk
				} else {
					r.pg.oldest = old.End
				}
			})
			r.pg.start()
			r.pg.commit("new run", 3000)
			if putBack {
				r.eventually("the archive ends", func() bool { return getChainT(r, old.ID).EndCode == "history_changed" })
				return
			}
			r.covered()
			if len(r.chains()) != 1 {
				t.Fatalf("a needless gap: %+v", r.chains()[0])
			}
			r.checkArchive(r.chains()[0])
		})
	}
}

// synchronous_commit = off: Postgres acknowledges a commit before its log is
// on disk, and so before anyone can stream it. The archive must not claim it.
func TestAsynchronousCommit(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.with(func() { r.pg.flushed = r.pg.end() })
	c := r.pg.commit("acknowledged, not on disk", 500)
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		r.m.worker(r.env.ID, r.db).now <- struct{}{}
		if s := r.status(); !s.CoveredAt.Before(c.Ack) {
			t.Fatalf("the archive claims %s and does not have the commit of %s", s.CoveredAt, c.Ack)
		}
	}
	r.pg.with(func() { r.pg.flushed = 0 })
	r.covered()
	r.checkArchive(r.chains()[0])
}

// Postgres 19 with wal_sender_shutdown_timeout says the same goodbye when it
// did not wait for the stream: the end of the archive is not the database's.
func TestGoodbyeBeforeEverythingWasSent(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(190000, segTest))
	r.pg.settings["wal_sender_shutdown_timeout"] = setting{"5000", "configuration file"}
	r.on()
	r.protected()
	r.pg.with(func() { r.pg.rude, r.pg.flushed = true, r.pg.end() })
	c := r.pg.commit("not sent", 500)
	r.pg.stop()
	r.eventually("stopped", func() bool { return r.status().State == StateStopped })
	if s := r.status(); !s.CoveredAt.Before(c.Ack) {
		t.Fatalf("claims %s without the commit of %s", s.CoveredAt, c.Ack)
	}
	if _, ok := r.m.Covers(r.ctx, r.env.ID, r.db); ok {
		t.Fatal("a restore would skip the dump of data that is only in the database")
	}
	r.pg.with(func() { r.pg.rude, r.pg.flushed = false, 0 })
	r.pg.start()
	r.covered()
	if len(r.chains()) != 1 {
		t.Fatal("a needless gap")
	}
	r.checkArchive(r.chains()[0])
}

// Something deletes objects of an archive that has ended: retention looks, and
// the moments whose log is gone are not offered any more.
func TestPruneFindsMissingPieces(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	for i := range 3 {
		r.pg.commit(fmt.Sprintf("row %d", i), 2000)
		r.covered()
	}
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{}))
	old := r.chains()[0]
	dst, _, err := r.bk.OpenDestination(r.ctx, old.DestinationID)
	must(t, err)
	ps, err := listPieces(r.ctx, dst, old)
	must(t, err)
	must(t, dst.Delete(r.ctx, ps[len(ps)-1].Key))
	for range 2 {
		must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	}
	until := *r.status().CoveredAt
	if c := getChainT(r, old.ID); !until.Before(old.CoveredAt) || !until.Equal(c.until()) {
		t.Fatalf("still claims %s: %+v", until, c)
	}
	if n := r.hasNotice("pitr.gap"); n == nil || !strings.Contains(n.Body, "lifecycle rule") || r.countNotices("pitr.gap") != 1 {
		t.Fatalf("notice: %+v", n)
	}
	_, err = r.m.Plan(r.ctx, r.env.ID, r.db, "", until)
	must(t, err)
	_, err = r.m.Plan(r.ctx, r.env.ID, r.db, "", old.CoveredAt)
	_ = r.problem(err, "target_not_archived")
}

// The archive goes on while a restore is stopped and resumed: only the log
// that restore has fetched counts for its end.
func TestResumeAfterTheArchiveGrew(t *testing.T) {
	t.Parallel()
	r, _ := history(t)
	last := r.pg.commit("the last one", 10)
	r.covered()
	r.host.with(func() { r.host.slow = true })
	setRecoveryForTest(t, r, 1500*time.Millisecond)
	rs, _ := r.failed(last.Ack, "recovery_timeout")
	r.pg.commit("much later", 3*segTest)
	r.covered()
	r.host.with(func() { r.host.slow = false })
	rs, err := r.bk.Resume(r.ctx, rs.ID)
	must(t, err)
	must(t, r.bk.RunRestore(r.ctx, rs))
	if _, c := r.restored(rs.ID); !slices.Equal(c.rows, r.pg.before(last.Ack)) {
		t.Fatalf("restored %q", c.rows)
	}
}

// Unlogged tables are in no archive: the dump before a swap is not skipped,
// and a restored copy says which tables are empty.
func TestUnloggedTables(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	r.host.with(func() { r.host.unlogged = "app.sessions\n" })
	if _, ok := r.m.Covers(r.ctx, r.env.ID, r.db); ok {
		t.Fatal("the archive claims tables it does not have")
	}
	r.host.with(func() { r.host.unlogged = "" })
	if _, ok := r.m.Covers(r.ctx, r.env.ID, r.db); !ok {
		t.Fatal("without such tables the archive has everything")
	}
	r.host.with(func() {
		r.host.hook = func(s string) error {
			if s == scriptReady {
				r.host.with(func() { r.host.unlogged = "app.sessions\n" })
			}
			return nil
		}
	})
	rs, _ := r.restore(good.At)
	if i := slices.IndexFunc(rs.Steps, func(s store.RestoreStep) bool { return strings.Contains(s.Message, "app.sessions") }); i < 0 {
		t.Fatalf("nobody is told: %+v", rs.Steps)
	}
}

// The target's image uses another C library, which sorts text differently: the
// restored indexes would be wrong, so the copy runs the image of the base.
func TestRestoreKeepsTheCLibrary(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	r.host.with(func() { r.host.libcs = []string{"musl"} })
	rs, c := r.restore(good.At)
	if !strings.Contains(string(rs.Work), `"swapImage":"postgres:17"`) || !slices.Equal(c.rows, r.pg.before(good.At)) {
		t.Fatalf("work %s, rows %q", rs.Work, c.rows)
	}
}

// A restore that is aborted while it runs stays aborted and leaves nothing.
func TestAbortWhileItRuns(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	rs := r.start(good.At)
	done := false
	r.host.with(func() {
		r.host.hook = func(s string) error {
			if s == scriptPoll && !done {
				done = true
				_, err := r.bk.Abort(r.ctx, rs.ID)
				return err
			}
			return nil
		}
	})
	_ = r.bk.RunRestore(r.ctx, rs)
	if got := r.reload(rs.ID); !done || got.State != store.RestoreAborted {
		t.Fatalf("aborted %v, state %s", done, got.State)
	}
	r.host.with(func() {
		if len(r.host.copies) != 0 || len(r.host.workloads) != 1 {
			t.Fatalf("left behind: %d volumes, %d containers", len(r.host.copies), len(r.host.workloads))
		}
	})
}

// The copy's time ends while somebody swaps it in: the swap wins.
func TestPreviewEndsDuringSwap(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	rs, _ := r.restore(good.At)
	stale := r.reload(rs.ID)
	_, err := r.bk.Swap(r.ctx, rs.ID, "db", "usr_test")
	must(t, err)
	must(t, r.bk.StopPreview(r.ctx, stale))
	if got := r.reload(rs.ID); got.State != store.RestoreSwapped {
		t.Fatalf("the restore is %s again", got.State)
	}
}

// The log held for the archive must not fill the disk, whatever keeps the
// archive from running.
func TestDiskLowWhateverElseIsWrong(t *testing.T) {
	t.Parallel()
	refuse := func(replication bool, code string) func(r *rig) {
		return func(r *rig) {
			r.pg.with(func() {
				r.pg.refuse = func(p map[string]string) *pgproto3.ErrorResponse {
					if replication && p["replication"] == "" {
						return nil
					}
					return pgErr(code, "no")
				}
			})
		}
	}
	for name, x := range map[string]struct {
		wrong func(r *rig)
		code  string
	}{
		"destination down":          {func(r *rig) { r.broken() }, "disk_low"},
		"login refused":             {refuse(false, "28P01"), "disk_low"},
		"no replication connection": {refuse(true, "53300"), "disk_low"},
		// Nobody would ever read the slot again: it goes, however much room there is.
		"settings changed": {func(r *rig) {
			r.host.with(func() { r.host.free = 1 << 40 })
			r.pg.with(func() { r.pg.settings["wal_level"] = setting{"minimal", "configuration file"} })
		}, "wal_level"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.on()
			r.protected()
			old := r.chains()[0]
			r.shutdown()
			r.pg.commit("while Kild is away", 3*segTest)
			r.host.with(func() { r.host.free = 100 << 20 })
			x.wrong(r)
			r.boot()
			r.eventually("the slot is gone", func() bool { return len(r.pg.slotList()) == 0 })
			if c := getChainT(r, old.ID); c.EndCode != x.code || r.hasNotice("pitr.gap") == nil {
				t.Fatalf("ended with %q", c.EndCode)
			}
			time.Sleep(1500 * time.Millisecond) // another session
			if s := r.pg.slotList(); len(s) != 0 {
				t.Fatalf("a new slot: %v", s)
			}
			if s := r.status(); s.State != StateAttention || s.Problem == nil {
				t.Fatalf("nobody can see why: %+v", s.LiveStatus)
			}
		})
	}
}

// The spool is full, the stream is closed and the database restarted since:
// the disk is still looked at, over a new connection.
func TestDiskLowAfterTheStreamClosed(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.spool.max", 16<<20)
	r.on()
	r.protected()
	r.broken()
	for i := range 40 {
		r.pg.commit(fmt.Sprintf("outage %d", i), 512<<10)
	}
	r.eventually("the stream is closed", func() bool { _, n := r.slot(); return n == 0 })
	r.pg.crash()
	r.host.with(func() { r.host.free = 100 << 20 })
	r.eventually("the slot is gone", func() bool { return len(r.pg.slotList()) == 0 })
	if c := r.chains()[0]; c.EndCode != "disk_low" {
		t.Fatalf("ended with %q", c.EndCode)
	}
}

// More log than the spool holds, and a destination that works: that is
// catching up, not a failure.
func TestSpoolFullIsNoProblem(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.spool.max", 16<<20)
	r.on()
	r.protected()
	r.shutdown()
	for i := range 40 {
		r.pg.commit(fmt.Sprintf("away %d", i), 1<<20)
	}
	r.boot()
	r.eventually("everything is archived", func() bool {
		if w := r.m.worker(r.env.ID, r.db); w != nil {
			if p := w.live(r.ctx, time.Now()).Problem; p != nil {
				t.Fatalf("a problem was shown: %+v", p)
			}
		}
		return r.chains()[0].End == r.pg.end()
	})
	r.checkArchive(r.chains()[0])
}

// A spool file is cut short behind Kild's back: the log is read again, and no
// piece says more than it holds.
func TestDamagedSpoolFile(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	repair := r.broken()
	r.pg.commit("in the spool", 5000)
	var file string
	r.eventually("a file is waiting", func() bool {
		r.m.Flush(r.ctx, r.env.ID, r.db, time.Now())
		fs, _ := filepath.Glob(filepath.Join(r.m.spool, "*", "*"))
		w := r.m.worker(r.env.ID, r.db)
		w.set(func() {
			if len(fs) > 0 && w.prob != nil { // it was tried, so the file is complete
				file = fs[0]
			}
		})
		return file != ""
	})
	must(t, os.Truncate(file, 100))
	repair()
	r.covered()
	if len(r.chains()) != 1 {
		t.Fatal("a needless gap")
	}
	r.checkArchive(r.chains()[0])
}

// pitr.spool.dir may name a folder that holds something else.
func TestSpoolFolderKeepsOtherFiles(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.shutdown()
	dir := t.TempDir()
	mine := filepath.Join(dir, "thesis.txt")
	must(t, os.WriteFile(mine, []byte("years"), 0o600))
	r.set("pitr.spool.dir", dir)
	r.boot()
	r.on()
	r.protected()
	r.pg.commit("one", 10)
	r.covered()
	r.shutdown()
	r.boot()
	r.covered()
	if b, err := os.ReadFile(mine); err != nil || string(b) != "years" {
		t.Fatalf("%q %v", b, err)
	}
}

// ALTER SYSTEM worked and the reload did not: without the limit no archive
// starts, and one that runs goes on and says so.
func TestLimitIsNotApplied(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.pg.deaf = true
	r.on()
	r.eventually("refused", func() bool { p := r.status().Problem; return p != nil && p.Code == "limit_not_applied" })
	if p := r.status().Problem; len(r.pg.slotList()) != 0 || !strings.Contains(p.Why, "line 7") {
		t.Fatalf("slots %v, why %q", r.pg.slotList(), p.Why)
	}
	r.pg.with(func() { r.pg.deaf = false })
	r.protected()
	r.pg.with(func() { r.pg.deaf, r.pg.settings["max_slot_wal_keep_size"] = true, setting{"-1", "default"} })
	r.pg.crash()
	r.eventually("a warning", func() bool {
		return slices.ContainsFunc(r.status().Warnings, func(s string) bool { return strings.Contains(s, "did not take the limit") })
	})
	r.covered()
	if len(r.chains()) != 1 {
		t.Fatal("a needless gap")
	}
}

// Only a superuser may limit the log. The message is the way out: a limit
// somebody else set is enough.
func TestLimitNeedsASuperuser(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.pg.mortal = true
	r.on()
	r.eventually("refused", func() bool { p := r.status().Problem; return p != nil && p.Code == "no_superuser" })
	if p := r.status().Problem; len(r.pg.slotList()) != 0 || !strings.Contains(p.Fix, "ALTER SYSTEM SET max_slot_wal_keep_size = '") {
		t.Fatalf("slots %v, fix %q", r.pg.slotList(), p.Fix)
	}
	r.pg.with(func() { r.pg.settings["max_slot_wal_keep_size"] = setting{"10240", "configuration file"} })
	r.protected()
}

// The limit shrinks with the disk, but not under slots of the user's own that
// were accepted with it.
func TestLimitUnderOtherSlots(t *testing.T) {
	t.Parallel()
	for _, theirs := range []bool{false, true} {
		t.Run(fmt.Sprintf("theirs %v", theirs), func(t *testing.T) {
			t.Parallel()
			pg := newFakePG(170002, segTest)
			if theirs {
				pg.slots["my_replica"] = &fakeSlot{restart: pg.end(), status: "reserved"}
			}
			r := newRig(t, pg)
			must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true, Accept: true}))
			r.protected()
			limit := func() (v string) {
				pg.with(func() { v = pg.settings["max_slot_wal_keep_size"].Value })
				return v
			}
			before := limit()
			r.host.with(func() { r.host.free = 4 << 30 })
			pg.crash()
			pg.commit("on a new connection", 10)
			r.covered()
			if (limit() == before) != theirs {
				t.Fatalf("the limit was %s and is %s", before, limit())
			}
			if warned := slices.ContainsFunc(r.status().Warnings, func(s string) bool { return strings.Contains(s, "my_replica") }); warned != theirs {
				t.Fatalf("warnings: %q", r.status().Warnings)
			}
		})
	}
}

// One database that takes connections and never answers must not hold up the others.
func TestHungDatabase(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.connect_timeout", 20_000)
	other := r.addEnv(r.env.ProjectID, "staging", newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.with(func() { r.pg.silent = true })
	r.pg.crash()
	_, err := r.m.updateConfig(r.ctx, r.env.ID, r.db, func(c *Config) { c.Enabled = false }) // its slot has to go, and can't
	must(t, err)
	r.m.kick()
	r.eventually("its archive ended", func() bool { return r.chains()[0].EndedAt != nil })
	began := time.Now()
	must(t, r.m.Set(r.ctx, other.ID, r.db, Change{Enabled: true}))
	r.eventually("the other one", func() bool {
		s, err := r.m.Status(r.ctx, other.ID, r.db, false)
		must(t, err)
		return s.State == StateProtected
	})
	if d := time.Since(began); d > 15*time.Second {
		t.Fatalf("it had to wait %s", d)
	}
	r.pg.with(func() { r.pg.silent = false })
	r.pg.crash()
	r.eventually("the slot goes once it answers", func() bool { return len(r.pg.slotList()) == 0 })
}

// The staged copy shares the disk with the live database.
func TestDiskLowDuringReplay(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	r.host.with(func() {
		r.host.slow = true
		r.host.hook = func(s string) error {
			if s == scriptStart {
				r.host.with(func() { r.host.free = 100 << 20 })
			}
			return nil
		}
	})
	rs, p := r.failed(good.At, "disk_low")
	if c := r.copyOf(rs); !rs.Resumable || c == nil || !c.wal || !strings.Contains(p.Why, "pitr.min_free") {
		t.Fatalf("resumable %v, %+v", rs.Resumable, p)
	}
	r.host.with(func() { r.host.slow, r.host.hook, r.host.free = false, nil, 1<<40 })
	rs, err := r.bk.Resume(r.ctx, rs.ID)
	must(t, err)
	must(t, r.bk.RunRestore(r.ctx, rs))
	if _, c := r.restored(rs.ID); !slices.Equal(c.rows, r.pg.before(good.At)) {
		t.Fatalf("restored %q", c.rows)
	}
}

// What a volume has left is the smallest of its own limit, its group's and the disk's.
func TestRoomIsTheSmallestLimit(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest)) // 1 MiB is used
	l, err := r.bk.Live(r.ctx, r.env.ID, r.db)
	must(t, err)
	for _, x := range []struct {
		size, free uint64
		quota      bool
		group      *volumev1.Group
		want       int64
	}{
		{10 << 30, 1 << 40, false, nil, 1 << 40}, // a size nobody enforces
		{10 << 20, 1 << 40, true, nil, 9 << 20},  // its own limit
		{10 << 30, 1 << 30, true, nil, 1 << 30},  // the disk is smaller
		{1 << 20, 1 << 40, true, nil, 1},         // full: 0 would mean unknown
		{0, 0, false, nil, 0},                    // unknown
		{0, 1 << 40, false, &volumev1.Group{GroupId: "g", MaxBytes: 5 << 20, UsedBytes: 4 << 20}, 1 << 20}, // shared with its siblings
		{0, 1 << 40, false, &volumev1.Group{GroupId: "g", UsedBytes: 4 << 20}, 1 << 40},
	} {
		r.host.with(func() { r.host.size, r.host.free, r.host.quota, r.host.group = x.size, x.free, x.quota, x.group })
		if _, _, free, err := l.Usage(r.ctx); err != nil || free != x.want {
			t.Errorf("%+v: %d %v", x, free, err)
		}
	}
	r.host.with(func() { r.host.free, r.host.group = 1<<40, nil })
}

// A backup of a group's member is a plain Postgres where it is restored: with
// the group's settings every commit would wait for replicas it does not have.
// Files that are not Kild's stay as they are.
func TestMemberToPlain(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here; CI has one")
	}
	const block = "# kild-ha begin: written by Kild (high availability)\nlocal all \"postgres\" trust\n# kild-ha end\n"
	member := map[string]string{
		"postgresql.conf": "include 'postgresql.base.conf'\nsynchronous_standby_names = '\"db-2\"'\n", "postgresql.base.conf": "work_mem = 8MB\n",
		"postgresql.auto.conf": "jit = 'off'\nsynchronous_standby_names = 'x'\n", "patroni.dynamic.json": "{}", "pg_hba.conf": block + "host all all all scram-sha-256\n",
	}
	other := maps.Clone(member)
	other["pg_hba.conf"] = "host all all all scram-sha-256\n"
	for _, x := range []struct{ was, want map[string]string }{
		{member, map[string]string{"postgresql.conf": "work_mem = 8MB\n", "postgresql.auto.conf": "jit = 'off'\n", "pg_hba.conf": "host all all all scram-sha-256\n"}},
		{other, other},
	} {
		dir := t.TempDir()
		for n, s := range x.was {
			must(t, os.WriteFile(filepath.Join(dir, n), []byte(s), 0o600))
		}
		c := exec.Command(shell, "-c", "set -e; "+memberToPlain+"echo on")
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil || string(out) != "on\n" {
			t.Fatalf("%v %s", err, out)
		}
		got := map[string]string{}
		fs, _ := os.ReadDir(dir)
		for _, f := range fs {
			b, err := os.ReadFile(filepath.Join(dir, f.Name()))
			must(t, err)
			got[f.Name()] = string(b)
		}
		if !maps.Equal(got, x.want) {
			t.Fatalf("got %q, want %q", got, x.want)
		}
	}
}

// The two commands Postgres itself runs during a recovery.
func TestRecoveryCommands(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here; the live test runs them in CI")
	}
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, "wal"), 0o700))
	for n, s := range map[string]string{"wal/A1": "1", "wal/A2": "2", "wal/A3": "3", "wal/A.history": "h", "get.sh": getSegment, "clean.sh": cleanSegments, "keep": "x"} {
		must(t, os.WriteFile(filepath.Join(dir, n), []byte(s), 0o600))
	}
	run := func(want int, args ...string) {
		t.Helper()
		c := exec.Command(shell, args...)
		c.Dir = dir
		out, err := c.CombinedOutput()
		if got := c.ProcessState.ExitCode(); got != want {
			t.Fatalf("%q ended with %d, want %d: %v %s", args, got, want, err, out)
		}
	}
	left := func() string {
		fs, _ := filepath.Glob(filepath.Join(dir, "wal", "*"))
		for i := range fs {
			fs[i] = filepath.Base(fs[i])
		}
		return strings.Join(fs, " ")
	}
	run(0, "./get.sh", "A2", "got")
	run(1, "./get.sh", "A4", "got")               // the end of the log
	run(255, "./get.sh", "A2", "no/such/folder/") // never mistaken for it
	run(0, "./clean.sh", "A9")                    // not here: nothing is removed
	if left() != "A.history A1 A2 A3" {
		t.Fatalf("removed too much: %s", left())
	}
	run(0, "./clean.sh", "A2")
	if left() != "A.history A2 A3" {
		t.Fatalf("left %s", left())
	}
	if _, err := os.Stat(filepath.Join(dir, "keep")); err != nil {
		t.Fatal(err)
	}
}

// Postgres 13 and later write a manifest into the tar, 13 in a way that
// busybox can't unpack. A tool that does not know the option is not given it.
func TestBaseWithoutManifest(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here; the live test runs it in CI")
	}
	for help, want := range map[string]bool{"  --no-manifest  suppress": true, "  --no-sync": false} {
		dir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(dir, "pg_basebackup"), []byte("#!/bin/sh\nif [ \"$1\" = --help ]; then echo '"+help+"'; else echo \"$@\"; fi\n"), 0o700))
		c := exec.Command(shell, "-c", "PATH=.:$PATH; "+baseScript)
		c.Dir = dir
		out, err := c.CombinedOutput()
		if err != nil || strings.Contains(string(out), "--no-manifest") != want || !strings.Contains(string(out), "-X none") {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

// The clock ran an hour ahead for a while. Commits from then carry times that
// come only later, so Postgres would stop at the first of them: no moment
// between the jump and the correction may be offered.
func TestFastClockCorrected(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("good", 100)
	r.covered()
	r.pg.with(func() { r.pg.offset = time.Hour })
	r.pg.commit("fast 1", 100)
	r.covered()
	r.pg.commit("fast 2", 100)
	r.covered()
	old := r.chains()[0]
	if len(old.Cuts) != 1 || old.EndedAt != nil {
		t.Fatalf("a jump ahead leaves a stretch and does not end the archive: %+v", old)
	}
	_, err := r.m.Plan(r.ctx, r.env.ID, r.db, "", old.Cuts[0].From.Add(time.Millisecond))
	if p := r.problem(err, "target_in_gap"); !strings.Contains(p.Why, "jumped ahead by 1h0m0s") {
		t.Fatalf("%+v", p)
	}
	fast := r.status().CoveredAt.UTC() // on the clock as it was, that is right
	if rows := r.rowsAt(fast); !slices.Contains(rows, "fast 2") {
		t.Fatalf("restored %q", rows)
	}
	r.pg.with(func() { r.pg.offset = 0 })
	r.eventually("the archive ends", func() bool { return getChainT(r, old.ID).EndedAt != nil })
	c := getChainT(r, old.ID)
	if c.EndCode != "clock_moved_back" || !c.CoveredAt.Equal(c.Cuts[0].From) {
		t.Fatalf("ended with %s, claims %s: %+v", c.EndCode, c.CoveredAt, c.Cuts)
	}
	// Until then a restore takes a dump first, which the fake database has no answer for.
	r.eventually("the next archive covers the database", func() bool { _, ok := r.m.Covers(r.ctx, r.env.ID, r.db); return ok })
	if _, x := r.restore(c.CoveredAt); !slices.Equal(x.rows, r.pg.before(c.CoveredAt)) || !slices.Contains(x.rows, "good") {
		t.Fatalf("restored %q", x.rows)
	}
	_, err = r.m.Plan(r.ctx, r.env.ID, r.db, old.ID, c.CoveredAt.Add(time.Millisecond))
	if err == nil {
		t.Fatal("a moment after the jump is offered")
	}
}

// What a wrong clock takes away, and what it does not.
func TestDistrust(t *testing.T) {
	cut := func(from, to float64, maybe bool) Cut {
		return Cut{From: at(from), To: at(to), Code: "clock_jumped", Maybe: maybe}
	}
	hole := Cut{From: at(5), To: at(7), Code: "archive_hole", Start: 1, End: 2}
	for name, x := range map[string]struct {
		cuts  []Cut
		now   float64
		back  time.Duration
		until float64
		maybe int // left
	}{
		"nothing known":                               {nil, 50, 5 * time.Minute, 50, 0},
		"inside the stretch":                          {[]Cut{cut(10, 70, false)}, 30, 59 * time.Minute, 10, 0},
		"it was wrong for longer than it was off":     {[]Cut{cut(10, 20, false)}, 50, 10 * time.Minute, 10, 0},
		"the host slept long before":                  {[]Cut{cut(10, 40, false)}, 50, 10 * time.Second, 50, 0},
		"Kild restarted while it went wrong":          {[]Cut{cut(10, 71, true)}, 11, time.Hour, 10, 0},
		"Kild restarted for less than it was off":     {[]Cut{cut(10, 11, true)}, 50, 5 * time.Minute, 50, 1},
		"a stretch in front of it that is missing":    {[]Cut{hole, cut(6.5, 70, false)}, 30, 59 * time.Minute, 5, 0},
		"log that is missing says nothing about time": {[]Cut{hole}, 50, 2 * time.Minute, 50, 0},
	} {
		c := &Chain{CoveredAt: at(90), Cuts: x.cuts}
		c.distrust(at(x.now), x.back)
		n := 0
		for _, y := range c.Cuts {
			if y.Maybe {
				n++
			}
		}
		if !c.CoveredAt.Equal(at(x.until)) || n != x.maybe {
			t.Errorf("%s: until %s, %d maybe; want %s, %d", name, c.CoveredAt, n, at(x.until), x.maybe)
		}
	}
}

// Kild starts after its host did, with a clock that is not set yet.
func TestClockWrongSinceTheHostStarted(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("good", 100)
	r.covered()
	r.shutdown()
	before := r.chains()[0]
	r.pg.with(func() { r.pg.offset = time.Hour })
	r.pg.commit("fast", 100)
	r.boot()
	r.covered()
	if c := getChainT(r, before.ID); len(c.Cuts) != 1 || !c.Cuts[0].Maybe || len(r.timeline().Gaps) != 0 {
		t.Fatalf("a restart alone is no gap: %+v", c.Cuts)
	}
	r.pg.with(func() { r.pg.offset = 0 })
	r.eventually("the archive ends", func() bool { return getChainT(r, before.ID).EndedAt != nil })
	if c := getChainT(r, before.ID); c.CoveredAt.After(time.Now()) || slices.Contains(r.pg.before(c.CoveredAt), "fast") || c.CoveredAt.Before(before.CoveredAt) {
		t.Fatalf("claims %s, it was sure until %s", c.CoveredAt, before.CoveredAt)
	}
}

// rowsAt restores to a moment, looks and throws the copy away.
func (r *rig) rowsAt(at time.Time) []string {
	r.t.Helper()
	rs, c := r.restore(at)
	rows := c.rows
	_, err := r.bk.Abort(r.ctx, rs.ID)
	must(r.t, err)
	return rows
}

func (r *rig) timeline() *Timeline {
	r.t.Helper()
	l, err := r.m.Timeline(r.ctx, r.env.ID, r.db, time.Time{}, time.Time{})
	must(r.t, err)
	return l
}

// The clock jumps ahead and back between two probes, and the moment lies
// before the next one: only the commit Postgres stopped at gives it away.
func TestJumpInOneInterval(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.set("pitr.flush_interval", 60000)
	r.on()
	r.protected()
	r.pg.commit("good", 100)
	r.covered()
	r.pg.with(func() { r.pg.write("an hour ahead", 100, time.Now().Add(time.Hour).UTC()) })
	last := r.pg.commit("after the jump", 100)
	time.Sleep(20 * time.Millisecond)
	r.covered()
	r.covered()
	r.failed(last.Ack.Add(5*time.Millisecond), "clock_jumped")
}

// The destination is down, the database restarts cleanly, then its disk runs
// low: the log still waits for an upload, and nobody reads the slot.
func TestDiskLowAfterACleanRestart(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.broken()
	r.pg.commit("outage", 300<<10)
	r.eventually("an upload fails", func() bool { w := r.m.worker(r.env.ID, r.db); return w != nil && w.failing() })
	r.pg.stop()
	r.host.with(func() { r.host.hidden = true })
	time.Sleep(1500 * time.Millisecond) // a disk check while it is stopped changes nothing
	if len(r.pg.slotList()) != 1 {
		t.Fatal("the slot of a stopped database was given up")
	}
	r.host.with(func() { r.host.hidden = false })
	r.pg.start()
	for i := range 20 {
		r.pg.commit(fmt.Sprintf("after the restart %d", i), 512<<10)
	}
	r.host.with(func() { r.host.free = 100 << 20 })
	r.eventually("the slot is gone", func() bool { return len(r.pg.slotList()) == 0 })
	if c := r.chains()[0]; c.EndCode != "disk_low" {
		t.Fatalf("ended with %q", c.EndCode)
	}
}

// A stopped database was archived whole. It runs again, and nobody read its
// new changes yet: the dump before a swap must not be skipped.
func TestCoversLooksWhetherItRunsAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.set("pitr.check_interval", 60000)
	r.host.with(func() { r.host.hidden = true })
	r.pg.stop()
	r.eventually("stopped", func() bool { _, ok := r.m.Covers(r.ctx, r.env.ID, r.db); return ok })
	r.pg.start()
	r.pg.commit("nobody saw this", 100)
	r.host.with(func() { r.host.hidden = false })
	if until, ok := r.m.Covers(r.ctx, r.env.ID, r.db); ok && !r.hasRow(until, "nobody saw this") {
		t.Fatal("the archive claims a commit it never saw")
	}
}

// A server that stops says goodbye and closes the connection. A status that is
// on its way at that moment must not hide the goodbye.
func TestGoodbyeWhileAStatusIsSent(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	ours, theirs := net.Pipe()
	f := &flow{w: &worker{m: r.m}, ch: &Chain{}, conn: ours, fe: pgproto3.NewFrontend(ours, ours), msgs: make(chan received), stop: make(chan struct{})}
	defer f.disconnect()
	go receive(f.fe, f.msgs, f.stop)
	be := pgproto3.NewBackend(theirs, theirs)
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte("COPY 0")})
	must(t, be.Flush())
	must(t, theirs.Close())
	f.tell(0)
	if got := <-f.msgs; !f.mute || !got.clean {
		t.Fatalf("the goodbye was lost: %+v", got)
	}
}

func (r *rig) hasRow(at time.Time, text string) bool { return slices.Contains(r.pg.before(at), text) }

// threeBases is an archive with three base backups, each followed by commits.
func threeBases(t *testing.T) (*rig, *Chain, []piece, backup.Destination, []fakeCommit) {
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	var marks []fakeCommit
	for i := range 3 {
		if i > 0 {
			r.pg.commit("fill", 3*segTest)
			b, err := r.m.TakeBase(r.ctx, r.env.ID, r.db, "")
			must(t, err)
			r.eventually("the base backup is usable", func() bool {
				return slices.ContainsFunc(basesOf(r.chains()[0], r.bases()), func(x baseInfo) bool { return x.ID == b.ID })
			})
		}
		for j := range 3 {
			marks = append(marks, r.pg.commit(fmt.Sprintf("row %d.%d", i, j), 2000))
			r.covered()
		}
	}
	c := r.chains()[0]
	dst, _, err := r.bk.OpenDestination(r.ctx, c.DestinationID)
	must(t, err)
	ps, err := listPieces(r.ctx, dst, c)
	must(t, err)
	return r, c, ps, dst, marks
}

// A bucket rule deletes the oldest objects: the archive goes on from the next
// base backup, and retention does not take the good rest for expired.
func TestOldestPieceExpires(t *testing.T) {
	t.Parallel()
	r, c, ps, dst, marks := threeBases(t)
	must(t, dst.Delete(r.ctx, ps[0].Key))
	for range 2 {
		must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	}
	got := getChainT(r, c.ID)
	if got.EndedAt != nil || len(got.Cuts) != 1 || !got.Cuts[0].From.IsZero() || len(r.chains()) != 1 {
		t.Fatalf("%+v", got)
	}
	if l := r.timeline(); len(l.Windows) != 1 || !l.Windows[0].From.Equal(got.Cuts[0].To) || !l.Windows[0].Live || len(l.Gaps) != 0 {
		t.Fatalf("%+v", l)
	}
	if n := r.countNotices("pitr.gap"); n != 1 {
		t.Fatalf("people were told %d times", n)
	}
	for _, m := range marks[3:] {
		if rows := r.rowsAt(m.Ack); !slices.Equal(rows, r.pg.before(m.Ack)) {
			t.Fatalf("restored %q", rows)
		}
	}
	_, err := r.m.Plan(r.ctx, r.env.ID, r.db, "", marks[0].Ack)
	_ = r.problem(err, "target_before_window")
	r.pg.commit("it goes on", 100)
	r.covered()
}

// Log is missing in the middle: what lies before it and what comes after the
// next base backup both stay, and only the stretch between is refused.
func TestHoleInTheMiddle(t *testing.T) {
	t.Parallel()
	r, c, ps, dst, marks := threeBases(t)
	// The piece that holds row 0.2.
	i := slices.IndexFunc(ps, func(p piece) bool { return p.Start < marks[2].End && p.End >= marks[2].End })
	must(t, dst.Delete(r.ctx, ps[i].Key))
	for range 2 {
		must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	}
	got := getChainT(r, c.ID)
	if got.EndedAt != nil || got.KeepFrom != c.KeepFrom || len(got.Cuts) != 1 || got.End < c.End {
		t.Fatalf("%+v", got)
	}
	if n := r.countNotices("pitr.gap"); n != 1 {
		t.Fatalf("people were told %d times", n)
	}
	if l := r.timeline(); len(l.Windows) != 2 || l.Windows[0].Live || !l.Windows[1].Live || len(l.Gaps) != 1 || l.Gaps[0].Code != "archive_hole" {
		t.Fatalf("%+v", l)
	}
	for _, at := range []time.Time{marks[0].Ack, got.Cuts[0].From, got.Cuts[0].To, marks[3].Ack, marks[8].Ack} {
		if rows := r.rowsAt(at); !slices.Equal(rows, r.pg.before(at)) {
			t.Fatalf("restored %q to %s", rows, at)
		}
	}
	_, err := r.m.Plan(r.ctx, r.env.ID, r.db, "", marks[2].Ack.Add(time.Millisecond))
	_ = r.problem(err, "target_in_gap")
	// The same log is read again after a restart, and the archive goes on.
	r.shutdown()
	r.boot()
	r.pg.commit("it goes on", 100)
	r.covered()
	if cs := r.chains(); len(cs) != 1 || cs[0].EndedAt != nil {
		t.Fatalf("%+v", cs[0])
	}
}

// The hole goes through the log a base backup itself needs: that one is gone
// too, and retention neither offers it nor keeps old log for it.
func TestHoleThroughABase(t *testing.T) {
	c := &Chain{ID: "a", SegmentSize: 0x100, Start: 0x1000, KeepFrom: 0x1000, End: 0x4000, CoveredAt: at(40)}
	bs := []*store.Backup{base("b1", "a", 0x1000, 0x1010, at(0)), base("b2", "a", 0x2020, 0x2130, at(10)), base("b3", "a", 0x3030, 0x3040, at(20))}
	var ps []piece
	for p := LSN(0x1000); p < 0x4000; p += 0x100 {
		if p != 0x2100 {
			ps = append(ps, piece{Start: p, End: p + 0x100, Clock: at(float64(p-0x1000) / 0x100)})
		}
	}
	s := look(c, bs, ps)
	if !s.whole || !s.news || s.lost == nil || len(s.cuts) != 1 || s.cuts[0].Start != 0x2100 || s.cuts[0].End != 0x3000 || !s.cuts[0].From.Equal(at(16)) || !s.cuts[0].To.Equal(at(20)) {
		t.Fatalf("%+v", s)
	}
	c.addCut(s.cuts[0])
	if look(c, bs, ps).news {
		t.Fatal("the same hole is found twice")
	}
	if ws, gaps := windows([]*Chain{c}, bs); len(ws) != 2 || len(gaps) != 1 || !ws[0].To.Equal(at(16)) || !ws[1].From.Equal(at(20)) {
		t.Fatalf("%+v %+v", ws, gaps)
	}
	if k := retain(c, bs, nil, at(5)); len(k.drop) != 0 || k.from != 0x1000 {
		t.Fatalf("minute 5, its log may come back: %+v", k)
	}
	if k := retain(c, bs, nil, at(15)); len(k.drop) != 0 || k.from != 0x1000 {
		t.Fatalf("minute 15, and the window needs b2 when it does: %+v", k)
	}
	if k := retain(c, bs, nil, at(25)); len(k.drop) != 2 || k.from != 0x3000 || !k.since.Equal(at(20)) {
		t.Fatalf("minute 25: %+v", k)
	}
	bs[1].Pinned = true
	if k := retain(c, bs, nil, at(25)); len(k.drop) != 1 || len(k.pinned) != 1 || k.from != 0x3000 {
		t.Fatalf("a pinned one must not hold the log back: %+v", k)
	} else {
		// The hole is older than the kept log now, and b2 still can't be restored,
		// also when more is found missing.
		late := *c
		late.KeepFrom, late.Cuts = k.from, k.cuts(c)
		late.setHoles(append(look(&late, bs, ps).cuts, Cut{From: at(30), Code: codeHole, Start: 0x3a00, End: 0x4000}))
		if ws, _ := windows([]*Chain{&late}, bs[1:]); len(late.Cuts) != 2 || len(ws) != 1 || !ws[0].From.Equal(at(20)) || !ws[0].To.Equal(at(30)) {
			t.Fatalf("%+v %+v", ws, late.Cuts)
		}
		if kept := (kept{since: at(35)}).cuts(&late); len(kept) != 1 || !kept[0].To.IsZero() {
			t.Fatalf("the archive's end does not come back when time passes: %+v", kept)
		}
	}
	bs[1].Pinned = false
	// None of its log can be read now: nobody knows which base backup is the one
	// the window will need, so all of them stay.
	away, end := *c, at(40)
	away.EndedAt, away.Cuts = &end, look(c, bs, nil).cuts
	if k := retain(&away, bs, nil, at(25)); len(k.drop) != 0 || k.whole || k.from != 0x1000 {
		t.Fatalf("away: %+v", k)
	}
	if s := look(c, bs, slices.Insert(slices.Clone(ps), 0, piece{Start: 0x2100, End: 0x2200})); !s.whole || !s.news || s.lost != nil || len(s.cuts) != 0 {
		t.Fatalf("the objects are back: %+v", s)
	}
	// The newest log is gone too, then everything.
	for n, want := range map[int]struct {
		windows int
		until   time.Time
	}{len(ps) - 3: {2, at(44)}, 1: {1, at(0)}, 0: {0, time.Time{}}} {
		c := *c
		s := look(&c, bs, ps[:n])
		if n == len(ps)-3 {
			c.CoveredAt = at(50)
		}
		c.Cuts = s.cuts
		if ws, _ := windows([]*Chain{&c}, bs); s.whole || s.lost == nil || len(ws) != want.windows || !c.until().Equal(want.until) {
			t.Errorf("%d pieces left: until %s, %+v, %+v", n, c.until(), ws, s)
		}
	}
}

// The destination's disk is not mounted for a while: nothing is taken back,
// and everything can be restored once it is there again.
func TestDestinationNotMounted(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{}))
	old := r.chains()[0]
	d, err := r.bk.DefaultDestination(r.ctx)
	must(t, err)
	move := func(raw json.RawMessage) {
		cur, err := r.st.GetBackupDestination(r.ctx, d.ID)
		must(t, err)
		cur.Config = raw
		must(t, r.st.UpdateBackupDestination(r.ctx, cur))
	}
	empty, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	move(empty)
	must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	if n := r.hasNotice("pitr.gap"); n == nil || !strings.Contains(n.Body, "mounted") {
		t.Fatalf("notice: %+v", n)
	}
	if c := getChainT(r, old.ID); c.End != old.End || len(r.bases()) != 1 || len(r.timeline().Windows) != 0 {
		t.Fatalf("%+v", c)
	}
	move(d.Config)
	must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	if r.countNotices("pitr.gap") != 1 {
		t.Fatal("people were told that objects which are back are gone")
	}
	r.on()
	r.covered() // it streams again: until then a restore starts with a dump, which the fake has not
	if rows := r.rowsAt(good.Ack); !slices.Equal(rows, r.pg.before(good.Ack)) {
		t.Fatalf("restored %q", rows)
	}
}

// Kild starts before the disk of its destination is mounted: the archive waits
// for it instead of starting over.
func TestDestinationMountedLate(t *testing.T) {
	t.Parallel()
	r, _ := history(t)
	r.set("pitr.lag_warn", 10_000)
	old := r.chains()[0]
	r.shutdown()
	d, err := r.bk.DefaultDestination(r.ctx)
	must(t, err)
	move := func(raw json.RawMessage) {
		cur, err := r.st.GetBackupDestination(r.ctx, d.ID)
		must(t, err)
		cur.Config = raw
		must(t, r.st.UpdateBackupDestination(r.ctx, cur))
	}
	empty, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	move(empty)
	r.boot()
	r.pg.commit("while it was away", 100)
	r.eventually("people can see why", func() bool { p := r.status().Problem; return p != nil && p.Code == "archive_not_there" })
	move(d.Config)
	r.covered()
	if cs := r.chains(); len(cs) != 1 || cs[0].EndedAt != nil || cs[0].ID != old.ID {
		t.Fatalf("a needless gap: %+v", cs[0])
	}
	r.checkArchive(r.chains()[0])
}

func (r *rig) countNotices(kind string) (n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.notices {
		if x.Kind == kind {
			n++
		}
	}
	return n
}

// Somebody aborts while Swap stops the copy: the volume is deleted, so nothing
// may point the database at it.
func TestAbortDuringSwap(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	rs, _ := r.restore(good.Ack)
	done := false
	r.host.with(func() {
		r.host.hook = func(s string) error {
			if s == scriptStop && !done {
				done = true
				_, err := r.bk.Abort(r.ctx, rs.ID)
				return err
			}
			return nil
		}
	})
	_, err := r.bk.Swap(r.ctx, rs.ID, "db", "usr_test")
	if got := r.reload(rs.ID); !done || !errors.Is(err, store.ErrConflict) || got.State != store.RestoreAborted || got.ChangesetID != "" {
		t.Fatalf("swap: %v; state %s, changeset %q", err, got.State, got.ChangesetID)
	}
}

// Somebody swaps or aborts while the copy is started again: the copy goes, and
// the row stays what they made it.
func TestSwapWhileTheCopyStarts(t *testing.T) {
	t.Parallel()
	for name, do := range map[string]func(r *rig, id string) error{
		store.RestoreSwapped: func(r *rig, id string) error { _, err := r.bk.Swap(r.ctx, id, "db", "usr_test"); return err },
		store.RestoreAborted: func(r *rig, id string) error { _, err := r.bk.Abort(r.ctx, id); return err },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, good := history(t)
			rs, _ := r.restore(good.Ack)
			must(t, r.bk.StopPreview(r.ctx, rs))
			done := false
			r.host.with(func() {
				r.host.hook = func(s string) error {
					if s == scriptUp && !done {
						done = true
						return do(r, rs.ID)
					}
					return nil
				}
			})
			_, err := r.bk.StartPreview(r.ctx, rs.ID)
			got := r.reload(rs.ID)
			if !done || !errors.Is(err, store.ErrConflict) || got.State != name || got.PreviewUntil != nil {
				t.Fatalf("start: %v; state %s, until %v", err, got.State, got.PreviewUntil)
			}
			r.host.with(func() {
				if len(r.host.workloads) != 1 || (len(r.host.copies) == 1) != (name == store.RestoreSwapped) {
					t.Fatalf("left behind: %d containers, %d volumes", len(r.host.workloads), len(r.host.copies))
				}
			})
		})
	}
}
