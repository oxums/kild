package pitr

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// at is a moment of the test day, in minutes.
func at(min float64) time.Time {
	return time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC).Add(time.Duration(min * float64(time.Minute)))
}

func base(id, chain string, start, end LSN, done time.Time) *store.Backup {
	return &store.Backup{ID: id, Method: backup.MethodBase, State: store.BackupSucceeded, StartedAt: &done, FinishedAt: &done,
		Meta: map[string]string{"chain": chain, "start_lsn": start.String(), "end_lsn": end.String(), "end_time": done.Format(time.RFC3339Nano)}}
}

func addRevision(r *rig, doc *domain.Document) {
	r.t.Helper()
	head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(r.t, err)
	_, err = r.st.AppendRevision(r.ctx, r.env.ID, head.Number, doc, "test")
	must(r.t, err)
}

func wantProblem(t *testing.T, err error, code string, says ...string) {
	t.Helper()
	var p *backup.Problem
	if !errors.As(err, &p) || p.Code != code {
		t.Fatalf("want the problem %s, got %v", code, err)
	}
	for _, s := range says {
		if !strings.Contains(p.Why+" "+p.Fix, s) {
			t.Fatalf("%s does not say %q: %s %s", code, s, p.Why, p.Fix)
		}
	}
}

// Two archives with a gap: a from 14:00 to 14:30, b from 14:40 to 15:00.
func twoChains() ([]*Chain, []*store.Backup) {
	end := at(30)
	a := &Chain{ID: "a", SegmentSize: segTest, Start: 0x100000, KeepFrom: 0x100000, End: 0x900000, CoveredAt: at(30), EndedAt: &end, EndCode: "slot_lost", EndReason: "Postgres dropped the log.", StartedAt: at(-1)}
	b := &Chain{ID: "b", SegmentSize: segTest, Start: 0xB00000, KeepFrom: 0xB00000, End: 0xF00000, CoveredAt: at(60), StartedAt: at(35)}
	return []*Chain{a, b}, []*store.Backup{base("a1", "a", 0x100000, 0x200000, at(0)), base("a2", "a", 0x500000, 0x600000, at(20)), base("b1", "b", 0xB00000, 0xC00000, at(40))}
}

// An archive is of one volume, and each part of it says so. That of a group goes
// from one primary's volume to the next, and names them all, also those from
// before the group. One from before Kild wrote that down names none.
func TestWindowsNameTheirVolume(t *testing.T) {
	cs, bs := twoChains()
	cs[0].VolumeKey, cs[1].VolumeKey, cs[1].Group = "env_1-res_a", "env_1-res_b", true
	cs[0].Past = []string{"env_1-res_0"}
	cs[0].KeepFrom, cs[0].Cuts = 0x500000, []Cut{{From: at(25), To: at(26)}} // a single moment, and two parts
	ws, _ := windows(cs, bs)
	var got []string
	for _, w := range ws {
		got = append(got, w.ChainID+" "+strings.Join(w.Volumes, ","))
	}
	if want := []string{"a env_1-res_0,env_1-res_a", "a env_1-res_0,env_1-res_a", "a env_1-res_0,env_1-res_a", "b env_1-res_b"}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	cs[1].Group, cs[1].Forks = false, []Fork{{1, 0xC00000}}                  // a single one again, after a failover
	for tli, want := range map[uint32][]string{1: {"env_1-res_b"}, 2: nil} { // on the first it still reads the rest, from the volume it names
		cs[1].Timeline = tli
		if ws, _ = windows(cs, bs); !slices.Equal(ws[len(ws)-1].Volumes, want) {
			t.Fatalf("on timeline %d it names %q, want %q", tli, ws[len(ws)-1].Volumes, want)
		}
	}
}

// Edge 5: older than everything: refused, with the earliest moment.
func TestTargetBeforeWindow(t *testing.T) {
	cs, bs := twoChains()
	_, _, err := pick(cs, bs, "", at(-5), at(60))
	wantProblem(t, err, "target_before_window", "2026-12-21T14:00:00Z")
	_, _, err = pick(nil, nil, "", at(1), at(60))
	wantProblem(t, err, "no_archive", "kild backup pitr on")
}

