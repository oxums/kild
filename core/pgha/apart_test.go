package pgha

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Two that lead on their own begin a timeline with the same number, and neither
// Patroni nor Postgres sees that they are two.

// parted makes a group of two machines whose old primary, main-db-2 on rack-1,
// led on its own while main-db-1 was promoted. It took what never comes back.
// seed drives that promotion, nil: it just works.
func parted(t *testing.T, seed func(r *rig)) *rig {
	t.Helper()
	r := newRig(t, "rack-1")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(2)
	r.look()
	r.split("rack-1", true)
	r.look()
	must(t, r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off = true })))
	if r.early = 2; seed != nil {
		seed(r)
	} else {
		r.works(r.done())
	}
	r.alone("main-db-2")
	d := r.data("main-db-2")
	d.Log = append(d.Log, row{d.TL, 900})
	if n, u := r.data("main-db-1"), r.group().Unmet[r.group().named("main-db-2").ID]; n.TL != d.TL || n.Line == d.Line || u == nil || u.Since != n.TL {
		t.Fatalf("this is about two timelines %d and %d, %+v", d.TL, n.TL, u)
	}
	r.writes(2)
	return r
}

// data is what a member has, whether it runs or not.
func (r *rig) data(name string) *pgdata {
	r.t.Helper()
	p := r.group().named(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.vols[p.Volume].data
}

func TestOldPrimaryLedOnItsOwn(t *testing.T) {
	t.Parallel()
	r := parted(t, nil)
	r.split("rack-1", false)
	if s := r.looks(3); s.Health != HealthOK || r.copies["main-db-2"] != 2 || r.data("main-db-2").Line != r.data("main-db-1").Line || len(r.group().Unmet) != 0 {
		t.Fatalf("%+v, copied %d times, %+v", s, r.copies["main-db-2"], r.group().Unmet)
	}
	r.whole()
}

// The promotion is given up, since its member does not start. It leads later, by itself, and Kild knows with which timeline.
func TestOldPrimaryAfterAGivenUpChange(t *testing.T) {
	t.Parallel()
	r := parted(t, func(r *rig) {
		r.broken["Main DB"] = true
		if op := r.done(); op.Failed != stepStart || r.group().Primary != "" {
			t.Fatalf("%+v", op)
		}
		r.broken = map[string]bool{}
		r.looks(4)
	})
	r.split("rack-1", false)
	if s := r.looks(5); s.Health != HealthOK || r.copies["main-db-2"] != 2 || r.data("main-db-2").Line != r.data("main-db-1").Line {
		t.Fatalf("%+v, copied %d times", s, r.copies["main-db-2"])
	}
	r.whole()
}

// Somebody promotes the member that waits while Kild looks at its data, or the primary goes away then: nothing is deleted.
func TestOwnTimelineChecksAgain(t *testing.T) {
	t.Parallel()
	for name, meanwhile := range map[string]func(r *rig, g *Group){
		"another change": func(r *rig, _ *Group) {
			_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) { cur.Op = newOp(OpPromote, ""); return true, nil })
			must(r.t, err)
		},
		"no primary": func(r *rig, g *Group) {
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.procs, g.Primary)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := parted(t, nil)
			g := r.group()
			p := *g.named("main-db-2")
			r.split("rack-1", false)
			r.looked = func() { meanwhile(r, g) }
			if ok, err := r.m.meet(r.ctx, g, p); ok || err != nil {
				t.Fatalf("%v %v", ok, err)
			}
			if l := r.data("main-db-2").Log; l[len(l)-1].N != 900 || r.group().Unmet[p.ID] == nil {
				t.Fatalf("%v", l)
			}
		})
	}
}

