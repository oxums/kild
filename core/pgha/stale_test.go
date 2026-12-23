package pgha

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

// What a change knew when it was asked for may be old when it stops something.

// onRack makes a group of three machines whose primary is main-db-2 on rack-1.
func onRack(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(2)
	r.look()
	return r
}

// failsOver has rack-1 die, the group go on without it, and rack-1 come back.
func (r *rig) failsOver() {
	r.t.Helper()
	r.power(false, "rack-1")
	r.write()
	r.writes(3)
	r.power(true, "rack-1")
	r.writes(1)
}

func (r *rig) again() {
	r.m.mu.Lock()
	r.m.tries = map[string]time.Time{}
	r.m.mu.Unlock()
}

func restored(r *rig) backup.GroupSwap {
	vol := domain.NewID(domain.PrefixResource)
	r.vols[vol] = &fakeVol{node: "server", data: &pgdata{TL: 4, Log: []row{{1, 1}, {4, 900}}, State: "shut down"}}
	return backup.GroupSwap{EnvironmentID: r.env.ID, ResourceID: r.db, By: "usr_test", VolumeID: vol, Volume: &domain.Resource{Kind: domain.KindVolume, Name: "pgdata restored", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}}
}

func (r *rig) swap(w backup.GroupSwap) error {
	return r.st.Tx(r.ctx, func(tx store.Tx) error { return r.m.SwapGroup(r.ctx, tx, w) })
}

// The group fails over between the request and the stop: going on would start
// from a member without the last writes, and delete the one that has them.
func TestFailoverBeforeStop(t *testing.T) {
	t.Parallel()
	for name, begin := range map[string]func(r *rig) error{
		"arrange": func(r *rig) error {
			r.set("pgha.voter.memory", 256<<20)
			return r.m.Convert(r.ctx, r.req())
		},
		"revert": func(r *rig) error { return r.m.Revert(r.ctx, r.req()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := onRack(t)
			g := r.group()
			was, err := r.m.open(r.ctx, r.st, g, &g.Shape)
			must(t, err)
			must(t, begin(r))
			must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { return r.m.Rotate(r.ctx, tx, r.db) }))
			r.failsOver()
			op := r.done()
			if op.Error == nil || op.Error.Code != "primary_moved" {
				t.Fatalf("%+v %+v", op, op.Error)
			}
			r.whole()
			r.again()
			for range 3 {
				r.look()
			}
			if s := r.look(); s.Health != HealthOK || s.Primary != r.db || s.Failover == nil {
				t.Fatalf("%+v", s)
			}
			// A password that was to change meanwhile is changed all the same.
			g = r.group()
			now, err := r.m.open(r.ctx, r.st, g, &g.Shape)
			must(t, err)
			if g.Renew || now.Password == was.Password {
				t.Fatal("the new password is forgotten")
			}
			must(t, begin(r))
			r.works(r.done())
			r.writes(1)
			r.whole()
		})
	}
}

// A restore replaces the data whoever leads, and what stays in the project as
// the older data is what the last primary had.
func TestFailoverBeforeRestore(t *testing.T) {
	t.Parallel()
	r := onRack(t)
	must(t, r.swap(restored(r)))
	r.failsOver()
	newest := r.group().member(r.db).Volume
	rows := len(r.vols[newest].data.Log)
	r.works(r.done())
	if v := r.vols[newest]; v == nil || len(v.data.Log) != rows || r.doc().Resources[newest] == nil {
		t.Fatalf("the newest data is deleted: %+v", v)
	}
}

// A restore that is turned back is not called swapped any more.
func TestRestoreUndone(t *testing.T) {
	t.Parallel()
	r := onRack(t)
	rst := &store.Restore{BackupID: "backup_1", Purpose: "restore", TargetEnvironmentID: r.env.ID, TargetResourceID: r.db, State: store.RestoreSwapped}
	must(t, r.st.CreateRestore(r.ctx, rst))
	w := restored(r)
	w.RestoreID = rst.ID
	must(t, r.swap(w))
	r.broken["Main DB"] = true
	op := r.done()
	if op.Error == nil || !op.Undo {
		t.Fatalf("%+v", op)
	}
	rst, err := r.st.GetRestore(r.ctx, rst.ID)
	must(t, err)
	if rst.State != store.RestoreAborted || rst.Error == nil {
		t.Fatalf("%+v", rst)
	}
	r.broken = map[string]bool{}
	r.again()
	for range 4 {
		r.look()
	}
	r.writes(1)
	r.whole()
}

