package pgha

import (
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
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

func has(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("%q is not in: %s", w, text)
		}
	}
}

func synced(on bool) func(*Request) { return func(q *Request) { q.Synchronous = &on } }

// The conversion keeps the volume, the address and every row, and the parts
// are where the labels say.
func TestConvert(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	_, err := r.m.Plan(r.ctx, r.req())
	must(t, err)
	r.refused(r.m.Convert(r.ctx, r.req(func(q *Request) { q.Confirm = "" })), "confirm_mismatch")
	vol := r.doc().Resources[r.db].Volumes[0].Volume
	g := r.converted()
	doc := r.doc()
	db := doc.Resources[r.db]
	if db.Name != "Main DB" || db.Volumes[0].Volume != vol || domain.EffectiveHostnames(doc)[r.db] != "main-db" || !db.InHA(domain.HADatabase) {
		t.Fatalf("the database is another one: %+v", db)
	}
	if domain.NetworkName(doc, g.Proxy) != "main-db" || domain.NetworkName(doc, r.db) != "main-db-1" || g.ReadHost != "main-db-ro" {
		t.Fatalf("addresses: %s %s %s", domain.NetworkName(doc, g.Proxy), domain.NetworkName(doc, r.db), g.ReadHost)
	}
	if g.Level != Automatic || len(g.Members) != 2 || len(g.Voters) != 3 || len(distinct(nodesOf(g.Voters))) != 3 || len(distinct(nodesOf(g.Members))) != 2 || g.Proxies != 3 {
		t.Fatalf("%+v", g.Shape)
	}
	s := r.look()
	if s.Health != HealthOK || s.Headline != "Healthy" || s.Detail != "Fails over by itself." || s.WriteAddress != "main-db.internal:5432" || s.Primary != r.db || s.Revert == nil || !s.Revert.Allowed || r.backups != 1 {
		t.Fatalf("%+v", s)
	}
	r.writes(3)
	r.whole()
	if len(r.member("main-db-2").files) != 4 {
		t.Fatal("files")
	}
	// The people's public address goes to the proxy, and stays a setting of the database.
	run := domain.HARunning(doc)
	if strings.Contains(string(run.Resources[r.db].Spec), "db.example.com") || !strings.Contains(string(run.Resources[g.Proxy].Spec), "db.example.com") || !strings.Contains(string(db.Spec), "db.example.com") {
		t.Fatal("the public address")
	}
	r.refused(r.m.Convert(r.ctx, r.req()), "nothing_to_change")
	r.refused(r.m.Convert(r.ctx, r.req(synced(true), func(q *Request) { q.Confirm = "" })), "confirm_mismatch") // what can be lost is agreed to
	must(t, r.m.Convert(r.ctx, r.req(synced(true))))
	if !r.look().Synchronous {
		t.Fatal("writes do not wait")
	}
	r.noSecret(g)
}

// noSecret looks for keys and passwords everywhere they must not be.
func (r *rig) noSecret(g *Group) {
	r.t.Helper()
	k, err := r.m.open(r.ctx, r.st, g, &g.Shape)
	must(r.t, err)
	raw, _ := json.Marshal([]any{r.doc(), g, r.said, r.states})
	all := string(raw) + r.log.String()
	if strings.Contains(all, k.Password) || strings.Contains(all, "PRIVATE KEY") {
		r.t.Fatal("a secret is shown")
	}
}

// 1 and 2: the primary's machine loses power, a replica takes over, clients
// find it at the same address, and the old one comes back as a replica.
func TestFailoverOnNodeLoss(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted(synced(true))
	r.writes(5)
	// The machine of the server is the primary's. Move it away first, so that Kild sees what happens.
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(2)
	p := r.look().Primary
	if p == r.db || len(r.said) != 0 {
		t.Fatalf("a switchover is no failover: %v", r.said)
	}
	r.power(false, g.member(p).Node)
	s := r.look()
	if s.Primary != r.db || s.Failover == nil || s.Failover.To != "main-db-1" || s.Health != HealthAlone {
		t.Fatalf("%+v", s)
	}
	r.writes(3)
	r.whole()
	if len(r.said) != 1 || r.said[0].Event != "database.failover" {
		t.Fatalf("%+v", r.said)
	}
	has(t, r.said[0].Body, "main-db.internal", "main-db-1", "main-db-2")

	t.Run("TestOldPrimaryRejoins", func(t *testing.T) {
		r.power(true, g.member(p).Node)
		s := r.look()
		if s.Primary != r.db || s.Health != HealthOK {
			t.Fatalf("%+v", s)
		}
		old := r.member("main-db-2")
		if old.primary || old.state != "streaming" || !ancestor(r.vols[old.vol].data.Log, r.vols[r.member("main-db-1").vol].data.Log) {
			t.Fatalf("%+v", old)
		}
		r.writes(1)
		r.whole()
	})
}

// 3: a machine that only votes is lost.
func TestVoterLoss(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.set("pgha.degraded_after", 0)
	g := r.converted()
	only := ""
	for _, v := range g.Voters {
		if !slices.Contains(nodesOf(g.Members), v.Node) {
			only = v.Node
		}
	}
	r.power(false, only)
	s := r.look()
	r.look()
	if s.Health != HealthPartial || s.Primary != r.db {
		t.Fatalf("%+v", s)
	}
	has(t, s.Detail, "2 of 3 voters")
	r.writes(2)
	if len(r.said) != 1 || r.said[0].Event != "database.ha.degraded" || !r.said[0].Bad {
		t.Fatalf("%+v", r.said)
	}
	r.look()
	r.power(true, only)
	r.look()
	if len(r.said) != 2 || r.said[1].Bad {
		t.Fatalf("it was not said that it is over, or said twice: %+v", r.said)
	}
	r.whole()
}

// 4: the voters are gone and the members are not.
func TestFailsafe(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted()
	r.mu.Lock()
	for _, v := range g.Voters {
		delete(r.procs, v.ID)
	}
	r.mu.Unlock()
	s := r.look()
	if s.Primary != r.db || !s.Failsafe || s.Health != HealthAlone {
		t.Fatalf("%+v", s)
	}
	has(t, s.Detail, "reaches every member")
	r.writes(2)
	r.whole()
	r.power(false, "rack-1", "rack-2") // now one is out of reach
	if r.write() {
		t.Fatal("a primary that reaches neither voters nor every member takes writes")
	}
}