// One member whose data can't be looked at does not hold back the others for good,
// and one look that fails does not keep it out as long as the others copy.
func TestOneCannotBeLookedAt(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted(func(q *Request) { q.Replicas = 2 })
	third := g.named("main-db-3")
	r.bad[third.Volume] = 1
	r.set("pgha.voter.memory", 256<<20)
	must(t, r.m.Convert(r.ctx, r.req()))
	r.works(r.done())
	if r.running()[third.ID] == nil || r.group().Unmet[third.ID] != nil {
		t.Fatal("it waits, though only one look failed")
	}
	r.look()

	r.bad[third.Volume] = 1000
	r.looked = func() { // pgha.start_timeout passes
		_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) {
			if cur.Op == nil {
				return false, nil
			}
			cur.Op.StepAt = time.Now().Add(-time.Hour)
			return true, nil
		})
		must(t, err)
	}
	r.set("pgha.voter.memory", 128<<20)
	must(t, r.m.Convert(r.ctx, r.req()))
	r.works(r.done())
	s := r.looks(2)
	if s.Health != HealthPartial || r.member("main-db-2").state != "streaming" || r.running()[third.ID] != nil {
		t.Fatalf("%+v", s)
	}
	has(t, s.Detail, "main-db-3 waits", "the disk does not answer", "kild nodes list")
	no := r.refused(r.m.Busy(r.ctx, r.st, r.doc().Resources[third.ID], third.ID, false), "member_unmet")
	has(t, no.Fix, "the disk does not answer")
	r.bad = map[string]int{}
	if s := r.looks(2); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// Looking at the data takes longer than a part that did not start is left alone: nobody looks a second time meanwhile.
func TestOneLookAtATime(t *testing.T) {
	t.Parallel()
	r := parted(t, nil)
	r.split("rack-1", false)
	looks, goOn := make(chan bool, 10), make(chan bool)
	r.looked = func() { looks <- true; <-goOn }
	r.m.pass(r.ctx)
	<-looks
	r.again()
	r.m.pass(r.ctx)
	select {
	case <-looks:
		t.Error("two look at the same data, and one of them may delete what the other one started")
	case <-time.After(300 * time.Millisecond):
	}
	close(goOn)
	r.m.wg.Wait()
	if s := r.looks(2); s.Health != HealthOK || r.copies["main-db-2"] != 2 {
		t.Fatalf("%+v, copied %d times", s, r.copies["main-db-2"])
	}
	r.whole()
}

// A machine that hangs is not waited for without an end: people are told, it is tried again, and no change of the group waits for it.
func TestLookHangs(t *testing.T) {
	t.Parallel()
	r := parted(t, nil)
	r.set("pgha.start_timeout", 10_000)
	p := *r.group().named("main-db-2")
	r.hangs[p.Volume] = true
	r.split("rack-1", false)
	ctx, cancel := context.WithTimeout(r.ctx, 25*time.Second)
	defer cancel()
	r.m.pass(ctx)
	r.m.wg.Wait()
	if ctx.Err() != nil || r.m.starts(p.ID) {
		t.Fatal("it waits for good")
	}
	has(t, r.look().Detail, "main-db-2 waits", "did not finish within 10s")
	delete(r.hangs, p.Volume)
	if s := r.looks(2); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// Two led on their own. What the second has stays until the first has the data again: it could be needed.
func TestTwoPartedOneByOne(t *testing.T) {
	t.Parallel()
	part := func(r *rig) {
		for i, n := range []string{"main-db-2", "main-db-3"} {
			d := r.data(n)
			d.TL, d.Line = d.TL+1, 98+i
			d.Log = append(d.Log, row{d.TL, 900 + i})
		}
	}
	left := func(r *rig) (out []string) {
		for _, n := range []string{"main-db-2", "main-db-3"} {
			if d := r.data(n); d != nil && d.Line >= 98 {
				out = append(out, n)
			}
		}
		return out
	}
	after := func(r *rig) {
		s := r.look()
		names := left(r)
		if len(names) != 1 {
			r.t.Fatalf("the old data is left on %v", names)
		}
		has(r.t, s.Detail, names[0]+" led on its own", "as soon as no other member copies")
		if at := slices.IndexFunc(s.Members, func(m MemberView) bool { return m.Name == names[0] }); s.Members[at].State != "waits" {
			r.t.Fatalf("%+v", s.Members[at])
		}
	}
	t.Run("on their return", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "rack-1", "rack-2")
		g := r.converted(func(q *Request) { q.Replicas = 2 })
		unmet := map[string]*Unmet{}
		for _, n := range []string{"main-db-2", "main-db-3"} {
			p := g.named(n)
			must(t, r.Stop(r.ctx, r.env.ID, p.ID))
			unmet[p.ID], r.slow[n] = &Unmet{Since: r.data(n).TL + 1}, true
		}
		part(r)
		_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) { cur.Unmet = unmet; return true, nil })
		must(t, err)
		r.writes(1)
		r.look()
		for range 3 { // the minutes pass, and the first still copies
			r.m.mu.Lock()
			for _, p := range g.Members {
				delete(r.m.tries, p.ID)
			}
			r.m.mu.Unlock()
			after(r)
		}
		r.mu.Lock()
		r.slow = map[string]bool{}
		r.mu.Unlock()
		r.look()
		if s := r.looks(3); s.Health != HealthOK || len(left(r)) != 0 {
			t.Fatalf("%+v", s)
		}
		r.whole()
	})
	t.Run("in a change", func(t *testing.T) { // which does not wait for the second one
		t.Parallel()
		r := newRig(t, "rack-1", "rack-2")
		r.converted(func(q *Request) { q.Replicas = 2 })
		r.set("pgha.voter.memory", 256<<20)
		r.m.crash = func(at string) error {
			if at == "after start" {
				part(r)
			}
			return nil
		}
		must(t, r.m.Convert(r.ctx, r.req()))
		r.works(r.done())
		if len(left(r)) != 1 {
			t.Fatalf("the old data is left on %v", left(r))
		}
		if s := r.looks(3); s.Health != HealthOK || len(left(r)) != 0 {
			t.Fatalf("%+v", s)
		}
		r.whole()
	})
}