// A machine goes silent, and Kild does not count it as gone yet. That it may
// run on is asked then too, before anybody else becomes the primary.
func TestPromoteWhileMachineGoesSilent(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.look()
	r.late["rack-1"] = true
	r.split("rack-1", true)
	must(t, r.m.Promote(r.ctx, r.req()))
	op := r.done()
	if op.Error == nil || op.Error.Code != "still_on" || r.group().Gen != 2 || r.write() {
		t.Fatalf("%+v %+v", op, op.Error)
	}
	has(t, op.Error.Fix, "--machine-is-off")
	r.refused(r.m.Promote(r.ctx, r.req()), "still_on")
	r.refused(r.swap(restored(r)), "still_on")
	must(t, r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off = true })))
	r.works(r.done())
	r.writes(1)
}

// Only Kild has lost the primary: the others still get what it writes.
func TestPrimaryOnlyKildLost(t *testing.T) {
	t.Parallel()
	r := onRack(t)
	r.set("pgha.ttl", 20_000)
	r.blind["rack-1"] = true
	r.look()
	no := r.refused(r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off = true })), "primary_answers")
	has(t, no.Why, "Only Kild can't reach it")
	r.m.sight(r.db).since = time.Now().Add(-time.Hour)
	if s := r.look(); s.Headline != "Kild can't reach the primary" {
		t.Fatalf("%+v", s)
	}
}

// Kild was away during a failover, and then the voters went: the member it
// takes for the primary is not the one with the newest data.
func TestPromoteTheNewest(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.set("pgha.failsafe", false)
	g := r.converted()
	r.slow["main-db-1"] = true
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(3)
	_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) { cur.Primary = r.db; return true, nil })
	must(t, err)
	for _, v := range g.Voters {
		must(t, r.Stop(r.ctx, r.env.ID, v.ID))
	}
	r.write()
	no := r.refused(r.m.Promote(r.ctx, r.req()), "member_further")
	has(t, no.Fix, "--to main-db-2")
	must(t, r.m.Promote(r.ctx, r.req(func(q *Request) { q.To = "main-db-2" })))
	r.works(r.done())
	r.whole()
	r.refused(r.m.Promote(r.ctx, r.req(func(q *Request) { q.To = "main-db-1" })), "primary_answers")
}

// Nobody can decide any more and no lag is known. The best one is the one that
// has the most of the log, and who names another reads that.
func TestPromoteTheFurthest(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted(synced(true), func(q *Request) { q.Replicas = 2 })
	last := g.Members[2] // not the first in the list
	must(t, r.m.Switchover(r.ctx, r.req(func(q *Request) { q.To = "main-db-2" })))
	r.works(r.done())
	r.slow["main-db-1"] = true
	r.writes(5)
	r.look()
	for _, v := range g.Voters {
		must(t, r.Stop(r.ctx, r.env.ID, v.ID))
	}
	r.power(false, g.Members[1].Node)
	off := func(q *Request) { q.Off = true }
	no := r.refused(r.m.Promote(r.ctx, r.req(off, func(q *Request) { q.To, q.Confirm = "main-db-1", "" })), "confirm_mismatch")
	has(t, no.Why, last.Name+" has 4.9 KiB more of the log")
	no = r.refused(r.m.Promote(r.ctx, r.req(off, func(q *Request) { q.Confirm = "" })), "confirm_mismatch")
	has(t, no.Why, last.Name+" becomes the primary", "You said that rack-1 is off")
	must(t, r.m.Promote(r.ctx, r.req(off)))
	r.works(r.done())
	r.whole()
}

