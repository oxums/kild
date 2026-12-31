package timetravel

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
)

func environment(r *rig) config.Ref { return config.Ref{Scope: config.ScopeEnvironment, ID: r.env.ID} }

// keepAll turns retention off.
func (r *rig) keepAll() {
	r.t.Helper()
	for _, k := range []string{"last", "hourly", "daily", "weekly"} {
		r.set("timetravel.keep."+k, 0)
	}
}

func (r *rig) points() []*Point {
	r.t.Helper()
	list, err := r.m.Points(context.Background(), r.env.ID)
	must(r.t, err)
	return list
}

// pass is one look of the loop.
func (r *rig) pass() {
	r.t.Helper()
	must(r.t, r.m.pass(r.ctx))
	r.m.wg.Wait()
}

func TestTakePoint(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	if p.State != PointDone || len(p.Parts) != 3 || len(p.Missed) != 0 || p.Wide || p.Revision != 1 || p.Seq != 1 {
		t.Fatalf("%+v", p)
	}
	for _, x := range p.Parts {
		if x.At.After(p.At) || x.At.IsZero() {
			t.Fatalf("a part that is newer than its point: %+v", x)
		}
	}
	r.write("two") // it goes on, and the point keeps what was there
	x := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(x, Done)
	r.same("the copy", r.world(x.Into), wantThen)
	r.same("the environment", r.here(), strings.ReplaceAll(wantThen, "one", "two"))
}

// TestPointWithoutGroups: a driver or an agent that can't take several volumes in one step.
func TestPointWithoutGroups(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.v.noGroup, r.v.slow = true, 5*time.Millisecond
	if p := r.point(); len(p.Parts) != 3 || len(r.v.shots()) != 2 {
		t.Fatalf("%+v", p)
	}
	r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["cache"]) })
	if p := r.point(); len(p.Parts) != 2 || p.SpreadMs < 10 { // one driver, one after the other: not of one moment
		t.Fatalf("%+v", p)
	}
	r.edit(func(doc *domain.Document) { // a database with two volumes would be of two moments
		r.add(doc, domain.KindDatabase, "db2", "postgres:16.1", "data2", "wal2")
	})
	r.deploy("db2")
	things, err := r.m.look(r.ctx, r.place(), r.doc(), r.doc(), nil, true)
	must(t, err)
	a := things[slices.IndexFunc(things, func(x *thing) bool { return x.Name == "db2" })]
	if a.Points || a.Way != WayNone || !strings.Contains(a.Why, "2 volumes") || a.Fix == "" {
		t.Fatalf("%+v", a.Ability)
	}

	r.backup("db2", "dump") // and one dump or archive would fill only the first of them
	r.arch[r.id["db2"]] = &pitr.Timeline{Windows: []pitr.Window{{ChainID: "arc_1", From: time.Now().Add(-time.Hour), To: time.Now()}}}
	for _, grouped := range []bool{false, true} {
		r.v.noGroup = !grouped
		if things, err = r.m.look(r.ctx, r.place(), r.doc(), r.doc(), nil, true); err != nil {
			t.Fatal(err)
		}
		a := things[slices.IndexFunc(things, func(x *thing) bool { return x.Name == "db2" })]
		if way := map[bool]string{true: WayPoints, false: WayNone}[grouped]; a.Way != way || len(a.Windows)+len(a.backups) != 0 || grouped != (a.Why == "") || !grouped && !strings.HasSuffix(a.Why, "fill only one of its volumes.") {
			t.Fatalf("%+v", a.Ability)
		}
	}
}

// TestPointOfWhatDoesNotRun: what does not run can have data all the same. The
// driver says what there is, and nobody calls a point complete that lacks it.
func TestPointOfWhatDoesNotRun(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		r.add(doc, domain.KindService, "fresh", "fresh:1", "new")
		r.add(doc, domain.KindDatabase, "filled", "postgres:16.1", "restored")
	})
	r.v.write(deploy.VolumeKey(r.env.ID, r.id["restored"]), "of a restore") // and never deployed
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["api"], false))
	must(t, second(r.st.TransitionDeployment(r.ctx, r.active(r.env.ID, r.id["db"]).ID, domain.DeployActive, domain.DeployCrashed, "", "It exited.")))
	p := r.point()
	of := map[string]Part{}
	for _, x := range p.Parts {
		of[x.Name] = x
	}
	if len(p.Parts) != 4 || len(p.Missed) != 0 || !slices.Equal(p.Empty, []string{r.id["new"]}) || of["api"].Deployment == "" || of["db"].Deployment == "" || of["filled"].Snapshot == "" || of["filled"].Deployment != "" {
		t.Fatalf("%+v", p)
	}
	r.v.breaks("get", errors.New("the machine is away"))
	q := r.point()
	var missed []string
	for _, x := range q.Missed {
		if !strings.Contains(x.Why, "the machine is away") {
			t.Fatalf("%+v", x)
		}
		missed = append(missed, x.Name)
	}
	if slices.Sort(missed); !slices.Equal(missed, []string{"api", "db", "filled", "fresh"}) || len(q.Parts) != 1 || len(q.Empty) != 0 {
		t.Fatalf("%+v", q)
	}
	r.v.breaks("get", nil)

	r.deploy("api", "db", "fresh", "filled")
	r.write("two")
	now, pl := r.here(), r.plan(p.At, Everything)
	r.in(pl.Back, "data_does_not_fit", "filled had data then and was not running on it")
	if row := pl.row("fresh"); row.Does != DoesEmpty || row.Why != "It had no data yet by then." {
		t.Fatalf("%+v", row)
	}
	if row := r.plan(p.At, OnlyData).row("fresh"); row.Does != DoesStay || !strings.HasSuffix(row.Why, "It keeps the data it has.") {
		t.Fatalf("%+v", row)
	}
	r.edit(func(doc *domain.Document) { r.mark(doc.Resources[r.id["filled"]]) })
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("after going back", r.here(), `api: paused runs api:1 /files=one
assets: bucket
cache: keys one
db: stopped
filled: active runs postgres:16.1 /restored=two
fresh: stopped
web: active runs web:1`)
	if s := r.v.read(deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id["db"]].Volumes[0].Volume)); s != "one" {
		t.Fatalf("the data of what is stopped: %q", s)
	}
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), now)
}

// TestNoPointInASwitch: right after a restart a point is due, and the run that
// has everything stopped did not go on yet. The point waits.
func TestNoPointInASwitch(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	dead := false
	stop := r.stop
	r.m.crash = func(at string) error {
		if dead = dead || at == "applied"; dead {
			stop()
			return errCrash
		}
		return nil
	}
	id := r.start(p.At, ModeBack, Everything).ID
	r.drive(id)
	r.restart()
	must(t, r.cfg.Set(environment(r), "timetravel.schedule", "hourly", ""))
	scheduled := func() bool {
		return slices.ContainsFunc(r.points(), func(p *Point) bool { return p.Reason == BySchedule })
	}
	must(t, r.m.tend(r.ctx, r.place()))
	if scheduled() {
		t.Fatal("a point was taken in the middle of a switch")
	}
	r.is(r.drive(id), Done)
	r.pass()
	if !scheduled() {
		t.Fatal("none was taken after it")
	}
}

