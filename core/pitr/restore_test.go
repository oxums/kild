package pitr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// history is a protected database with commits on both sides of a moment.
func history(t *testing.T) (*rig, fakeCommit) {
	t.Helper()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("order 1", 300<<10)
	good := r.pg.commit("order 2", 900<<10)
	r.pg.commit("DROP TABLE orders", 0)
	r.pg.commit("order 3", 200<<10)
	r.covered()
	return r, good
}

func (r *rig) start(at time.Time) *store.Restore {
	r.t.Helper()
	rs, err := r.bk.StartRestore(r.ctx, backup.RestoreRequest{SourceEnvironmentID: r.env.ID, SourceResourceID: r.db, TargetTime: &at})
	must(r.t, err)
	return rs
}

func (r *rig) reload(id string) *store.Restore {
	r.t.Helper()
	rs, err := r.st.GetRestore(r.ctx, id)
	must(r.t, err)
	return rs
}

// The whole way: everything committed before the moment is in the copy, and
// nothing after it. Then it is looked at, stopped and swapped in.
func TestRestoreExactlyBeforeTheMoment(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	rs, c := r.restore(good.Ack)
	want := r.pg.before(good.Ack)
	if !slices.Equal(c.rows, want) || !slices.Contains(want, "order 2") || slices.Contains(want, "DROP TABLE orders") {
		t.Fatalf("restored %q, want %q", c.rows, want)
	}
	// The mistake's own moment is one before it, too.
	if args := argsFor("/k", 1<<27, r.bases()[0], "current", &good.At); !strings.Contains(args, "'recovery_target_inclusive=off'") {
		t.Fatalf("a commit at exactly the moment would be in the copy: %s", args)
	}
	if !c.running || rs.PreviewUntil == nil || rs.PreRestoreBackupID != "" {
		t.Fatalf("running %v, preview until %v, extra backup %q (the archive holds the current data)", c.running, rs.PreviewUntil, rs.PreRestoreBackupID)
	}
	if len(r.pg.slotList()) != 1 || r.chains()[0].EndedAt != nil {
		t.Fatal("the restore disturbed the running archive")
	}
	must(t, r.bk.ExpirePreviews(r.ctx, time.Now().Add(25*time.Hour)))
	if rs = r.reload(rs.ID); rs.PreviewUntil != nil || c.running {
		t.Fatal("the copy still runs after pitr.preview.ttl")
	}
	rs, err := r.bk.StartPreview(r.ctx, rs.ID)
	must(t, err)
	if !c.running || rs.PreviewUntil == nil {
		t.Fatal("the copy was not started again")
	}
	sw, err := r.bk.Swap(r.ctx, rs.ID, "db", "usr_test")
	must(t, err)
	if c.running || sw.ChangesetID == "" || r.reload(rs.ID).State != store.RestoreSwapped {
		t.Fatalf("swap: running %v, %+v", c.running, sw)
	}
}

// Edge 19: the copy takes the target's password. The engine's own step does
// it, and it must run on a copy like on a dump.
func TestRestoredPassword(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	var ran, role bool
	r.host.mu.Lock()
	r.host.hook = func(script string) error {
		ran = ran || script == backup.EngineByName("postgres").Post
		role = role || strings.Contains(script, "CREATE ROLE")
		return nil
	}
	r.host.mu.Unlock()
	r.restore(good.Ack)
	if !ran || !role {
		t.Fatalf("password set: %v, the target's user made: %v", ran, role)
	}
	if r.bases()[0].Meta["user"] != "postgres" {
		t.Fatalf("the base backup does not say whose it is: %v", r.bases()[0].Meta)
	}
}

// Edge 20: too little room is found before anything is written.
func TestRestoreDiskPreflight(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	r.host.mu.Lock()
	r.host.free = 2 << 20
	r.host.mu.Unlock()
	rs := r.start(good.Ack)
	_ = r.bk.RunRestore(r.ctx, rs)
	rs = r.reload(rs.ID)
	if rs.State != store.RestoreFailed || rs.Error == nil || rs.Error.Code != "disk_full" || !strings.Contains(rs.Error.Why, "MiB") {
		t.Fatalf("%s %+v", rs.State, rs.Error)
	}
	if c := r.copyOf(rs); c != nil && (c.base || c.wal) {
		t.Fatal("data was written")
	}
	r.host.mu.Lock()
	r.host.free = 1 << 40
	r.host.mu.Unlock()
	rs, err := r.bk.Resume(r.ctx, rs.ID)
	must(t, err)
	must(t, r.bk.RunRestore(r.ctx, rs))
	if _, c := r.restored(rs.ID); !slices.Equal(c.rows, r.pg.before(good.Ack)) {
		t.Fatalf("resumed: %q", c.rows)
	}
}