// Edge 6: inside a gap: refused, with both edges and why.
func TestTargetInGap(t *testing.T) {
	cs, bs := twoChains()
	_, _, err := pick(cs, bs, "", at(35), at(60))
	wantProblem(t, err, "target_in_gap", "2026-12-21T14:30:00Z", "2026-12-21T14:40:00Z", "Postgres dropped the log.")
	for target, want := range map[float64]string{0: "a1", 19.99: "a1", 20: "a2", 30: "a2", 40: "b1", 60: "b1"} {
		_, b, err := pick(cs, bs, "", at(target), at(60))
		if err != nil || b.ID != want {
			t.Fatalf("minute %v: base %q, %v; want %q", target, b.ID, err, want)
		}
	}
	// Two archives hold the moment (the clock went back): the newest, or the one asked for.
	cs[1].CoveredAt, bs[2].Meta["end_time"] = at(60), at(10).Format(time.RFC3339Nano)
	if c, _, err := pick(cs, bs, "", at(25), at(60)); err != nil || c.ID != "b" {
		t.Fatalf("newest: %v %v", c, err)
	}
	if c, _, err := pick(cs, bs, "a", at(25), at(60)); err != nil || c.ID != "a" {
		t.Fatalf("asked for a: %v %v", c, err)
	}
}

// Edge 7: after the last commit is the same data; after the archive's end is refused.
func TestTargetAfterLastCommit(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	r.pg.commit("the last one", 100)
	r.covered()
	time.Sleep(20 * time.Millisecond)
	r.covered() // nothing was written: only the clock moves
	now := *r.status().CoveredAt
	rs, c := r.restore(now)
	if want := r.pg.before(now); !slices.Equal(c.rows, want) || c.target {
		t.Fatalf("restored %q (still with a target: %v), want %q", c.rows, c.target, want)
	}
	if rs.TargetTime == nil || !rs.TargetTime.Equal(now) || rs.PreviewUntil == nil {
		t.Fatalf("restore: %+v", rs)
	}
	cs, bs := twoChains()
	_, _, err := pick(cs, bs, "", at(61), at(70))
	wantProblem(t, err, "target_not_archived", "2026-12-21T15:00:00Z", "same data")
	_, _, err = pick(cs, bs, "", at(71), at(70))
	wantProblem(t, err, "target_in_future", "offset")
}

// Edge 8: only a time with its offset is a moment.
func TestTargetTimeParsing(t *testing.T) {
	got, err := ParseTarget(" 2026-12-21T14:02:00.123456+01:00 ")
	if err != nil || !got.Equal(time.Date(2026, 12, 21, 13, 2, 0, 123456000, time.UTC)) {
		t.Fatalf("%v %v", got, err)
	}
	// The hour that repeats: the offset says which one.
	first, _ := ParseTarget("2026-10-25T02:30:00+02:00")
	second, _ := ParseTarget("2026-10-25T02:30:00+01:00")
	if second.Sub(first) != time.Hour {
		t.Fatalf("%s and %s", first, second)
	}
	for _, bad := range []string{"", "2026-12-21 14:02", "2026-12-21T14:02:00", "yesterday", "14:02"} {
		_, err := ParseTarget(bad)
		wantProblem(t, err, "bad_target_time", "offset")
	}
	b := &store.Backup{Meta: map[string]string{}}
	if s := argsFor("/w", 128<<20, b, "current", &got); !strings.Contains(s, `'recovery_target_time=2026-12-21 13:02:00.123456+00'`) || !strings.Contains(s, "shared_buffers=131072kB") {
		t.Fatalf("args: %s", s)
	}
	if s := argsFor("/w", 128<<20, b, "current", nil); !strings.Contains(s, `'recovery_target_time='`) {
		t.Fatalf("args without a target: %s", s)
	}
}

