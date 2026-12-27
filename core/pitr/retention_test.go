package pitr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// shelf is an archive made by hand next to a database whose switch is off. It
// has one piece of log a minute, 0x100 long, from 0x1000 to 0x4000, and three
// base backups that ended in minutes 0, 17 and 32. A cutoff before minute 17
// needs all of them, one before 32 the last two.
type shelf struct {
	*rig
	id  string // the chain
	dst backup.Destination
	t0  time.Time
	b   []*store.Backup
}

func newShelf(t *testing.T, ended bool) *shelf {
	t.Helper()
	r := newRig(t, newFakePG(170002, segTest))
	s := &shelf{rig: r, id: newChainID(), t0: time.Now().UTC().Add(-20 * 24 * time.Hour).Truncate(time.Millisecond)}
	d, err := r.bk.DefaultDestination(r.ctx)
	must(t, err)
	s.dst, _, err = r.bk.OpenDestination(r.ctx, d.ID)
	must(t, err)
	home := strings.ToLower(r.env.ProjectID + "/" + r.env.ID + "/" + r.db)
	c := &Chain{ID: s.id, ProjectID: r.env.ProjectID, EnvironmentID: r.env.ID, ResourceID: r.db, Name: "db", DestinationID: d.ID, Prefix: home + "/pitr/a",
		Timeline: 1, SegmentSize: 0x100, Start: 0x1000, KeepFrom: 0x1000, End: 0x4000, CoveredAt: s.min(47), StartedAt: s.min(-1)}
	if ended {
		end := s.min(47)
		c.EndedAt, c.EndCode, c.EndReason = &end, "turned_off", "Turned off."
	}
	must(t, putChain(r.ctx, r.st, c))
	must(t, putConfig(r.ctx, r.st, &Config{ProjectID: r.env.ProjectID, EnvironmentID: r.env.ID, ResourceID: r.db, Name: "db", DestinationID: d.ID}))
	for p := c.Start; p < c.End; p += 0x100 {
		s.put(piece{Start: p, End: p + 0x100, Pos: p + 0x100, Clock: s.min(float64(p-c.Start) / 0x100)}.key(c.Prefix, 1))
	}
	for _, x := range []struct {
		start, end LSN
		min        float64
	}{{0x1000, 0x1010, 0}, {0x2020, 0x2130, 17}, {0x3030, 0x3040, 32}} {
		b := base(domain.NewID("bkp"), s.id, x.start, x.end, s.min(x.min))
		b.ProjectID, b.EnvironmentID, b.ResourceID, b.ResourceName, b.DestinationID, b.Engine, b.Image = c.ProjectID, c.EnvironmentID, r.db, "db", d.ID, "postgres", "postgres:17"
		b.ObjectKey = home + "/" + strings.ToLower(b.ID) + ".kbk"
		must(t, r.st.CreateBackup(r.ctx, b))
		s.put(b.ObjectKey)
		s.b = append(s.b, b)
	}
	return s
}

func (s *shelf) min(m float64) time.Time { return s.t0.Add(time.Duration(m * float64(time.Minute))) }

func (s *shelf) put(key string) {
	s.t.Helper()
	must(s.t, s.dst.Put(s.ctx, key, bytes.NewReader([]byte("x")), 1))
}

// window makes the window begin at a minute.
func (s *shelf) window(min float64) {
	s.t.Helper()
	_, err := s.m.updateConfig(s.ctx, s.env.ID, s.db, func(c *Config) { c.WindowMs = time.Since(s.min(min)).Milliseconds() })
	must(s.t, err)
}

func (s *shelf) prune(min float64) {
	s.t.Helper()
	s.window(min)
	must(s.t, s.m.Prune(s.ctx, s.env.ID, s.db))
}

// has checks which base backups are left, by number, and which log.
func (s *shelf) has(when string, bases []int, pieces ...[2]LSN) {
	s.t.Helper()
	var got []int
	for i, b := range s.b {
		_, err := s.dst.Stat(s.ctx, b.ObjectKey)
		row, e := s.st.GetBackup(s.ctx, b.ID)
		if (err == nil) != (e == nil && row.State == store.BackupSucceeded) {
			s.t.Fatalf("%s: base backup %d: its object %v, its row %+v %v", when, i, err, row, e)
		}
		if err == nil {
			got = append(got, i)
		}
	}
	if !slices.Equal(got, bases) {
		s.t.Fatalf("%s: base backups %v are left, want %v", when, got, bases)
	}
	c := &Chain{Prefix: strings.ToLower(s.env.ProjectID+"/"+s.env.ID+"/"+s.db) + "/pitr/a", Timeline: 1}
	ps, err := listPieces(s.ctx, s.dst, c)
	must(s.t, err)
	want := 0
	for _, x := range pieces {
		if _, end, _ := run(ps, x[0]); end < x[1] {
			s.t.Fatalf("%s: the log from %s to %s is needed and ends at %s", when, x[0], x[1], end)
		}
		want += int(x[1]-x[0]) / 0x100
	}
	if len(ps) != want {
		s.t.Fatalf("%s: %d pieces of log are left, want %d", when, len(ps), want)
	}
}

