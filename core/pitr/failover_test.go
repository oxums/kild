package pitr

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// noBases makes every base backup from now on fail, so that restores have to
// cross the switch.
func (r *rig) noBases(on bool) {
	r.host.with(func() {
		r.host.hook = nil
		if on {
			r.host.hook = func(script string) error {
				if script == baseScript {
					return errors.New("no base backup now")
				}
				return nil
			}
		}
	})
}

// followed waits until the archive is on the primary's timeline, and returns it.
func (r *rig) followed(id string) *Chain {
	r.t.Helper()
	r.eventually("the archive follows", func() bool { return getChainT(r, id).Timeline == r.pg.tli })
	r.covered()
	if cs := r.chains(); len(cs) != 1 || cs[0].EndedAt != nil {
		r.t.Fatalf("the archive did not go on: %d of them, the first ended with %q (%s)", len(cs), cs[0].EndCode, cs[0].EndReason)
	}
	c := r.chains()[0]
	r.checkArchive(c)
	return c
}

// restores checks that the copy at a moment has what the database had.
func (r *rig) restores(what string, at time.Time) {
	r.t.Helper()
	rs, c := r.restore(at)
	if want := r.pg.before(at); !slices.Equal(c.rows, want) {
		r.t.Fatalf("%s: restored %q, want %q", what, c.rows, want)
	}
	_, err := r.bk.Abort(r.ctx, rs.ID) // one restore of a database at a time
	must(r.t, err)
}

func (r *rig) objects(c *Chain) []piece {
	r.t.Helper()
	dst, _, err := r.bk.OpenDestination(r.ctx, c.DestinationID)
	must(r.t, err)
	ps, err := listPieces(r.ctx, dst, c)
	must(r.t, err)
	return ps
}

// The primary is lost with everything archived: the same archive goes on with
// the new one, without a gap, and restores to both sides of the switch.
func TestFailoverEverythingArchived(t *testing.T) {
	t.Parallel()
	for name, boundary := range map[string]bool{"inside a segment": false, "at a segment boundary": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.group()
			r.set("pitr.base.retry", 10_000)
			r.on()
			r.protected()
			first := r.pg.commit("before", 300<<10)
			r.pg.commit("before too", 10)
			last := r.pg.commit("the old primary's last", 10)
			if boundary {
				const head = 13 + 1 // of a record, and its text's end
				last = r.pg.commit("fill", int(segTest-int64(r.pg.end())%segTest)-head-len("fill"))
				if int64(last.End)%segTest != 0 {
					t.Fatalf("the switch is at %s", last.End)
				}
			}
			r.covered()
			c, bases := r.chains()[0], len(r.bases())
			r.noBases(true)
			r.failover(last.End)
			c = r.followed(c.ID)
			if want := []Fork{{1, last.End}}; !slices.Equal(c.Forks, want) || slices.ContainsFunc(c.Cuts, func(x Cut) bool { return !x.Maybe }) || r.hasNotice("pitr.gap") != nil {
				t.Fatalf("forks %v, want %v; cuts %+v; notice %+v", c.Forks, want, c.Cuts, r.hasNotice("pitr.gap"))
			}
			if len(r.pg.slotList()) != 1 {
				t.Fatalf("slots %v", r.pg.slotList())
			}
			after := r.pg.commit("after", 300<<10)
			r.pg.commit("after that", 10)
			r.covered()
			if s := r.status(); !slices.ContainsFunc(s.Warnings, func(s string) bool { return strings.Contains(s, "failed over") }) {
				t.Fatalf("nobody hears of the new base backup: %q", s.Warnings)
			}
			r.restores("before the switch", first.Ack)
			r.restores("at the switch", last.Ack)
			r.restores("after it", after.Ack)
			// The history file is there, under a name that says what it is.
			dst, _, err := r.bk.OpenDestination(r.ctx, c.DestinationID)
			must(t, err)
			files, err := r.m.histories(r.ctx, dst, c)
			must(t, err)
			if past, err := parseHistory(files["00000002.history"]); err != nil || !slices.Equal(past, c.Forks) {
				t.Fatalf("history %q: %v", files, err)
			}
			// A base backup of the new primary follows at once, and says why.
			r.noBases(false)
			r.eventually("a base backup after the failover", func() bool { return !r.chains()[0].needsBase(r.bases()) })
			b := r.bases()[len(r.bases())-1]
			if len(r.bases()) <= bases || b.Note != "After a failover" || b.Meta["timeline"] != "2" {
				t.Fatalf("%d base backups, the last: %q %v", len(r.bases()), b.Note, b.Meta)
			}
			later := r.pg.commit("later", 10)
			r.pg.commit("the end", 10)
			r.covered()
			if s := r.status(); slices.ContainsFunc(s.Warnings, func(s string) bool { return strings.Contains(s, "failed over") }) {
				t.Fatalf("still warns: %q", s.Warnings)
			}
			r.restores("from the new base backup", later.Ack)
			r.restores("the older one stays usable", first.Ack)
		})
	}
}