// Edge 4: pieces of any size become the segment files Postgres wrote.
func TestSegmentsFromPieces(t *testing.T) {
	const seg = 1 << 20
	log := make([]byte, 3*seg+777)
	for i := range log {
		log[i] = byte(i*7 + i>>8 + 1)
	}
	origin := LSN(0x1_FFE00000) // crosses into the next 4 GiB: names change shape
	cut := func(from, to int) piece { return piece{Tli: 3, Start: origin + LSN(from), End: origin + LSN(to)} }
	open := func(p piece) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(log[p.Start-origin : p.End-origin])), nil
	}
	ps := []piece{cut(0, 100), cut(100, seg), cut(seg, seg+5000), cut(seg+5000, 2*seg), cut(2*seg, 3*seg), cut(3*seg, len(log))}
	ps = append(ps, cut(100, 90000), cut(seg, seg+10)) // an upload that finished after Kild gave up on it
	joined, end, hole := run(ps, origin)
	if hole || end != origin+LSN(len(log)) {
		t.Fatalf("run ends at %s, hole %v", end, hole)
	}
	var out bytes.Buffer
	last, err := writeSegments(&out, seg, origin+LSN(seg)+4321, joined[2:], open, func(piece) {})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"00000003" + "00000001" + "00000FFF", "00000003" + "00000002" + "00000000", "00000003" + "00000002" + "00000001"}
	if last != want[2] {
		t.Fatalf("last segment %s", last)
	}
	tr := tar.NewReader(&out)
	for i := range want {
		h, err := tr.Next()
		if err != nil || h.Name != want[i] || h.Size != seg {
			t.Fatalf("segment %d: %+v %v", i, h, err)
		}
		b, _ := io.ReadAll(tr)
		exp := make([]byte, seg)
		copy(exp, log[(i+1)*seg:])
		if !bytes.Equal(b, exp) {
			t.Fatalf("segment %s differs", h.Name)
		}
	}
	// A piece in the middle is missing: that is a hole, and never glued over.
	if _, end, hole := run(slices.Delete(slices.Clone(ps[:6]), 3, 4), origin); !hole || end != origin+seg+5000 {
		t.Fatalf("missing piece: end %s hole %v", end, hole)
	}
	if _, err := writeSegments(io.Discard, seg, origin, []piece{ps[0], ps[2]}, open, func(piece) {}); err == nil {
		t.Fatal("pieces that do not join were written")
	}
	short := func(p piece) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(make([]byte, 50))), nil }
	_, err = writeSegments(io.Discard, seg, origin, ps[:1], short, func(piece) {})
	wantProblem(t, err, "archive_damaged", "lifecycle"[:0])
	long := func(p piece) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(make([]byte, 101))), nil }
	if _, err = writeSegments(io.Discard, seg, origin, ps[:1], long, func(piece) {}); err == nil {
		t.Fatal("a piece longer than its name says was accepted")
	}
	// Names round-trip, in log order, and claim nothing they do not know.
	p := piece{Start: 0xF00, End: 0x1000, Pos: 0xFFF, Clock: at(1).Add(123456789)}
	k := p.key("a/b", 1)
	got, ok := parsePiece(backup.ObjectInfo{Key: k, Size: 9})
	if !ok || got.Start != p.Start || got.End != p.End || got.Pos != p.Pos || got.Clock.After(p.Clock) || p.Clock.Sub(got.Clock) >= time.Millisecond {
		t.Fatalf("%s: %+v", k, got)
	}
	if q := (piece{Start: 0x1000, End: 0x10000000000}).key("a/b", 1); k >= q {
		t.Fatalf("%s sorts after %s", k, q)
	}
	for _, bad := range []string{"x", "a/b/wal/00000001/1-2-3-4.kbk", strings.Replace(k, ".kbk", ".kbk.json", 1)} {
		if _, ok := parsePiece(backup.ObjectInfo{Key: bad}); ok {
			t.Fatalf("%s was read as a piece", bad)
		}
	}
}