// offered are the minutes in which something that can be restored begins.
func (s *shelf) offered() (out []float64) {
	ws, _ := windows(s.chains(), s.bases())
	for _, w := range ws {
		out = append(out, w.From.Sub(s.t0).Minutes())
	}
	return out
}

func (s *shelf) offers(when string, want ...float64) {
	s.t.Helper()
	if got := s.offered(); !slices.Equal(got, want) {
		s.t.Fatalf("%s: moments from minutes %v on are offered, want %v", when, got, want)
	}
}

func (s *shelf) pin(i int, on bool) {
	s.t.Helper()
	_, err := s.bk.Pin(s.ctx, s.b[i].ID, on)
	must(s.t, err)
}

// lose deletes the log between two positions, and returns what puts it back.
func (s *shelf) lose(from, to LSN) (back func()) {
	s.t.Helper()
	c := s.chains()[0]
	var keys []string
	for p := from; p < to; p += 0x100 {
		k := piece{Start: p, End: p + 0x100, Pos: p + 0x100, Clock: s.min(float64(p-c.Start) / 0x100)}.key(c.Prefix, 1)
		must(s.t, s.dst.Delete(s.ctx, k))
		keys = append(keys, k)
	}
	return func() {
		for _, k := range keys {
			s.put(k)
		}
	}
}

// away is a destination whose disk is not mounted: the folder is there and empty.
func (s *shelf) away() (back func()) {
	s.t.Helper()
	d, err := s.bk.DefaultDestination(s.ctx)
	must(s.t, err)
	move := func(raw json.RawMessage) {
		cur, err := s.st.GetBackupDestination(s.ctx, d.ID)
		must(s.t, err)
		cur.Config = raw
		must(s.t, s.st.UpdateBackupDestination(s.ctx, cur))
	}
	empty, _ := json.Marshal(map[string]string{"path": s.t.TempDir()})
	move(empty)
	return func() { move(d.Config) }
}

// reads is a restore that reads base backup i.
func (s *shelf) reads(i int, state string, resumable bool) *store.Restore {
	s.t.Helper()
	at := s.min(40)
	x := &store.Restore{ID: domain.NewID("rst"), Purpose: backup.PurposeRestore, BackupID: s.b[i].ID, SourceEnvironmentID: s.env.ID, SourceResourceID: s.db,
		TargetEnvironmentID: s.env.ID, TargetResourceID: s.db, State: state, Resumable: resumable, TargetTime: &at, ChainID: s.id}
	must(s.t, s.st.CreateRestore(s.ctx, x))
	return x
}

// between runs something right after one read of the store.
type between struct {
	store.Store
	after map[string]func()
}

func (b *between) ran(op string) {
	if f := b.after[op]; f != nil {
		delete(b.after, op)
		f()
	}
}

func (b *between) ListRestores(ctx context.Context, f store.RestoreFilter, p store.Page) (store.List[*store.Restore], error) {
	defer b.ran("restores")
	return b.Store.ListRestores(ctx, f, p)
}

func (b *between) ListBackups(ctx context.Context, f store.BackupFilter, p store.Page) (store.List[*store.Backup], error) {
	defer b.ran("backups")
	return b.Store.ListBackups(ctx, f, p)
}

// second is a manager over the same data that does f right after it read op.
func (s *shelf) second(op string, f func()) *Manager {
	return New(Options{Store: &between{s.st, map[string]func(){op: f}}, Config: s.cfg, Backups: s.bk, DataDir: s.t.TempDir()})
}