// The old primary acknowledged changes that its replica never got, and they
// were archived. They never happened on the new primary: no restore has them,
// and the moments in between are not offered.
func TestFailoverLosesLog(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.group()
	r.on()
	r.protected()
	kept := r.pg.commit("kept", 1000)
	r.covered()
	r.pg.commit("kept too", 1000) // its piece says that the one before is complete
	r.covered()
	c := r.chains()[0]
	r.set("pitr.flush_interval", 3_600_000)
	r.shutdown()
	r.boot()
	r.eventually("streaming", func() bool { return r.status().State == StateProtected })
	survived := r.pg.commit("survived", 1000) // in one piece with what is lost
	lost := r.pg.commit("lost", 1000)
	r.covered()
	before := r.chains()[0]
	if before.End < lost.End {
		t.Fatalf("archived to %s only", before.End)
	}
	r.noBases(true)
	r.set("pitr.flush_interval", 1000)
	r.shutdown()
	r.failover(survived.End)
	r.boot()
	c = r.followed(c.ID)
	i := slices.IndexFunc(c.Cuts, func(x Cut) bool { return x.Code == codeFailover })
	if i < 0 || c.Cuts[i].From.Before(kept.Ack) || !lost.Ack.After(c.Cuts[i].From) || !lost.Ack.Before(c.Cuts[i].To) {
		t.Fatalf("lost at %s, cuts %+v", lost.Ack, c.Cuts)
	}
	n := r.hasNotice("pitr.gap")
	if n == nil || n.Severity != "warning" || !strings.Contains(n.Body, "gone") {
		t.Fatalf("notice %+v", n)
	}
	all := r.objects(c)
	if dead := slices.DeleteFunc(slices.Clone(all), func(p piece) bool { return p.Parent != 0 || p.Tli != 1 || p.End <= survived.End }); len(dead) == 0 {
		t.Fatal("the test lost nothing")
	}
	after := r.pg.commit("after", 1000)
	r.pg.commit("the end", 10)
	r.covered()
	_, err := r.bk.StartRestore(r.ctx, backup.RestoreRequest{SourceEnvironmentID: r.env.ID, SourceResourceID: r.db, TargetTime: &lost.Ack})
	wantProblem(t, err, "target_in_gap", "gone from the database")
	r.restores("before", kept.Ack)
	r.restores("after", after.Ack)
	if want := r.pg.before(after.Ack); !slices.Contains(want, "survived") || slices.Contains(want, "lost") {
		t.Fatalf("the new primary has %q", want)
	}
	tl, err := r.m.Timeline(r.ctx, r.env.ID, r.db, time.Time{}, time.Time{})
	must(t, err)
	if len(tl.Gaps) != 1 || tl.Gaps[0].Code != codeFailover || len(tl.Windows) != 2 {
		t.Fatalf("%+v", tl)
	}
}

// A restore that was asked for a moment which a failover then took away says so.
func TestFailoverUnderARestore(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.group()
	r.on()
	r.protected()
	end := r.pg.commit("kept", 1000).End
	r.covered()
	lost := r.pg.commit("lost", 1000)
	r.pg.commit("lost too", 1000)
	r.covered()
	rs := r.start(lost.Ack)
	r.failover(end)
	r.followed(r.chains()[0].ID)
	_ = r.bk.RunRestore(r.ctx, rs)
	if rs = r.reload(rs.ID); rs.State != store.RestoreFailed || rs.Error == nil || rs.Error.Code != "target_in_gap" || rs.Error.Fix == "" {
		t.Fatalf("%s %+v", rs.State, rs.Error)
	}
}