// 5: the primary is on the small side of a split.
func TestMinorityPrimaryStops(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(2)
	p := r.look().Primary
	node := r.group().member(p).Node
	r.split(node, true)
	s := r.look()
	if s.Primary != r.db {
		t.Fatalf("%+v", s)
	}
	if r.member("main-db-2").primary {
		t.Fatal("two primaries")
	}
	r.writes(2)
	r.split(node, false)
	if s = r.look(); s.Health != HealthOK || s.Primary != r.db {
		t.Fatalf("%+v", s)
	}
	r.whole()
}

// 6: the replica is too far behind. Nothing takes over, and people read what it would cost.
func TestLaggingReplicaNotPromoted(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.set("pgha.max_lag_on_failover", 3000)
	g := r.converted(synced(false))
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	p := r.look().Primary
	r.slow["main-db-1"] = true
	r.writes(8)
	if s := r.look(); s.Health != HealthAlone || s.Members[0].LagBytes == nil || *s.Members[0].LagBytes < 8000 {
		t.Fatalf("%+v", s)
	}
	r.power(false, g.member(p).Node)
	s := r.look()
	if s.Primary != "" || s.Health != HealthDown || r.write() {
		t.Fatalf("%+v", s)
	}
	has(t, s.Detail, "pgha.max_lag_on_failover", "main-db-1 lacks 7.8", "promote")
	no := r.refused(r.m.Promote(r.ctx, r.req(func(q *Request) { q.Confirm = "" })), "confirm_mismatch")
	has(t, no.Why, "7.8", "is lost")
	must(t, r.m.Promote(r.ctx, r.req()))
	if op := r.group().Op; !op.Force || len(op.Steps) != 1 {
		t.Fatalf("a group that has its voters decides itself: %+v", op)
	}
	r.works(r.done())
	r.writes(1)
	if l := r.lost(); len(l) != 8 {
		t.Fatalf("lost %v", l)
	}
	if s = r.look(); s.Failover != nil { // people asked for it
		t.Fatalf("%+v", s.Failover)
	}
}

// 7: two machines. Promote refuses as long as the primary answers, and asks about the machine when nobody can tell.
func TestManualPromoteGuard(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	g := r.converted()
	if g.Level != Manual || len(g.Voters) != 1 || g.Voters[0].Node != placement.Server || !r.member("main-db-2").noFailover {
		t.Fatalf("%+v", g.Shape)
	}
	has(t, r.look().Detail, "nobody can press Promote", "Switch over") // Kild dies with the primary
	r.refused(r.m.Promote(r.ctx, r.req()), "primary_answers")
	must(t, r.m.Switchover(r.ctx, r.req())) // the voter goes along
	r.works(r.done())
	has(t, r.look().Detail, "you press Promote")
	g = r.group()
	if g.Primary == r.db || g.Voters[0].Node != "rack-1" || g.Gen != 2 {
		t.Fatalf("%+v", g)
	}
	r.whole()
	r.writes(4)
	r.look()

	r.split("rack-1", true)
	s := r.look()
	if s.Health != HealthDown {
		t.Fatalf("%+v", s)
	}
	has(t, s.Detail, "promote the other member")
	no := r.refused(r.m.Promote(r.ctx, r.req()), "still_on")
	has(t, no.What, "rack-1")
	must(t, r.m.Promote(r.ctx, r.req(func(q *Request) { q.Off = true })))
	r.works(r.done())
	r.writes(2)
	if s = r.look(); s.Primary != r.db || r.group().Gen != 3 {
		t.Fatalf("%+v", s)
	}
	// The old one is back, with an older shape's certificate. It is stopped, and joins the new one.
	r.split("rack-1", false)
	r.m.tries = map[string]time.Time{}
	for range 3 {
		s = r.look()
	}
	if s.Health != HealthOK || s.Primary != r.db || r.member("main-db-2").scope != r.db+"-3" {
		t.Fatalf("%+v %+v", s, r.member("main-db-2"))
	}
	r.whole()
}

// 8: a third machine makes the group automatic, when somebody asks for it.
func TestUpgradeToAutomatic(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	g := r.converted()
	r.writes(2)
	if s := r.look(); s.Improve != "" {
		t.Fatal(s.Improve)
	}
	r.nodes = append(r.nodes, placement.Node{ID: "rack-2", Name: "rack-2", Arch: "amd64", MemoryFree: 1 << 30})
	has(t, r.look().Improve, "fails over by itself")
	old := g.Voters[0]
	must(t, r.m.Convert(r.ctx, r.req()))
	r.works(r.done())
	if g = r.group(); g.Level != Automatic || len(g.Voters) != 3 || r.member("main-db-2").noFailover || g.Primary != r.db {
		t.Fatalf("%+v", g)
	}
	if r.doc().Resources[old.ID] != nil || r.doc().Resources[old.Volume] != nil || r.vols[old.Volume] != nil || r.running()[old.ID] != nil {
		t.Fatal("the old voter is still there")
	}
	r.whole()
	if s := r.look(); s.Health != HealthOK || s.Improve != "" {
		t.Fatalf("%+v", s)
	}
}

// 9: whatever fails before the primary of the group takes a write, the
// database runs on as it was.
func TestConvertRollback(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		breaks func(r *rig)
		code   string
	}{
		"backup":        {func(r *rig) { r.backupErr = refuse("backup_failed", "a", "b", "c", nil) }, "backup_failed"},
		"image missing": {func(r *rig) { r.images = nil }, "image_missing"},
		"voters":        {func(r *rig) { r.broken[domain.HAVoter] = true }, "ha_voters_failed"},
		"the primary":   {func(r *rig) { r.broken[haImage] = true }, "ha_start_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, "rack-1", "rack-2")
			before := r.doc().Resources[r.db]
			c.breaks(r)
			must(t, r.m.Convert(r.ctx, r.req()))
			op := r.done()
			if op == nil || op.Error == nil || op.Error.Code != c.code || op.Error.Fix == "" {
				t.Fatalf("%+v", op)
			}
			r.single(before)
			s := r.look()
			if s.Group || s.Offer == nil || s.Last == nil || s.Last.Error == nil {
				t.Fatalf("%+v", s)
			}
			// And with the reason gone it works.
			r.backupErr, r.broken, r.images = nil, map[string]bool{}, map[string]*ImageFacts{haImage: {Patroni: "5.0.0", Major: 18, Libc: "glibc 2.41", Controls: []string{"plpgsql"}}}
			r.converted()
			r.writes(1)
			r.whole()
		})
	}
}