// Several machines out of sight can choose a primary among them, whichever
// one of them is switched off. The question names each that has a copy.
func TestStillOnNamesAll(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2", "rack-3")
	r.converted(func(q *Request) { q.Replicas = 3 })
	r.split(placement.Server, true) // the others go on without Kild
	r.look()
	no := r.refused(r.m.Promote(r.ctx, r.req()), "still_on")
	has(t, no.What, "Are ", "rack-1", "rack-2", " and ", "rack-3", " really off?")
	has(t, no.Why, "main-db-2", "main-db-3", "main-db-4")
}

// Promoting has no way back. When the new primary's container needs longer
// than the change waits, the group still becomes whole once it runs.
func TestFailedStartHeals(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(2)
	r.look()
	r.power(false, "rack-1")
	must(t, r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off = true })))
	r.broken["Main DB"] = true
	op := r.done()
	if op.Failed != stepStart || r.group().Primary != "" {
		t.Fatalf("%+v", op)
	}
	r.broken = map[string]bool{}
	for range 4 {
		r.again()
		r.look()
	}
	r.writes(1)
	r.power(true, "rack-1")
	for range 4 {
		r.again()
		r.look()
	}
	if s := r.look(); s.Health != HealthOK || s.Primary != r.db || r.member("main-db-2").scope != r.db+"-3" {
		t.Fatalf("%+v %+v", s, r.member("main-db-2"))
	}
	r.whole()
}

// Volumes of an older shape on a machine that is away are deleted when it is back.
func TestTrashWaitsForItsMachine(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted()
	old := map[string]string{}
	for _, v := range g.Voters {
		old[v.Node] = v.Volume
	}
	r.power(false, "rack-2")
	must(t, r.m.Convert(r.ctx, r.req()))
	r.works(r.done())
	if g = r.group(); g.Level != Manual || r.vols[old["server"]] != nil || r.vols[old["rack-2"]] == nil || len(g.Trash) != 1 {
		t.Fatalf("%+v %v", g.Shape, g.Trash)
	}
	r.power(true, "rack-2")
	r.again()
	r.look()
	if r.vols[old["rack-2"]] != nil || len(r.group().Trash) != 0 {
		t.Fatalf("it is still there: %v", r.group().Trash)
	}
}

// One member after the other: a new container on its way counts as one that is away.
func TestRollWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted()
	d := &domain.Deployment{EnvironmentID: r.env.ID, ResourceID: g.Voters[0].ID, Revision: g.Revision, State: domain.DeployQueued, Snapshot: []byte("{}")}
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		if err := tx.CreateDeployment(r.ctx, d); err != nil {
			return err
		}
		_, err := r.m.Roll(r.ctx, tx, r.doc(), []string{r.db, g.Members[1].ID})
		return err
	}))
	r.deploys = nil
	r.look()
	if len(r.deploys) != 0 || len(r.group().Pending) != 2 {
		t.Fatalf("started: %v", r.deploys)
	}
	must(t, r.move(r.ctx, d, domain.DeployCancelled, ""))
}

// A step's time is the time Kild worked on it, and an environment that was
// deleted meanwhile ends the operation.
func TestKildWasAway(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	must(t, r.m.Convert(r.ctx, r.req()))
	_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) {
		cur.Op.StepAt = time.Now().Add(-100 * 24 * time.Hour)
		cur.Op.Step = stepCheck
		return true, nil
	})
	must(t, err)
	r.works(r.done())
	r.writes(1)
	r.whole()

	must(t, r.m.Revert(r.ctx, r.req()))
	must(t, r.st.DeleteEnvironment(r.ctx, r.env.ID))
	ctx, cancel := context.WithTimeout(r.ctx, 20*time.Second)
	defer cancel()
	r.m.drive(ctx, r.db)
	if g, err := r.m.get(r.ctx, r.st, r.db); g != nil || err != nil || ctx.Err() != nil {
		t.Fatalf("%+v %v", g, err)
	}
}