// What the window needs stays, what it does not need goes, and an archive from
// before it goes as a whole.
func TestShelfRetention(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.prune(10)
	s.has("minute 10", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	s.prune(25)
	s.has("minute 25", []int{1, 2}, [2]LSN{0x2000, 0x4000})
	s.offers("minute 25", 17)
	s.prune(40)
	s.has("minute 40", []int{2}, [2]LSN{0x3000, 0x4000})
	s.prune(60)
	s.has("minute 60", nil)
	if len(s.chains()) != 0 || s.countNotices("pitr.gap") != 0 {
		t.Fatalf("%d archives are left, %d notices", len(s.chains()), s.countNotices("pitr.gap"))
	}
}

// F1: a workspace's window counts, for retention as for what is shown.
func TestWorkspaceWindow(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true) // 20 days old
	p, err := s.st.GetProject(s.ctx, s.env.ProjectID)
	must(t, err)
	days := func(n int) int64 { return (time.Duration(n) * 24 * time.Hour).Milliseconds() }
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID}, "pitr.window", days(30), ""))
	must(t, s.m.Prune(s.ctx, s.env.ID, s.db))
	s.has("30 days for the workspace", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	if w := s.status().WindowMs; w != days(30) {
		t.Fatalf("the window shown is %d", w)
	}
	// A narrower scope still wins.
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeEnvironment, ID: s.env.ID}, "pitr.window", days(10), ""))
	must(t, s.m.Prune(s.ctx, s.env.ID, s.db))
	s.has("10 days for the environment", nil)
}

// F2: someone sets the host's clock a year ahead.
func TestClockSetForwardExpiresNothing(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.window(10)
	m := s.second("", nil)
	m.wall = func() time.Time { return time.Now().Add(365 * 24 * time.Hour) }
	must(t, m.Prune(s.ctx, s.env.ID, s.db))
	s.has("a year ahead", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	// One that is behind keeps more, and one that is right is believed.
	m.wall = func() time.Time { return time.Now().Add(-time.Hour) }
	if d := time.Since(m.now()); d < time.Hour || d > time.Hour+time.Minute {
		t.Fatalf("an hour behind: %s", d)
	}
	m.wall = time.Now
	if d := time.Since(m.now()); d < 0 || d > time.Minute {
		t.Fatalf("right: %s", d)
	}
}

// noSettings is a settings table that can't be read right now.
type noSettings struct{ config.Store }

func (noSettings) ListOverrides([]config.Ref) ([]config.Override, error) {
	return nil, errors.New("database is locked")
}

// F3: the resolver then says 7 days, whatever someone chose.
func TestUnreadableWindowDeletesNothing(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeEnvironment, ID: s.env.ID}, "pitr.window", (30*24*time.Hour).Milliseconds(), ""))
	cfg := config.NewResolver(noSettings{s.st.ConfigStore()}, nil)
	bk := backup.New(backup.Options{Store: s.st, Config: cfg, Keys: s.keys, DataDir: t.TempDir(), Components: s.comps})
	m := New(Options{Store: s.st, Config: cfg, Backups: bk, DataDir: t.TempDir()})
	p := s.problem(m.Prune(s.ctx, s.env.ID, s.db), "retention_unknown")
	if !strings.Contains(p.Why, "pitr.window") {
		t.Fatalf("%+v", p)
	}
	s.has("settings can't be read", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
}

// F4: someone pins a base backup after retention looked at the pins.
func TestPinWhilePruneRuns(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.window(40)
	must(t, s.second("restores", func() { s.pin(0, true) }).Prune(s.ctx, s.env.ID, s.db))
	s.has("pinned meanwhile", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	s.prune(40)
	s.has("the next pass", []int{0, 2}, [2]LSN{0x1000, 0x1100}, [2]LSN{0x3000, 0x4000})
	s.offers("the next pass", 0, 32)
}

// F4: someone starts a restore after retention looked at the restores.
func TestRestoreStartsWhilePruneRuns(t *testing.T) {
	t.Parallel()
	for name, pinned := range map[string]bool{"from one that goes": false, "from a pinned one that keeps only its own log": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newShelf(t, true)
			s.pin(0, pinned)
			s.window(40)
			var rs *store.Restore
			must(t, s.second("restores", func() { rs = s.start(s.min(10)) }).Prune(s.ctx, s.env.ID, s.db))
			b, err := s.st.GetBackup(s.ctx, rs.BackupID)
			must(t, err)
			if _, _, ps, _, err := s.m.source(s.ctx, rs, b); err != nil || b.ID != s.b[0].ID || ps[0].Start != 0x1000 || ps[len(ps)-1].Clock.Before(s.min(10)) {
				t.Fatalf("the restore lost what it reads: %v", err)
			}
			if c := s.chains()[0]; c.KeepFrom != 0x1000 {
				t.Fatalf("the kept log begins at %s", c.KeepFrom)
			}
			// It is over: now the next pass does it.
			rs.State = store.RestoreAborted
			must(t, s.st.UpdateRestore(s.ctx, rs))
			s.prune(40)
			if pinned {
				s.has("after it", []int{0, 2}, [2]LSN{0x1000, 0x1100}, [2]LSN{0x3000, 0x4000})
			} else {
				s.has("after it", []int{2}, [2]LSN{0x3000, 0x4000})
			}
		})
	}
}