// The same with pgha.fresh_copy off: nothing is deleted, and nobody can start it by accident.
func TestOwnTimelineIsKept(t *testing.T) {
	t.Parallel()
	r := parted(t, nil)
	r.set("pgha.fresh_copy", false)
	r.split("rack-1", false)
	s := r.looks(4)
	at := slices.IndexFunc(s.Members, func(m MemberView) bool { return m.Name == "main-db-2" })
	if s.Health != HealthAlone || s.Members[at].State != "stays out" || r.running()[s.Members[at].ID] != nil {
		t.Fatalf("%+v", s)
	}
	has(t, s.Detail, "led on its own", "kild config set pgha.fresh_copy true")
	if l := r.data("main-db-2").Log; l[len(l)-1].N != 900 {
		t.Fatalf("its data is gone: %v", l)
	}
	part := r.doc().Resources[s.Members[at].ID]
	r.refused(r.m.Busy(r.ctx, r.st, part, s.Members[at].ID, false), "member_apart")
	r.whole()

	r.set("pgha.fresh_copy", true)
	if s = r.looks(2); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// Nothing is deleted while nobody leads: this may be the last copy then.
func TestOwnTimelineWaitsForAPrimary(t *testing.T) {
	t.Parallel()
	r := parted(t, nil)
	g := r.group()
	r.mu.Lock()
	delete(r.procs, g.Primary)
	r.mu.Unlock()
	r.split("rack-1", false)
	r.looks(2)
	if l := r.data("main-db-2").Log; r.running()[g.named("main-db-2").ID] != nil || l[len(l)-1].N != 900 {
		t.Fatalf("it was started or deleted: %v", l)
	}
	part := g.named("main-db-2").ID
	r.refused(r.m.Busy(r.ctx, r.st, r.doc().Resources[part], part, false), "member_unmet")
}

// The new primary's machine dies, and the one that waits is the only one left. A
// person can promote it, and the other one is what does not fit then.
func TestPromoteOneThatWaited(t *testing.T) {
	t.Parallel()
	r := onRack(t) // main-db-2 leads on rack-1
	g := r.group()
	waits, lead := g.named("main-db-1"), g.named("main-db-2")
	must(t, r.Stop(r.ctx, r.env.ID, waits.ID))
	d := r.data("main-db-1")
	d.TL, d.Line = r.data("main-db-2").TL, 99
	_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) {
		cur.Unmet = map[string]*Unmet{waits.ID: {Since: d.TL}}
		return true, nil
	})
	must(t, err)
	r.writes(1)
	r.power(false, "rack-1", "rack-2")
	r.looks(2)
	if r.running()[waits.ID] != nil {
		t.Fatal("it runs without a primary")
	}
	no := r.refused(r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off, q.Confirm = true, "" })), "confirm_mismatch")
	has(t, no.Why, "main-db-1 becomes the primary", "has not run since")
	must(t, r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off = true })))
	r.works(r.done())
	r.writes(1)
	if u := r.group().Unmet[lead.ID]; u == nil || u.Since > r.data("main-db-2").TL {
		t.Fatalf("%+v", u)
	}
	r.power(true, "rack-1", "rack-2")
	if s := r.looks(4); s.Health != HealthOK || s.Primary != waits.ID || r.data("main-db-2").Line != r.data("main-db-1").Line {
		t.Fatalf("%+v", s)
	}
}