// A database that is deleted before its new shape's seed leads leaves the seed's data in the project.
func TestLeaveKeepsTheSeed(t *testing.T) {
	doc := domain.NewDocument()
	part := func(p string) *domain.HAPart { return &domain.HAPart{Of: "db", Part: p} }
	doc.Resources["v1"] = &domain.Resource{Kind: domain.KindVolume, Name: "pgdata"}
	doc.Resources["v2"] = &domain.Resource{Kind: domain.KindVolume, Name: "db 2 data", HA: part(domain.HAVolume)}
	doc.Resources["m2"] = &domain.Resource{Kind: domain.KindDatabase, Name: "db 2", HA: part(domain.HAMember), Volumes: []domain.VolumeAttachment{{Volume: "v2"}}}
	g := &Group{ResourceID: "db", Shape: Shape{Seed: "m2", Members: []Part{{ID: "db", Volume: "v1"}, {ID: "m2", Volume: "v2"}}}}
	left := leave(doc, &domain.Resource{HA: part(domain.HADatabase), Volumes: []domain.VolumeAttachment{{Volume: "v1"}}}, g)
	if len(doc.Resources) != 1 || doc.Resources["v2"] == nil || doc.Resources["v2"].Name != "pgdata" || len(left) != 1 || left["v1"] != "" {
		t.Fatalf("%v %v", doc.Resources, left)
	}
}

// A replica on a machine that takes nothing new moves when the group is arranged again.
func TestArrangeOffDrainedMachine(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2", "rack-3")
	g := r.converted()
	left := g.Members[1]
	for i := range r.nodes {
		if r.nodes[i].ID == left.Node {
			r.nodes[i].Out = "drained"
		}
	}
	has(t, r.look().Improve, left.Name+" is on "+left.Node)
	must(t, r.m.Convert(r.ctx, r.req()))
	r.works(r.done())
	g = r.group()
	for _, p := range append(g.Members, g.Voters...) {
		if p.Node == left.Node {
			t.Fatalf("%s is still there", p.Name)
		}
	}
	if s := r.look(); s.Health != HealthOK || s.Improve != "" || g.Level != Automatic {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// Patroni may switch over to another member than the one it was asked for.
func TestSwitchoverElsewhere(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted(func(q *Request) { q.Replicas = 2 })
	must(t, r.m.Switchover(r.ctx, r.req(func(q *Request) { q.To = "main-db-2" })))
	r.instead = "main-db-3"
	op := r.done()
	r.works(op)
	if g := r.group(); g.member(g.Primary).Name != "main-db-3" || op.To != g.Primary {
		t.Fatalf("%+v", op)
	}
}

// after runs f once when the operation comes to a place.
func (r *rig) after(place string, f func()) {
	r.m.crash = func(at string) error {
		if at == place && f != nil {
			g := f
			f = nil
			g()
		}
		return nil
	}
}

func (r *rig) looks(n int) (s *State) {
	r.t.Helper()
	for range n {
		r.again()
		s = r.look()
	}
	return s
}

// The new shape leaves a replica out, and the primary dies with its machine
// before it leads there. The one that was left out has the only copy then.
func TestSeedAndItsMachineDie(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2", "rack-3")
	r.set("pgha.start_timeout", 10_000)
	two := func(q *Request) { q.Replicas = 2 }
	r.converted(two)
	must(t, r.m.Switchover(r.ctx, r.req(func(q *Request) { q.To = "main-db-2" })))
	r.works(r.done())
	r.writes(2)
	r.look()
	g := r.group()
	from, third := g.Members[1], g.Members[2]
	for i := range r.nodes {
		if r.nodes[i].ID == third.Node {
			r.nodes[i].Out = "drained"
		}
	}
	must(t, r.m.Convert(r.ctx, r.req(two)))
	r.after("after commit of "+stepStart, func() { r.power(false, from.Node) })
	op := r.done()
	if op.Failed != stepStart || !op.Undo || op.Error == nil {
		t.Fatalf("%+v", op)
	}
	if r.vols[third.Volume] == nil || r.group().member(third.ID) == nil {
		t.Fatal("the copy on the drained machine is deleted")
	}
	r.looks(4)
	r.writes(1)
	r.whole()
	r.power(true, from.Node)
	r.looks(6)
	if s := r.look(); s.Health != HealthOK || len(r.group().Trash) != 0 {
		t.Fatalf("%+v %v", s, r.group().Trash)
	}
	r.whole()
	r.set("pgha.voter.memory", 256<<20)
	must(t, r.m.Convert(r.ctx, r.req(two))) // and a change works the next time
	r.works(r.done())
	r.whole()
	if gen := r.group().Gen; gen != 3 {
		t.Fatalf("generation %d is used twice", gen)
	}
}

// The seed starts neither in the new shape nor on the way back. No other member
// may lead before it, unless a person says so: Patroni would let it.
func TestReplicasWaitForTheSeed(t *testing.T) {
	t.Parallel()
	for name, promote := range map[string]bool{"heals": false, "promoted": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := onRack(t)
			r.set("pgha.voter.memory", 256<<20)
			must(t, r.m.Convert(r.ctx, r.req()))
			r.broken["Main DB 2"] = true
			if op := r.done(); op.Failed != stepStart || r.group().Primary != "" {
				t.Fatalf("%+v", op)
			}
			r.looks(3)
			if r.write() {
				t.Fatal("a member that may lack the last writes leads")
			}
			r.refused(r.m.Busy(r.ctx, r.st, r.doc().Resources[r.db], r.db, false), "no_primary")
			if promote {
				must(t, r.m.Promote(r.ctx, r.req()))
				r.after("after "+stepStart, func() { r.broken = map[string]bool{} })
				r.works(r.done())
			}
			r.broken = map[string]bool{}
			if s := r.looks(5); s.Health != HealthOK || (s.Primary == r.db) != promote {
				t.Fatalf("%+v", s)
			}
			r.writes(1)
			r.whole()
		})
	}
}