// F4 the other way round: retention runs after a restore picked its base
// backup and before it is written down.
func TestPruneWhileARestoreStarts(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	at := s.min(10)
	first := s.m
	s.second("backups", func() {
		s.window(40)
		must(t, first.Prune(s.ctx, s.env.ID, s.db))
	})
	_, err := s.bk.StartRestore(s.ctx, backup.RestoreRequest{SourceEnvironmentID: s.env.ID, SourceResourceID: s.db, TargetTime: &at})
	_ = s.problem(err, "target_before_window")
	s.has("retention went first", []int{2}, [2]LSN{0x3000, 0x4000})
}

// F5: an open restore keeps the log after its base backup, not only that one's
// own, also when the disk was away in between or its own log is damaged.
func TestOpenRestoreKeepsItsLog(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.pin(0, true)
	s.reads(1, store.RestoreRestoring, true)
	back := s.away()
	s.prune(40)
	back()
	s.prune(40)
	s.has("back", []int{0, 1, 2}, [2]LSN{0x1000, 0x1100}, [2]LSN{0x2000, 0x4000})
	s.pin(0, false)
	s.prune(60) // also when the archive is older than the window
	s.has("unpinned", []int{1, 2}, [2]LSN{0x2000, 0x4000})

	c := s.chains()[0]
	c.setHoles([]Cut{{From: s.min(16), To: s.min(32), Code: codeHole, Start: 0x2100, End: 0x3000}})
	if k := retain(c, s.bases(), map[string]bool{s.b[1].ID: true}, s.min(60)); len(k.drop) != 0 || k.from != 0x2000 || k.whole {
		t.Fatalf("its own log is missing for now: %+v", k)
	}
}