// What a restore fetches: up to the first piece that holds the moment, and one
// more; never across a hole.
func TestNeededPieces(t *testing.T) {
	c := &Chain{ID: "a", Prefix: "p", SegmentSize: 0x100, Start: 0x1000, KeepFrom: 0x1000, End: 0x1500, CoveredAt: at(10)}
	b, _ := readBase(base("b", "a", 0x1050, 0x1150, at(1)))
	ps := []piece{{Start: 0x1000, End: 0x1100, Clock: at(0)}, {Start: 0x1100, End: 0x1200, Clock: at(2)}, {Start: 0x1200, End: 0x1300, Clock: at(4)}, {Start: 0x1300, End: 0x1400, Clock: at(6)}, {Start: 0x1400, End: 0x1500, Clock: at(8)}}
	for target, n := range map[float64]int{1: 3, 2: 3, 3: 4, 6: 5, 8: 5, 9.5: 5} {
		got, err := needed(c, b, ps, at(target))
		if err != nil || len(got) != n {
			t.Fatalf("minute %v: %d pieces, %v; want %d", target, len(got), err, n)
		}
	}
	_, err := needed(c, b, slices.Delete(slices.Clone(ps), 2, 3), at(5))
	wantProblem(t, err, "archive_incomplete", "2026-12-21T14:02:00Z")
	_, err = needed(c, b, ps[:3], at(9)) // the end of the archive is gone
	wantProblem(t, err, "archive_incomplete")
	_, err = needed(c, b, ps[1:], at(5)) // its beginning
	wantProblem(t, err, "archive_incomplete")
}

// Edge 24: the base backup before the window stays, with the log since then.
func TestRetentionKeepsNeededBase(t *testing.T) {
	ids := func(bs []baseInfo) (out []string) {
		for _, b := range bs {
			out = append(out, b.ID)
		}
		return out
	}
	mk := func() (*Chain, []*store.Backup) {
		return &Chain{ID: "a", SegmentSize: 0x100, Start: 0x1000, KeepFrom: 0x1000, End: 0x5000, CoveredAt: at(50)},
			[]*store.Backup{base("b1", "a", 0x1000, 0x1010, at(0)), base("b2", "a", 0x2020, 0x2030, at(10)), base("b3", "a", 0x3030, 0x3040, at(20)), base("b4", "a", 0x4040, 0x4050, at(30))}
	}
	c, bs := mk()
	if k := retain(c, bs, nil, at(25)); !slices.Equal(ids(k.drop), []string{"b1", "b2"}) || k.from != 0x3000 || k.whole {
		t.Fatalf("minute 25: %+v", k)
	}
	if k := retain(c, bs, nil, at(-5)); len(k.drop) != 0 || k.from != 0x1000 {
		t.Fatalf("nothing is older than the window: %+v", k)
	}
	if k := retain(c, bs, nil, at(500)); !slices.Equal(ids(k.drop), []string{"b1", "b2", "b3"}) || k.from != 0x4000 || k.whole {
		t.Fatalf("a running archive always keeps its newest base: %+v", k)
	}
	if k := retain(c, bs, map[string]bool{"b2": true}, at(25)); !slices.Equal(ids(k.drop), []string{"b1"}) || k.from != 0x2000 {
		t.Fatalf("an open restore reads b2: %+v", k)
	}
	bs[0].Pinned = true
	if k := retain(c, bs, nil, at(25)); !slices.Equal(ids(k.drop), []string{"b2"}) || !slices.Equal(ids(k.pinned), []string{"b1"}) || k.from != 0x3000 {
		t.Fatalf("a pinned base: %+v", k)
	}
	// One is running, or the archive has not passed it: its log stays.
	c, bs = mk()
	bs = append(bs, &store.Backup{ID: "b5", Method: backup.MethodBase, State: store.BackupRunning, Meta: map[string]string{"chain": "a"}})
	if k := retain(c, bs[4:], nil, at(25)); k.from != 0x1000 || k.whole {
		t.Fatalf("the first base is running: %+v", k)
	}
	c, bs = mk()
	c.End = 0x4045
	if k := retain(c, bs, nil, at(500)); !slices.Equal(ids(k.drop), []string{"b1", "b2"}) || k.from != 0x3000 {
		t.Fatalf("b4 is not usable yet, so b3 is still needed: %+v", k)
	}
	// Ended: it goes as a whole once its last moment left the window.
	c, bs = mk()
	end := at(50)
	c.EndedAt = &end
	if k := retain(c, bs, nil, at(45)); k.whole || k.from != 0x4000 {
		t.Fatalf("its last minutes are inside the window: %+v", k)
	}
	if k := retain(c, bs, nil, at(51)); !k.whole || len(k.drop) != 4 {
		t.Fatalf("it is older than the window: %+v", k)
	}
	if k := retain(c, nil, nil, time.Time{}); !k.whole {
		t.Fatalf("an ended archive without a base can restore nothing: %+v", k)
	}
}