// TestPointGoneMeanwhile: its record is deleted while it is taken, so nobody
// would ever find its snapshots again.
func TestPointGoneMeanwhile(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	left := r.left()
	r.m.crash = func(at string) error {
		if at != "point taken" {
			return nil
		}
		return r.st.Tx(r.ctx, func(tx store.Tx) error { return tx.DeleteRecord(r.ctx, KindPoint, r.points()[0].ID) })
	}
	if _, err := r.m.Take(r.ctx, r.env.ID, "", "", false); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	r.same("the volumes and stores", r.left(), left)
	if s := r.v.shots(); len(s) != 0 {
		t.Fatalf("snapshots %q", s)
	}
}

// TestPointWithTheClockBehind: the server's clock was set back after the last
// deployments. What runs is still what runs.
func TestPointWithTheClockBehind(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.ahead.Store(-int64(time.Hour))
	p := r.point()
	if len(p.Parts) != 3 || len(p.Missed) != 0 || slices.ContainsFunc(p.Parts, func(x Part) bool { return x.Volume != "" && x.Deployment == "" }) {
		t.Fatalf("%+v", p)
	}
}

func (r *rig) place() *place {
	r.t.Helper()
	p, err := r.m.placeOf(r.ctx, r.st, r.env.ID)
	must(r.t, err)
	return p
}

// TestPointAllOrNone: what a driver can't take is missing as a whole and named; with nothing left there is no point.
func TestPointAllOrNone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.v.breaks("group", errors.New("the pool is busy"))
	p := r.point()
	if len(p.Parts) != 1 || len(p.Missed) != 2 || !strings.Contains(p.Missed[0].Why, "the pool is busy") {
		t.Fatalf("%+v", p)
	}
	r.write("two")
	r.in(r.plan(p.At, Everything).Back, "no_data", "api")
	r.in(r.plan(p.At, Everything).Back, "no_data", "db")
	r.kv.fail = errors.New("the disk is broken")
	_, err := r.m.Take(r.ctx, r.env.ID, "", "", false)
	r.problem(err, "point_failed", "the pool is busy")
	if n := len(r.points()); n != 1 {
		t.Fatalf("%d points", n)
	}
	if len(r.v.shots()) != 0 {
		t.Fatalf("left behind: %q", r.v.shots())
	}

	r = newRig(t) // a store that was added a moment ago
	must(t, r.st.DeleteRecord(r.ctx, kindKeys, r.id["cache"]))
	if p := r.point(); len(p.Parts) != 2 || len(p.Missed) != 1 || !strings.HasPrefix(p.Missed[0].Why, "Kild has not made this store yet") {
		t.Fatalf("%+v", p)
	}
}

// TestPointLeavesNothing: a driver took its snapshots and then failed to say so.
// They go at once, or with the point when they can't be deleted now.
func TestPointLeavesNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.v.late = errors.New("the answer took too long")
	if p := r.point(); len(p.Parts) != 1 || len(p.Missed) != 2 || len(p.Stray) != 0 || len(r.v.shots()) != 0 {
		t.Fatalf("%+v, snapshots %q", p, r.v.shots())
	}
	r.v.breaks("delete snapshot", errors.New("the driver is away"))
	p := r.point()
	if len(p.Parts) != 1 || len(p.Stray) != 2 || len(r.v.shots()) != 2 {
		t.Fatalf("%+v, snapshots %q", p, r.v.shots())
	}
	r.problem(r.m.DeletePoint(r.ctx, r.env.ID, p.ID), "point_not_deleted", "the driver is away")
	r.v.breaks("delete snapshot", nil)
	r.pass()
	if len(r.v.shots()) != 0 || len(r.points()) != 1 {
		t.Fatalf("%d points, snapshots %q", len(r.points()), r.v.shots())
	}
}

// TestKeptJustNow: somebody keeps a point in the moment in which retention lets it go. It stays.
func TestKeptJustNow(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point() // as retention saw it
	must(t, second(r.m.Mark(r.ctx, r.env.ID, p.ID, nil, new(true))))
	must(t, r.m.dropPoint(r.ctx, p, true))
	if l := r.points(); len(l) != 1 || l[0].State != PointDone || len(r.v.shots()) != 2 {
		t.Fatalf("%+v, snapshots %q", l, r.v.shots())
	}
	must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID)) // by a person it goes
	if len(r.points()) != 0 || len(r.v.shots()) != 0 {
		t.Fatalf("%+v, snapshots %q", r.points(), r.v.shots())
	}
}

// TestPointsAreMissing: people hear of points that can't be taken or lack
// something the second time in a row, and of each kind once until one was good.
func TestPointsAreMissing(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	must(t, r.cfg.Set(environment(r), "timetravel.schedule", "hourly", ""))
	busy, broken := errors.New("the pool is busy"), errors.New("the disk is broken")
	for i, c := range []struct {
		away, group, keys error  // away: the driver does not even say what it can
		failed            string // the note's code
		said              int
	}{
		{nil, busy, nil, "point_incomplete", 0},
		{nil, busy, nil, "point_incomplete", 1},
		{busy, nil, nil, "point_incomplete", 1},
		{nil, busy, broken, "point_failed", 2},
		{busy, nil, broken, "point_failed", 2},
		{nil, busy, nil, "point_incomplete", 2},
		{nil, nil, nil, "", 2},
		{busy, nil, broken, "point_failed", 2},
		{nil, busy, broken, "point_failed", 3},
	} {
		r.v.breaks("capabilities", c.away)
		r.v.breaks("group", c.group)
		r.kv.fail = c.keys
		r.ahead.Add(int64(time.Hour))
		r.pass()
		s, err := r.m.State(r.ctx, r.env.ID)
		must(t, err)
		if c.failed == "" && s.Failed != nil || c.failed != "" && (s.Failed == nil || s.Failed.Code != c.failed) || len(r.said) != c.said {
			t.Fatalf("hour %d: %+v, want %q; people heard %d times, want %d: %+v", i+1, s.Failed, c.failed, len(r.said), c.said, r.said)
		}
	}
	if a, b := r.said[0], r.said[1]; a.Event != "timetravel.points_paused" || a.Title != "Points of production are not complete" || !strings.HasPrefix(a.Body, "api: the pool is busy.") || b.Title != "Points of production can't be taken" {
		t.Fatalf("%+v\n%+v", a, b)
	}
}

// TestRetentionKeepsTheLastOfEach: a point that lacks something does not let go
// of the last one that has it, also when the disk is full.
func TestRetentionKeepsTheLastOfEach(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, points string // oldest first: what each has, what it lacks after a dash, * for one that is kept, + for one that a run took
		gone, first  string // by number: what keeping only the newest lets go, and what a full disk lets go first
	}{
		{"all of them have all", "ab ab ab", "12", "1"},
		{"the last ones lack b", "ab ab a-b a-b", "13", "1"},
		{"b was never missed: it is not there any more", "ab ab a a", "123", "1"},
		{"one that is kept has it", "ab ab* a-b a-b", "13", "1"},
		{"one that is kept lacks it", "ab a-b* a-b", "", ""},
		{"each lacks another one", "ab a-b b-a", "1", "1"},
		{"b was back in between", "ab a-b ab a", "123", "1"},
		{"a run's own goes when it is over", "ab ab+ ab", "12", "1"},
		{"only one", "a", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var list []*Point
			for i, s := range strings.Fields(c.points) {
				p := &Point{ID: strconv.Itoa(i + 1), Seq: int64(i), At: base.Add(time.Duration(i) * time.Hour), State: PointDone}
				has, rest, _ := strings.Cut(s, "-")
				p.Kept = strings.HasSuffix(s, "*")
				if strings.HasSuffix(s, "+") {
					p.Run = "trv_1"
				}
				for _, x := range strings.Trim(has, "*+") {
					p.Parts = append(p.Parts, Part{Resource: string(x)})
				}
				for _, x := range strings.Trim(rest, "*+") {
					p.Missed = append(p.Missed, Missed{Resource: string(x)})
				}
				list = append(list, p)
			}
			no := func(*Point) bool { return false }
			loose, over := judge(list, no)
			var gone []string
			for _, p := range append(expired(list, backup.Retention{KeepLast: 1}, time.UTC, no), over...) {
				gone = append(gone, p.ID)
			}
			slices.Sort(gone)
			first := ""
			for _, p := range slices.Backward(loose) {
				if !p.last {
					first = p.ID
					break
				}
			}
			if got := strings.Join(slices.Compact(gone), ""); got != c.gone || first != c.first {
				t.Fatalf("%q go, want %q; first %q, want %q", got, c.gone, first, c.first)
			}
		})
	}
}