// single checks that the project has the database a person made and nothing of a group.
func (r *rig) single(before *domain.Resource) {
	r.t.Helper()
	doc := r.doc()
	if !same(doc.Resources[r.db], before) {
		a, _ := json.Marshal(before)
		b, _ := json.Marshal(doc.Resources[r.db])
		r.t.Fatalf("the database is not as it was:\n%s\n%s", a, b)
	}
	if len(doc.Resources) != 2 {
		r.t.Fatalf("%d resources are left", len(doc.Resources))
	}
	if ps := r.running(); len(ps) != 1 || ps[r.db] == nil {
		r.t.Fatalf("what runs: %v", ps)
	}
	r.mu.Lock()
	if len(r.vols) != 1 {
		r.t.Errorf("%d volumes are left", len(r.vols))
	}
	r.mu.Unlock()
	r.writes(2)
	r.whole()
}

// The server dies at every point of every operation, starts again, and brings it to its end.
func TestCrashes(t *testing.T) {
	t.Parallel()
	ops := map[string]struct {
		nodes []string
		begin func(r *rig) error
	}{
		"convert":    {[]string{"rack-1", "rack-2"}, nil},
		"switchover": {[]string{"rack-1"}, func(r *rig) error { return r.m.Switchover(r.ctx, r.req()) }},
		"arrange": {[]string{"rack-1"}, func(r *rig) error {
			r.nodes = append(r.nodes, placement.Node{ID: "rack-2", Name: "rack-2", Arch: "amd64", MemoryFree: 4 << 30})
			return r.m.Convert(r.ctx, r.req())
		}},
		"revert": {[]string{"rack-1", "rack-2"}, func(r *rig) error { return r.m.Revert(r.ctx, r.req()) }},
		"undo":   {[]string{"rack-1", "rack-2"}, nil},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, op.nodes...)
			before := r.doc().Resources[r.db]
			if op.begin == nil {
				r.broken[haImage] = name == "undo"
				must(t, r.m.Convert(r.ctx, r.req()))
			} else {
				r.converted()
				r.writes(2)
				must(t, op.begin(r))
			}
			seen := map[string]bool{}
			crashes := 0
			for r.group() != nil && r.group().Op != nil {
				if crashes++; crashes > 40 {
					t.Fatal("it never ends")
				}
				r.m.crash = func(at string) error {
					if seen[at] {
						return nil
					}
					seen[at] = true
					return errCrashed
				}
				ctx, cancel := context.WithTimeout(r.ctx, 40*time.Second)
				r.m.drive(ctx, r.db)
				cancel()
				r.restart()
			}
			if crashes < 4 {
				t.Fatalf("only %d crashes: %v", crashes, seen)
			}
			if name == "revert" || name == "undo" {
				r.single(before)
				return
			}
			r.works(r.group().Last)
			for range 2 {
				r.look()
			}
			if s := r.look(); s.Health != HealthOK {
				t.Fatalf("%+v", s)
			}
			r.writes(2)
			r.whole()
			if n := len(r.doc().Resources); n != 2+2*(len(r.group().Members)+len(r.group().Voters)) {
				t.Fatalf("%d resources", n)
			}
		})
	}
}