// The data goes into a new volume: how full the one in use is says nothing about its room.
func TestRestoreBesideFullVolume(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	r.host.mu.Lock()
	r.host.quota, r.host.size = true, 1<<20+1 // it holds 1 MiB
	r.host.mu.Unlock()
	if _, c := r.restore(good.Ack); !slices.Equal(c.rows, r.pg.before(good.Ack)) {
		t.Fatalf("restored: %q", c.rows)
	}
}

// Edge 21: a recovery that takes too long stops, keeps what it did and goes on.
func TestRecoveryTimeoutResumes(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	r.host.mu.Lock()
	r.host.slow = true
	r.host.mu.Unlock()
	setRecoveryForTest(t, r, 1500*time.Millisecond)
	rs := r.start(good.Ack)
	_ = r.bk.RunRestore(r.ctx, rs)
	rs = r.reload(rs.ID)
	if rs.State != store.RestoreFailed || rs.Error == nil || rs.Error.Code != "recovery_timeout" || !rs.Resumable {
		t.Fatalf("%s %+v", rs.State, rs.Error)
	}
	c := r.copyOf(rs)
	if c == nil || !c.base || !c.wal || c.running {
		t.Fatalf("what was done is not kept: %+v", c)
	}
	unpacked := &c.files
	r.host.mu.Lock()
	r.host.slow = false
	r.host.mu.Unlock()
	rs, err := r.bk.Resume(r.ctx, rs.ID)
	must(t, err)
	must(t, r.bk.RunRestore(r.ctx, rs))
	if _, got := r.restored(rs.ID); !slices.Equal(got.rows, r.pg.before(good.Ack)) || &got.files != unpacked {
		t.Fatalf("resumed on another copy or with other data: %q", got.rows)
	}
}

// setRecoveryForTest goes below the setting's own minimum of a minute.
func setRecoveryForTest(t *testing.T, r *rig, d time.Duration) {
	t.Helper()
	r.m.recoveryLimit = d
}

// Kild dies at every step of a restore. The next run finishes it, with exactly
// the same rows, and a copy that is not proved complete is never offered.
func TestRestoreCrashes(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{"state": scriptState, "unpack": scriptUnpack, "log": scriptLog, "start": scriptStart, "poll": scriptPoll, "ready": scriptReady} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, good := history(t)
			ctx, cancel := context.WithCancel(r.ctx)
			hit := false
			r.host.mu.Lock()
			r.host.hook = func(s string) error {
				if s == script && !hit {
					hit = true
					cancel()
					return errors.New("the server died")
				}
				return nil
			}
			r.host.mu.Unlock()
			rs := r.start(good.Ack)
			if err := r.bk.RunRestore(ctx, rs); err == nil || !hit {
				t.Fatalf("crash at %s: %v, reached %v", name, err, hit)
			}
			rs = r.reload(rs.ID)
			if rs.State == store.RestoreReady {
				t.Fatal("ready after a crash")
			}
			must(t, r.bk.RunRestore(r.ctx, rs))
			if _, c := r.restored(rs.ID); !slices.Equal(c.rows, r.pg.before(good.Ack)) {
				t.Fatalf("restored %q", c.rows)
			}
		})
	}
}