// A replica that runs and gets nothing copies the data again, once, and only when it could.
func TestStuckReplica(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		breaks func(r *rig)
		copies int // more
		state  string
		says   []string
	}{
		"its log is gone":      {func(r *rig) { r.data("main-db-2").Cut = true }, 1, "streaming", nil},
		"a copy does not help": {func(r *rig) { r.deaf["main-db-2"] = true }, 1, "stuck", []string{"did not change that", "kild logs main-db-2"}},
		"it can't log in": {func(r *rig) { r.data("main-db-2").Cut, r.login = true, errors.New("password authentication failed") }, 0, "stuck",
			[]string{"password authentication failed", "What it has stays"}},
		"cut off without data": {func(r *rig) { // the machine died during the copy it was told to make
			r.data("main-db-2").Cut = true
			r.m.again("copied:"+r.group().named("main-db-2").ID, time.Hour)
			r.mark = "no control file"
		}, 1, "streaming", nil},
		"switched off": {func(r *rig) { r.data("main-db-2").Cut = true; r.set("pgha.fresh_copy", false) }, 0, "stuck", []string{"kild config set pgha.fresh_copy true"}},
		"still starts": {func(r *rig) { r.data("main-db-2").Cut, r.mark = true, "recovering 1" }, 1, "streaming", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, "rack-1", "rack-2")
			g := r.converted()
			had, id := r.copies["main-db-2"], g.named("main-db-2").ID
			c.breaks(r)
			r.writes(1)
			state := func() string {
				s := r.look()
				return s.Members[slices.IndexFunc(s.Members, func(m MemberView) bool { return m.ID == id })].State
			}
			if s := state(); s == "stuck" || r.copies["main-db-2"] != had {
				t.Fatalf("too early: %s", s)
			}
			if r.mark == "recovering 1" { // it gets on, as far as anybody can see from inside
				for _, m := range []string{"recovering 1", "recovering 2"} {
					r.mark = m
					if r.later("main-db-2"); r.copies["main-db-2"] != had || r.data("main-db-2") == nil {
						t.Fatal("it was at work, and began anew")
					}
				}
			}
			for range 3 {
				r.later("main-db-2")
			}
			if s := state(); s != c.state || r.copies["main-db-2"] != had+c.copies {
				t.Fatalf("%s, copied %d times more", s, r.copies["main-db-2"]-had)
			}
			has(t, r.look().Detail, c.says...)
			r.whole()
		})
	}
}

// later has pgha.stuck_after pass for some members, as Kild saw them last.
func (r *rig) later(names ...string) {
	for _, n := range names {
		id := r.group().named(n).ID
		r.m.mu.Lock()
		delete(r.m.tries, "stuck:"+id)
		r.m.mu.Unlock()
		r.m.found(r.group(), id, func(x *memberSight) { x.moved = x.moved.Add(-time.Hour) })
	}
	r.look()
}