// TestPointBeingTakenIsNotUsed: Kild stops in the middle of a point. Nobody goes back to it, and it is cleaned up.
func TestPointBeingTakenIsNotUsed(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"point", "point taken"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			good := r.point()
			r.write("two")
			dead := false
			stop := r.stop
			r.m.crash = func(at string) error {
				if dead = dead || at == step; dead {
					stop()
					return errCrash
				}
				return nil
			}
			_, err := r.m.Take(r.ctx, r.env.ID, "", "", false)
			if err == nil {
				t.Fatal("it went on")
			}
			r.restart()
			half := r.points()[1]
			if half.State != PointTaking {
				t.Fatalf("%+v", half)
			}
			time.Sleep(3 * time.Millisecond)
			if row := r.plan(time.Now(), Everything).row("api"); row.Point != good.ID {
				t.Fatalf("it would use %s, want %s: %+v", row.Point, good.ID, row)
			}
			r.problem(r.m.DeletePoint(r.ctx, r.env.ID, half.ID), "point_taking")
			r.problem(second(r.m.Mark(r.ctx, r.env.ID, half.ID, nil, new(true))), "point_taking") // it would be forgotten
			r.pass()
			if n := len(r.points()); n != 1 || len(r.v.shots()) != 2 {
				t.Fatalf("%d points, snapshots %q", n, r.v.shots())
			}
		})
	}
}

// TestPointDeletedHalfWay: Kild stops while it deletes one. Nobody goes back to it, and the rest goes too.
func TestPointDeletedHalfWay(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.m.crash = func(at string) error { return errCrash }
	if err := r.m.DeletePoint(r.ctx, r.env.ID, p.ID); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	r.restart()
	if row := r.plan(time.Now(), Everything).row("api"); row.Source != "" || row.Does != DoesBlock {
		t.Fatalf("%+v", row)
	}
	r.problem(second(r.m.Mark(r.ctx, r.env.ID, p.ID, new("x"), nil)), "point_deleting")
	r.pass()
	if len(r.points()) != 0 || len(r.v.shots()) != 0 {
		t.Fatalf("%v, snapshots %q", r.points(), r.v.shots())
	}
}

// TestDataInAPoint: what stays as it is when going back is in a point all the
// same, because the mark may go again. Somebody who leaves one out has all that is
// added later; somebody who names what a point has does not.
func TestDataInAPoint(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	has := func(list, want string) {
		t.Helper()
		must(t, r.cfg.Set(environment(r), SetResources.Key, list, ""))
		p := r.point()
		var names []string
		for _, x := range p.Parts {
			names = append(names, x.Name)
		}
		slices.Sort(names)
		if got := strings.Join(names, " "); got != want || len(p.Missed) > 0 {
			t.Fatalf("with %q a point has %q, want %q, and lacks %+v", list, got, want, p.Missed)
		}
	}
	r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
	has("", "api cache db")
	has("-"+r.id["cache"]+",-"+r.id["db"], "api")
	has("-"+r.id["cache"], "api db")
	r.edit(func(doc *domain.Document) { r.add(doc, domain.KindService, "new", "new:1", "newdata") })
	r.deploy("new")
	has("-"+r.id["cache"], "api db new")
	has(r.id["db"]+", "+r.id["cache"], "cache db")

	r.h.named = true // nothing on volumes can be in one, and what is marked is no reason to warn
	r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["db"]], "timeTravel", Stays) })
	has("", "cache")
}

func TestSchedule(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.pass()
	if len(r.points()) != 0 {
		t.Fatal("a point was taken although nobody asked for any")
	}
	must(t, r.cfg.Set(environment(r), "timetravel.schedule", "hourly", ""))
	must(t, r.cfg.Set(environment(r), "timetravel.resources", r.id["db"], ""))
	r.pass()
	r.pass()
	if l := r.points(); len(l) != 1 || l[0].Reason != BySchedule || len(l[0].Parts) != 1 || l[0].Parts[0].Name != "db" {
		t.Fatalf("%+v", l)
	}
	r.ahead.Store(int64(time.Hour))
	r.pass()
	if len(r.points()) != 2 {
		t.Fatalf("%d points an hour later", len(r.points()))
	}
	for _, s := range []string{"hourly", "@daily", "*/15 * * * *", "", "off"} {
		if err := r.cfg.Set(environment(r), "timetravel.schedule", s, ""); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
	}
	if err := r.cfg.Set(environment(r), "timetravel.schedule", "every now and then", ""); err == nil || !strings.Contains(err.Error(), "hourly, daily, weekly") {
		t.Fatalf("%v", err)
	}
	r.set("timetravel.enabled", false)
	r.ahead.Store(int64(5 * time.Hour))
	r.pass()
	if len(r.points()) != 2 {
		t.Fatal("a point was taken although time travel is off")
	}
	_, err := r.m.Take(r.ctx, r.env.ID, "", "", false)
	r.problem(err, "time_travel_off", "timetravel.enabled true")
	p := r.plan(r.m.now(), Everything) // no button for what would be refused
	r.in(p.Back, "time_travel_off", "timetravel.enabled true")
	r.in(p.Copy, "time_travel_off", "timetravel.enabled true")
}

// TestCloseTogether: several deployments in one hour each keep the point from before them, up to a number of them.
func TestCloseTogether(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for range 3 {
		r.point()
	}
	all := r.points()
	r.pass()
	if n := len(r.points()); n != 3 {
		t.Fatalf("%d of 3 are left", n)
	}
	r.keepAll()
	r.set("timetravel.keep.last", 2)
	r.pass()
	if l := r.points(); len(l) != 2 || l[0].ID != all[1].ID || l[1].ID != all[2].ID {
		t.Fatalf("%+v", l)
	}
}

// TestDrops: what is said of a point before somebody lets it go is what the next look does with it.
func TestDrops(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.keepAll()
	p := r.point()
	must(t, second(r.m.Mark(r.ctx, r.env.ID, p.ID, nil, new(true))))
	r.point()
	r.point()
	for last, want := range map[int]bool{0: false, 3: false, 2: true} { // 0: all of them
		r.set("timetravel.keep.last", last)
		if goes, err := r.m.Drops(r.ctx, r.env.ID, p.ID); err != nil || goes != want {
			t.Fatalf("with the last %d kept: %v, %v", last, goes, err)
		}
	}
	r.set("timetravel.keep.last", 2)
	must(t, second(r.m.Mark(r.ctx, r.env.ID, p.ID, nil, new(false))))
	r.pass()
	if l := r.points(); len(l) != 2 || l[0].ID == p.ID {
		t.Fatalf("%+v", l)
	}
	if goes, err := r.m.Drops(r.ctx, r.env.ID, p.ID); err != nil || goes { // it is gone, and Mark says so
		t.Fatalf("%v, %v", goes, err)
	}
}