// F6: the restore that reads the oldest base backup is on the second page.
func TestManyOpenRestores(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.reads(0, store.RestorePreparing, true)
	must(t, s.st.Tx(s.ctx, func(tx store.Tx) error {
		for range 500 {
			if err := tx.CreateRestore(s.ctx, &store.Restore{ID: domain.NewID("rst"), Purpose: backup.PurposeTest, BackupID: s.b[2].ID, TargetEnvironmentID: s.env.ID, TargetResourceID: s.db, State: store.RestorePreparing}); err != nil {
				return err
			}
		}
		return nil
	}))
	s.prune(40)
	s.has("501 restores", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
}

// F19: a restore that failed for good reads nothing any more; one that can be
// resumed does.
func TestFailedRestoreHoldsNothing(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	rs := s.reads(0, store.RestoreFailed, true)
	s.prune(40)
	s.has("it can be resumed", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	rs.Resumable = false
	must(t, s.st.UpdateRestore(s.ctx, rs))
	s.reads(1, store.RestoreReady, true) // has its own copy of everything
	s.prune(40)
	s.has("it can't", []int{2}, [2]LSN{0x3000, 0x4000})
}

// F8: log is gone across two base backups, the first one pinned. It is not
// offered, however often retention looks and wherever the kept log begins.
func TestPinnedBaseWithoutItsLog(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.pin(0, true)
	back := s.lose(0x1000, 0x2100)
	for _, min := range []float64{20, 20, 40, 40, 40} {
		s.prune(min)
		s.offers(fmt.Sprintf("minute %v", min), 32)
	}
	at := s.min(0)
	_, err := s.m.Plan(s.ctx, s.env.ID, s.db, s.id, at)
	_ = s.problem(err, "target_before_window")
	if n := s.countNotices("pitr.gap"); n != 1 {
		t.Fatalf("people were told %d times", n)
	}
	back()
	s.prune(40)
	s.offers("the log is back", 0, 32)
	s.has("the log is back", []int{0, 2}, [2]LSN{0x1000, 0x1100}, [2]LSN{0x3000, 0x4000})

	// The kept log begins inside the hole.
	c := &Chain{ID: "a", SegmentSize: 0x100, Start: 0x1000, KeepFrom: 0x2000, End: 0x4000, CoveredAt: at.Add(time.Hour)}
	c.setHoles([]Cut{{To: s.min(32), Code: codeHole, Start: 0x1000, End: 0x3000}})
	b := base("b1", "a", 0x1000, 0x1010, at)
	b.Pinned = true
	bs := []*store.Backup{b, base("b3", "a", 0x3030, 0x3040, s.min(32))}
	var ps []piece
	for p := LSN(0x3000); p < 0x4000; p += 0x100 {
		ps = append(ps, piece{Start: p, End: p + 0x100})
	}
	for range 2 {
		v := look(c, bs, ps)
		c.setHoles(v.cuts)
		if got := basesOf(c, bs); len(got) != 1 || got[0].ID != "b3" || v.lost != nil {
			t.Fatalf("offered %+v, cuts %+v, told of %+v", got, c.Cuts, v.lost)
		}
	}
	if look(c, bs, ps).news {
		t.Fatal("the same hole is written down each time")
	}
}

// F10: the window has long passed the pinned base backup when its log goes.
func TestPinnedBaseLosesItsLogLater(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.pin(0, true)
	s.prune(40)
	s.offers("before", 0, 32)
	back := s.lose(0x1000, 0x1100)
	s.prune(40)
	s.offers("without its log", 32)
	if n := s.hasNotice("pitr.gap"); n == nil || !strings.Contains(n.Body, "The base backup of ") {
		t.Fatalf("%+v", n)
	}
	back()
	s.prune(40)
	s.offers("its log is back", 0, 32)
	if s.countNotices("pitr.gap") != 1 {
		t.Fatal("people were told that something is back")
	}
}

// F9 and F17: an archive expires while the disk is away. Nothing is given up
// for something that can't be seen, so nothing is left behind there either.
func TestExpiresWhileAway(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.pin(0, true)
	back := s.away()
	for range 3 {
		s.prune(60)
	}
	if len(s.bases()) != 3 || len(s.chains()) != 1 || len(s.offered()) != 0 {
		t.Fatalf("away: %d base backups, %d archives, offered %v", len(s.bases()), len(s.chains()), s.offered())
	}
	if n := s.countNotices("pitr.gap"); n != 1 {
		t.Fatalf("people were told %d times", n)
	}
	back()
	s.prune(60)
	s.has("back", []int{0}, [2]LSN{0x1000, 0x1100})
	s.offers("back", 0)
	// Only the pinned one is left, and the disk is away while it is unpinned.
	s.pin(0, false)
	back = s.away()
	s.prune(60)
	back()
	s.has("unpinned while away", []int{0}, [2]LSN{0x1000, 0x1100})
	s.prune(60)
	left, err := s.dst.List(s.ctx, "")
	must(t, err)
	if len(left) != 0 || len(s.bases()) != 0 || len(s.chains()) != 0 {
		t.Fatalf("left behind: %+v", left)
	}
}

// F20: the kept log moved on, and something stopped Kild before the old was deleted.
func TestLeftoverLogIsDeletedLater(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.pin(0, true)
	must(t, s.bk.Delete(s.ctx, s.b[1]))
	_, err := s.m.updateChain(s.ctx, s.id, func(c *Chain) { c.KeepFrom = 0x3000 })
	must(t, err)
	s.prune(40)
	s.has("the next pass", []int{0, 2}, [2]LSN{0x1000, 0x1100}, [2]LSN{0x3000, 0x4000})
}

// F11 and F13: the object of a base backup is gone. It does not count as the
// one the window needs, and is not offered.
func TestMissingBaseObject(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	must(t, s.dst.Delete(s.ctx, s.b[1].ObjectKey))
	for range 2 {
		s.prune(25)
	}
	if _, err := s.dst.Stat(s.ctx, s.b[0].ObjectKey); err != nil {
		t.Fatalf("the base backup the window needs now: %v", err)
	}
	if c := s.chains()[0]; c.KeepFrom != 0x1000 || !slices.Equal(c.Gone, []string{s.b[1].ID}) {
		t.Fatalf("%+v", c)
	}
	s.offers("the middle one is gone", 0)
	b, err := s.m.Plan(s.ctx, s.env.ID, s.db, "", s.min(25))
	must(t, err)
	if b.ID != s.b[0].ID {
		t.Fatalf("minute 25 is restored from %s, which is gone", b.ID)
	}
	if n := s.hasNotice("pitr.gap"); n == nil || !strings.Contains(n.Body, s.b[1].ID) || s.countNotices("pitr.gap") != 1 {
		t.Fatalf("notice: %+v", n)
	}
	s.put(s.b[1].ObjectKey)
	s.prune(25)
	s.has("it is back", []int{1, 2}, [2]LSN{0x2000, 0x4000})
}

// deny is a destination that refuses one kind of question.
type deny struct {
	backup.Destination
	list, stat error
}

func (d deny) List(ctx context.Context, prefix string) ([]backup.ObjectInfo, error) {
	if d.list != nil {
		return nil, d.list
	}
	l, err := d.Destination.List(ctx, prefix)
	return l[:len(l)/2], err // an eventually consistent one
}

func (d deny) Stat(ctx context.Context, key string) (backup.ObjectInfo, error) {
	if d.stat != nil {
		return backup.ObjectInfo{}, d.stat
	}
	return d.Destination.Stat(ctx, key)
}

// Only an object the destination itself calls absent is missing.
func TestOnlyAbsentIsMissing(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	no := errors.New("access denied")
	for name, d := range map[string]deny{"list": {s.dst, no, nil}, "stat": {s.dst, nil, no}} {
		if gone, err := missingObjects(s.ctx, d, s.b); !errors.Is(err, no) || gone != nil {
			t.Errorf("%s is refused: %v, %v", name, gone, err)
		}
	}
	if gone, err := missingObjects(s.ctx, deny{Destination: s.dst}, s.b); err != nil || gone != nil {
		t.Errorf("half a list: %v, %v", gone, err)
	}
}

// F15: retention moved the kept start since the session read the archive.
func TestNothingThereWithAnOlderRecord(t *testing.T) {
	t.Parallel()
	s := newShelf(t, false)
	old := s.chains()[0]
	_, err := s.m.updateChain(s.ctx, s.id, func(c *Chain) { c.KeepFrom = 0x2000 })
	must(t, err)
	back := s.away()
	defer back()
	d, _, err := s.bk.OpenDestination(s.ctx, old.DestinationID)
	must(t, err)
	if v, err := s.m.archive(s.ctx, d, old); err != nil || !v.empty || v.whole {
		t.Fatalf("a disk that is not mounted looks like a hole: %+v %v", v, err)
	}
}

// The host's clock is long ago for a moment: the archive ends "60 days ago",
// though it holds log that is newer.
func TestEndedWhileTheClockWasBehind(t *testing.T) {
	t.Parallel()
	day := 24 * time.Hour
	for name, x := range map[string]struct {
		covered time.Time // where the archive reached
		window  float64   // minute
	}{
		"log inside the window":       {time.Time{}, -10 * 24 * 60},
		"nothing written for a while": {time.Now().UTC().Add(-time.Hour), 60},
	} {
		s := newShelf(t, false)
		bad := time.Now().UTC().Add(-60 * day)
		_, err := s.m.updateChain(s.ctx, s.id, func(c *Chain) {
			if !x.covered.IsZero() {
				c.CoveredAt = x.covered
			}
			c.distrust(bad, 60*day)
			c.EndedAt, c.EndCode = &bad, "clock_moved_back"
		})
		must(t, err)
		s.prune(x.window)
		s.has(name, []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	}
	// The host slept before that, so Kild counts less time than passed, and the archive's end lies ahead of it.
	s := newShelf(t, true)
	s.m.wall = func() time.Time { return time.Now().Add(30 * day) }
	_, err := s.m.updateChain(s.ctx, s.id, func(c *Chain) {
		bad := s.min(-1e5)
		c.CoveredAt = time.Now().UTC().Add(29 * day)
		c.distrust(bad, 60*day)
		c.EndedAt = &bad
	})
	must(t, err)
	s.prune(60)
	s.has("the host slept", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	// Its log and base backups are older than the window too: it goes.
	s = newShelf(t, true)
	_, err = s.m.updateChain(s.ctx, s.id, func(c *Chain) { bad := s.min(-1e5); c.distrust(bad, 60*day); c.EndedAt = &bad })
	must(t, err)
	s.prune(60)
	if len(s.bases()) != 0 || len(s.chains()) != 0 {
		t.Fatalf("%d base backups and %d archives are left", len(s.bases()), len(s.chains()))
	}
}

// An archive ends in one write: a crash in between would leave one that looks
// open for ever, and that retention never ends.
func TestEndsInOneWrite(t *testing.T) {
	t.Parallel()
	s := newShelf(t, false)
	_, err := s.m.updateConfig(s.ctx, s.env.ID, s.db, func(c *Config) { c.ChainID = s.id })
	must(t, err)
	m := s.second("", nil)
	m.st = &crashes{Store: s.st}
	err = m.endChain(s.ctx, s.chains()[0], "turned_off", "Turned off.")
	if c := s.chains()[0]; err != nil || c.EndedAt == nil || s.config().ChainID != "" {
		t.Fatalf("%v, ended %v, open %q", err, c.EndedAt, s.config().ChainID)
	}
}

// crashes is a store that goes away after its first write.
type crashes struct {
	store.Store
	n int
}

func (c *crashes) write() (err error) {
	if c.n++; c.n > 1 {
		err = errors.New("crashed")
	}
	return err
}

func (c *crashes) PutRecord(ctx context.Context, r *store.Record) error {
	if err := c.write(); err != nil {
		return err
	}
	return c.Store.PutRecord(ctx, r)
}

func (c *crashes) Tx(ctx context.Context, f func(store.Tx) error) error {
	if err := c.write(); err != nil {
		return err
	}
	return c.Store.Tx(ctx, f)
}

// Nothing reads the archive of a sleeping database, so retention tells people
// that a part of it is gone.
func TestAsleepWithMissingLog(t *testing.T) {
	t.Parallel()
	s := newShelf(t, false)
	ds, err := s.st.ServingDeployments(s.ctx, s.env.ID)
	must(t, err)
	_, err = s.st.TransitionDeployment(s.ctx, ds[s.db].ID, domain.DeployActive, domain.DeploySleeping, "", "")
	must(t, err)
	back := s.away()
	s.prune(25)
	if back(); s.countNotices("pitr.gap") != 0 {
		t.Fatal("a disk that is away looks like a hole")
	}
	s.lose(0x3f00, 0x4000)
	for range 2 {
		s.prune(25)
	}
	if n := s.countNotices("pitr.gap"); n != 1 {
		t.Fatalf("people were told %d times", n)
	}
	if ws, _ := windows(s.chains(), s.bases()); len(ws) != 1 || !ws[0].To.Equal(s.min(46)) {
		t.Fatalf("offered: %+v, the log ends in minute 46", ws)
	}
	s.has("nothing is deleted", []int{0, 1, 2}, [2]LSN{0x1000, 0x3f00})
}

// Someone removed the destination of an archive without base backups.
func TestDestinationRemoved(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	s.window(10)
	id := s.chains()[0].DestinationID
	for i, b := range s.b {
		if err := s.st.DeleteBackupDestination(s.ctx, id); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("removed with %d base backups there: %v", 3-i, err)
		}
		must(t, s.bk.Delete(s.ctx, b))
	}
	must(t, s.st.DeleteBackupDestination(s.ctx, id))
	must(t, s.m.Prune(s.ctx, s.env.ID, s.db))
	if len(s.chains()) != 0 {
		t.Fatal("its record stays for ever")
	}
}

// F18: retention finds archives that have no base backup at all.
func TestArchivedWithoutBackups(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true)
	for _, b := range s.b {
		must(t, s.bk.Delete(s.ctx, b))
	}
	got, err := s.m.Archived(s.ctx)
	must(t, err)
	if !slices.Equal(got, []backup.Archived{{EnvironmentID: s.env.ID, ResourceID: s.db}}) {
		t.Fatalf("%+v", got)
	}
	s.prune(10)
	left, err := s.dst.List(s.ctx, "")
	must(t, err)
	if len(left) != 0 || len(s.chains()) != 0 {
		t.Fatalf("%d objects and %d archives are left", len(left), len(s.chains()))
	}
}

// F23: base backups keep failing and the archive has none.
func TestBaseBackupsKeepFailing(t *testing.T) {
	t.Parallel()
	s := newShelf(t, false)
	for _, b := range s.b {
		must(t, s.bk.Delete(s.ctx, b))
	}
	s.shutdown() // its check would end the archive, which is not turned on here
	s.set("pitr.base.warn_after", 3)
	_, err := s.m.updateConfig(s.ctx, s.env.ID, s.db, func(c *Config) { c.ChainID = s.id })
	must(t, err)
	fail := func() {
		s.m.BaseDone(s.ctx, &store.Backup{ID: "bkp_x", ProjectID: s.env.ProjectID, EnvironmentID: s.env.ID, ResourceID: s.db, ResourceName: "db", Method: backup.MethodBase, State: store.BackupFailed,
			Error: &store.BackupError{Code: "base_failed", What: "It failed", Why: "A reason.", Fix: "A fix."}})
	}
	for i, want := range []int{1, 1, 2, 2, 2} {
		if fail(); s.countNotices("backup.failed") != want {
			t.Fatalf("failure %d: people were told %d times, want %d", i+1, s.countNotices("backup.failed"), want)
		}
	}
	s.mu.Lock()
	last := s.notices[len(s.notices)-1]
	s.mu.Unlock()
	if !strings.Contains(last.Body, "3 base backups in a row failed") || !strings.Contains(last.Body, "A fix.") {
		t.Fatalf("%+v", last)
	}
	s.has("nothing is deleted for it", nil, [2]LSN{0x1000, 0x4000})
}

// F11 on a running archive: the next base backup is taken now, not in a day.
func TestMissingBaseIsReplaced(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("row", 100)
	r.covered()
	c := r.chains()[0]
	dst, _, err := r.bk.OpenDestination(r.ctx, c.DestinationID)
	must(t, err)
	lost := r.bases()[0]
	must(t, dst.Delete(r.ctx, lost.ObjectKey))
	must(t, r.m.Prune(r.ctx, r.env.ID, r.db))
	r.eventually("another base backup", func() bool {
		return slices.ContainsFunc(basesOf(r.chains()[0], r.bases()), func(b baseInfo) bool { return b.ID != lost.ID })
	})
	if cs := r.chains(); len(cs) != 1 || cs[0].EndedAt != nil {
		t.Fatalf("a needless gap: %+v", cs[0])
	}
}

// F12: with synchronous_commit = off someone commits right after the base
// backup, which ends at the end of a segment. Its moment has that commit, also
// when only its own log is left.
func TestBaseMomentHasUnflushedCommit(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.with(func() {
		r.pg.based = func() {
			r.pg.with(func() {
				end := r.pg.end()
				r.pg.write("switch", int(end.segStart(segTest)+segTest-end)-13-len("switch")-1, r.pg.now())
				r.pg.flushed = r.pg.end()
				r.pg.write("not flushed", 100, r.pg.now())
			})
		}
	})
	b, err := r.m.TakeBase(r.ctx, r.env.ID, r.db, "")
	must(t, err)
	r.eventually("the base backup ended", func() bool { x, _ := r.st.GetBackup(r.ctx, b.ID); return x.State == store.BackupSucceeded })
	r.pg.with(func() { r.pg.flushed = 0 })
	r.pg.commit("later", 3*segTest)
	r.covered()
	_, err = r.bk.Pin(r.ctx, b.ID, true)
	must(t, err)
	next, err := r.m.TakeBase(r.ctx, r.env.ID, r.db, "")
	must(t, err)
	r.eventually("the next one is usable", func() bool {
		return slices.ContainsFunc(basesOf(r.chains()[0], r.bases()), func(x baseInfo) bool { return x.ID == next.ID })
	})
	must(t, r.m.pruneChain(r.ctx, r.chains()[0], time.Now()))
	pin, err := r.st.GetBackup(r.ctx, b.ID)
	must(t, err)
	info, _ := readBase(pin)
	if c := r.chains()[0]; c.KeepFrom <= info.End {
		t.Fatalf("the log after it is still there: %s", c.KeepFrom)
	}
	_, got := r.restore(info.EndTime)
	if want := r.pg.before(info.EndTime); !slices.Equal(got.rows, want) || !slices.Contains(got.rows, "not flushed") {
		t.Fatalf("restored %q, want %q", got.rows, want)
	}
}

// A shorter window says first which base backups go, of the setting and of one
// archive, and it says what Prune then does.
func TestLessWindow(t *testing.T) {
	t.Parallel()
	s := newShelf(t, true) // 20 days old
	p, err := s.st.GetProject(s.ctx, s.env.ProjectID)
	must(t, err)
	days := func(n int) int64 { return (time.Duration(n) * 24 * time.Hour).Milliseconds() }
	ws := config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID}
	must(t, s.cfg.Set(ws, WindowKey, days(30), ""))
	less := func(ref config.Ref, v any) int {
		t.Helper()
		now, err := s.cfg.With(ref, WindowKey, v)
		must(t, err)
		ls, err := s.m.Less(s.ctx, now)
		must(t, err)
		n := 0
		for _, l := range ls {
			n += l.Count
		}
		return n
	}
	env := config.Ref{Scope: config.ScopeEnvironment, ID: s.env.ID}
	if a, b, c := less(env, days(40)), less(env, days(25)), less(config.Instance[0], days(1)); a != 0 || b != 0 || c != 0 {
		t.Fatalf("%d, %d and %d go, and all of it is in the window", a, b, c)
	}
	if a, b := less(env, days(10)), less(ws, nil); a != 3 || b != 3 { // the default is 7 days
		t.Fatalf("%d and %d go, want all 3", a, b)
	}
	l, err := s.m.LessWindow(s.ctx, s.env.ID, s.db, days(10))
	must(t, err)
	if l.Count != 3 || l.Oldest.IsZero() {
		t.Fatalf("%+v", l)
	}
	s.has("asking deletes nothing", []int{0, 1, 2}, [2]LSN{0x1000, 0x4000})
	must(t, s.cfg.Set(env, WindowKey, days(10), ""))
	must(t, s.m.Prune(s.ctx, s.env.ID, s.db))
	s.has("10 days", nil)
}