// 10: two copies on one machine are refused, or called what they are.
func TestAntiAffinityOrLabel(t *testing.T) {
	t.Parallel()
	node := func(id string, free int64) placement.Node {
		return placement.Node{ID: id, Name: id, Arch: "amd64", MemoryFree: free}
	}
	gone := node("b", 8<<30)
	gone.Gone, gone.Out = true, "unreachable"
	arm := node("c", 8<<30)
	arm.Arch = "arm64"
	n := need{Arch: "amd64", Memory: 256 << 20, Voter: 128 << 20, Reserve: 256 << 20}
	for name, c := range map[string]struct {
		nodes    []placement.Node
		replicas int
		level    string
		voters   int
		code     string
	}{
		"one machine":                 {[]placement.Node{node("a", 8<<30)}, 1, Process, 1, ""},
		"two":                         {[]placement.Node{node("a", 8<<30), node("b", 8<<30)}, 1, Manual, 1, ""},
		"three":                       {[]placement.Node{node("a", 8<<30), node("b", 8<<30), node("c", 8<<30)}, 1, Automatic, 3, ""},
		"three copies on two":         {[]placement.Node{node("a", 8<<30), node("b", 8<<30)}, 2, "", 0, "not_enough_machines"},
		"one of two is gone":          {[]placement.Node{node("a", 8<<30), gone}, 1, Process, 1, ""},
		"no room on the others":       {[]placement.Node{node("a", 8<<30), node("b", 300<<20), node("c", 300<<20)}, 1, "", 0, "no_room"},
		"another processor":           {[]placement.Node{node("a", 8<<30), arm}, 1, "", 0, "no_room"},
		"another one that only votes": {[]placement.Node{node("a", 8<<30), node("b", 8<<30), arm}, 1, Automatic, 3, ""},
	} {
		l, err := arrange(c.nodes, []string{"a"}, c.replicas, false, n)
		var no refusal
		if c.code != "" {
			if !errors.As(err, &no) || no.Code != c.code || no.Fix == "" {
				t.Errorf("%s: %v, want %s", name, err, c.code)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if l.Level != c.level || len(l.Voters) != c.voters || len(l.Members) != c.replicas+1 || l.Members[0] != "a" || l.Level != Process && len(distinct(l.Members)) != len(l.Members) || len(distinct(l.Voters)) != len(l.Voters) {
			t.Errorf("%s: %+v", name, l)
		}
	}
	if s := sites([]placement.Node{{ID: "a", Region: "eu"}, {ID: "b"}}, []string{"a", "b"}); s[0] != "" || s[1] != "" {
		t.Errorf("Patroni wants a site for all members or for none: %v", s)
	}
}

// 11: what core/backup asks when a backup breaks off.
func TestBackupDuringFailover(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	if r.m.Primary(r.ctx, nil, r.db) != r.db || r.m.Failover(r.ctx, r.env.ID, r.db, time.Now()) {
		t.Fatal("a single Postgres")
	}
	g := r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.look()
	p := r.group().Primary
	if r.m.Primary(r.ctx, nil, r.db) != p || p == r.db {
		t.Fatal("not the primary")
	}
	since := time.Now()
	if r.m.Failover(r.ctx, r.env.ID, r.db, since) {
		t.Fatal("nothing happened")
	}
	r.power(false, g.member(p).Node)
	if !r.m.Failover(r.ctx, r.env.ID, r.db, since) || r.m.Primary(r.ctx, nil, r.db) != r.db {
		t.Fatal("the failover was not seen")
	}
}

// 12: the replication role gets another password while the group works, and a
// new password of the database reaches every member, one after the other.
func TestRotationOnGroup(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted()
	k, err := r.m.open(r.ctx, r.st, g, &g.Shape)
	must(t, err)
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { return r.m.Rotate(r.ctx, tx, r.db) }))
	r.look()
	g = r.group()
	now, err := r.m.open(r.ctx, r.st, g, &g.Shape)
	must(t, err)
	if now.Password == k.Password || now.Next != "" || g.Renew || !scramOK(r.vols[r.member("main-db-1").vol].data.Role, now.Password) {
		t.Fatal("the password is the old one")
	}
	r.writes(2)
	if s := r.look(); s.Health != HealthOK || len(g.Pending) != 0 {
		t.Fatalf("%+v %v", s, g.Pending)
	}
	r.noSecret(g)

	var ids []string
	for _, p := range g.Members {
		ids = append(ids, p.ID)
	}
	r.deploys = nil
	was := r.running()
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		rest, err := r.m.Roll(r.ctx, tx, r.doc(), append([]string{"res_other"}, ids...))
		if !slices.Equal(rest, []string{"res_other"}) {
			t.Errorf("%v", rest)
		}
		return err
	}))
	for i := 0; i < 12 && (i < 2 || len(r.group().Pending) > 0 || r.group().Op != nil); i++ {
		r.look()
		if r.write() == false {
			t.Fatal("a write was refused")
		}
	}
	if !slices.Equal(r.deploys, []string{"main-db-2", "main-db-1"}) {
		t.Fatalf("started: %v", r.deploys)
	}
	if n := r.running(); n[ids[0]].dep == was[ids[0]].dep || n[ids[1]].dep == was[ids[1]].dep {
		t.Fatal("not every member started anew")
	}
	r.whole()
}

// 13: a replica that is away can't fill the primary's disk.
func TestReplicaSlotBounded(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted()
	tune := tuning(r.cfg, r.m.chainOf(r.ctx, g))
	d := dynamic(&g.Shape, tune)
	var seed struct{ Bootstrap struct{ DCS obj } }
	b, err := patroni(g, &g.Shape, *g.member(g.Seed), &keys{}, tune, "/data")
	must(t, err)
	must(t, json.Unmarshal(b, &seed))
	if seed.Bootstrap.DCS["check_timeline"] != false || d["check_timeline"] != true {
		t.Fatal("the first start waits for a role that is made after it, or the check stays off")
	}
	// A pgha.watchdog saved before the setting went changes nothing (core/config ignores a key it does not know), and no group is told to arrange itself again.
	if !strings.Contains(string(b), `"watchdog":{"mode":"automatic"}`) || tune.Watchdog != "auto" {
		t.Fatalf("watchdog %q in %s", tune.Watchdog, b)
	}
	p := d["postgresql"].(obj)["parameters"].(obj)
	if p["max_slot_wal_keep_size"] != "10240MB" || p["max_connections"] != "250" || p["wal_level"] != "replica" || p["wal_log_hints"] != "on" {
		t.Fatalf("%v", p)
	}
	r.set("pgha.max_retained", 20<<30) // a running group takes it over
	more := tuning(r.cfg, r.m.chainOf(r.ctx, g))
	if v := dynamic(&g.Shape, more)["postgresql"].(obj)["parameters"].(obj)["max_slot_wal_keep_size"]; v != "20480MB" || more.fixed() != tune.fixed() || r.m.wanted(r.ctx, g) == g.Sent {
		t.Fatalf("%v", v)
	}
	r3 := newRig(t, "rack-1")
	r3.set("pgha.max_retained", 40<<30)
	g = r3.converted()
	r3.set("pgha.max_retained", 0) // Kild chooses again
	if v := dynamic(&g.Shape, tuning(r3.cfg, r3.m.chainOf(r3.ctx, g)))["postgresql"].(obj)["parameters"].(obj)["max_slot_wal_keep_size"]; v != "10240MB" {
		t.Fatalf("%v", v)
	}
	r2 := newRig(t, "rack-1")
	for want, says := range map[int64]bool{40 << 30: false, 50 << 30: true} { // 90 GB are free
		r2.set("pgha.max_retained", want)
		p, err := r2.m.Plan(r2.ctx, r2.req())
		must(t, err)
		if slices.ContainsFunc(p.Findings, func(f Finding) bool { return f.Code == "retained_large" && !f.Blocks }) != says {
			t.Fatalf("%d: %+v", want, p.Findings)
		}
	}
	r2.facts = func(f *Facts) { f.Free = 100 << 20 }
	r2.refused(r2.m.Convert(r2.ctx, r2.req()), "disk_low")
}