// TestAgain: after a try that failed the next one waits, but not for somebody who saves the schedule.
func TestAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	must(t, r.cfg.Set(environment(r), "timetravel.schedule", "hourly", ""))
	r.v.breaks("group", errors.New("the pool is busy"))
	r.kv.fail = errors.New("the disk is broken")
	r.pass()
	r.v.breaks("group", nil)
	r.kv.fail = nil
	r.pass()
	if n := len(r.points()); n != 0 {
		t.Fatalf("it did not wait: %d points", n)
	}
	r.m.Again(r.env.ID)
	r.pass()
	if n := len(r.points()); n != 1 {
		t.Fatalf("%d points after saving", n)
	}
}

// TestDiskNearlyFull: no points then. The oldest that nobody kept go, one per try, and the last one stays.
func TestDiskNearlyFull(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	kept := r.point()
	must(t, second(r.m.Mark(r.ctx, r.env.ID, kept.ID, new("release"), new(true))))
	for range 3 {
		r.point()
	}
	r.v.free = 5
	r.keepAll()
	must(t, r.cfg.Set(environment(r), "timetravel.schedule", "hourly", ""))
	for i, want := range []int{3, 2, 2} {
		r.ahead.Add(int64(time.Hour))
		r.pass()
		if l := r.points(); len(l) != want || l[0].ID != kept.ID {
			t.Fatalf("after try %d: %d points", i+1, len(l))
		}
	}
	if len(r.said) != 1 || r.said[0].Event != "timetravel.points_paused" || !strings.Contains(r.said[0].Body, "5% of the disk is free") {
		t.Fatalf("%+v", r.said)
	}
	r.v.free = 50
	r.ahead.Add(int64(time.Hour))
	r.pass()
	if n, err := get[note](r.ctx, r.st, KindNote, r.env.ID); err != nil || n.Paused != nil || len(r.points()) != 3 {
		t.Fatalf("%+v, %v, %d points", n, err, len(r.points()))
	}
}

// TestPointsClockBack: the server's clock was set back. Points keep their order, the newest stays, and the next is not waited for.
func TestPointsClockBack(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	must(t, r.cfg.Set(environment(r), "timetravel.schedule", "hourly", ""))
	r.ahead.Store(int64(3 * time.Hour))
	r.pass()
	r.write("two")
	r.ahead.Store(0)
	r.pass() // the last one is from the future: this one is not put off for three hours
	l := r.points()
	if len(l) != 2 || !l[1].At.Before(l[0].At) || l[0].Seq != 1 || l[1].Seq != 2 {
		t.Fatalf("%+v", l)
	}
	time.Sleep(3 * time.Millisecond)
	if row := r.plan(time.Now(), Everything).row("api"); row.Point != l[1].ID {
		t.Fatalf("%+v", row)
	}
	out := expired(l, backup.Retention{Hourly: 1}, time.UTC, func(*Point) bool { return false })
	if len(out) != 1 || out[0].ID != l[0].ID {
		t.Fatalf("retention lets go %+v, want the older one", out)
	}
}

// TestBeforeDeploy: one point for several deployments that were made together,
// and none by default. One that was made later has its own, also when both were
// built at the same time: what the first one did lies between them.
func TestBeforeDeploy(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	var id string
	must(t, r.h.Deploy(r.ctx, Deploy{EnvironmentID: r.env.ID, ResourceID: r.id["api"], Title: "by hand"}, func(_ store.Tx, dep string) error { id = dep; return nil }))
	a, err := r.st.GetDeployment(r.ctx, id)
	must(t, err)
	made := func(after time.Duration) *domain.Deployment {
		d := *a
		d.ID, d.ResourceID, d.CreatedAt = domain.NewID("dep"), r.id["web"], a.CreatedAt.Add(after)
		return &d
	}
	of := func(d *domain.Deployment) (n int) {
		for _, p := range r.points() {
			if p.Reason == ByDeploy && p.Deployment == d.ID {
				n++
			}
		}
		return n
	}
	must(t, r.m.BeforeDeploy(r.ctx, a))
	if len(r.points()) != 0 {
		t.Fatal("nobody asked for it")
	}
	must(t, r.cfg.Set(environment(r), "timetravel.before_deploy", true, ""))
	r.ahead.Store(int64(time.Minute)) // it took so long to build
	must(t, r.m.BeforeDeploy(r.ctx, a))
	must(t, r.m.BeforeDeploy(r.ctx, a)) // once more after a restart
	must(t, r.m.BeforeDeploy(r.ctx, made(3*time.Second)))
	if len(r.points()) != 1 || of(a) != 1 {
		t.Fatalf("%+v", r.points())
	}
	r.point() // somebody's own is from some moment before, not from right before
	later := made(30 * time.Second)
	must(t, r.m.BeforeDeploy(r.ctx, later))
	if len(r.points()) != 3 || of(later) != 1 {
		t.Fatalf("a later deployment has no point of its own: %+v", r.points())
	}
	done, err := r.m.claim(r.ctx, r.env.ID) // one that never ends must not hold a deployment up for good
	must(t, err)
	defer done()
	r.set("timetravel.point.timeout", 1000)
	r.problem(r.m.BeforeDeploy(r.ctx, &domain.Deployment{EnvironmentID: r.env.ID, CreatedAt: time.Now()}), "point_failed", "still being taken after 1 second (timetravel.point.timeout)")
}

// TestBeforeDeployLacksIt: the deployment's logs say that its data is in no
// point, and only its own is worth a word there.
func TestBeforeDeployLacksIt(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	must(t, r.cfg.Set(environment(r), "timetravel.before_deploy", true, ""))
	r.v.breaks("group", errors.New("the pool is busy"))
	before := func(name string) error {
		time.Sleep(3 * time.Millisecond)
		return r.m.BeforeDeploy(r.ctx, &domain.Deployment{EnvironmentID: r.env.ID, ResourceID: r.id[name], CreatedAt: time.Now()})
	}
	r.problem(before("api"), "point_incomplete", "api: the pool is busy.")
	must(t, before("web"))
	if l := r.points(); len(l) != 2 {
		t.Fatalf("%+v", l)
	}
}

// TestPointsOfDeletedEnvironment: they go when an undo would be over too. Kept ones stay.
func TestPointsOfDeletedEnvironment(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.point()
	kept := r.point()
	must(t, second(r.m.Mark(r.ctx, r.env.ID, kept.ID, nil, new(true))))
	must(t, r.st.DeleteEnvironment(r.ctx, r.env.ID))
	r.pass()
	if len(r.points()) != 2 {
		t.Fatal("they went at once")
	}
	r.ahead.Store(int64(8 * 24 * time.Hour))
	r.pass()
	if l := r.points(); len(l) != 1 || l[0].ID != kept.ID {
		t.Fatalf("%+v", l)
	}
}

// TestRunOfDeletedEnvironment: the environment is deleted while its copies wait.
func TestRunOfDeletedEnvironment(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	left := r.left()
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	r.is(r.drive(x.ID), Ready)
	must(t, r.st.DeleteEnvironment(r.ctx, r.env.ID))
	x = r.drive(x.ID)
	r.is(x, Failed)
	r.problem(x.Error, "environment_gone")
	r.drive(x.ID)
	r.same("the volumes and stores", r.left(), left)
}