// Two failovers while Kild was away: it reads the rest of each timeline from
// the newest primary, and restores to each of them from a base before all.
func TestFailoverTwice(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.group()
	r.on()
	r.protected()
	r.pg.commit("first", 1000)
	r.covered()
	c := r.chains()[0]
	r.noBases(true)
	r.shutdown()
	var moments []time.Time
	for i := range 2 {
		moments = append(moments, r.pg.commit(fmt.Sprintf("row %d", i), 700<<10).Ack)
		moments = append(moments, r.pg.commit(fmt.Sprintf("last of %d", i+1), 700<<10).Ack)
		r.failover(r.pg.end())
	}
	moments = append(moments, r.pg.commit("on the third", 700<<10).Ack)
	r.pg.commit("the end", 10)
	r.boot()
	c = r.followed(c.ID)
	if !slices.Equal(c.Forks, r.pg.past) || r.hasNotice("pitr.gap") != nil {
		t.Fatalf("forks %v, want %v; notice %+v", c.Forks, r.pg.past, r.hasNotice("pitr.gap"))
	}
	for i, at := range moments {
		r.restores(fmt.Sprintf("moment %d", i), at)
	}

	// Kild did not always write down the volumes. One name more would then look like all of them.
	_, err := r.m.updateChain(r.ctx, c.ID, func(c *Chain) { c.Past = nil })
	must(t, err)
	r.failover(r.pg.end())
	if c = r.followed(c.ID); len(c.Past) != 0 {
		t.Fatalf("it names %q, and was on others before", c.Past)
	}
}

// The new primary does not have the slot (its replica was too far behind, or
// Patroni did not know it): nobody can say that its log is complete, so a new
// archive starts by itself and the gap is shown.
func TestFailoverWithoutTheSlot(t *testing.T) {
	t.Parallel()
	for code, change := range map[string]func(p *fakePG){
		"slot_gone": func(p *fakePG) { clear(p.slots) },
		"slot_lost": func(p *fakePG) {
			for _, s := range p.slots {
				s.status = "lost"
			}
		},
		"new_timeline": func(p *fakePG) { p.past = nil }, // the file that says where it began is gone
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newFakePG(170002, segTest))
			r.group()
			r.on()
			r.protected()
			good := r.pg.commit("before", 1000)
			r.covered()
			old := r.chains()[0]
			r.shutdown()
			r.failover(r.pg.end())
			change(r.pg)
			r.boot()
			r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != old.ID })
			c := getChainT(r, old.ID)
			if n := r.hasNotice("pitr.gap"); c.EndCode != code || n == nil {
				t.Fatalf("ended with %q (%s), notice %+v", c.EndCode, c.EndReason, n)
			}
			r.pg.commit("after", 1000)
			r.covered()
			r.restores("the old archive", good.Ack)
			r.eventually("one slot", func() bool { return len(r.pg.slotList()) == 1 })
		})
	}
}