// 14: what the image lacks is named before anything is stopped.
func TestExtensionPreflight(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.facts = func(f *Facts) {
		f.Extensions["postgis"], f.Preload = []string{"app", "maps"}, "timescaledb, pg_stat_statements"
	}
	r.images[haImage].Libraries = []string{"pg_stat_statements"}
	p, err := r.m.Plan(r.ctx, r.req())
	must(t, err)
	at := slices.IndexFunc(p.Findings, func(f Finding) bool { return f.Code == "extensions_missing" })
	if at < 0 || !p.Findings[at].Blocks {
		t.Fatalf("%+v", p.Findings)
	}
	has(t, p.Findings[at].What, "postgis (in app, maps)", "timescaledb")
	has(t, p.Findings[at].Fix, "docker build", oldImage)
	must(t, r.m.Convert(r.ctx, r.req()))
	if op := r.done(); op.Error == nil || op.Error.Code != "extensions_missing" || op.Failed != stepCheck {
		t.Fatalf("%+v", op)
	}
	if len(r.deploys) != 0 {
		t.Fatalf("something was started: %v", r.deploys)
	}
}

// Members copy the data directory and nothing else.
func TestSeveralVolumes(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		doc := r.doc()
		id := domain.NewID(domain.PrefixResource)
		doc.Resources[id] = &domain.Resource{Kind: domain.KindVolume, Name: "maps", Icon: doc.Resources[r.db].Icon}
		doc.Resources[r.db].Volumes = append(doc.Resources[r.db].Volumes, domain.VolumeAttachment{Volume: id, MountPath: "/maps"})
		head, err := tx.GetRevision(r.ctx, r.env.ID, 0)
		if err != nil {
			return err
		}
		_, err = tx.AppendRevision(r.ctx, r.env.ID, head.Number, doc, "A second volume")
		return err
	}))
	_, err := r.m.Plan(r.ctx, r.req())
	r.refused(err, "several_volumes")
	r.refused(r.m.Convert(r.ctx, r.req()), "several_volumes")
}

func TestJudge(t *testing.T) {
	t.Parallel()
	good := func() *Facts {
		return &Facts{Version: 170004, Super: true, PostgresDB: true, DataDir: "/d/pgdata", Conf: "/d/pgdata/postgresql.conf", HBA: "/d/pgdata/pg_hba.conf", MountPath: "/d", Libc: "glibc 2.41", Settings: map[string]string{}, Collations: []string{"en_US.utf8"}, Free: 10 << 30, Size: 20 << 30, Name: "db", Image: "postgres:17"}
	}
	img := func() *ImageFacts { return &ImageFacts{Patroni: "5.0.0", Major: 17, Libc: "glibc 2.41"} }
	for code, breaks := range map[string]func(f *Facts, i *ImageFacts){
		"":                    func(*Facts, *ImageFacts) {},
		"in_cluster":          func(f *Facts, _ *ImageFacts) { f.Cluster = true },
		"version_unsupported": func(f *Facts, i *ImageFacts) { f.Version, i.Major = 130001, 13 },
		"no_superuser":        func(f *Facts, _ *ImageFacts) { f.Super = false },
		"is_replica":          func(f *Facts, _ *ImageFacts) { f.Recovery = true },
		"no_postgres_db":      func(f *Facts, _ *ImageFacts) { f.PostgresDB = false },
		"config_outside":      func(f *Facts, _ *ImageFacts) { f.Conf = "/etc/postgresql.conf" },
		"data_outside":        func(f *Facts, _ *ImageFacts) { f.MountPath = "/other" },
		"tablespaces":         func(f *Facts, _ *ImageFacts) { f.WalLink = true },
		"foreign_slot":        func(f *Facts, _ *ImageFacts) { f.Slots = []slotFact{{"mine", "physical"}} },
		"sync_names":          func(f *Facts, _ *ImageFacts) { f.Settings["synchronous_standby_names"] = "x" },
		"image_version":       func(_ *Facts, i *ImageFacts) { i.Major = 18 },
		"image_no_patroni":    func(_ *Facts, i *ImageFacts) { i.Patroni = "" },
		"other_libc":          func(f *Facts, _ *ImageFacts) { f.Libc = "musl" },
	} {
		f, i := good(), img()
		breaks(f, i)
		var no refusal
		err := firstBlock(judge(f, i, "img", 1))
		if code == "" && err != nil || code != "" && (!errors.As(err, &no) || no.Code != code || no.Fix == "") {
			t.Errorf("%q: %v", code, err)
		}
	}
	f := good()
	has(t, f.build(), "--build-arg BASE=postgres:17 -t <registry>/postgres-ha:17 https://github.com/oxums/kild.git#master:images/postgres-ha,") // it works where Kild's source is not
	f.Image, f.Libc = "postgres:17-alpine", "musl"
	has(t, f.build(), "BASE=postgres:17 ")
	f, i := good(), img()
	i.Libc = "glibc 2.36" // text sorts the same in databases with C or ICU
	f.Collations = nil
	if err := firstBlock(judge(f, i, "img", 1)); err != nil {
		t.Error(err)
	}
}

// 15: certificates are made again before they end, and people are told a week ahead when that does not work.
func TestEtcdCertificates(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted()
	was := r.member("main-db-2").files[confDir+"/tls.crt"]
	if r.look(); r.member("main-db-2").files[confDir+"/tls.crt"] != was {
		t.Fatal("renewed too early")
	}
	soon := func() {
		_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) {
			cur.CertsUntil = time.Now().Add(6 * 24 * time.Hour)
			return true, nil
		})
		must(t, err)
	}
	soon()
	r.commitErr = errors.New("rack-1 is away")
	r.look()
	if s := r.look(); s.Certificates.Warning == "" || len(r.said) != 1 {
		t.Fatalf("%+v %v", s.Certificates, r.said)
	}
	has(t, r.said[0].Title+r.said[0].Body, "certificates", "rack-1 is away")
	r.commitErr, r.m.tries = nil, map[string]time.Time{}
	s := r.look()
	if s.Certificates.Warning != "" || r.member("main-db-2").files[confDir+"/tls.crt"] == was || r.running()[g.Voters[0].ID].files[confDir+"/tls.crt"] == "" {
		t.Fatalf("%+v", s.Certificates)
	}
	if s = r.look(); s.Health != HealthOK || len(r.group().Pending) != 0 { // the files were written in place: nothing restarts
		t.Fatalf("%+v", s)
	}
	// Another group's certificate is a stranger's.
	ca, key, err := newAuthority("x", time.Now())
	must(t, err)
	c, _, err := (&keys{CA: ca, CAKey: key}).leaf("main-db-2", time.Now(), time.Hour)
	must(t, err)
	if signedBy(string(c), r.member("main-db-2").files[confDir+"/ca.crt"]) {
		t.Fatal("it is trusted")
	}
}