// TestReadyEnds: nobody switches, and it ends by itself.
func TestReadyEnds(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	left := r.left()
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token, By: "usr_ada"})
	must(t, err)
	r.is(r.drive(x.ID), Ready)
	if len(r.said) != 1 || r.said[0].Event != "timetravel.ready" || r.said[0].Run != x.ID || !slices.Contains(r.said[0].By, "usr_ada") {
		t.Fatalf("whoever asked has to say when: %+v", r.said)
	}
	r.ahead.Store(int64(25 * time.Hour))
	r.is(r.drive(x.ID), Aborted)
	r.drive(x.ID)
	r.same("the volumes and stores", r.left(), left)
	r.same("the environment", r.world(r.env.ID), wantNow)
}

// ---- backups and archives ----

func TestFromBackupAndArchive(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	from := time.Now().UTC().Truncate(time.Millisecond)
	r.backup("files", "files of the backup")
	r.backup("db", "dump")
	time.Sleep(3 * time.Millisecond)
	at := time.Now().UTC().Truncate(time.Millisecond)
	time.Sleep(3 * time.Millisecond)
	r.write("two")
	r.backup("db", "a dump from after it")
	pl := r.plan(at, Everything)
	if a, d := pl.row("api"), pl.row("db"); a.Source != FromBackup || d.Source != FromBackup || a.At.After(at) || d.At.After(at) || d.After == nil {
		t.Fatalf("%+v\n%+v", a, d)
	}
	r.in(pl.Back, "no_data", "cache") // it has no point from then: its keys of now would be lost for nothing
	r.edit(func(doc *domain.Document) { r.mark(doc.Resources[r.id["cache"]]) })
	r.arch[r.id["db"]] = &pitr.Timeline{Windows: []pitr.Window{{ChainID: "arc_1", From: from.Add(-time.Hour), To: time.Now().Add(time.Hour)}}}
	r.bk.data["arc_1"] = "rows"
	pl = r.plan(at, Everything)
	if d := pl.row("db"); d.Source != FromMoment || !d.At.Equal(at) || !pl.Back.OK {
		t.Fatalf("%+v %+v", d, pl.Back)
	}
	x := r.drive(r.start(at, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("after going back", r.here(), `api: active runs api:1 /files=files of the backup
assets: bucket
cache: keys two
db: active runs postgres:16.1 /pgdata=rows as of `+at.Format(time.RFC3339Nano)+`
web: active runs web:1`)
	r.is(r.undo(x.ID), Undone)

	r.bk.data["arc_1"] = "" // the archive is broken
	x = r.drive(r.start(at, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "broken", "The backup is broken", "Start again")
	r.drive(x.ID)
	if v := r.v.all(); len(v) != 4 { // api's and db's, and what the first run's undo left for now
		t.Fatalf("volumes: %q", v)
	}
}

// TestAllFromOneMoment: another moment is offered only where not everything
// would be from one already.
func TestAllFromOneMoment(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	time.Sleep(3 * time.Millisecond)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, at := range []time.Time{p.At, now} {
		if pl := r.plan(at, Everything); pl.Same != nil || pl.row("db").Point != p.ID {
			t.Fatalf("all of it is from the point, and it offers %v: %+v", pl.Same, pl.row("db"))
		}
	}
	r.arch[r.id["db"]] = &pitr.Timeline{Windows: []pitr.Window{{ChainID: "arc_1", From: now.Add(-time.Hour), To: now.Add(time.Hour)}}}
	if pl := r.plan(now, Everything); pl.Same == nil || !pl.Same.Equal(p.At) || pl.row("db").Source != FromMoment {
		t.Fatalf("the files are older than the rows, and it offers %v: %+v", pl.Same, pl.row("db"))
	}
}

// ---- the pure parts ----

func TestLength(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]string{7 * 24 * time.Hour: "7 days", 24 * time.Hour: "1 day", 36 * time.Hour: "36 hours", 6 * time.Hour: "6 hours", 90 * time.Minute: "90 minutes", time.Minute: "1 minute",
		90 * time.Second: "90 seconds", 1500 * time.Millisecond: "1.5s", 0: "0s"} {
		if got := Length(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

// TestOfferedMoments: a moment that is offered can be asked for. It comes back
// in milliseconds, and archives and backups begin and end somewhere in one.
func TestOfferedMoments(t *testing.T) {
	t.Parallel()
	at := func(us int) time.Time {
		return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).Add(time.Duration(us) * time.Microsecond)
	}
	dump := func(us int) *store.Backup {
		end := at(us)
		return &store.Backup{ResourceID: "db", Engine: "postgres", FinishedAt: &end}
	}
	for name, h := range map[string]*have{
		"archives": {windows: []pitr.Window{{ChainID: "a", From: at(0), To: at(10_400)}, {ChainID: "b", From: at(50_600), To: at(90_000)}}},
		"backups":  {backups: []*store.Backup{dump(50_600), dump(10_400)}},
	} {
		h.resource, h.engine, h.volumes = "db", true, []domain.VolumeAttachment{{Volume: "v"}}
		_, before, after := pick(at(30_000), h)
		if before == nil || after == nil || !before.Equal(at(11_000)) || !after.Equal(at(51_000)) {
			t.Fatalf("%s: %v and %v", name, before, after)
		}
		for _, x := range []time.Time{*before, *after} {
			if s, _, _ := pick(x, h); s == nil || x.Sub(s.at) >= time.Millisecond {
				t.Errorf("%s: %s was offered, and there is %+v", name, x, s)
			}
		}
	}
}

func TestSameServer(t *testing.T) {
	t.Parallel()
	img := func(d *domain.Deployment) string { return d.Message }
	for _, c := range []struct {
		a, b string
		ok   bool
	}{
		{"postgres:16.1", "postgres:16.4-alpine", true},
		{"postgres:16", "postgres:17", false},
		{"postgres:latest", "postgres:latest", true},
		{"postgres:latest", "postgres:16", false},
		{"postgres", "postgres:16", false},
		{"pgvector/pgvector:pg16", "pgvector/pgvector:pg17", false}, // it does not say its version plainly
		{"localhost:5000/postgres:16", "localhost:5000/postgres:16.2", true},
		{"localhost:5000/postgres", "localhost:5000/postgres", true},
		{"postgres:16", "timescale/timescaledb:16", false},
		{"mysql:8.4@sha256:aa", "mysql:8.0@sha256:bb", true},
		{"", "", false},
	} {
		if got := sameServer(&domain.Deployment{ID: "a", Message: c.a}, &domain.Deployment{ID: "b", Message: c.b}, img); got != c.ok {
			t.Errorf("%q wrote, %q reads: %v", c.a, c.b, got)
		}
	}
	d := &domain.Deployment{ID: "a"}
	if !sameServer(d, d, img) || sameServer(nil, d, img) {
		t.Error("the deployment itself")
	}
}

// TestSizeGroups: a volume that is put aside leaves its size group with a size of its own, else the group is full.
func TestSizeGroups(t *testing.T) {
	t.Parallel()
	r := &rig{t: t, id: map[string]string{}}
	now := domain.NewDocument()
	now.VolumeGroups = map[string]domain.VolumeGroup{"vgr_1": {Name: "all", MaxBytes: 5 << 30}}
	r.add(now, domain.KindService, "api", "api:1", "files", "cache")
	now.Resources[r.id["files"]].VolumeGroup = "vgr_1"
	now.Resources[r.id["cache"]].Spec = []byte(`{"config":{"sizeBytes":1024}}`)
	fresh := map[string]string{r.id["files"]: "res_new1", r.id["cache"]: "res_new2"}
	next := goBack(now, now, fresh, "before 1 Jan 00:00", keptBy(now))
	must(t, next.Validate())
	if v := next.Resources["res_new1"]; v.VolumeGroup != "vgr_1" || v.Name != "files" {
		t.Fatalf("%+v", v)
	}
	if v := next.Resources[r.id["files"]]; v.VolumeGroup != "" || string(v.Spec) != `{"config":{"sizeBytes":5368709120}}` || v.Name != "files (before 1 Jan 00:00)" {
		t.Fatalf("%+v %s", v, v.Spec)
	}
	if v := next.Resources[r.id["cache"]]; string(v.Spec) != `{"config":{"sizeBytes":1024}}` {
		t.Fatalf("%s", v.Spec)
	}
	again := goBack(next, next, map[string]string{"res_new1": "res_new3", "res_new2": "res_new4"}, "before 2 Jan 00:00", keptBy(next)) // names don't grow with each run
	if n := again.Resources["res_new1"].Name; n != "files (before 2 Jan 00:00)" {
		t.Fatal(n)
	}
	must(t, again.Validate())
}

// TestRestored: settings of before don't bring data of before back. What has the
// place of a volume since keeps it, whatever somebody did with either.
func TestRestored(t *testing.T) {
	t.Parallel()
	r := &rig{t: t, id: map[string]string{}}
	then := domain.NewDocument()
	r.add(then, domain.KindService, "api", "api:1", "files", "cache")
	r.add(then, domain.KindService, "web", "web:1", "pages")
	api, web, files, cache, pages := r.id["api"], r.id["web"], r.id["files"], r.id["cache"], r.id["pages"]
	first := map[string]string{files: "res_files2", cache: "res_cache2", pages: "res_pages2"}
	went := goBack(then, then, first, "before 1 Jan 00:00", keptBy(then))
	went.Resources[api].Spec = []byte(`{"source":{"image":"api:2"}}`)
	undone := goBack(then, went, nil, "from 1 Jan 00:00", keptBy(then))
	twice := goBack(went, went, map[string]string{"res_files2": "res_files3", "res_cache2": "res_cache3", "res_pages2": "res_pages3"}, "before 2 Jan 00:00", keptBy(went))
	change := func(doc *domain.Document, f func(doc *domain.Document)) *domain.Document {
		doc = doc.Clone()
		f(doc)
		return doc
	}
	drop := func(ids ...string) func(doc *domain.Document) {
		return func(doc *domain.Document) {
			for _, id := range ids {
				delete(doc.Resources, id)
			}
		}
	}
	mine := func(doc *domain.Document) string { // a volume of their own instead of what web has
		v := r.add(doc, domain.KindService, "tmp", "", "mine").Volumes
		delete(doc.Resources, r.id["tmp"])
		v[0].MountPath = "/pages"
		doc.Resources[web].Volumes = v
		return v[0].Volume
	}
	byHand := went.Clone()
	mine(byHand)
	look := func(doc *domain.Document, in, volume string) *domain.Document { // somebody looks into a volume that is out of use
		return change(doc, func(doc *domain.Document) {
			if doc.Resources[in] == nil {
				doc.Resources[in] = clone(doc.Resources[web])
				doc.Resources[in].Name, doc.Resources[in].Volumes = in, nil
			}
			doc.Resources[in].Volumes = append(doc.Resources[in].Volumes, domain.VolumeAttachment{Volume: volume, MountPath: "/old"})
		})
	}
	lay := func(files2, cache2, pages2 string) layout { // as a run writes it down
		return layout{
			files: {Volume: files2, Places: []spot{{mount{api, "/files"}, 1}}},
			cache: {Volume: cache2, Places: []spot{{mount{api, "/cache"}, 1}}},
			pages: {Volume: pages2, Places: []spot{{mount{web, "/pages"}, 1}}},
		}
	}
	with := func(l layout, key string, d data) layout {
		l = maps.Clone(l)
		l[key] = d
		return l
	}
	once, undo, again := lay("res_files2", "res_cache2", "res_pages2"), lay(files, cache, pages), lay("res_files3", "res_cache3", "res_pages3")
	touched := map[string]bool{files: true, cache: true, pages: true, "res_look": true}
	for _, n := range []string{"2", "3"} {
		touched["res_files"+n], touched["res_cache"+n], touched["res_pages"+n] = true, true, true
	}
	noWeb := change(then, drop(web, pages))
	looked := func(path string) *domain.Document { // somebody looks into the old one, and it went back again
		return change(look(went, web, "res_look"), func(doc *domain.Document) {
			for _, id := range []string{"res_look", "res_pages3"} {
				doc.Resources[id] = clone(doc.Resources["res_pages2"])
				doc.Resources[id].Name = id
			}
			doc.Resources[web].Volumes[0] = domain.VolumeAttachment{Volume: "res_pages3", MountPath: path}
		})
	}
	lookAgain := with(lay("res_files2", "res_cache2", "res_pages3"), pages+"@1", data{Volume: "res_look", Places: []spot{{mount{web, "/old"}, 1}}})
	byHandOld := with(once, pages+"@2", data{Volume: pages, Places: []spot{{mount{web, "/pages"}, 2}}})
	const second, aside = "res_files2 res_cache2 res_pages2", "cache (before 1 Jan 00:00), files (before 1 Jan 00:00), pages (before 1 Jan 00:00)"
	old := files + " " + cache + " " + pages
	for name, c := range map[string]struct {
		then, now *domain.Document
		was, is   layout // as the last run before each wrote it down
		mounts    string // of api and web
		loose     string
	}{
		"it went back":         {then, went, nil, once, second, aside},
		"and they are deleted": {then, change(went, drop(files, cache, pages)), nil, once, second, ""},
		"somebody took them out, and no run touched them": {then, change(went, drop(files, cache, pages)), nil, nil, old, ""},
		"the undo": {went, undone, once, undo, old,
			"cache (from 1 Jan 00:00), files (from 1 Jan 00:00), pages (from 1 Jan 00:00)"},
		"it went back twice": {then, twice, nil, again, "res_files3 res_cache3 res_pages3",
			"cache (before 1 Jan 00:00), cache (before 2 Jan 00:00), files (before 1 Jan 00:00), files (before 2 Jan 00:00), pages (before 1 Jan 00:00), pages (before 2 Jan 00:00)"},
		"it is at another path": {then, change(went, func(doc *domain.Document) { doc.Resources[web].Volumes[0].MountPath = "/srv" }), nil, once, second, aside},
		"both changed places": {then, change(went, func(doc *domain.Document) {
			v := doc.Resources[api].Volumes
			v[0].MountPath, v[1].MountPath = v[1].MountPath, v[0].MountPath
		}), nil, once, second, aside},
		"nothing has it":             {then, change(went, func(doc *domain.Document) { doc.Resources[web].Volumes = nil }), nil, once, second, aside},
		"its service is gone":        {then, change(went, drop(web)), nil, once, second, aside},
		"another by hand since":      {then, byHand, nil, once, second, aside},
		"and its service is gone":    {then, change(byHand, drop(web)), nil, once, second, aside},
		"or that was only taken off": {then, change(byHand, func(doc *domain.Document) { doc.Resources[web].Volumes = nil }), nil, once, second, aside},
		"another one has it": {then, change(went, func(doc *domain.Document) {
			r.add(doc, domain.KindService, "site", "site:1").Volumes = doc.Resources[web].Volumes
			delete(doc.Resources, web)
		}), nil, once, second, aside},
		"somebody looks into the old one": {then, change(went, func(doc *domain.Document) {
			r.add(doc, domain.KindService, "look", "look:1").Volumes = []domain.VolumeAttachment{{Volume: pages, MountPath: "/old"}}
		}), nil, once, second, aside},
		"in the same service":                   {then, look(went, web, pages), nil, once, second, aside},
		"and it went back again":                {then, looked("/pages"), nil, lookAgain, "res_files2 res_cache2 res_pages3", "cache (before 1 Jan 00:00), files (before 1 Jan 00:00), pages, pages (before 1 Jan 00:00), res_look"},
		"with the new at another path":          {then, looked("/srv"), nil, lookAgain, "res_files2 res_cache2 res_pages3", "cache (before 1 Jan 00:00), files (before 1 Jan 00:00), pages, pages (before 1 Jan 00:00), res_look"},
		"and the new one was taken off":         {then, look(change(went, func(doc *domain.Document) { doc.Resources[web].Volumes = nil }), web, pages), nil, once, second, aside},
		"and another one by hand has its place": {then, look(byHand, web, pages), nil, once, second, aside},
		"somebody looked into it then, and it was undone": {look(went, web, pages), undone, once, undo, old + " res_pages2",
			"cache (from 1 Jan 00:00), files (from 1 Jan 00:00)"},
		"the same, and what had both is gone": {look(went, web, pages), change(undone, drop(web)), once, undo, old + " res_pages2",
			"cache (from 1 Jan 00:00), files (from 1 Jan 00:00)"},
		"in another service, and both are gone": {look(went, "res_000", pages), change(undone, drop(web)), once, undo, old,
			"cache (from 1 Jan 00:00), files (from 1 Jan 00:00)"},
		"one has what the other had, which is gone": {then, change(went, func(doc *domain.Document) {
			doc.Resources[web].Volumes[0].Volume = "res_files2"
			delete(doc.Resources, api)
		}), nil, once, second, aside},
		"and then to when there was none": {then, change(twice, drop(web, "res_pages3")), nil, with(again, pages, data{Volume: "res_pages2", Places: []spot{{mount{web, "/pages"}, 1}}, Out: true}),
			"res_files3 res_cache3 res_pages2", "cache (before 1 Jan 00:00), cache (before 2 Jan 00:00), files (before 1 Jan 00:00), files (before 2 Jan 00:00), pages (before 1 Jan 00:00)"},
		"nothing used it then": {change(then, func(doc *domain.Document) { doc.Resources[web].Volumes = nil }), went, nil, once, "res_files2 res_cache2",
			"cache (before 1 Jan 00:00), files (before 1 Jan 00:00), pages, pages (before 1 Jan 00:00)"},
		"somebody had attached the old one again": {change(went, func(doc *domain.Document) { doc.Resources[web].Volumes[0].Volume = pages }), went, once, byHandOld, "res_files2 res_cache2 " + pages,
			"cache (before 1 Jan 00:00), files (before 1 Jan 00:00), pages"},
		"which is deleted by now": {change(went, func(doc *domain.Document) { doc.Resources[web].Volumes[0].Volume = pages }), change(went, drop(pages)), once, byHandOld, second,
			"cache (before 1 Jan 00:00), files (before 1 Jan 00:00)"},
		"somebody attached the old one, and took it off": {then, change(went, func(doc *domain.Document) { doc.Resources[web].Volumes = nil }), nil, byHandOld, "res_files2 res_cache2 " + pages,
			"cache (before 1 Jan 00:00), files (before 1 Jan 00:00), pages 2"},
		"only the old one is left": {then, change(went, func(doc *domain.Document) {
			doc.Resources[web].Volumes = nil
			delete(doc.Resources, "res_pages2")
		}), nil, once, "res_files2 res_cache2 " + pages, "cache (before 1 Jan 00:00), files (before 1 Jan 00:00)"},
		"it did not exist then": {then, goBack(noWeb, then, map[string]string{files: "res_files2", cache: "res_cache2"}, "before 1 Jan 00:00", keptBy(then)), nil,
			with(once, pages, data{Volume: pages, Places: []spot{{mount{web, "/pages"}, 1}}, Out: true}), "res_files2 res_cache2 " + pages, "cache (before 1 Jan 00:00), files (before 1 Jan 00:00)"},
		"another by hand": {then, change(then, func(doc *domain.Document) { mine(doc) }), nil, nil, old, ""},
		"by hand, at another path": {then, change(then, func(doc *domain.Document) {
			mine(doc)
			doc.Resources[web].Volumes[0].MountPath = "/mine"
		}), nil, nil, old, ""},
		"nothing happened": {then, then, nil, nil, old, ""},
	} {
		was, is, ids := layout{}, layout{}, touched
		if maps.Copy(was, c.was); c.is == nil {
			ids = nil
		}
		maps.Copy(is, c.is)
		was.change(c.then, 2)
		is.change(c.now, 3)
		next := restored(c.then, c.now, was, is, ids)
		if err := next.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var mounts, loose []string
		for _, id := range []string{api, web} {
			for _, v := range next.Resources[id].Volumes {
				mounts = append(mounts, v.Volume)
				if next.Resources[v.Volume] == nil {
					t.Fatalf("%s: %s mounts %s, and there is none", name, next.Resources[id].Name, v.Volume)
				}
			}
		}
		for id, x := range next.Resources {
			if x.Kind == domain.KindVolume && !mounted(next, id) {
				loose = append(loose, x.Name)
			}
		}
		slices.Sort(loose)
		if strings.Join(mounts, " ") != c.mounts || strings.Join(loose, ", ") != c.loose {
			t.Errorf("%s: %q beside %q, want %q beside %q", name, mounts, loose, c.mounts, c.loose)
		}
		if s := string(next.Resources[api].Spec); s != string(c.then.Resources[api].Spec) {
			t.Errorf("%s: its settings are not those of then: %s", name, s)
		}
		if v := next.Resources[web].Volumes; len(v) > 0 && v[0].MountPath != "/pages" {
			t.Errorf("%s: at %s", name, v[0].MountPath)
		}
	}

	// Something else of then may have the name of a volume of now.
	next := restored(then, change(went, func(doc *domain.Document) { doc.Resources[web].Name, doc.Resources["res_pages2"].Name = "site", "web" }), nil, once, touched)
	if must(t, next.Validate()); next.Resources[web].Name != "web" || next.Resources["res_pages2"].Name != "web 2" {
		t.Fatalf("%q and %q", next.Resources[web].Name, next.Resources["res_pages2"].Name)
	}
}

// TestSizeGroupAtTheDriver: what is out of use leaves the group there too, before the new volumes join it, in a switch and in its undo.
func TestSizeGroupAtTheDriver(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		doc.VolumeGroups = map[string]domain.VolumeGroup{"vgr_1": {Name: "all", MaxBytes: 5 << 30}}
		doc.Resources[r.id["files"]].VolumeGroup = "vgr_1"
	})
	r.deploy("api")
	in := func(volume string) string { return r.v.groups[deploy.VolumeKey(r.env.ID, volume)] }
	r.edit(func(doc *domain.Document) { // nothing uses it then, and something does later
		r.add(doc, domain.KindService, "helper", "helper:1", "extra")
		delete(doc.Resources, r.id["helper"])
		doc.Resources[r.id["extra"]].VolumeGroup = "vgr_1"
	})
	p := history(r)
	r.edit(func(doc *domain.Document) {
		later := doc.Resources[r.id["later"]]
		later.Volumes = append(later.Volumes, domain.VolumeAttachment{Volume: r.id["extra"], MountPath: "/extra"})
	})
	r.deploy("later")
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	files := r.doc().Resources[r.id["api"]].Volumes[0].Volume
	if files == r.id["files"] || in(files) != "vgr_1" || in(r.id["files"]) != "" {
		t.Fatalf("the new volume is in %q, the old one in %q", in(files), in(r.id["files"]))
	}
	if in(r.id["extra"]) != "" {
		t.Fatal("a volume that nothing uses any more still fills the group")
	}
	r.edit(func(doc *domain.Document) { // attached since, and the undo takes it out of use
		x := r.add(doc, domain.KindService, "since", "since:1", "more")
		doc.Resources[x.Volumes[0].Volume].VolumeGroup = "vgr_1"
	})
	r.deploy("since")
	r.v.breaks("set group", errors.New("the driver is away")) // an undo waits for it and says so
	_, err := r.m.Undo(r.ctx, x.ID, "", nil)
	must(t, err)
	must(t, ignore(r.m.pass(r.ctx), errCrash))
	r.m.wg.Wait()
	x, err = r.m.Get(r.ctx, x.ID)
	must(t, err)
	if r.is(x, Undoing); len(x.Notes) != 1 || !strings.Contains(x.Notes[0], "the driver is away") {
		t.Fatalf("%q", x.Notes)
	}
	r.v.breaks("set group", nil)
	r.is(r.drive(x.ID), Undone)
	if in(files) != "" || in(r.id["files"]) != "vgr_1" {
		t.Fatalf("after the undo the new volume is in %q, the old one in %q", in(files), in(r.id["files"]))
	}
	if in(r.id["extra"]) != "vgr_1" || in(r.id["more"]) != "" {
		t.Fatalf("after the undo extra is in %q, more in %q", in(r.id["extra"]), in(r.id["more"]))
	}
}

// TestState: what the page shows, and which points a lower number lets go.
func TestState(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.keepAll()
	s, err := r.m.State(r.ctx, r.env.ID)
	must(t, err)
	if !s.Enabled || s.NextAt != nil || len(s.Points)+len(s.Runs) != 0 || s.Schedule.UndoKeepMs != (7*24*time.Hour).Milliseconds() || s.Schedule.Resources == nil {
		t.Fatalf("%+v", s)
	}
	if len(s.Abilities) != 4 || s.Abilities[0].Name != "api" || s.Abilities[0].Way != WayPoints || !s.Abilities[1].Stays || s.Abilities[1].Way != WayNone {
		t.Fatalf("%+v", s.Abilities)
	}
	must(t, r.cfg.Set(environment(r), "backup.schedule.timezone", "Europe/Rome", ""))
	if s, err = r.m.State(r.ctx, r.env.ID); err != nil || s.Schedule.TimeZone != "Europe/Rome" {
		t.Fatalf("%+v, %v", s.Schedule, err)
	}
	must(t, r.cfg.Set(environment(r), "timetravel.schedule", "hourly", ""))
	for range 3 {
		r.pass()
		r.ahead.Add(int64(time.Hour))
	}
	if s, err = r.m.State(r.ctx, r.env.ID); err != nil || len(s.Points) != 3 || !s.Points[0].At.After(s.Points[1].At) {
		t.Fatalf("%v %+v", err, s)
	}
	if s.UsedBytes != 3*21 || s.NextAt == nil || s.NextAt.After(r.m.now()) { // two snapshots of 10 and a store of 1
		t.Fatalf("%d bytes, next at %v", s.UsedBytes, s.NextAt)
	}
	r.pass()
	if s, err = r.m.State(r.ctx, r.env.ID); err != nil || !s.NextAt.After(r.m.now()) || s.NextAt.Sub(r.m.now()) > time.Hour {
		t.Fatalf("%v %v", err, s.NextAt)
	}
	must(t, second(r.m.Mark(r.ctx, r.env.ID, s.Points[3].ID, nil, new(true)))) // not counted, and never gone
	now, err := r.cfg.With(environment(r), "timetravel.keep.hourly", 1)
	must(t, err)
	l, err := r.m.Less(r.ctx, now)
	if err != nil || len(l) != 1 || l[0].Count != 2 || !l[0].Oldest.Equal(s.Points[2].At) || l[0].Env != r.env.ID {
		t.Fatalf("%v %+v", err, l)
	}
	if l, err = r.m.Less(r.ctx, r.cfg); err != nil || len(l) != 0 {
		t.Fatalf("nothing changes, and it deletes %+v, %v", l, err)
	}
	r.v.breaks("list snapshots", errors.New("the driver is away"))
	if _, err = r.m.State(r.ctx, r.env.ID); err != nil {
		t.Fatalf("a driver that is away takes the page with it: %v", err)
	}
}

// TestBackupsOnly: without snapshots its backups are the moments there are, and
// a service with two volumes needs one of each.
func TestBackupsOnly(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.v.noSnaps = true
	r.edit(func(doc *domain.Document) { r.add(doc, domain.KindService, "wiki", "wiki:1", "pages", "media") })
	r.deploy("wiki")
	way := func(name string) Ability {
		s, err := r.m.State(r.ctx, r.env.ID)
		must(t, err)
		return s.Abilities[slices.IndexFunc(s.Abilities, func(a Ability) bool { return a.Name == name })]
	}
	if a := way("db"); a.Way != WayNone || a.Points || a.Backups == nil || len(a.Backups) != 0 {
		t.Fatalf("%+v", a)
	}
	first, second := r.backup("db", "one"), r.backup("db", "two")
	if a := way("db"); a.Way != WayBackup || a.Why == "" || len(a.Backups) != 2 || !a.Backups[0].Equal(*second.FinishedAt) || !a.Backups[1].Equal(*first.FinishedAt) {
		t.Fatalf("%+v", a)
	}
	if row := r.plan(way("db").Backups[1], Everything).row("db"); row.Does != DoesReturn || row.Source != FromBackup || !row.At.Equal(*first.FinishedAt) {
		t.Fatalf("%+v", row)
	}
	r.backup("pages", "of one volume")
	if a := way("wiki"); a.Way != WayNone || len(a.Backups) != 0 {
		t.Fatalf("%+v", a)
	}
	media := r.backup("media", "of the other")
	if a := way("wiki"); a.Way != WayBackup || len(a.Backups) != 1 || !a.Backups[0].Equal(*media.FinishedAt) {
		t.Fatalf("%+v", a)
	}
}

// TestBeforeRevision: the settings of a moment are those of the last revision by then.
func TestBeforeRevision(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	_, err := r.m.Plan(r.ctx, Ask{EnvironmentID: r.env.ID, At: r.env.CreatedAt.Add(-time.Hour)})
	r.problem(err, "moment_too_early")
	_, err = r.m.Plan(r.ctx, Ask{EnvironmentID: r.env.ID, At: time.Now().Add(time.Hour)})
	r.problem(err, "moment_ahead")
	if _, err = r.m.Plan(r.ctx, Ask{EnvironmentID: r.env.ID, At: time.Now(), What: "some"}); !errors.Is(err, store.ErrInvalid) {
		t.Fatal(err)
	}
}