// Becoming a group, failing over and going back to a single database is one
// archive. A restore that is swapped in begins a new one, in a group too.
func TestGroupComesAndGoes(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	was := deploy.VolumeKey(r.env.ID, r.vol)
	r.on()
	r.protected()
	first := r.pg.commit("single", 1000)
	r.covered()
	id := r.chains()[0].ID
	r.group()
	r.pg.crash()
	r.eventually("the archive knows", func() bool { return getChainT(r, id).Group })
	r.failover(r.pg.end())
	c := r.followed(id)
	if c.VolumeKey == deploy.VolumeKey(r.env.ID, r.vol) {
		t.Fatal("still on the old volume")
	}
	r.pg.commit("group", 1000)
	r.covered()

	// Back: the database keeps the primary's volume.
	r.mu.Lock()
	member := r.primary
	r.primary = ""
	r.mu.Unlock()
	var vol string
	r.edit(func(doc *domain.Document) {
		db := doc.Resources[r.db]
		db.HA, db.Volumes = nil, doc.Resources[member].Volumes
		vol = db.Volumes[0].Volume
		doc.Resources[vol].HA = nil
		delete(doc.Resources, member)
	})
	r.host.with(func() { delete(r.host.workloads, "w-"+member) })
	r.vol = vol
	r.deploy(r.env, r.pg, 2)
	r.pg.crash()
	r.eventually("a single database", func() bool { return !getChainT(r, id).Group })
	last := r.pg.commit("single again", 1000)
	r.pg.commit("the end", 10)
	r.covered()
	if c = r.followed(id); c.VolumeKey != deploy.VolumeKey(r.env.ID, vol) || r.hasNotice("pitr.gap") != nil {
		t.Fatalf("on %s; notice %+v", c.VolumeKey, r.hasNotice("pitr.gap"))
	}
	r.restores("before it all", first.Ack)
	r.restores("after it all", last.Ack)
	all, err := r.m.Timelines(r.ctx, r.env.ID)
	must(t, err)
	for what, x := range map[string]struct {
		at     time.Time
		volume string
	}{"before": {first.Ack, was}, "after": {last.Ack, c.VolumeKey}} {
		if !slices.ContainsFunc(all[r.db].Windows, func(w Window) bool {
			return !x.at.Before(w.From) && !x.at.After(w.To) && slices.Contains(w.Volumes, x.volume)
		}) {
			t.Fatalf("nobody can tell that a moment %s the group is of the volume %s: %+v", what, x.volume, all[r.db].Windows)
		}
	}

	r.group()
	r.pg.crash()
	r.eventually("a group again", func() bool { return getChainT(r, id).Group })
	rs, _ := r.restore(first.Ack)
	rs.State = store.RestoreSwapped
	must(t, r.st.UpdateRestore(r.ctx, rs))
	r.failover(r.pg.end())
	r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != id })
	if c = getChainT(r, id); c.EndCode != "volume_changed" || r.hasNotice("pitr.gap") != nil {
		t.Fatalf("ended with %q, notice %+v", c.EndCode, r.hasNotice("pitr.gap"))
	}
}

// Between two primaries Kild may reach a member that is a replica. That ends nothing.
func TestGroupWithoutAPrimary(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.group()
	r.on()
	r.protected()
	id := r.chains()[0].ID
	r.pg.with(func() { r.pg.standby = true })
	r.pg.crash()
	r.eventually("it waits", func() bool {
		w := r.m.worker(r.env.ID, r.db)
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.prob != nil && w.prob.Code == "no_primary" && w.prob.Fix != ""
	})
	r.pg.with(func() { r.pg.standby = false })
	r.pg.commit("again", 10)
	r.covered()
	if cs := r.chains(); len(cs) != 1 || cs[0].ID != id || cs[0].EndedAt != nil {
		t.Fatalf("%+v", cs)
	}
}

// Patroni removes slots it was not told about, so it hears of one before it is
// made and forgets it after it is gone. What it does not take is tried again.
func TestKeepSlotOrder(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.group()
	var mu = &r.mu
	mu.Lock()
	r.refuses = func(string, bool) error { return errors.New("no member answers") }
	mu.Unlock()
	r.on()
	r.eventually("the reason is shown", func() bool { p := r.status().Problem; return p != nil && p.Code == "slot_not_kept" && p.Fix != "" })
	if len(r.pg.slotList()) != 0 {
		t.Fatalf("made a slot the group does not know: %v", r.pg.slotList())
	}
	mu.Lock()
	r.refuses = nil
	mu.Unlock()
	r.protected()
	slot := r.chains()[0].Slot
	told := func(want string) bool {
		mu.Lock()
		defer mu.Unlock()
		i := slices.IndexFunc(r.told, func(s string) bool { return strings.HasPrefix(s, slot) })
		if i < 0 || r.told[i] != slot+" keep=true made=false" {
			t.Fatalf("not told before the slot was made: %q", r.told)
		}
		return r.told[len(r.told)-1] == slot+" "+want
	}
	if !told("keep=true made=false") {
		t.Fatalf("told %q", r.told)
	}
	r.shutdown()
	r.boot()
	r.eventually("a new worker says it again", func() bool { return told("keep=true made=true") })
	r.protected()

	mu.Lock()
	r.refuses = func(_ string, keep bool) error {
		if !keep {
			return errors.New("no member answers")
		}
		return nil
	}
	mu.Unlock()
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: false}))
	if !told("keep=false made=false") || !slices.Equal(r.config().DropSlots, []string{slot}) {
		t.Fatalf("told %q, still to do %q", r.told, r.config().DropSlots)
	}
	mu.Lock()
	r.refuses = nil
	mu.Unlock()
	r.eventually("it is told again", func() bool { return len(r.config().DropSlots) == 0 })
	if !told("keep=false made=false") {
		t.Fatalf("told %q", r.told)
	}
}