// 16: a deleted database takes its group with it. The data of the last primary stays in the project, as for a single one.
func TestDeleteGroup(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.look()
	g := r.group()
	data := g.member(g.Primary).Volume
	if v := r.look().Revert.Volumes; len(v) != 4 {
		t.Fatalf("the volumes that go: %v", v)
	}
	r.edit(func(d *domain.Document) { delete(d.Resources, r.db) })
	op := r.done()
	if op != nil || r.group() != nil {
		t.Fatalf("%+v", op)
	}
	doc := r.doc()
	if len(doc.Resources) != 1 || doc.Resources[data] == nil || doc.Resources[data].Name != "pgdata" || doc.Resources[data].HA != nil {
		t.Fatalf("%+v", doc.Resources)
	}
	if len(r.running()) != 0 || len(r.vols) != 1 || r.vols[data] == nil {
		t.Fatalf("%v %v", r.running(), r.vols)
	}
}

// edit is a person's change of the project, as core/api stores it.
func (r *rig) edit(f func(d *domain.Document)) {
	r.t.Helper()
	must(r.t, r.edited(f))
}

func (r *rig) edited(f func(d *domain.Document)) error {
	return r.Commit(r.ctx, Change{EnvironmentID: r.env.ID, Message: "edit", Edit: func(tx store.Tx, doc *domain.Document) error {
		before := doc.Clone()
		f(doc)
		out, err := r.m.Edited(r.ctx, tx, r.env.ID, before, doc)
		if out != nil {
			*doc = *out
		}
		return err
	}})
}

func set(doc *domain.Document, id string, patch any) {
	r := doc.Resources[id]
	var spec any
	_ = json.Unmarshal(r.Spec, &spec)
	raw, _ := json.Marshal(patch)
	var p any
	_ = json.Unmarshal(raw, &p)
	r.Spec, _ = json.Marshal(domain.MergePatch(spec, p))
}

// What a person may change on the parts, and what only the group does.
func TestEdits(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted()
	other := g.Members[1].ID
	for name, f := range map[string]func(d *domain.Document){
		"image":           func(d *domain.Document) { set(d, r.db, obj{"source": obj{"image": "postgres:19"}}) },
		"machine":         func(d *domain.Document) { set(d, r.db, obj{"config": obj{"placement": nil}}) },
		"start command":   func(d *domain.Document) { set(d, r.db, obj{"config": obj{"startCommand": "sleep 1"}}) },
		"volume":          func(d *domain.Document) { d.Resources[r.db].Volumes = nil },
		"member's limits": func(d *domain.Document) { set(d, other, obj{"config": obj{"memoryLimit": 1}}) },
		"delete a member": func(d *domain.Document) { delete(d.Resources, other) },
		"delete a voter":  func(d *domain.Document) { delete(d.Resources, g.Voters[0].ID) },
		"delete a volume": func(d *domain.Document) { delete(d.Resources, g.Members[1].Volume) },
		"by hand":         func(d *domain.Document) { d.Resources[r.db].HA = nil },
		"a file of ours":  func(d *domain.Document) { d.Resources[r.db].Files = nil },
	} {
		if err := r.edited(f); err == nil {
			t.Errorf("%s: allowed", name)
		} else {
			r.refused(err, "part_of_group")
		}
	}
	r.edit(func(d *domain.Document) {
		d.Resources[r.db].Name = "Orders"
		d.Resources[r.db].Variables["TZ"] = domain.Variable{Value: "UTC"}
		d.Resources[other].Name = "Second"
		set(d, r.db, obj{"config": obj{"memoryLimit": 1 << 30, "domains": []obj{{"domain": "x.example.com", "port": 5432}}}})
	})
	doc := r.doc()
	if domain.NetworkName(doc, g.Proxy) != "main-db" { // renamed, and everybody still finds it
		t.Fatal(domain.NetworkName(doc, g.Proxy))
	}
	// The members follow with their limits.
	r.m.tries = map[string]time.Time{}
	for i := 0; i < 8 && (i < 2 || len(r.group().Pending) > 0); i++ {
		r.look()
	}
	if memoryLimit(r.doc().Resources[other]) != 1<<30 || memoryLimit(r.doc().Resources[r.db]) != 1<<30 {
		t.Fatal("the limits differ")
	}
	if s := r.look(); s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
	// Stop and start by hand.
	db := r.doc().Resources[r.db]
	r.refused(r.m.Busy(r.ctx, r.st, db, r.db, true), "part_of_group")
	must(t, r.m.Busy(r.ctx, r.st, db, r.db, false))
	must(t, r.m.Changing(r.ctx, r.st, r.db))
	must(t, r.m.Switchover(r.ctx, r.req(func(q *Request) { q.Confirm = "Orders" })))
	r.refused(r.m.Busy(r.ctx, r.st, db, r.db, false), "ha_busy")
	r.refused(r.m.Changing(r.ctx, r.st, r.db), "ha_busy")
	r.refused(r.edited(func(d *domain.Document) { delete(d.Resources, r.db) }), "ha_busy")
	r.works(r.done())

	// What people see of it elsewhere: one database, with their settings.
	flat := domain.WithoutHA(r.doc())
	if len(flat.Resources) != 2 || flat.Resources[r.db].HA != nil || imageOf(flat.Resources[r.db]) != oldImage || memoryLimit(flat.Resources[r.db]) != 1<<30 || len(flat.Resources[r.db].Files) != 0 {
		t.Fatalf("%+v", flat.Resources[r.db])
	}
	flat = flat.Clone()
	flat.Resources[r.db].Variables["TZ"] = domain.Variable{Value: "CET"}
	on, err := domain.OnHA(r.doc(), flat)
	must(t, err)
	if on.Resources[r.db].Variables["TZ"].Value != "CET" || len(on.Resources) != len(r.doc().Resources) || !on.Resources[r.db].InHA() {
		t.Fatal("the edit did not arrive")
	}
}