// Retention against a real archive: everything still offered can be restored.
func TestPruneThenRestore(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.on()
	r.protected()
	var marks []fakeCommit
	for i := range 3 {
		marks = append(marks, r.pg.commit(fmt.Sprintf("row %d", i), segTest))
		r.covered()
		b, err := r.m.TakeBase(r.ctx, r.env.ID, r.db, "")
		must(t, err)
		r.eventually("the base backup is usable", func() bool {
			c := r.chains()[0]
			return slices.ContainsFunc(basesOf(c, r.bases()), func(x baseInfo) bool { return x.ID == b.ID })
		})
	}
	pin := r.bases()[0]
	pin.Pinned = true
	must(t, r.st.UpdateBackup(r.ctx, pin))
	c := r.chains()[0]
	bs := r.bases()
	must(t, r.m.pruneChain(r.ctx, c, time.Now()))
	left := r.bases()
	if len(left) != 2 || left[0].ID != pin.ID || left[1].ID != bs[3].ID {
		t.Fatalf("%d base backups left", len(left))
	}
	c = r.chains()[0]
	dst, _, err := r.bk.OpenDestination(r.ctx, c.DestinationID)
	must(t, err)
	ps, err := listPieces(r.ctx, dst, c)
	must(t, err)
	if len(ps) == 0 || c.KeepFrom <= c.Start {
		t.Fatalf("nothing was deleted: keep from %s, %d pieces", c.KeepFrom, len(ps))
	}
	r.eventually("the stream goes on", func() bool { r.m.Flush(r.ctx, r.env.ID, r.db, time.Now()); return r.status().State == StateProtected })
	r.checkArchive(r.chains()[0])
	if len(r.chains()) != 1 {
		t.Fatal("retention looked like a hole to the stream")
	}
	// The pinned base's own moment, and nothing between it and the window.
	info, _ := readBase(pin)
	_, got := r.restore(info.EndTime)
	if want := r.pg.before(info.EndTime); !slices.Equal(got.rows, want) {
		t.Fatalf("pinned: %q, want %q", got.rows, want)
	}
	_, err = r.m.Plan(r.ctx, r.env.ID, r.db, "", marks[1].At)
	_ = r.problem(err, "target_in_gap")
}

// slowList answers the first question last, with what was true when it was asked.
type slowList struct {
	store.Store
	asked atomic.Int32
	first chan struct{}
}

func (s *slowList) ListBackups(context.Context, store.BackupFilter, store.Page) (store.List[*store.Backup], error) {
	n := s.asked.Add(1)
	if n == 1 {
		<-s.first
	}
	return store.List[*store.Backup]{Items: []*store.Backup{{ID: fmt.Sprint(n), Method: backup.MethodBase}}}, nil
}

// Two that read the base backups at once must not leave the older list: the
// database would look unprotected, and get no base backup, until the next change.
func TestBasesAreNeverOlder(t *testing.T) {
	st := &slowList{first: make(chan struct{})}
	w := &worker{m: &Manager{st: st}, stale: true}
	var both sync.WaitGroup
	both.Go(func() { w.refresh(t.Context()) })
	for st.asked.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	w.set(func() { w.stale = true }) // a base backup is done
	both.Go(func() { w.refresh(t.Context()) })
	time.Sleep(50 * time.Millisecond) // time for the second to overtake, if it could
	close(st.first)
	both.Wait()
	if got := w.refresh(t.Context()); len(got) != 1 || got[0].ID != "2" {
		t.Fatalf("the list is from question %v, want 2", got[0].ID)
	}
}