// Two are stuck: the second keeps what it has until the first has the data again.
func TestStuckOneByOne(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted(func(q *Request) { q.Replicas = 2 })
	r.writes(1)
	r.data("main-db-2").Cut, r.data("main-db-3").Cut, r.slow["main-db-2"] = true, true, true
	r.look()
	for range 3 {
		r.later("main-db-2", "main-db-3")
	}
	if r.data("main-db-2") != nil || r.data("main-db-3") == nil {
		t.Fatal("both copy, or none")
	}
	has(t, r.look().Detail, "main-db-3", "when another member is done")
	delete(r.slow, "main-db-2")
	r.look()
	r.later("main-db-3")
	if s := r.looks(1); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// Every copy ends early, on a full disk, say. The page says so, and the other one that is stuck does not wait for it.
func TestCopyFailsAgainAndAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	two := r.converted(func(q *Request) { q.Replicas = 2 }).named("main-db-2")
	r.data("main-db-3").Cut = true
	r.writes(1)
	r.mu.Lock()
	r.vols[two.Volume].data = nil
	r.mu.Unlock()
	for i := range failedCopies {
		for _, state := range []string{"creating replica", "stopped"} {
			r.mu.Lock()
			r.says["main-db-2"] = state
			r.mu.Unlock()
			s := r.look()
			if told := strings.Contains(s.Detail, "never finished"); told != (i == failedCopies-1 && state == "stopped") {
				t.Fatalf("copy %d is %s: %s", i+1, state, s.Detail)
			}
		}
	}
	r.later("main-db-3")
	r.looks(1)
	if r.data("main-db-3").Cut {
		t.Fatal("the other one still waits")
	}
	r.mu.Lock()
	r.says = map[string]string{}
	r.mu.Unlock()
	if s := r.looks(2); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// While no voter answers nobody can say who follows, so nobody is stuck.
func TestNoVoterNobodyStuck(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted(func(q *Request) { q.Replicas = 2 })
	r.mu.Lock()
	for _, v := range g.Voters {
		r.broken[v.Name] = true
		delete(r.procs, v.ID)
	}
	had := r.copies["main-db-2"]
	r.mu.Unlock()
	r.look()
	for range 3 {
		r.later("main-db-2", "main-db-3")
	}
	if s := r.look(); !s.Failsafe || r.copies["main-db-2"] != had || slices.ContainsFunc(s.Members, func(m MemberView) bool { return m.State == "stuck" }) {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// The newest deployment of a member had another volume, of a change that was undone.
func TestVolumeOfAnOlderDeployment(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	g := r.converted()
	p := *g.named("main-db-2")
	ds, err := r.st.ListDeployments(r.ctx, store.DeploymentFilter{EnvironmentID: r.env.ID, ResourceID: p.ID}, store.Page{Limit: 1})
	must(t, err)
	snap := deploy.ReadSnapshot(ds.Items[0])
	snap.Resource.Volumes[0].Volume = "res_other"
	raw, err := json.Marshal(snap)
	must(t, err)
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		return tx.CreateDeployment(r.ctx, &domain.Deployment{EnvironmentID: r.env.ID, ResourceID: p.ID, Revision: ds.Items[0].Revision, State: domain.DeployFailed, Snapshot: raw})
	}))
	c := Containers{Store: r.st, Backups: backup.New(backup.Options{Store: r.st, Config: r.cfg, DataDir: t.TempDir(), Keys: backup.StaticKeys(make([]byte, 32))})}
	for volume, want := range map[string]string{"": "res_other", p.Volume: p.Volume} {
		if l, err := c.stopped(r.ctx, r.env.ID, p.ID, volume); err != nil || l.VolumeID() != want {
			t.Fatalf("%q: %+v %v", volume, l, err)
		}
	}
}

// The machine dies while the data is deleted: no server starts with what is left, and the rest goes later.
func TestMeetScriptDies(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("there is no shell here")
	}
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, "global"), 0o700))
	for _, f := range []string{"PG_VERSION", "global/pg_control"} {
		must(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600))
	}
	for _, c := range []struct{ find, says string }{{"find() { exit 9; }; ", ""}, {"", "gone"}} {
		cmd := exec.Command(sh, "-c", c.find+`pg_controldata() { echo "Latest checkpoint's TimeLineID:       4"; }; `+scriptMeet)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "KILD_DATA=.", "KILD_SINCE=4", "KILD_FRESH=on")
		if out, _ := cmd.CombinedOutput(); strings.TrimSpace(string(out)) != c.says {
			t.Fatalf("%q", out)
		}
		if _, err := os.Stat(filepath.Join(dir, "global/pg_control")); err == nil {
			t.Fatal("the control file is there")
		}
	}
}

// A member that was killed starts without the locks of its last Postgres: Patroni
// would look for that process, and find another one with its number. With a shell.
func TestEntrypointForgetsTheLastPostgres(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("there is no shell here")
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "images", "postgres-ha", "kild-ha-entrypoint"))
	must(t, err)
	dir := t.TempDir()
	for _, d := range []string{"data", "run"} {
		must(t, os.Mkdir(filepath.Join(dir, d), 0o700))
	}
	stale := []string{"data/postmaster.pid", "run/.s.PGSQL.5432", "run/.s.PGSQL.5432.lock"}
	for _, f := range append([]string{"patroni.yml", "data/PG_VERSION", "data/postmaster.opts"}, stale...) {
		must(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600))
	}
	// exec runs programs, not functions, so its last line is called without it.
	body := strings.NewReplacer("/etc/kild-ha/", "./", "/var/run/postgresql", "run", "exec patroni", "patroni").Replace(string(script))
	cmd := exec.Command(sh, "-c", `python3() { echo data; echo postgres; }; id() { echo 999; }; patroni() { ls -A data run; }; `+body, "entrypoint", "postgres")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), "PG_VERSION") || !strings.Contains(string(out), "postmaster.opts") {
		t.Fatalf("data is gone, or it did not start: %s", out)
	}
	for _, f := range stale {
		if strings.Contains(string(out), filepath.Base(f)) {
			t.Errorf("%s is still there when Patroni starts:\n%s", f, out)
		}
	}
}