// Going back keeps what the primary has, whoever that is, on one volume.
func TestRevert(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.refused(r.m.Revert(r.ctx, r.req()), "not_a_group")
	before := r.doc().Resources[r.db]
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(3)
	r.look()
	g := r.group()
	r.refused(r.m.Revert(r.ctx, r.req(func(q *Request) { q.Confirm = "x" })), "confirm_mismatch")
	must(t, r.m.Revert(r.ctx, r.req()))
	r.works(r.done())
	before.Volumes[0].Volume = g.member(g.Primary).Volume // the data is there now
	r.single(before)
	if r.vols[before.Volumes[0].Volume].data.Patroni || r.vols[before.Volumes[0].Volume].data.Role != "" {
		t.Fatal("something of the group is left on the volume")
	}
	if s := r.look(); s.Group || s.Offer == nil || s.Level != "" {
		t.Fatalf("%+v", s)
	}
	// It can become one again.
	r.converted()
	if n := r.group().Gen; n != 2 {
		t.Fatalf("shape %d: an older one's certificates would be believed", n)
	}
	_, err := r.m.change(r.ctx, r.db, func(_ store.Tx, cur *Group) (bool, error) {
		u := time.Now().Add(-time.Hour)
		cur.RevertUntil = &u
		return true, nil
	})
	must(t, err)
	r.refused(r.m.Revert(r.ctx, r.req()), "revert_over")
	r.set("pgha.revert.window", 0)
	must(t, r.m.Revert(r.ctx, r.req()))
	r.works(r.done())
	r.whole()
}

// A planned switchover with two machines loses nothing, or does not happen.
func TestSwitchoverProves(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	r.set("pgha.start_timeout", 10_000)
	r.set("pgha.stop_timeout", 1000)
	r.converted()
	r.refused(r.m.Switchover(r.ctx, r.req(func(q *Request) { q.To = "nobody" })), "no_such_member")
	r.refused(r.m.Switchover(r.ctx, r.req(func(q *Request) { q.To = "main-db-1" })), "is_primary")
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.slow["main-db-2"] = true
	r.writes(3)
	op := r.done()
	if op.Error == nil || op.Failed != stepStop || r.group().Gen != 1 {
		t.Fatalf("%+v", op)
	}
	has(t, op.Error.Why, "still lacks")
	r.slow = map[string]bool{}
	r.look()
	r.writes(1)
	r.whole()
	if s := r.look(); s.Primary != r.db || s.Health != HealthOK {
		t.Fatalf("%+v", s)
	}
}

// The member that should take over does not start: the old primary leads again, in a shape of its own.
func TestSwitchoverTurnsBack(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1")
	g := r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.broken[r.doc().Resources[g.Members[1].ID].Name] = true
	op := r.done()
	if op.Error == nil || op.Error.Code != "ha_start_failed" || !op.Undo {
		t.Fatalf("%+v", op)
	}
	r.broken = map[string]bool{}
	r.m.tries = map[string]time.Time{}
	for range 3 {
		r.look()
	}
	r.writes(1)
	r.whole()
	if s := r.look(); s.Primary != r.db || s.Health != HealthOK || r.group().Gen != 3 {
		t.Fatalf("%+v", s)
	}
}

// A restored volume is swapped into a group: every member starts from it.
func TestRestoreIntoGroup(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.converted()
	must(t, r.m.Switchover(r.ctx, r.req()))
	r.works(r.done())
	r.writes(4)
	r.look()
	g := r.group()
	vol := domain.NewID(domain.PrefixResource)
	r.vols[vol] = &fakeVol{node: placement.Server, data: &pgdata{TL: 4, Log: []row{{1, 1}, {4, 900}}, State: "shut down"}}
	swap := backup.GroupSwap{EnvironmentID: r.env.ID, ResourceID: r.db, By: "usr_test", VolumeID: vol, Volume: &domain.Resource{Kind: domain.KindVolume, Name: "pgdata restored", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}}
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { return r.m.SwapGroup(r.ctx, tx, swap) }))
	r.works(r.done())
	r.acked = []int{1, 900}
	r.writes(2)
	r.whole()
	if s := r.look(); s.Health != HealthOK || s.Primary != r.db {
		t.Fatalf("%+v", s)
	}
	last := g.member(g.Primary).Volume // what the primary had stays in the project, as after any restore
	if v := r.doc().Resources[last]; r.doc().Resources[r.db].Volumes[0].Volume != vol || v == nil || v.HA != nil || v.Name != "pgdata" || r.vols[last] == nil {
		t.Fatalf("the older data: %+v", v)
	}
	if n := len(r.vols); n != 1+len(g.Members)+len(g.Voters) {
		t.Fatalf("%d volumes", n)
	}
}