func TestBaseDue(t *testing.T) {
	ok := func(min float64) *store.Backup { return base("b", "a", 1, 2, at(min)) }
	failed := func(min float64) *store.Backup {
		x := at(min)
		return &store.Backup{Method: backup.MethodBase, State: store.BackupFailed, FinishedAt: &x, Meta: map[string]string{"chain": "a"}}
	}
	running := &store.Backup{Method: backup.MethodBase, State: store.BackupRunning, Meta: map[string]string{"chain": "old"}}
	cut := failed(55) // the archive it was for ended while it ran
	cut.Meta["chain"] = "old"
	for name, x := range map[string]struct {
		bases []*store.Backup
		hours bool
		want  bool
	}{
		"none yet": {nil, true, true}, "none yet, outside the hours": {nil, false, true}, "fresh": {[]*store.Backup{ok(50)}, true, false},
		"old": {[]*store.Backup{ok(0)}, true, true}, "old, outside the hours": {[]*store.Backup{ok(0)}, false, false},
		"another archive's": {[]*store.Backup{base("b", "z", 1, 2, at(59))}, true, true}, "running": {[]*store.Backup{running}, true, false},
		"failed just now": {[]*store.Backup{failed(55)}, true, false}, "another archive's failed just now": {[]*store.Backup{cut}, true, true}, "failed a while ago": {[]*store.Backup{failed(40)}, true, true},
		"taken while the clock was ahead": {[]*store.Backup{ok(90)}, true, true}, "failed while the clock was ahead": {[]*store.Backup{ok(0), failed(90)}, true, true},
	} {
		if got := baseDue("a", x.bases, at(60), time.Hour, 15*time.Minute, x.hours); got != x.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	for _, x := range []struct {
		window string
		hour   int
		want   bool
	}{{"01:00-05:00", 3, true}, {"01:00-05:00", 5, false}, {"22:00-04:00", 23, true}, {"22:00-04:00", 3, true}, {"22:00-04:00", 12, false}, {"", 12, true}, {"nonsense", 12, true}, {"03:00-03:00", 12, true}, {"03:00-03:00", 3, true}} {
		if got := inHours(x.window, time.Date(2026, 1, 1, x.hour, 0, 0, 0, time.UTC)); got != x.want {
			t.Errorf("%q at %d: %v", x.window, x.hour, got)
		}
	}
}

// Edges 11, 13, 14 and warnings: what a server's settings refuse.
func TestPreflightServerSettings(t *testing.T) {
	good := func() *facts {
		return &facts{Version: 170002, Settings: map[string]setting{"wal_level": {"replica", ""}, "max_wal_senders": {"10", ""}, "max_replication_slots": {"2", ""}, "fsync": {"on", ""}}}
	}
	if p := check("db", good()); p != nil {
		t.Fatalf("a normal server: %v", p)
	}
	for code, change := range map[string]func(*facts){
		"wal_level":             func(f *facts) { f.Settings["wal_level"] = setting{"minimal", ""} },
		"max_wal_senders":       func(f *facts) { f.Settings["max_wal_senders"] = setting{"1", ""} }, // the stream and a base backup
		"max_replication_slots": func(f *facts) { f.Slots = []slotInfo{{Name: "a"}, {Name: "b"}} },
		"fsync_off":             func(f *facts) { f.Settings["fsync"] = setting{"off", ""} },
		"is_standby":            func(f *facts) { f.Standby = true },
	} {
		f := good()
		change(f)
		p := check("db", f)
		if p == nil || p.Code != code || p.Fix == "" || p.Why == "" {
			t.Errorf("%s: %+v", code, p)
		}
	}
	f := good()
	f.Slots = []slotInfo{{Name: "a"}, {Name: "kild_pitr_x"}}
	if p := check("db", f); p != nil {
		t.Errorf("the slot in use is Kild's own: %v", p)
	}
	f.Settings["synchronous_standby_names"] = setting{"*", ""}
	f.Settings["idle_replication_slot_timeout"] = setting{"60", ""}
	f.Settings["max_slot_wal_keep_size"] = setting{"-1", "configuration file"}
	f.Version = 140000
	if w := warnings(f, Keep{Source: "yours"}); len(w) != 4 {
		t.Errorf("%d warnings: %q", len(w), w)
	}
	if w := warnings(f, Keep{Bytes: 1 << 30, Source: "kild"}); len(w) != 5 || !strings.Contains(w[0], "slots a:") {
		t.Errorf("Kild's limit over the user's own slot: %q", w)
	}
	// How much log may be kept.
	for _, x := range []struct{ want, size, used, free, held, mb int64 }{
		{0, 100 << 30, 0, 90 << 30, 0, 10 << 10}, {0, 0, 10 << 30, 30 << 30, 0, 4 << 10}, {0, 5 << 30, 0, 4 << 30, 0, 1 << 10}, {0, 100 << 30, 0, 1 << 30, 0, 512}, {3 << 30, 0, 0, 0, 0, 3 << 10}, {0, 0, 0, 0, 0, 1 << 10},
		{0, 100 << 30, 0, 1 << 30, 9 << 30, 5 << 10}, // log the slot holds already is room it has
		{1 << 20, 0, 0, 0, 0, 64},                    // Postgres would drop the slot at each checkpoint
	} {
		if got, p := KeepMB(x.want, x.size, x.used, x.free, x.held); p != nil || got != x.mb {
			t.Errorf("%+v: %d %v", x, got, p)
		}
	}
	if _, p := KeepMB(0, 1<<30, 1<<30, 100<<20, 0); p == nil || p.Code != "disk_low" {
		t.Errorf("100 MiB free: %v", p)
	}
}

func TestPreflightTablespaces(t *testing.T) {
	t.Parallel()
	pg := newFakePG(170002, segTest)
	pg.tables = "fast_disk"
	r := newRig(t, pg)
	p := r.problem(r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}), "tablespaces")
	if !strings.Contains(p.Why, "fast_disk") || len(pg.slotList()) != 0 {
		t.Fatalf("%s, slots %v", p.Why, pg.slotList())
	}
}