// Postgres stops early (a segment it cannot read): the restore fails instead
// of handing out a copy that misses data.
func TestRecoveryEndsTooEarly(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	r.host.mu.Lock()
	r.host.hook = func(s string) error {
		if s == scriptStart {
			r.host.mu.Lock()
			defer r.host.mu.Unlock()
			for _, c := range r.host.copies {
				var last string
				for n := range c.segs {
					last = max(last, n)
				}
				delete(c.segs, last)
				for n, b := range c.segs { // and the one before it ends in the middle
					clear(b[len(b)/2:])
					c.segs[n] = b
				}
			}
		}
		return nil
	}
	r.host.mu.Unlock()
	rs := r.start(good.Ack)
	_ = r.bk.RunRestore(r.ctx, rs)
	rs = r.reload(rs.ID)
	if rs.State != store.RestoreFailed || rs.Error == nil || rs.Error.Code != "archive_damaged" || !strings.Contains(rs.Error.Why, "missed data") {
		t.Fatalf("%s %+v", rs.State, rs.Error)
	}
}

// A restore is only offered with a proof: Postgres' own words and the position
// it stopped at.
func TestProve(t *testing.T) {
	const seg, before, after = "000000010000000000000009", "recovery stopping before commit of transaction 5\n", "recovery stopping after commit of transaction 5\n"
	ps := []piece{{Tli: 1, Start: 0x100, End: 0x200}, {Tli: 1, Start: 0x200, End: 0x300, Pos: 0x2F0, Clock: at(1)}, {Tli: 1, Start: 0x300, End: 0x400, Pos: 0x3F0, Clock: at(5)}}
	p := &replay{run: backup.RestoreRun{Restore: &store.Restore{TargetTime: new(at(3))}}}
	log := msgSeg + seg + "\" from archive\n"
	why := "before " + at(4).Format("2006-01-02 15:04:05.999999-07") // the commit that made it stop
	for name, x := range map[string]struct {
		x      polled
		target bool
		code   string
	}{
		"at a later commit":                {polled{tli: "1", end: 0x310, why: why, log: log + before + msgReady}, true, ""},
		"after one":                        {polled{tli: "1", end: 0x310, why: "after" + why[6:], log: log + after + msgReady}, true, ""},
		"exactly where the log was":        {polled{tli: "1", end: 0x2F0, why: why, log: log + before + msgReady}, true, ""},
		"a commit with a wrong time":       {polled{tli: "1", end: 0x2EF, why: "before 2027-01-01 00:00:00+00", log: log + before + msgReady}, true, "clock_jumped"},
		"it lies before log of an earlier": {polled{tli: "1", end: 0x310, why: "before " + at(5.1).Format("2006-01-02 15:04:05.999999-07"), log: log + before + msgReady}, true, "clock_jumped"},
		"all of it, and then a wrong time": {polled{tli: "1", end: 0x3F0, why: "before 2027-01-01 00:00:00+00", log: log + before + msgReady}, true, ""},
		"it does not say why":              {polled{tli: "1", end: 0x310, why: why, log: log + msgReady}, true, "recovery_unproven"},
		"it does not say when":             {polled{tli: "1", end: 0x310, why: "before", log: log + before + msgReady}, true, "recovery_unproven"},
		"no position":                      {polled{why: why, log: log + before + msgReady}, true, "recovery_unproven"},
		"another recovery's history":       {polled{tli: "2", end: 0x310, why: why, log: log + before + msgReady}, true, "recovery_unproven"},
		"the end of the log":               {polled{tli: "1", end: 0x3F0, log: log + msgReady}, false, ""},
		"the last segment, cut short":      {polled{tli: "1", end: 0x3E0, log: log + msgReady}, false, "archive_damaged"},
		"not the last segment":             {polled{tli: "1", end: 0x3F0, log: msgSeg + "000000010000000000000008\" from archive\n" + msgReady}, false, "recovery_unproven"},
		"an older start's words, no proof": {polled{tli: "1", end: 0x3F0}, false, "recovery_unproven"},
	} {
		err := p.prove(&Chain{}, ps, x.x, x.target, seg)
		if x.code == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		wantProblem(t, err, x.code)
	}
}