// The labels say what is true, never more.
func TestHonestLabels(t *testing.T) {
	t.Parallel()
	lag := func(n int64) *int64 { return &n }
	g := &Group{Name: "db", Primary: "a", Shape: Shape{Gen: 1, Level: Automatic, Members: []Part{{ID: "a", Name: "db-1"}, {ID: "b", Name: "db-2"}}, Voters: []Part{{ID: "x"}, {ID: "y"}, {ID: "z"}}}}
	tun := Tuning{MaxLag: 1 << 20, TTL: 30 * time.Second}
	now := time.Now()
	up := map[string]bool{"x": true, "y": true, "z": true}
	fine := func() *sight {
		return &sight{primary: "a", voters: up, members: map[string]*memberSight{"a": {state: "running", role: "primary"}, "b": {state: "streaming", role: "replica", lag: lag(0)}}}
	}
	for name, c := range map[string]struct {
		edit   func(s *sight, g *Group)
		health string
		says   string
	}{
		"fine":         {func(*sight, *Group) {}, HealthOK, "Fails over by itself"},
		"two machines": {func(_ *sight, g *Group) { g.Level = Manual }, HealthOK, "you press Promote"},
		"two, on Kild's": {func(_ *sight, g *Group) {
			g.Level, g.Members = Manual, []Part{{ID: "a", Name: "db-1", Node: placement.Server}, {ID: "b", Name: "db-2", Node: "rack-1"}}
		}, HealthOK, "nobody can press Promote. Switch over"},
		"one":               {func(_ *sight, g *Group) { g.Level = Process }, HealthOK, "not a dead machine"},
		"no replica":        {func(s *sight, _ *Group) { delete(s.members, "b") }, HealthAlone, "db-2"},
		"far behind":        {func(s *sight, _ *Group) { s.members["b"].lag = lag(5 << 20) }, HealthAlone, "db-2 lacks 5"},
		"still copying":     {func(s *sight, _ *Group) { s.members["b"] = &memberSight{state: "creating replica"} }, HealthAlone, "db-2"},
		"two voters gone":   {func(s *sight, _ *Group) { s.voters = map[string]bool{"x": true} }, HealthAlone, "1 of 3"},
		"one voter gone":    {func(s *sight, _ *Group) { s.voters = map[string]bool{"x": true, "y": true} }, HealthPartial, "2 of 3"},
		"choosing":          {func(s *sight, _ *Group) { s.primary, s.since = "", now.Add(-10*time.Second) }, HealthMoving, "new primary"},
		"nobody took over":  {func(s *sight, _ *Group) { s.primary, s.since = "", now.Add(-5*time.Minute) }, HealthDown, "promote one"},
		"nobody can decide": {func(s *sight, _ *Group) { s.primary, s.voters = "", nil }, HealthDown, "0 of 3"},
	} {
		s, x := fine(), *g
		c.edit(s, &x)
		h := judgeGroup(&x, s, tun, now)
		if h.Health != c.health || !strings.Contains(h.Detail, c.says) {
			t.Errorf("%s: %+v", name, h)
		}
	}
	for n, want := range map[int]string{1: "not a dead machine", 2: "you press Promote", 3: "fails over by itself"} {
		if !strings.Contains(offerText(n), want) {
			t.Errorf("%d machines: %s", n, offerText(n))
		}
	}
}

// The proxies ask with TLS, never believe another shape, and end what is open on a primary that is none any more.
func TestProxyFile(t *testing.T) {
	t.Parallel()
	s := &Shape{Members: []Part{{Name: "db-1"}, {Name: "db-2"}}}
	t0 := Tuning{Conns: 100, Idle: time.Hour, Check: time.Second, MaxLag: 1 << 20}
	w, r := proxy(s, t0, false), proxy(s, t0, true)
	has(t, w, "uri /primary", "on-marked-down shutdown-sessions", "verify required", "server db-1 db-1.internal:5432 check-sni db-1.internal verifyhost db-1.internal", "option clitcpka", "monitor-uri /health")
	has(t, r, "uri /replica?lag=16777216", "use_backend primary if { nbsrv(replicas) eq 0 }")
	if strings.Contains(w, "/replica") {
		t.Fatal("writes may go to a replica")
	}
	if x := tuning(config.NewResolver(nil, nil), nil); x.TTL < x.Loop+2*x.Retry {
		t.Fatalf("%+v", x)
	}
	for _, v := range []struct {
		db, id, mount, want string
	}{{"a", "a", "/d", "/d"}, {"a", "b", "/d", "/d/pgdata"}} {
		if got := dataDirOf(&Shape{DataDir: "/d"}, v.db, v.id, v.mount); got != v.want {
			t.Errorf("%+v: %s", v, got)
		}
	}
}

// A slot of the continuous archive follows the primary, and Patroni is told.
func TestKeepSlot(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	r.slots = []slotFact{{"kild_archive", "physical"}}
	must(t, r.m.KeepSlot(r.ctx, r.env.ID, r.db, "kild_x", true)) // not a group: nothing to do
	g := r.converted()
	if !slices.Equal(g.Slots, []string{"kild_archive"}) {
		t.Fatalf("%v", g.Slots)
	}
	conf := func() string {
		r.mu.Lock()
		defer r.mu.Unlock()
		return fmt.Sprint(r.dcs[r.db+"-1"].conf["slots"])
	}
	must(t, r.m.KeepSlot(r.ctx, r.env.ID, r.db, "kild_new", true))
	has(t, conf(), "kild_archive", "kild_new")
	must(t, r.m.KeepSlot(r.ctx, r.env.ID, r.db, "kild_archive", false))
	if s := conf(); strings.Contains(s, "kild_archive") {
		t.Fatal(s)
	}
	// A setting that changed reaches the members too.
	r.set("pgha.max_lag_on_failover", 4096)
	r.look()
	r.mu.Lock()
	defer r.mu.Unlock()
	if v := num(r.dcs[r.db+"-1"].conf["maximum_lag_on_failover"]); v != 4096 {
		t.Fatal(v)
	}
}

// An older deployment would bring back another arrangement.
func TestStale(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	d, err := r.st.GetDeployment(r.ctx, r.running()[r.db].dep)
	must(t, err)
	must(t, r.m.Stale(r.ctx, d))
	r.converted()
	r.refused(r.m.Stale(r.ctx, d), "part_of_group")
}

// A lower pgha.max_retained says which replica has to copy everything again,
// and one that can't be looked at is asked about too.
func TestLessRetained(t *testing.T) {
	t.Parallel()
	r := newRig(t, "rack-1", "rack-2")
	g := r.converted() // it keeps 10 GiB
	away := g.Members[0]
	if away.ID == g.Primary {
		away = g.Members[1]
	}
	r.mu.Lock()
	r.needs = strings.ReplaceAll(away.Name, "-", "_") + fmt.Sprintf(" %d\nmine %d\n", int64(3)<<30, int64(1)<<20)
	r.mu.Unlock()
	less := func(to int64) string {
		t.Helper()
		now, err := r.cfg.With(config.Instance[0], RetainedKey, to)
		must(t, err)
		ls, err := r.m.Less(r.ctx, now)
		must(t, err)
		out := ""
		for _, l := range ls {
			out += l.Note
		}
		return out
	}
	if got := less(4<<30) + less(20<<30) + less(0); got != "" {
		t.Fatalf("nothing is lost, and it says %q", got)
	}
	got := less(1 << 30)
	has(t, got, away.Name, "3.0 GiB", "copies the whole database again")
	if strings.Contains(got, "mine") {
		t.Fatal(got)
	}
	r.mu.Lock()
	r.needs = "gone"
	r.end(g.Primary, false)
	r.mu.Unlock()
	has(t, less(1<<30), "can't ask", "1.0 GiB")
}