// The group was told about the slot and made it before Kild did.
func TestSlotMadeByTheGroup(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	r.group()
	r.mu.Lock()
	r.refuses = func(slot string, keep bool) error {
		r.pg.with(func() {
			if keep && r.pg.slots[slot] == nil {
				r.pg.slots[slot] = &fakeSlot{restart: r.pg.end(), status: "reserved"}
			}
		})
		return nil
	}
	r.mu.Unlock()
	r.on()
	r.protected()
	last := r.pg.commit("row", 1000)
	r.pg.commit("the end", 10)
	r.covered()
	r.checkArchive(r.chains()[0])
	r.restores("one archive", last.Ack)
	if len(r.chains()) != 1 {
		t.Fatalf("%d archives", len(r.chains()))
	}
}

// What a history file says, and what an archive's object names say of it.
func TestHistoryFile(t *testing.T) {
	text := "# a comment\n1\t0/3000148\tno recovery target specified\n\n2\t1/A0\tbefore 2026-12-21 14:02:00+00\n"
	past, err := parseHistory(text)
	if want := []Fork{{1, 0x3000148}, {2, 0x1_000000A0}}; err != nil || !slices.Equal(past, want) {
		t.Fatalf("%v %v", past, err)
	}
	for _, bad := range []string{"1", "x\t0/1", "1\tnowhere", "2\t0/1\n1\t0/2", "1\t0/1\n1\t0/2"} {
		if _, err := parseHistory(bad); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
	id := identity{Timeline: 4, Past: past}
	for tli, want := range map[uint32]Fork{1: {2, 0x3000148}, 2: {4, 0x1_000000A0}, 3: {}, 4: {}} {
		if at, next := id.left(tli); at != want.At || next != want.Timeline {
			t.Errorf("timeline %d was left at %s for %d", tli, at, next)
		}
	}
	files, err := historyFiles(4, text)
	must(t, err)
	second, _ := parseHistory(files["00000002.history"])
	fourth, _ := parseHistory(files["00000004.history"])
	if len(files) != 2 || !slices.Equal(second, past[:1]) || !slices.Equal(fourth, past) {
		t.Fatalf("%q", files)
	}
	// Names alone rebuild it: timelines, pieces and where each switch was.
	want := []piece{{Tli: 1, Start: 0x100, End: 0x200, Pos: 0x180, Clock: at(1)}, {Tli: 2, Parent: 1, Start: 0x200, End: 0x200}, {Tli: 2, Start: 0x200, End: 0x300}, {Tli: 0x1F, Parent: 2, Start: 0x1_00000300, End: 0x1_00000300}}
	for _, p := range want {
		key := p.key("a/b", p.Tli)
		got, ok := parsePiece(backup.ObjectInfo{Key: key, Size: 9})
		if p.Key, p.Size = key, 9; !ok || got != p {
			t.Errorf("%s: %+v, want %+v", key, got, p)
		}
	}
	if k := (piece{Parent: 1, Start: 0x200}).key("a/b", 2); k != "a/b/wal/00000002/history-00000001-0000000000000200.kbk" {
		t.Error(k)
	}
	for _, bad := range []string{"a/b/wal/00000002/history-00000000-0000000000000200.kbk", "a/b/wal/00000002/history-1-200.kbk", "a/b/wal/x/history-00000001-0000000000000200.kbk"} {
		if _, ok := parsePiece(backup.ObjectInfo{Key: bad}); ok {
			t.Errorf("%s was read", bad)
		}
	}
}

// line is an archive over three timelines. Its log on each: 0x1000 to 0x1250,
// to 0x1480, and on. The old primaries wrote more, which does not count.
func line() (*Chain, []piece) {
	c := &Chain{ID: "a", Prefix: "p", Timeline: 3, SegmentSize: 0x100, Start: 0x1000, KeepFrom: 0x1000, End: 0x1600, CoveredAt: at(10), Forks: []Fork{{1, 0x1250}, {2, 0x1480}}}
	return c, []piece{
		{Tli: 1, Start: 0x1000, End: 0x1100, Clock: at(1)}, {Tli: 1, Start: 0x1100, End: 0x1200, Clock: at(2)}, {Tli: 1, Start: 0x1200, End: 0x1250, Clock: at(3)},
		{Tli: 1, Start: 0x1200, End: 0x1300, Clock: at(3.5)}, {Tli: 1, Start: 0x1300, End: 0x1400, Clock: at(3.6)},
		{Tli: 2, Parent: 1, Start: 0x1250, End: 0x1250},
		{Tli: 2, Start: 0x1250, End: 0x1300, Clock: at(5)}, {Tli: 2, Start: 0x1300, End: 0x1400, Clock: at(6)}, {Tli: 2, Start: 0x1400, End: 0x1480, Clock: at(7)},
		{Tli: 2, Start: 0x1480, End: 0x1500, Clock: at(7.5)},
		{Tli: 3, Parent: 2, Start: 0x1480, End: 0x1480},
		{Tli: 3, Start: 0x1480, End: 0x1500, Clock: at(9)}, {Tli: 3, Start: 0x1500, End: 0x1600, Clock: at(10)},
		{Tli: 7, Start: 0x1600, End: 0x1700, Clock: at(11)},
	}
}

func onTimeline(b *store.Backup, tli int) *store.Backup {
	b.Meta["timeline"] = fmt.Sprint(tli)
	return b
}

// The planner follows the history: each timeline up to its switch, then the
// next, and never further than the timeline that has the moment.
func TestPlanAcrossTimelines(t *testing.T) {
	c, all := line()
	first := onTimeline(base("b1", "a", 0x1010, 0x1020, at(1)), 1)
	dead := onTimeline(base("b2", "a", 0x1210, 0x1260, at(3.4)), 1) // it ended after the switch, on the old primary
	third := onTimeline(base("b3", "a", 0x1490, 0x14A0, at(8.5)), 3)
	var ids []string
	for _, b := range basesOf(c, []*store.Backup{first, dead, third}) {
		ids = append(ids, b.ID)
	}
	if !slices.Equal(ids, []string{"b1", "b3"}) {
		t.Fatalf("usable: %v", ids)
	}
	b, _ := readBase(first)
	seg := func(tli, n int) string { return segmentName(uint32(tli), LSN(n*0x100), 0x100) }
	for _, x := range []struct {
		min  float64
		tli  uint32
		end  LSN
		segs []string
	}{
		{1.5, 1, 0x1250, []string{seg(1, 0x10), seg(1, 0x11), seg(1, 0x12)}}, // before the switch: nothing of the next timeline
		{3, 1, 0x1250, []string{seg(1, 0x10), seg(1, 0x11), seg(1, 0x12)}},   // the last moment of the old one
		{4, 2, 0x1400, []string{seg(1, 0x10), seg(1, 0x11), seg(2, 0x12), seg(2, 0x13)}},
		{7, 2, 0x1480, []string{seg(1, 0x10), seg(1, 0x11), seg(2, 0x12), seg(2, 0x13), seg(2, 0x14)}},
		{8, 3, 0x1600, []string{seg(1, 0x10), seg(1, 0x11), seg(2, 0x12), seg(2, 0x13), seg(3, 0x14), seg(3, 0x15)}},
	} {
		ps, err := needed(c, b, c.live(all), at(x.min))
		must(t, err)
		if last := ps[len(ps)-1]; last.Tli != x.tli || last.End != x.end {
			t.Errorf("minute %v: to %s on timeline %d", x.min, last.End, last.Tli)
		}
		// Each byte is marked with the timeline of the piece it comes from.
		var out bytes.Buffer
		if _, err := writeSegments(&out, 0x100, b.Start, ps, func(p piece) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{byte(p.Tli)}, int(p.End-p.Start)))), nil
		}, func(piece) {}); err != nil {
			t.Fatal(err)
		}
		var names []string
		for tr := tar.NewReader(&out); ; {
			h, err := tr.Next()
			if err != nil {
				break
			}
			names = append(names, h.Name)
			if h.Name == seg(2, 0x12) {
				if got, _ := io.ReadAll(tr); got[0x4F] != 1 || got[0x50] != 2 {
					t.Errorf("minute %v: the switch is not at its place in %s", x.min, h.Name)
				}
			}
		}
		if !slices.Equal(names, x.segs) || !slices.IsSorted(names) {
			t.Errorf("minute %v: %v, want %v", x.min, names, x.segs)
		}
	}
}