// A replica runs on where Kild can't stop it. While the primary is replaced by
// restored data, it must not find enough votes to take over.
func TestRestoreStopsTheVoters(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	r.blind["rack-1"] = true
	must(t, r.swap(restored(r)))
	r.after("before commit of "+stepStart, func() {
		if r.member("main-db-2").primary {
			t.Error("the old group has a primary again")
		}
	})
	r.works(r.done())
	r.blind = map[string]bool{}
	r.split("rack-1", false) // it is back, as far as Kild can tell
	r.acked = []int{1, 900}
	r.writes(1)
	if s := r.looks(4); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// The group failed over to a member only Kild can't reach: a restore can't stop
// that one, and would delete what it has.
func TestRestoreNextToHiddenPrimary(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	must(t, r.swap(restored(r)))
	r.after("after "+stepVoters, func() {
		r.mu.Lock()
		r.procs[r.db].primary, r.dcs[r.db+"-1"].leader = false, r.group().Members[1].ID
		r.blind["rack-1"], r.late["rack-1"] = true, true
		r.mu.Unlock()
	})
	if op := r.done(); op.Error == nil || op.Error.Code != "still_on" || r.group().Gen != 1 {
		t.Fatalf("%+v %+v", op, op.Error)
	}
	r.blind, r.late = map[string]bool{}, map[string]bool{}
	r.looks(3)
	r.writes(1)
	r.whole()
}

// Two of three machines can't be seen. If they run, they take over the moment the primary stops.
func TestTooMuchOutOfSight(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	r.blind["rack-1"], r.blind["rack-2"] = true, true
	must(t, r.m.Revert(r.ctx, r.req()))
	if op := r.done(); op.Error == nil || op.Error.Code != "machines_away" {
		t.Fatalf("%+v %+v", op, op.Error)
	}
	r.refused(r.swap(restored(r)), "machines_away")
	r.writes(1)
	r.blind = map[string]bool{}
	if s := r.looks(3); s.Health != HealthOK || s.Primary != r.db {
		t.Fatalf("%+v", s)
	}
	r.whole()
	r.split("rack-1", true) // now they are gone, and the primary has stopped
	r.split("rack-2", true)
	r.write()
	r.refused(r.m.Promote(r.ctx, r.req()), "still_on")
	must(t, r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off = true })))
	r.works(r.done())
	r.writes(1)
	r.whole()
}