// Edge 22: two restores of one database at the same position write to two
// archives, not over each other.
func TestTwoRestoresTwoChains(t *testing.T) {
	t.Parallel()
	pg := newFakePG(170002, segTest)
	r := newRig(t, pg)
	twin := newFakePG(170002, segTest)
	pg.with(func() { twin.sys, twin.tli, pg.tli = pg.sys, 2, 2 }) // both promoted from the same backup
	other := r.addEnv(r.env.ProjectID, "staging", twin)
	r.on()
	must(t, r.m.Set(r.ctx, other.ID, r.db, Change{Enabled: true}))
	r.protected()
	r.eventually("the twin too", func() bool {
		s, err := r.m.Status(r.ctx, other.ID, r.db, false)
		must(t, err)
		return s.State == StateProtected
	})
	pg.commit("mine", 100)
	twin.commit("theirs", 100)
	r.covered()
	a := r.chains()[0]
	bs, err := listChains(r.ctx, r.st, other.ID, r.db)
	must(t, err)
	if b := bs[0]; a.SystemID != b.SystemID || a.Timeline != b.Timeline || a.Prefix == b.Prefix || a.Slot == b.Slot {
		t.Fatalf("%+v\n%+v", a, b)
	}
	r.checkArchive(a)
}

// Edge 25: pieces from before a rotation of the master key stay readable.
func TestPiecesAfterKeyRotation(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("old key", 1000)
	r.covered()
	r.keys.mu.Lock()
	r.keys.k = backup.StaticKeys(bytes.Repeat([]byte{9}, 32), bytes.Repeat([]byte{7}, 32))
	r.keys.mu.Unlock()
	last := r.pg.commit("new key", 1000)
	r.pg.commit("later", 0)
	r.covered()
	_, c := r.restore(last.Ack)
	if want := r.pg.before(last.Ack); !slices.Equal(c.rows, want) {
		t.Fatalf("restored %q, want %q", c.rows, want)
	}
}

// The database was upgraded since: the copy runs the image its base backup was
// taken with, and the swap puts that image back too.
func TestRestoreAcrossMajorVersions(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(t, err)
	doc := *head.Document
	raw, _ := json.Marshal(doc.Resources)
	doc.Resources = map[string]*domain.Resource{}
	must(t, json.Unmarshal(raw, &doc.Resources))
	doc.Resources[r.db].Spec = json.RawMessage(`{"source":{"image":"postgres:18"}}`)
	addRevision(r, &doc)
	r.host.mu.Lock()
	r.host.versions = []string{"18.1", "17.2"} // the second container is made from the old image
	r.host.mu.Unlock()
	rs, c := r.restore(good.Ack)
	if !slices.Equal(c.rows, r.pg.before(good.Ack)) {
		t.Fatalf("restored %q", c.rows)
	}
	sw, err := r.bk.Swap(r.ctx, rs.ID, "db", "usr_test")
	must(t, err)
	cs, err := r.st.GetChangeset(r.ctx, sw.ChangesetID)
	must(t, err)
	found := false
	for _, p := range cs.Patches {
		var res domain.Resource
		if p.ResourceID == r.db && json.Unmarshal(p.Value, &res) == nil {
			found = strings.Contains(string(res.Spec), "postgres:17")
		}
	}
	if !found {
		t.Fatalf("the swap does not put the image back: %+v", cs.Patches)
	}
}

// The copy's settings must win over anything the restored files say, and it
// must not act on the world.
func TestCopyIsHarmless(t *testing.T) {
	b := &store.Backup{Meta: map[string]string{"shared_preload_libraries": "timescaledb, pg_cron", "max_prepared_transactions": "5"}}
	s := argsFor("/data/.kild-pitr-x", 64<<20, b, "current", nil)
	for _, want := range []string{"'listen_addresses=127.0.0.1'", "'max_worker_processes=0'", "'max_logical_replication_workers=0'", "'archive_mode=off'", "'primary_conninfo='", "'shared_preload_libraries=timescaledb, pg_cron'", "'max_prepared_transactions=5'", "'recovery_target_timeline=current'"} {
		if !strings.Contains(s, want) {
			t.Errorf("%s is missing: %s", want, s)
		}
	}
	if sh(`it's`) != `'it'\''s'` {
		t.Error("quoting")
	}
	// The work folder names the restore: an older restore's "done" inside a
	// base backup of a volume that is the data directory never counts.
	if !strings.Contains(shRun, workDir+"$KILD_RESTORE") || !strings.Contains(scriptUnpack, `[ "$x" = "$K" ] || rm -rf "$x"`) {
		t.Error("the work folder is not the restore's own")
	}
}