func TestPreflightVersionAndTools(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(120019, segTest))
	_ = r.problem(r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}), "version_too_old")
	r.pg.with(func() { r.pg.version = 130014 })
	r.host.mu.Lock()
	r.host.noTools = true
	r.host.mu.Unlock()
	_ = r.problem(r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}), "no_pg_basebackup")
	r.host.mu.Lock()
	r.host.noTools, r.host.free = false, 1<<20
	r.host.mu.Unlock()
	_ = r.problem(r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}), "disk_low")
	if len(r.pg.slotList()) != 0 || r.status().Enabled {
		t.Fatal("a refused switch changed something")
	}
	_ = r.problem(r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true, WindowMs: new(int64(5))}), "bad_window")
	r.host.mu.Lock()
	r.host.free = 1 << 40
	r.host.mu.Unlock()
	r.on() // 13, the oldest supported
	r.protected()
	r.set("pitr.enabled", false)
	_ = r.problem(r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}), "feature_off")
}

func TestEstimate(t *testing.T) {
	if e := estimate(-1, 1<<30, 24*time.Hour, 7*24*time.Hour); e != nil {
		t.Fatalf("an estimate out of nothing: %+v", e)
	}
	e := estimate(2<<30, 10<<30, 24*time.Hour, 7*24*time.Hour)
	if e.PerDay != 12<<30 || e.Total != 9*(10<<30)+8*(2<<30) {
		t.Fatalf("%+v", e)
	}
}

// Kild's own limit follows the disk, the user's is never touched.
func TestKeepSizeIsRespected(t *testing.T) {
	t.Parallel()
	pg := newFakePG(170002, segTest)
	pg.settings["max_slot_wal_keep_size"] = setting{"2048", "configuration file"}
	r := newRig(t, pg)
	r.on()
	r.protected()
	if s := r.status(); s.Keep == nil || s.Keep.Source != "yours" || s.Keep.Bytes != 2<<30 {
		t.Fatalf("keep: %+v", s.Keep)
	}
	must(t, r.m.Set(context.WithoutCancel(r.ctx), r.env.ID, r.db, Change{}))
	if v := pg.settings["max_slot_wal_keep_size"]; v.Value != "2048" {
		t.Fatalf("the user's limit became %s", v.Value)
	}
}