// Which programs scriptMark takes for work, with a shell and a /proc of files.
func TestMarkScript(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("there is no shell here")
	}
	for cmdline, c := range map[string]struct {
		works bool // it says another thing a moment later
		says  string
	}{
		"pg_rewind\x00-D\x00/data\x00":                                      {true, ""}, // Patroni has no bin_dir here
		"/usr/lib/postgresql/18/bin/pg_rewind\x00-D\x00/data\x00":           {true, ""},
		"postgres\x00--single\x00-D\x00/data\x00":                           {true, ""}, // a primary that crashed reads its log like that
		"/usr/lib/postgresql/18/bin/pg_basebackup\x00-D\x00/data\x00":       {true, ""},
		"postgres: res_a-2: startup recovering 000000040000000000000007   ": {false, "postgres: res_a-2: startup recovering 000000040000000000000007"},
		"postgres\x00-D\x00/data\x00--port=5432\x00":                        {false, ""},
		"python3\x00/usr/bin/patroni\x00/etc/kild-ha/patroni.yml\x00":       {false, ""},
	} {
		dir := t.TempDir()
		must(t, os.Mkdir(filepath.Join(dir, "7"), 0o700))
		must(t, os.WriteFile(filepath.Join(dir, "7", "cmdline"), []byte(cmdline), 0o600))
		cmd := exec.Command(sh, "-c", `pg_controldata() { :; }; date() { echo works; }; `+strings.ReplaceAll(scriptMark, "/proc/", "./"))
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		want := c.says
		if c.works {
			want = "works"
		}
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("%q: %v %q", cmdline, err, got)
		}
	}
}

// What scriptMeet deletes and what it leaves, with a shell.
func TestMeetScript(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("there is no shell here")
	}
	for name, c := range map[string]struct {
		timeline, history string
		fresh, says       string
		gone              bool
		breaks            func(dir string) error
	}{
		"older":                       {"3", "00000003.history", "on", "", false, nil},
		"its own":                     {"4", "00000004.history", "on", "gone", true, nil},
		"later":                       {"11", "0000000B.history", "on", "gone", true, nil},
		"before its first checkpoint": {"3", "00000004.history", "on", "gone", true, nil},
		"off":                         {"4", "00000004.history", "off", "apart", false, nil},
		"deleted halfway": {"4", "00000004.history", "on", "gone", true, func(dir string) error {
			return errors.Join(os.WriteFile(filepath.Join(dir, ".kild-apart"), nil, 0o600), os.Remove(filepath.Join(dir, "PG_VERSION")), os.Remove(filepath.Join(dir, "global/pg_control")))
		}},
		// The machine died right after the mark, and somebody promoted this member then. Those that copied it have the mark too.
		"an old mark":              {"3", "00000003.history", "on", "", false, func(dir string) error { return os.WriteFile(filepath.Join(dir, ".kild-apart"), nil, 0o600) }},
		"deleted halfway, and off": {"4", "00000004.history", "off", "apart", false, func(dir string) error { return os.WriteFile(filepath.Join(dir, ".kild-apart"), nil, 0o600) }},
		"nothing copied yet":       {"4", "00000004.history", "on", "", false, func(dir string) error { return os.Remove(filepath.Join(dir, "PG_VERSION")) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			must(t, os.Mkdir(filepath.Join(dir, "pg_wal"), 0o700))
			must(t, os.Mkdir(filepath.Join(dir, "global"), 0o700))
			for f, text := range map[string]string{"PG_VERSION": "15", "pg_wal/" + c.history: "x", ".hidden": "x", "global/pg_control": "x"} {
				must(t, os.WriteFile(filepath.Join(dir, f), []byte(text), 0o600))
			}
			if c.breaks != nil {
				must(t, c.breaks(dir))
			}
			cmd := exec.Command(sh, "-c", `pg_controldata() { echo "Latest checkpoint's TimeLineID:       `+c.timeline+`"; }; `+scriptMeet)
			cmd.Dir, cmd.Env = dir, append(os.Environ(), "KILD_DATA=.", "KILD_SINCE=4", "KILD_FRESH="+c.fresh)
			out, err := cmd.CombinedOutput()
			left, rerr := os.ReadDir(dir)
			must(t, rerr)
			if err != nil || strings.TrimSpace(string(out)) != c.says || (len(left) == 0) != c.gone {
				t.Fatalf("%v: %q, %d files left", err, out, len(left))
			}
		})
	}
}