// The machine that was to take over dies on the way: the old primary goes on.
func TestTargetMachineDies(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	r.set("pgha.start_timeout", 10_000)
	r.converted()
	r.writes(1)
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.asked = func(_, sql string) {
		if !strings.Contains(sql, "CREATE ROLE") {
			return
		}
		r.asked = nil // it leads, and is about to be given up
		if r.write() {
			t.Error("somebody could write to it already")
		}
		r.power(false, "rack-1")
	}
	op := r.done()
	if op.Failed != stepStart || !op.Undo || r.group().Primary != r.db {
		t.Fatalf("%+v", op)
	}
	r.whole()
	r.writes(1)
	r.power(true, "rack-1")
	if s := r.looks(5); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// The database has to run again after a conversion that did not work, however often its start fails.
func TestUndoTriesAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	before := r.doc().Resources[r.db]
	must(t, r.m.Convert(r.ctx, r.req()))
	r.broken["Main DB"] = true
	undos := 0
	r.m.crash = func(at string) error {
		if at == "before commit of "+stepUndo {
			if undos++; undos == 2 {
				r.broken = map[string]bool{}
			}
		}
		return nil
	}
	if op := r.done(); op.Error == nil || !op.Undo || undos != 2 {
		t.Fatalf("%+v, %d", op, undos)
	}
	r.single(before)
}

// A database that never starts again is not held for ever: a person has to be able to repair and deploy it.
func TestUndoGivesUp(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	before := r.doc().Resources[r.db]
	must(t, r.m.Convert(r.ctx, r.req()))
	r.broken["Main DB"] = true
	r.m.crash = func(at string) error {
		if at == "before commit of "+stepUndo {
			r.again()
		}
		return nil
	}
	op := r.done()
	if op.Error == nil || op.Error.Code != "undo_failed" || op.Tries != undoTries || r.group().Ready {
		t.Fatalf("%+v %+v", op, op.Error)
	}
	r.look()
	if len(r.group().Trash) == 0 {
		t.Fatal("the copies went before the database runs")
	}
	r.broken = map[string]bool{}
	must(t, r.m.Busy(r.ctx, r.st, r.doc().Resources[r.db], r.db, false))
	must(t, r.Commit(r.ctx, Change{EnvironmentID: r.env.ID, Deploy: []string{r.db}}))
	r.looks(2)
	r.single(before)
}