// Whether an archive goes on with a server, and where from.
func TestFollowHistory(t *testing.T) {
	past := func(fs ...Fork) identity { return identity{Timeline: fs[len(fs)-1].Timeline + 1, Past: fs} }
	fresh := func() *Chain {
		return &Chain{Timeline: 1, SegmentSize: 0x100, Start: 0x1000, KeepFrom: 0x1100, End: 0x1400, CoveredAt: at(4)}
	}
	ps := []piece{{Tli: 1, Start: 0x1100, End: 0x1200, Clock: at(2)}, {Tli: 1, Start: 0x1200, End: 0x1300, Clock: at(3)}, {Tli: 1, Start: 0x1300, End: 0x1400, Clock: at(4)}}
	for name, x := range map[string]struct {
		id   identity
		on   bool
		tli  uint32
		end  LSN
		lost bool
	}{
		"the same":                       {identity{Timeline: 1}, true, 1, 0x1400, false},
		"everything archived":            {past(Fork{1, 0x1400}), true, 2, 0x1400, false},
		"the archive is behind":          {past(Fork{1, 0x1500}), true, 1, 0x1400, false},
		"the archive is ahead":           {past(Fork{1, 0x1350}), true, 1, 0x1300, true},
		"ahead by whole pieces":          {past(Fork{1, 0x1300}), true, 2, 0x1300, true},
		"two switches":                   {past(Fork{1, 0x1400}, Fork{2, 0x1500}), true, 2, 0x1400, false},
		"left before the kept log":       {past(Fork{1, 0x1080}), false, 0, 0, false},
		"no history":                     {identity{Timeline: 2}, false, 0, 0, false},
		"a history without its timeline": {past(Fork{2, 0x1400}), false, 0, 0, false},
	} {
		c := fresh()
		if on := c.goesOn(x.id); on != x.on {
			t.Errorf("%s: goes on %v", name, on)
		}
		if !x.on {
			continue
		}
		lost := c.follow(x.id, ps, at(6))
		if c.Timeline != x.tli || c.End != x.end || (lost != nil) != x.lost {
			t.Errorf("%s: timeline %d from %s, lost %+v", name, c.Timeline, c.End, lost)
		}
		if lost != nil && (!lost.From.Equal(at(3)) || !lost.To.Equal(at(6)) || !c.CoveredAt.Equal(at(3)) || !c.goesOn(x.id)) {
			t.Errorf("%s: %+v, covered to %s", name, lost, c.CoveredAt)
		}
	}
	// The same number is not the same history, once the archive knows where it began.
	c := fresh()
	c.follow(past(Fork{1, 0x1400}), ps, at(6))
	if c.goesOn(past(Fork{1, 0x1380})) || c.goesOn(identity{Timeline: 1}) || !c.goesOn(past(Fork{1, 0x1400}, Fork{2, 0x1400})) {
		t.Error("another history was taken for the archive's")
	}
	// Uploaded, and Kild stopped before it wrote that down.
	c = fresh()
	c.End, c.CoveredAt = 0x1200, at(2)
	if lost := c.follow(past(Fork{1, 0x1350}), ps, at(6)); lost == nil || c.End != 0x1200 || !lost.From.Equal(at(3)) {
		t.Errorf("lost %+v, from %s", lost, c.End)
	}
}