// The seed does not start, and on the way back the machine of the member that
// was the primary dies: the others of the older shape decide.
func TestMachineDiesOnTheWayBack(t *testing.T) {
	t.Parallel()
	r := onRack(t)
	r.set("pgha.start_timeout", 10_000)
	from := r.group().member(r.group().Primary)
	r.writes(1)
	r.set("pgha.voter.memory", 256<<20)
	must(t, r.m.Convert(r.ctx, r.req()))
	r.broken["Main DB 2"] = true
	starts := 0
	r.m.crash = func(at string) error {
		if at == "after commit of "+stepStart {
			if starts++; starts == 2 {
				r.power(false, from.Node)
			}
		}
		return nil
	}
	op := r.done()
	if starts != 3 || !op.Undo || op.Error == nil || op.Error.Code != "ha_start_failed" { // forward, back, and as it was
		t.Fatalf("%d %+v %+v", starts, op, op.Error)
	}
	r.broken = map[string]bool{}
	r.looks(4)
	r.writes(1)
	r.whole()
	r.power(true, from.Node)
	if s := r.looks(5); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// The old primary stopped cleanly and its machine died: the new one has everything, whenever it starts.
func TestSwitchoverGoesOn(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(1)
	r.look()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.broken["Main DB"] = true
	r.after("after commit of "+stepStart, func() { r.power(false, "rack-1") })
	if op := r.done(); op.Failed != stepStart || op.Undo || r.group().Seed != r.db {
		t.Fatalf("%+v", op)
	}
	r.broken = map[string]bool{}
	r.looks(3)
	r.writes(1)
	r.whole()
	r.power(true, "rack-1")
	if s := r.looks(5); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// A slow start turned the switchover round, and then the old primary's machine
// died: the shape of the new one is still there, and that one has everything.
func TestSwitchoverGoesOnHalfwayBack(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(1)
	r.look()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.broken["Main DB"] = true
	voters := 0
	r.m.crash = func(at string) error {
		if at == "after "+stepVoters {
			if voters++; voters == 2 {
				r.power(false, "rack-1")
			}
		}
		return nil
	}
	if op := r.done(); voters != 2 || !op.Undo || r.group().Seed != r.db {
		t.Fatalf("%d %+v", voters, op)
	}
	r.broken = map[string]bool{}
	r.looks(3)
	r.writes(1)
	r.whole()
	r.power(true, "rack-1")
	if s := r.looks(5); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// On the way back the member that failed does not stop. The others must not
// start then: they are the old cluster's, and would lead that again.
func TestStuckOnTheWayBack(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.set("pgha.start_timeout", 10_000)
	r.set("pgha.stop_timeout", 1_000)
	r.converted()
	r.writes(1)
	r.set("pgha.voter.memory", 256<<20)
	must(t, r.m.Convert(r.ctx, r.req()))
	r.broken["Main DB"] = true
	voters := 0
	r.m.crash = func(at string) error {
		switch at {
		case "after " + stepVoters:
			if voters++; voters == 2 {
				r.stuck = map[string]bool{r.db: true}
			}
		case "before the end":
			if r.write() {
				t.Error("the old cluster has a primary again")
			}
		}
		return nil
	}
	if op := r.done(); voters != 2 || !op.Undo || r.group().Primary != "" {
		t.Fatalf("%d %+v", voters, op)
	}
	r.broken, r.stuck = map[string]bool{}, nil
	for range 5 { // without a second try, which would come minutes later
		r.look()
	}
	if s := r.look(); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.writes(1)
	r.whole()
}

// A setting has moved the volumes elsewhere since the group started. Kild knows that before it stops anything.
func TestVolumesElsewhere(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	r.set("pgha.voter.memory", 256<<20)
	before := r.member("main-db-1").started
	r.empty = map[string]string{r.db: "its volume would start empty"}
	must(t, r.m.Convert(r.ctx, r.req()))
	if op := r.done(); op.Error == nil || op.Error.Code != "volume_elsewhere" || !r.member("main-db-1").started.Equal(before) {
		t.Fatalf("%+v %+v", op, op.Error)
	}
	r.writes(1)
	r.empty = nil
	must(t, r.m.Convert(r.ctx, r.req()))
	r.works(r.done())
	r.whole()
}

// The database had a container backend of its own, and the data is with a
// member that has another one: going back keeps the one that has the data.
func TestRevertKeepsTheBackend(t *testing.T) {
	t.Parallel()
	r := onRack(t)
	r.edit(func(d *domain.Document) { d.Resources[r.db].Bindings = map[string]string{"backend": "cmp_other"} })
	r.looks(2)
	must(t, r.m.Revert(r.ctx, r.req()))
	r.works(r.done())
	if b := r.doc().Resources[r.db].Bindings; len(b) != 0 {
		t.Fatalf("it would look for the data in %v", b)
	}
	r.writes(1)
	r.whole()
}

// The machines go out of sight after the replicas were stopped, and the primary has to go on.
func TestOutOfSightHalfway(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	r.set("pgha.voter.memory", 256<<20)
	must(t, r.m.Convert(r.ctx, r.req()))
	g := r.group()
	g.Op.Proven = true // as halt leaves it just before it stops the primary
	r.blind["rack-1"], r.blind["rack-2"] = true, true
	_, err := r.m.halt(r.ctx, g, g.Primary)
	r.refused(err, "machines_away")
	r.writes(1)
	r.blind = map[string]bool{}
	r.works(r.done())
	r.whole()
}

// The primary dies while the only new replica copies: the change ends, and the
// copy that was to be replaced is still there.
func TestPrimaryDiesDuringTheCopy(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2", "rack-3")
	one := func(q *Request) { q.Replicas = 1 }
	left := r.converted(one).Members[1]
	for i := range r.nodes {
		if r.nodes[i].ID == left.Node {
			r.nodes[i].Out = "drained"
		}
	}
	must(t, r.m.Convert(r.ctx, r.req(one)))
	r.m.crash = func(at string) error {
		switch at {
		case "before commit of " + stepCopy:
			for _, p := range r.group().Members {
				r.slow[p.Name] = true
			}
		case "after commit of " + stepCopy:
			return errCrashed
		}
		return nil
	}
	r.m.drive(r.ctx, r.db)
	r.mu.Lock()
	r.end(r.db, false)
	r.mu.Unlock()
	r.restart()
	r.m.look(r.ctx, r.group())
	r.m.sight(r.db).since = time.Now().Add(-time.Hour)
	if op := r.done(); op.Failed != stepCopy || op.Error.Code != "no_primary" {
		t.Fatalf("%+v %+v", op, op.Error)
	}
	if v := r.doc().Resources[left.Volume]; v == nil || v.HA != nil || r.vols[left.Volume] == nil || slices.Contains(slices.Collect(maps.Keys(r.group().Trash)), left.Volume) {
		t.Fatalf("the older copy is gone: %+v, %v", v, r.group().Trash)
	}
	r.slow = map[string]bool{}
	must(t, r.Stop(r.ctx, r.env.ID, r.db)) // the watch loop starts it
	if s := r.looks(4); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.writes(1)
	r.whole()
}

// A replica the watch loop is just starting is stopped after that, not taken for stopped.
func TestStopWaitsForAStart(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	b := r.converted().Members[1].ID
	must(t, r.Stop(r.ctx, r.env.ID, b))
	hold := make(chan struct{})
	r.held = map[string]chan struct{}{b: hold}
	r.m.pass(r.ctx)
	r.set("pgha.voter.memory", 256<<20)
	must(t, r.m.Convert(r.ctx, r.req()))
	r.after("before commit of "+stepStart, func() {
		if r.m.starts(b) {
			t.Error("it was still being started")
		}
	})
	time.AfterFunc(3*time.Second, func() { close(hold) })
	r.works(r.done())
	r.whole()
}

// The server dies between giving a change up and closing it: it does not try the step again.
func TestGivenUpStaysGivenUp(t *testing.T) {
	t.Parallel()
	r := onRack(t)
	must(t, r.m.Revert(r.ctx, r.req()))
	r.failsOver()
	r.m.crash = func(at string) error {
		if at == "before the end" {
			return errCrashed
		}
		return nil
	}
	r.m.drive(r.ctx, r.db)
	if op := r.group().Op; op == nil || !op.Over {
		t.Fatalf("%+v", op)
	}
	r.restart()
	if op := r.done(); op.Error == nil || op.Error.Code != "primary_moved" || !r.group().Ready {
		t.Fatalf("%+v", op)
	}
	if s := r.looks(3); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	r.writes(1)
	r.whole()
}

// What a deleted group left on a machine that is away is not forgotten after a while.
func TestDeletedGroupWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.set("pgha.start_timeout", 10_000)
	r.converted()
	r.power(false, "rack-2")
	r.edit(func(d *domain.Document) { delete(d.Resources, r.db) })
	time.AfterFunc(12*time.Second, func() {
		r.mu.Lock()
		if len(r.vols) != 2 {
			t.Errorf("%d volumes: only the database's and those of the machine that is away should be left", len(r.vols))
		}
		r.mu.Unlock()
		r.power(true, "rack-2")
	})
	if op := r.done(); op != nil || r.group() != nil || len(r.vols) != 1 {
		t.Fatalf("%+v %v", op, r.vols)
	}
}
