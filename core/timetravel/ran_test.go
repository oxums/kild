package timetravel

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
)

// What really ran at a moment, where the settings of then say something else.

const ahead = "Its settings had a change by then that did not run yet. It comes back as it ran."

// TestBeforeFailedDeploy: the point right before a deployment has the settings
// of that deployment, and it failed. Going back there brings back what worked.
func TestBeforeFailedDeploy(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	must(t, r.cfg.Set(environment(r), "timetravel.before_deploy", true, ""))
	r.broken("api", "api:bad")
	r.write("two")
	p := r.points()[0]
	row := r.plan(p.At, Everything).row("api")
	if p.Reason != ByDeploy || row.Runs != "same" || !slices.Contains(row.Notes, ahead) {
		t.Fatalf("%+v\n%+v", p, row)
	}
	c := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(c, Done)
	r.same("the copy", r.world(c.Into), wantThen)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("in place", r.here(), wantThen)
	if s := string(r.doc().Resources[r.id["api"]].Spec); !strings.Contains(s, "api:1") {
		t.Fatalf("the next deployment would be the one that failed: %s", s)
	}
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), strings.ReplaceAll(wantThen, "one", "two"))
	if s := string(r.doc().Resources[r.id["api"]].Spec); !strings.Contains(s, "api:bad") {
		t.Fatalf("the undo has other settings than before: %s", s)
	}
}

// TestAppliedNotDeployed: settings were applied and not deployed by then, with
// another volume. A point has the data that is written to, and it comes back
// with the volume the settings had given up.
func TestAppliedNotDeployed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		api := doc.Resources[r.id["api"]]
		api.Volumes = nil
		delete(doc.Resources, r.id["files"])
		api.Volumes = r.add(doc, domain.KindService, "helper", "helper:1", "uploads").Volumes
		delete(doc.Resources, r.id["helper"])
	})
	p := r.point()
	if i := slices.IndexFunc(p.Parts, func(x Part) bool { return x.Resource == r.id["api"] }); i < 0 || p.Parts[i].Volume != r.id["files"] || len(p.Missed) != 0 {
		t.Fatalf("it does not have what api writes to: %+v", p)
	}
	r.write("two")
	now := r.here()
	if row := r.plan(p.At, Everything).row("api"); row.Does != DoesReturn || row.Point != p.ID || !slices.Equal(row.Volumes, []string{"files"}) || !slices.Contains(row.Notes, ahead) {
		t.Fatalf("%+v", row)
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("after going back", r.here(), wantThen)
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), now)
}

// TestSharedAsRan: a shared variable has one value for everybody. The one that
// an earlier deployment ran with comes back only when nobody ran with another.
func TestSharedAsRan(t *testing.T) {
	t.Parallel()
	mode := func(r *rig, v string) {
		r.edit(func(doc *domain.Document) {
			doc.SharedVariables = map[string]domain.Variable{"MODE": {Value: v}}
			doc.Resources[r.id["api"]].SharedVariables = []string{"MODE"}
			doc.Resources[r.id["web"]].Variables = map[string]domain.Variable{"MODE": {Value: "${{ shared.MODE }}"}}
		})
	}
	for _, c := range []struct {
		name, want string
		then       func(r *rig)
	}{
		{"nobody was deployed with it", "two", func(r *rig) { mode(r, "two") }},
		{"the deployment that would have had it failed", "one", func(r *rig) { mode(r, "two"); r.broken("api", "api:bad") }},
		{"somebody else runs with it", "two", func(r *rig) { mode(r, "two"); r.deploy("web"); r.broken("api", "api:bad") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			mode(r, "one")
			r.deploy("api", "web")
			c.then(r)
			p := r.point()
			mode(r, "three")
			r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Done)
			if v := r.doc().SharedVariables["MODE"].Value; v != c.want {
				t.Fatalf("%q came back, want %q", v, c.want)
			}
		})
	}
}

// TestCrashedThen: what had crashed by then is not started again, in place or in
// a copy, and what runs instead of it today does not go on either.
func TestCrashedThen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	crash := func(name string) {
		must(t, second(r.st.TransitionDeployment(r.ctx, r.active(r.env.ID, r.id[name]).ID, domain.DeployActive, domain.DeployCrashed, "", "It exited.")))
		time.Sleep(3 * time.Millisecond)
	}
	crash("web")
	p := r.point()
	r.image("web", "web:2")
	r.write("two")
	now, want := r.here(), strings.Replace(wantThen, "web: active runs web:1", "web: stopped", 1)
	if row := r.plan(p.At, Everything).row("web"); row.Starts != "stopped" || row.InCopyRuns != "stopped" || len(row.Notes) != 1 || !strings.HasPrefix(row.Notes[0], "It had crashed by then") {
		t.Fatalf("%+v", row)
	}
	if row := r.plan(p.At, OnlyData).row("web"); row.Runs != "same" || row.Starts != "" || len(row.Notes) != 0 { // that keeps what runs today
		t.Fatalf("%+v", row)
	}
	c := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(c, Done)
	r.same("the copy", r.world(c.Into), want)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("in place", r.here(), want)
	if l, err := r.st.ListDeployments(r.ctx, store.DeploymentFilter{EnvironmentID: r.env.ID, ResourceID: r.id["web"], Unfinished: true}, store.Page{Limit: 10}); err != nil || len(l.Items) != 0 {
		t.Fatalf("somebody could resume what ran before: %d, %v", len(l.Items), err)
	}
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), now)

	crash("api") // today, and only the data goes back: it is there, and api is not started
	if row := r.plan(p.At, OnlyData).row("api"); row.Does != DoesReturn || row.Starts != "stopped" {
		t.Fatalf("%+v", row)
	}
	r.is(r.drive(r.start(p.At, ModeBack, OnlyData).ID), Done)
	files := deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id["api"]].Volumes[0].Volume)
	if got := r.here(); !strings.HasPrefix(got, "api: stopped\n") || r.v.read(files) != "one" {
		t.Fatalf("%s, and its data is %s", got, r.v.read(files))
	}
}

// TestDeletedWithIt: one change deletes a service and gives another a new
// version. Right before that is deployed the first is gone already. The plan
// says so, with the last moment that has both.
func TestDeletedWithIt(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.point()
	r.edit(func(doc *domain.Document) {
		doc.Resources[r.id["web"]].Spec = json.RawMessage(`{"source":{"image":"web:2"}}`)
		delete(doc.Resources, r.id["api"])
	})
	at := r.moment()
	r.deploy("web")
	of := func(at time.Time) *Row {
		pl := r.plan(at, Everything)
		if i := slices.IndexFunc(pl.Rows, func(x Row) bool { return x.Resource == r.id["api"] }); i >= 0 {
			return &pl.Rows[i]
		}
		return nil
	}
	x := of(at)
	if x == nil || x.Does != DoesLeave || x.Before == nil || !strings.Contains(x.Why, "deleted right before that") {
		t.Fatalf("%+v", x)
	}
	both := *x.Before
	if x = of(both); x == nil || x.Does != DoesRevive || x.Source != FromPoint {
		t.Fatalf("the moment before: %+v", x)
	}

	// A later change doesn't hide it, for as long as the setting says.
	r.image("web", "web:3")
	next := r.moment()
	if x = of(next); x == nil || !x.Before.Equal(both) {
		t.Fatalf("one change later: %+v", x)
	}
	r.set("timetravel.plan.deleted_within", 1)
	if x = of(next); x != nil {
		t.Fatalf("it was deleted longer before that: %+v", x)
	}
	r.set("timetravel.plan.deleted_within", 0)
	if x = of(at); x != nil {
		t.Fatalf("nobody wants to know: %+v", x)
	}

	// Made and deleted within that time, twice: the last time before the moment counts.
	r.set("timetravel.plan.deleted_within", 3_600_000)
	r.edit(func(doc *domain.Document) { r.add(doc, domain.KindService, "short", "short:1") })
	id := r.id["short"]
	short := r.doc().Resources[id]
	r.edit(func(doc *domain.Document) { delete(doc.Resources, id) })
	r.edit(func(doc *domain.Document) { doc.Resources[r.id["web"]].Name = "site" })
	first := r.moment()
	r.edit(func(doc *domain.Document) { doc.Resources[id] = short })
	r.edit(func(doc *domain.Document) { delete(doc.Resources, id) })
	for _, at := range []time.Time{first, r.moment()} {
		row := r.plan(at, Everything).row("short")
		if row.Before == nil || row.Before.After(first) != at.After(first) {
			t.Fatalf("%s: %+v", at, row)
		}
		rev, err := r.st.RevisionAt(r.ctx, r.env.ID, *row.Before)
		if must(t, err); rev.Document.Resources[id] == nil {
			t.Fatalf("it was not there at %s", row.Before)
		}
	}
}

// TestNotYetThen: what runs today and did not run yet by then, or was paused, is
// not started. The plan says so, and only while it changes something.
func TestNotYetThen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) { r.add(doc, domain.KindService, "mail", "mail:1") })
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["web"], false))
	time.Sleep(3 * time.Millisecond)
	p := r.point()
	says := func(what, name, starts string, notes ...string) {
		t.Helper()
		if row := r.plan(p.At, what).row(name); row.Starts != starts || !slices.Equal(row.Notes, notes) {
			t.Fatalf("%s: starts %q, notes %q", name, row.Starts, row.Notes)
		}
	}
	says(Everything, "mail", "stopped")
	says(Everything, "web", "paused")
	r.deploy("mail")
	must(t, r.h.Start(r.ctx, r.env.ID, r.id["web"], r.paused1("web"), false))
	says(Everything, "mail", "stopped", "It had not run yet by then, so it is not started. Deploy it to run it.")
	says(Everything, "web", "paused", "It was paused by then, so it is not started. Resume it to run it.")
	says(OnlyData, "mail", "")
	says(OnlyData, "web", "")
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Done)
	if got := r.here(); !strings.Contains(got, "mail: stopped") || !strings.Contains(got, "web: paused runs web:1") {
		t.Fatal(got)
	}
}

// TestStoppedThen: somebody had stopped a service and a database by then. Going
// back starts neither of them, and brings the database's data back all the same.
// From there one can go on, and come back once more.
func TestStoppedThen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	const note = "It was stopped by then, so it is not started. Deploy it to run it."
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["web"], true))
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], true))
	time.Sleep(3 * time.Millisecond)
	p := r.point()
	if len(p.Parts) != 3 || len(p.Missed)+len(p.Empty) != 0 {
		t.Fatalf("%+v", p)
	}
	r.image("web", "web:2")
	r.deploy("db")
	r.write("two")
	now, want := r.here(), strings.NewReplacer("web: active runs web:1", "web: stopped", "db: active runs postgres:16.1 /pgdata=one", "db: stopped").Replace(wantThen)
	pgdata := func() string {
		return r.v.read(deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id["db"]].Volumes[0].Volume))
	}
	pl := r.plan(p.At, Everything)
	for _, name := range []string{"web", "db"} {
		if row := pl.row(name); row.Starts != "stopped" || row.InCopyRuns != "stopped" || !slices.Contains(row.Notes, note) {
			t.Fatalf("%+v", row)
		}
	}
	if row := pl.row("db"); row.Does != DoesReturn || row.Point != p.ID {
		t.Fatalf("%+v", row)
	}
	c := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(c, Done)
	r.same("the copy", r.world(c.Into), want)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("in place", r.here(), want)
	if pgdata() != "one" {
		t.Fatalf("its data: %q", pgdata())
	}

	q := r.point() // of data that nothing ran on yet, and whose reader is known all the same
	r.deploy("db")
	r.same("what came back", r.here(), strings.Replace(want, "db: stopped", "db: active runs postgres:16.1 /pgdata=one", 1))
	r.write("three")
	y := r.drive(r.start(q.At, ModeBack, Everything).ID)
	r.is(y, Done)
	if r.same("once more", r.here(), want); pgdata() != "one" {
		t.Fatalf("its data: %q", pgdata())
	}
	r.is(r.undo(y.ID), Undone)
	r.is(r.undo(x.ID), Undone)
	r.same("after both undos", r.here(), now)

	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], true)) // today, and only the data goes back: it is there, and db is not started
	time.Sleep(3 * time.Millisecond)
	if row := r.plan(p.At, OnlyData).row("db"); row.Does != DoesReturn || row.Starts != "stopped" || len(row.Notes) != 0 {
		t.Fatalf("%+v", row)
	}
	r.is(r.drive(r.start(p.At, ModeBack, OnlyData).ID), Done)
	if got := r.here(); !strings.Contains(got, "db: stopped") || pgdata() != "one" {
		t.Fatalf("%s, and its data is %q", got, pgdata())
	}
}

// TestPendingWithOnlyData: what starts on the data of then has the settings of
// now, also those that nobody deployed yet. The plan says so.
func TestPendingWithOnlyData(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.write("two")
	r.edit(func(doc *domain.Document) {
		doc.Resources[r.id["api"]].Variables = map[string]domain.Variable{"MODE": {Value: "new"}}
	})
	pl := r.plan(p.At, OnlyData)
	if a, d := pl.row("api").Notes, pl.row("db").Notes; !slices.Equal(a, []string{"Its settings have a change that does not run yet. It takes effect with this."}) || len(d) != 0 {
		t.Fatalf("api: %q, db: %q", a, d)
	}
	r.is(r.drive(r.start(p.At, ModeBack, OnlyData).ID), Done)
	if v := deploy.ReadSnapshot(r.active(r.env.ID, r.id["api"])).Env["MODE"]; v != "new" {
		t.Fatalf("it runs with %q", v)
	}
}

// TestPastOfThen: after going back the data is in other volumes and stores. What
// is older than the switch is the past of those from before, and never of these.
// After the undo it is the other way round.
func TestPastOfThen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	key := func() string {
		return deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id["db"]].Volumes[0].Volume)
	}
	then := func(at time.Time, name string) Row { t.Helper(); return r.plan(at, Everything).row(name) }
	blocked := func(at time.Time) {
		t.Helper()
		pl := r.plan(at, Everything)
		r.in(pl.Back, "no_data", "db can't go back. Its archive and backups from then or before are of another volume")
		r.in(pl.Back, "no_data", "cache can't go back.")
	}
	archive := func(chain string, from time.Time) {
		r.arch[r.id["db"]] = &pitr.Timeline{Windows: append(r.arch[r.id["db"]].Windows, pitr.Window{ChainID: chain, From: from, To: r.moment(), Volumes: []string{key()}})}
		r.bk.data[chain] = "rows of " + chain
	}
	start := r.moment()
	r.arch[r.id["db"]] = &pitr.Timeline{Windows: []pitr.Window{{ChainID: "arc_0", From: start, To: r.moment()}}} // from before Kild wrote down of which volume one is
	if d := then(r.moment(), "db"); d.Source != FromMoment {
		t.Fatalf("%+v", d)
	}
	p := r.point()
	r.backup("db", "a dump from before")
	archive("arc_1", start)
	r.write("two")
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.write("after")
	blocked(r.moment())

	q := r.point() // of what is there now
	r.write("later")
	if d, c := then(r.moment(), "db"), then(r.moment(), "cache"); d.Point != q.ID || c.Point != q.ID {
		t.Fatalf("%+v\n%+v", d, c)
	}
	r.backup("db", "a dump from after")
	if d := then(r.moment(), "db"); d.Source != FromBackup {
		t.Fatalf("%+v", d)
	}
	archive("arc_2", r.moment())
	if d := then(r.moment(), "db"); d.Source != FromMoment || d.At.Before(q.At) {
		t.Fatalf("%+v", d)
	}
	if d := then(p.At, "db"); d.Point != p.ID { // and from before the switch as before
		t.Fatalf("%+v", d)
	}

	r.is(r.undo(x.ID), Undone)
	points := r.points()
	i := slices.IndexFunc(points, func(p *Point) bool { return p.Reason == BySwitch })
	if d, c := then(r.moment(), "db"), then(r.moment(), "cache"); d.Point != points[i].ID || c.Point != points[i].ID { // the last moment of these before the switch
		t.Fatalf("%+v\n%+v", d, c)
	}
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { return tx.DeleteRecord(r.ctx, KindPoint, points[i].ID) }))
	if d := then(r.moment(), "db"); d.Source != FromMoment || d.At.After(*x.DownFrom) {
		t.Fatalf("%+v", d)
	}
	r.write("four")
	at := q.At.Add(time.Millisecond)
	y := r.drive(r.start(at, ModeBack, Everything).ID) // a moment between the switch and its undo
	r.is(y, Done)
	r.same("between the switch and its undo", r.here(), strings.ReplaceAll(wantThen, "one", "after"))
}

// TestKeysAfterUndos: going back changes which store the keys are in, and so does
// its undo. With runs on top of each other, undone or gone back by themselves, the
// keys of a moment are those its settings had.
func TestKeysAfterUndos(t *testing.T) {
	t.Parallel()
	back := func(r *rig, p *Point) *Run { return r.drive(r.start(p.At, ModeBack, Everything).ID) }
	fails := func(r *rig, p *Point) {
		r.h.fails["web"] = "It crashed."
		r.is(back(r, p), Failed)
		delete(r.h.fails, "web")
	}
	t.Run("each of the settings there were", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		p := history(r)
		type seen struct {
			when, store string
			revision    int64
		}
		var truth []seen
		note := func(when string) {
			rec, err := r.kv.Record(r.ctx, r.id["cache"])
			must(t, err)
			head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
			must(t, err)
			truth = append(truth, seen{when, rec.StoreID(), head.Number})
		}
		note("before all")
		x := back(r, p)
		note("x back")
		y := back(r, p)
		note("y back on x")
		r.is(r.undo(y.ID), Undone)
		note("y undone")
		fails(r, p)
		note("one on x failed")
		r.is(r.undo(x.ID), Undone)
		note("x undone")
		fails(r, p)
		note("one failed on nothing")
		z := back(r, p)
		note("z back")
		r.is(r.undo(z.ID), Undone)
		note("z undone")
		runs, err := all[run](r.ctx, r.st, KindRun, r.env.ID)
		must(t, err)
		for _, s := range truth {
			if is := storeAt(runs, r.id["cache"], s.revision); is != s.store {
				t.Errorf("%s: %q, want %q", s.when, is, s.store)
			}
		}
	})
	for _, c := range []struct {
		name, want string
		play       func(r *rig, p *Point) *Point
	}{
		{"a point of what was undone, and a run that failed since", strings.ReplaceAll(wantThen, "one", "four"), func(r *rig, p *Point) *Point {
			x := back(r, p)
			r.write("four")
			q := r.point()
			r.is(r.undo(x.ID), Undone)
			fails(r, p)
			return q
		}},
		{"a run on a run, both undone", strings.ReplaceAll(wantNow, "three", "four"), func(r *rig, p *Point) *Point {
			x := back(r, p)
			r.write("after")
			r.is(r.undo(back(r, p).ID), Undone)
			r.is(r.undo(x.ID), Undone)
			r.write("four")
			return r.point()
		}},
		{"a run that failed on a run that was undone", strings.ReplaceAll(wantNow, "three", "four"), func(r *rig, p *Point) *Point {
			x := back(r, p)
			r.write("after")
			fails(r, p)
			r.is(r.undo(x.ID), Undone)
			r.write("four")
			return r.point()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			q := c.play(r, history(r))
			r.write("five")
			for _, o := range r.points() { // no other one may be taken for it
				if o.ID != q.ID {
					must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { return tx.DeleteRecord(r.ctx, KindPoint, o.ID) }))
				}
			}
			if pl := r.plan(q.At, Everything); !pl.Back.OK || pl.row("cache").Point != q.ID {
				t.Fatalf("%+v\n%+v", pl.Back, pl.row("cache"))
			}
			r.is(back(r, q), Done)
			r.same("back there", r.here(), c.want)
		})
	}
}

// TestHeldAndResumed: a run made a database paused, as it was then. Somebody
// resumed it, worked with it, and paused it again: it has what it wrote.
func TestHeldAndResumed(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{false, true} {
		t.Run(map[bool]string{true: "volumes of Docker", false: "volumes of a driver"}[named], func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			if r.h.named = named; named { // nothing but backups there
				r.edit(func(doc *domain.Document) {
					configure(doc.Resources[r.id["api"]], "timeTravel", Stays)
					configure(doc.Resources[r.id["cache"]], "timeTravel", Stays)
				})
			}
			r.backup("db", "rows one")
			must(t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], false))
			at := r.moment()
			if !named {
				at = r.point().At
			}
			r.write("two")
			r.is(r.drive(r.start(at, ModeBack, Everything).ID), Done)
			held, id := r.moment(), r.paused1("db")
			must(t, r.h.Start(r.ctx, r.env.ID, r.id["db"], id, false))
			r.write("weeks of work")
			r.backup("db", "weeks of work")
			must(t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], false))
			at = r.moment()
			for asOf, want := range map[time.Time]bool{held: false, at: true} {
				if ran, err := r.m.everRan(r.ctx, &draft{p: r.place(), asOf: asOf}, r.doc().Resources[r.id["db"]].Volumes[0]); err != nil || ran != want {
					t.Errorf("something had run on it by then: %t, want %t (%v)", ran, want, err)
				}
			}
			must(t, r.h.Start(r.ctx, r.env.ID, r.id["db"], r.paused1("db"), false))
			for _, what := range []string{Everything, OnlyData} {
				if pl := r.plan(at, what); pl.row("db").Does != DoesReturn || pl.row("db").Source != FromBackup {
					t.Errorf("%s: what it had then is left out: %+v", what, pl.row("db"))
				}
			}
		})
	}
}

// TestPausedThenUndone: somebody paused what had worked for weeks, and a run was
// undone or went back by itself. What is paused now is a deployment that never
// ran. Its volume has those weeks all the same.
func TestPausedThenUndone(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{false, true} {
		for _, how := range []string{Undone, Failed} {
			t.Run(how+map[bool]string{true: " on volumes of Docker", false: " on volumes of a driver"}[named], func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				moment := func() time.Time { return r.point().At }
				if r.h.named = named; named { // nothing but backups there
					r.edit(func(doc *domain.Document) { r.mark(doc.Resources[r.id["cache"]]) })
					moment = r.moment
				}
				save := func(data string) {
					r.write(data)
					r.backup("db", data)
					r.backup("files", data)
				}
				save("one")
				p := moment()
				save("weeks")
				both := []string{"api", "db"}
				for _, name := range both {
					must(t, r.h.Stop(r.ctx, r.env.ID, r.id[name], false))
				}
				want := r.here()
				if how == Failed {
					r.h.fails["web"] = "It crashed."
				}
				x := r.drive(r.start(p, ModeBack, Everything).ID)
				if delete(r.h.fails, "web"); how == Undone {
					r.is(x, Done)
					x = r.undo(x.ID)
				}
				r.is(x, how)
				r.same("before anybody resumes them", r.here(), want)
				q := moment()
				for _, name := range both {
					d, err := r.st.GetDeployment(r.ctx, r.paused1(name))
					must(t, err)
					if !deploy.ReadSnapshot(d).Hold {
						t.Fatalf("%s is paused as somebody paused it: this proves nothing", name)
					}
					must(t, r.h.Start(r.ctx, r.env.ID, r.id[name], d.ID, false))
				}
				r.write("later")
				for _, what := range []string{Everything, OnlyData} {
					pl := r.plan(q, what)
					for _, name := range both {
						if row := pl.row(name); row.Does != DoesReturn {
							t.Errorf("%s: what %s had then is left out: %+v", what, name, row)
						}
					}
				}
				r.is(r.drive(r.start(q, ModeBack, Everything).ID), Done)
				if got := r.here(); strings.Count(got, "=weeks") != 2 || strings.Count(got, ": paused") != 2 {
					t.Fatalf("back there:\n%s\n\nwant:\n%s", got, want)
				}
			})
		}
	}
}

// TestHeldAndEmpty: a copy has a paused database without its data, because there
// was none of it any more. Nobody says later that the copy had some, also not
// when somebody ended it without ever resuming it.
func TestHeldAndEmpty(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], false))
	p := r.point()
	for _, x := range p.Parts {
		if x.Name == "db" {
			delete(r.v.snaps, x.Snapshot)
		}
	}
	c := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(c, Done)
	e, err := r.st.GetEnvironment(r.ctx, c.Into)
	must(t, err)
	r.env = e
	for id, x := range r.doc().Resources {
		r.id[x.Name] = id
	}
	at := []time.Time{r.moment()}
	d, err := r.st.GetDeployment(r.ctx, r.paused1("db"))
	if must(t, err); !deploy.ReadSnapshot(d).Hold {
		t.Fatal("it is paused as somebody paused it: this proves nothing")
	}
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], true))
	for _, at := range append(at, r.moment()) {
		if row := r.plan(at, Everything).row("db"); row.Does != DoesEmpty || row.Why != "It had no data yet by then." {
			t.Fatalf("%+v", row)
		}
	}
}

// watched is a store that shows, and may change, the deployments it lists.
type watched struct {
	store.Store
	see func(l []*domain.Deployment)
}

func (s watched) ListDeployments(ctx context.Context, f store.DeploymentFilter, p store.Page) (store.List[*domain.Deployment], error) {
	l, err := s.Store.ListDeployments(ctx, f, p)
	s.see(l.Items)
	return l, err
}

// TestDeployedWhilePaused: somebody paused a service, gave it a new volume and
// deployed it. It stays paused, so nothing was on that volume yet.
func TestDeployedWhilePaused(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{false, true} {
		r := newRig(t)
		r.h.named = named
		must(t, r.h.Stop(r.ctx, r.env.ID, r.id["api"], false))
		r.edit(func(doc *domain.Document) {
			r.add(doc, domain.KindService, "helper", "helper:1", "fresh")
			delete(doc.Resources, r.id["helper"])
			doc.Resources[r.id["api"]].Volumes[0].Volume = r.id["fresh"]
		})
		must(t, r.h.Deploy(r.ctx, Deploy{EnvironmentID: r.env.ID, ResourceID: r.id["api"], Title: "by hand"}, func(store.Tx, string) error { return nil }))
		l, err := r.st.ListDeployments(r.ctx, store.DeploymentFilter{EnvironmentID: r.env.ID, ResourceID: r.id["api"]}, store.Page{Limit: 1})
		must(t, err)
		must(t, r.h.Start(r.ctx, r.env.ID, r.id["api"], l.Items[0].ID, true))
		if !named {
			r.point()
		}
		if x := r.plan(r.moment(), Everything).row("api"); r.paused1("api") != l.Items[0].ID || x.Does != DoesEmpty || x.Why != "It had no data yet by then." {
			t.Fatalf("Docker's volumes %t: %+v", named, x)
		}
	}
}

// TestPausedWithTheClockBack: a database ran and was paused in an hour that the
// clock showed twice. It had data, although it was made later than that moment.
func TestPausedWithTheClockBack(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.h.named = true // Docker does not say when a volume was made, so only this tells
	r.write("weeks")
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], false))
	r.m.Store = watched{r.st, func(l []*domain.Deployment) {
		for _, d := range l {
			d.CreatedAt = d.CreatedAt.Add(time.Hour)
		}
	}}
	if x := r.plan(r.moment(), Everything).row("db"); x.Does != DoesBlock {
		t.Fatalf("%+v", x)
	}
}

// TestPlanReadsOnce: a plan goes through the deployments once, however many
// databases had not run yet by then.
func TestPlanReadsOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	reads := func(names ...string) (n int) {
		r.edit(func(doc *domain.Document) {
			for _, name := range names {
				r.add(doc, domain.KindDatabase, name, "postgres:16.1", "of "+name)
			}
		})
		at := r.moment()
		r.deploy(names...)
		r.m.Store = watched{r.st, func([]*domain.Deployment) { n++ }}
		r.plan(at, Everything)
		return n
	}
	if one, more := reads("a"), reads("b", "c", "d", "e"); one != more {
		t.Fatalf("%d pages of deployments for one new database, %d for four", one, more)
	}
}

// TestDataNobodyServed: what served at a moment had not run on the volume the
// settings had then, and something was on it all the same. Nobody says that it
// was empty. One that only a failed start ran on was.
func TestDataNobodyServed(t *testing.T) {
	t.Parallel()
	for what, x := range map[string]struct {
		name  string
		setUp func(r *rig)
		empty bool
	}{
		"it had run on it before": {"db", func(r *rig) {
			home := r.doc().Resources[r.id["db"]].Volumes[0].Volume
			r.edit(func(doc *domain.Document) {
				r.add(doc, domain.KindService, "helper", "helper:1", "other")
				delete(doc.Resources, r.id["helper"])
				doc.Resources[r.id["db"]].Volumes[0].Volume = r.id["other"]
			})
			r.deploy("db")
			r.write("a try")
			must(r.t, r.h.Stop(r.ctx, r.env.ID, r.id["db"], true))
			r.edit(func(doc *domain.Document) { doc.Resources[r.id["db"]].Volumes[0].Volume = home })
		}, false},
		"another service had": {"web", func(r *rig) {
			r.edit(func(doc *domain.Document) {
				api, web := doc.Resources[r.id["api"]], doc.Resources[r.id["web"]]
				web.Volumes, api.Volumes = api.Volumes, nil
			})
			r.deploy("api")
			must(r.t, r.h.Stop(r.ctx, r.env.ID, r.id["web"], true))
			r.edit(func(*domain.Document) {})
		}, false},
		"a restore filled it": {"new", func(r *rig) {
			r.edit(func(doc *domain.Document) { r.add(doc, domain.KindDatabase, "new", "postgres:16.1", "filled") })
			r.v.write(deploy.VolumeKey(r.env.ID, r.id["filled"]), "of a restore")
			must(r.t, r.st.CreateRestore(r.ctx, &store.Restore{BackupID: "bkp_1", TargetEnvironmentID: r.env.ID, TargetResourceID: r.id["new"], StagedVolumeID: r.id["filled"], State: store.RestoreSwapped}))
		}, false},
		"only a failed start had": {"new", func(r *rig) {
			r.edit(func(doc *domain.Document) { r.add(doc, domain.KindDatabase, "new", "postgres:bad", "fresh") })
			r.broken("new", "postgres:bad")
			r.edit(func(doc *domain.Document) { doc.Resources[r.id["new"]].Spec = clone(doc.Resources[r.id["db"]]).Spec })
		}, true},
	} {
		for _, named := range []bool{false, true} {
			t.Run(what+map[bool]string{true: ", a volume of Docker", false: ", a volume of a driver"}[named], func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				r.h.named = named
				r.write("weeks")
				x.setUp(r)
				at := r.moment()
				r.deploy(x.name)
				r.write("later")
				for _, what := range []string{Everything, OnlyData} {
					row := r.plan(at, what).row(x.name)
					if x.empty != strings.HasPrefix(row.Why, "It had no data yet by then") || x.empty == (row.Does == DoesBlock) {
						t.Errorf("%s: %+v", what, row)
					}
				}
			})
		}
	}
}

// TestFailedStartIsNoData: the first deployments of a new database failed, and
// their volume was made by then. A moment of that time is no reason to refuse
// the whole environment. What was in a volume before its first start is, and what
// a restore or a copy filled, also when its machine has a clock that is ahead.
func TestFailedStartIsNoData(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		r.add(doc, domain.KindDatabase, "db2", "postgres:bad", "data2")
		r.add(doc, domain.KindDatabase, "db3", "postgres:bad", "data3")
		r.add(doc, domain.KindDatabase, "db4", "postgres:bad", "data4")
		r.add(doc, domain.KindDatabase, "db5", "postgres:bad", "data5")
	})
	r.v.write(deploy.VolumeKey(r.env.ID, r.id["data3"]), "of another service")
	r.moment()
	all := []string{"db2", "db3", "db4", "db5"}
	for _, name := range all {
		r.broken(name, "postgres:bad")
	}
	r.v.write(deploy.VolumeKey(r.env.ID, r.id["data2"]), "half made")
	for name, label := range map[string]string{"data4": backup.LabelBackup, "data5": "kild/from-snapshot"} {
		r.v.write(deploy.VolumeKey(r.env.ID, r.id[name]), "of a restore")
		r.v.labels[deploy.VolumeKey(r.env.ID, r.id[name])] = map[string]string{label: "x"}
	}
	p := r.point()
	for _, name := range all {
		r.image(name, "postgres:16.1")
	}
	r.write("two")
	for what, does := range map[string]string{Everything: DoesEmpty, OnlyData: DoesStay} {
		pl := r.plan(p.At, what)
		for _, name := range all[1:] {
			r.in(pl.Back, "data_does_not_fit", name+" had data then")
		}
		if len(pl.Back.Problems) != 3 || pl.row("db2").Does != does {
			t.Fatalf("%s: %+v\n%+v", what, pl.Back, pl.row("db2"))
		}
	}
	r.edit(func(doc *domain.Document) {
		for _, name := range all[1:] {
			r.mark(doc.Resources[r.id[name]])
		}
	})
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.is(r.undo(x.ID), Undone)
	if got := r.here(); !strings.Contains(got, "db2: active runs postgres:16.1 /data2=two") {
		t.Fatalf("after the undo:\n%s", got)
	}
}

// TestBackupWithoutItsVolume: a backup from before Kild wrote down of which
// volume it is. A service with one can only have that one in it, unless a restore
// or a guided upgrade has filled another one since.
func TestBackupWithoutItsVolume(t *testing.T) {
	t.Parallel()
	for purpose, volumes := range map[string]int{backup.PurposeRestore: 1, backup.PurposeUpgrade: 1, "": 2} {
		r := newRig(t)
		if volumes == 2 {
			r.edit(func(doc *domain.Document) {
				api, more := doc.Resources[r.id["api"]], r.add(doc, domain.KindService, "helper", "helper:1", "more")
				api.Volumes = append(api.Volumes, more.Volumes...)
				delete(doc.Resources, r.id["helper"])
			})
			r.deploy("api")
			r.backup("more", "of its other volume")
		}
		now := r.moment()
		b := &store.Backup{ProjectID: r.proj.ID, EnvironmentID: r.env.ID, ResourceID: r.id["api"], ResourceName: "api", Method: "archive", State: store.BackupSucceeded, Trigger: "manual", StartedAt: &now, FinishedAt: &now}
		must(t, r.st.CreateBackup(r.ctx, b))
		pl := r.plan(r.moment(), Everything)
		if row := pl.row("api"); volumes == 1 && (row.Does != DoesReturn || row.Source != FromBackup || !row.At.Equal(now)) {
			t.Fatalf("%+v", row)
		} else if volumes == 2 {
			r.in(pl.Back, "no_data", "api can't go back.")
			continue
		}
		done := r.moment()
		x := &store.Restore{Purpose: purpose, BackupID: b.ID, TargetEnvironmentID: r.env.ID, TargetResourceID: r.id["api"], StagedVolumeID: r.id["files"], State: store.RestoreSwapped,
			Steps: []store.RestoreStep{{Name: "switch", State: store.StepDone, FinishedAt: &done}}}
		must(t, r.st.CreateRestore(r.ctx, x))
		r.in(r.plan(r.moment(), Everything).Back, "no_data", "api can't go back. Its archive and backups from then or before are of another volume")
		next := r.moment()
		b.ID, b.StartedAt, b.FinishedAt = "", &next, &next
		must(t, r.st.CreateBackup(r.ctx, b))
		if purpose == backup.PurposeUpgrade { // a week later its old volume is deleted, and it is saved again
			r.moment()
			must(t, r.st.UpdateRestore(r.ctx, x))
		}
		if row := r.plan(r.moment(), Everything).row("api"); row.Source != FromBackup || !row.At.Equal(next) {
			t.Fatalf("%s: %+v", purpose, row)
		}
	}
}

// TestBackToTheLastMoment: the points Kild takes right before a switch and right
// before an undo have what ran until then, although all of it was stopped by then.
func TestBackToTheLastMoment(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	last := func(reason string) (p *Point) {
		for _, x := range r.points() {
			if x.Reason == reason && (p == nil || x.At.After(p.At)) {
				p = x
			}
		}
		return p
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.write("after")
	y := r.drive(r.start(last(BySwitch).At, ModeBack, Everything).ID)
	r.is(y, Done)
	r.same("as right before the switch", r.here(), wantNow)
	r.is(r.undo(y.ID), Undone)
	r.is(r.undo(x.ID), Undone)
	r.same("after both undos", r.here(), wantNow)
	z := r.drive(r.start(last(ByUndo).At, ModeBack, Everything).ID)
	r.is(z, Done)
	r.same("as right before the undo", r.here(), strings.ReplaceAll(wantThen, "one", "after"))
}

// TestPlaces: which volume of now is where one of then was.
func TestPlaces(t *testing.T) {
	t.Parallel()
	of := func(s string) (out []domain.VolumeAttachment) {
		for _, x := range strings.Fields(s) {
			id, path, _ := strings.Cut(x, ":")
			out = append(out, domain.VolumeAttachment{Volume: id, MountPath: path})
		}
		return out
	}
	went := map[string]string{"a": "n"}
	for _, c := range []struct {
		then, now, want string
		today           map[string]string
	}{
		{"a:/x b:/y", "a:/x b:/y", "a=a b=b", nil},
		{"a:/x b:/y", "a:/y b:/x", "a=a b=b", nil}, // they changed places: each keeps its data
		{"a:/x", "c:/x", "a=c", nil},
		{"a:/x b:/y", "c:/x", "a=c", nil},
		{"a:/x b:/y", "a:/y c:/x", "a=a", nil}, // b was at /y, and a is there now
		{"b:/y a:/x", "a:/y", "a=a", nil},
		{"a:/x", "", "", nil},
		{"a:/x", "n:/x a:/old", "a=n", went}, // somebody looks into the one from before
		{"a:/x", "n:/z a:/old", "a=n", went},
		{"a:/x", "a:/x n:/new", "a=n", went},                        // and there, where that was once
		{"a:/x", "a:/x n:/new", "a=a", map[string]string{"a": "a"}}, // by hand
		{"a:/x", "c:/x", "a=c", went},                               // another one by hand
	} {
		at := places(of(c.then), of(c.now), func(v domain.VolumeAttachment) string { return c.today[v.Volume] })
		var got []string
		for _, v := range of(c.then) {
			if at[v.Volume] != "" {
				got = append(got, v.Volume+"="+at[v.Volume])
			}
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%q then, %q now: %q, want %q", c.then, c.now, s, c.want)
		}
	}
}

// TestUnusedThen: nothing mounted a volume then, and something does now. It was
// part of the project all the time and stays that, with what is in it.
func TestUnusedThen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		r.add(doc, domain.KindService, "helper", "helper:1", "archive")
		delete(doc.Resources, r.id["helper"])
	})
	key := deploy.VolumeKey(r.env.ID, r.id["archive"])
	r.v.write(key, "of years ago")
	p := r.point()
	r.edit(func(doc *domain.Document) {
		api := doc.Resources[r.id["api"]]
		api.Volumes = append(api.Volumes, domain.VolumeAttachment{Volume: r.id["archive"], MountPath: "/archive"})
	})
	r.deploy("api")
	r.write("two")
	if row := r.plan(p.At, Everything).row("api"); !slices.ContainsFunc(row.Notes, func(s string) bool { return strings.HasPrefix(s, "Nothing used its volume archive then.") }) {
		t.Fatalf("%+v", row)
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("after going back", r.here(), wantThen)
	must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
	r.week(x.ID)
	if r.v.read(key) != "two" || r.doc().Resources[r.id["archive"]] == nil || len(r.v.all()) != 3 { // and the new files and pgdata
		t.Fatalf("archive has %q, volumes: %q", r.v.read(key), r.v.all())
	}
}

// TestMarksAreOfNow: what stays as it is is what somebody marked by today.
func TestMarksAreOfNow(t *testing.T) {
	t.Parallel()
	mark := func(r *rig, value any) {
		r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", value) })
	}
	of := func(r *rig) string { return r.active(r.env.ID, r.id["api"]).ID }
	t.Run("only then", func(t *testing.T) { // the mark of then would keep everybody from starting it
		t.Parallel()
		r := newRig(t)
		mark(r, Stays)
		r.deploy("api")
		p := r.point()          // it has its data all the same
		r.image("api", "api:2") // and it has no mark any more
		r.write("two")
		now := r.here()
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		r.same("after going back", r.here(), wantThen)
		if marked(r.doc().Resources[r.id["api"]]) {
			t.Fatal("the mark of then is back")
		}
		r.is(r.undo(x.ID), Undone)
		r.same("after the undo", r.here(), now)
	})
	t.Run("since it went back", func(t *testing.T) { // the undo leaves alone what somebody wants to keep
		t.Parallel()
		r := newRig(t)
		p := history(r)
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		r.write("after")
		mark(r, Stays)
		r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["web"]], "timeTravel", Stays) }) // it has no data
		mine, log := of(r), len(r.h.log)
		n, err := r.m.Newer(r.ctx, x.ID)
		must(t, err)
		slices.Sort(n.Stays)
		if n.Problem != nil || len(n.Resources) != 0 || !slices.Equal(n.Stays, []string{"api", "web"}) || !slices.Equal(n.Drops, []string{"api"}) {
			t.Fatalf("%+v", n)
		}
		x = r.undo(x.ID)
		if r.is(x, Undone); len(x.Notes) != 1 || !strings.HasPrefix(x.Notes[0], "Marked since, so left as it is: ") || !strings.HasSuffix(x.Notes[0], ". What api had before is deleted with the rest.") {
			t.Fatalf("%q", x.Notes)
		}
		want := strings.Replace(wantNow, "runs api:2 /files=three", "runs api:1 /files=after", 1) + "\nweb: active runs web:1"
		r.same("after the undo", r.here(), want)
		if of(r) != mine || slices.Contains(r.h.log[log:], "stop api") {
			t.Fatalf("it was stopped: %q", r.h.log[log:])
		}
		must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
		r.week(x.ID)
		r.same("a week later", r.world(r.env.ID), want)
		if v := r.v.all(); len(v) != 3 || slices.Contains(v, deploy.VolumeKey(r.env.ID, r.id["files"])) { // what it had before going back is out of use
			t.Fatalf("volumes: %q", v)
		}
	})
	t.Run("since it went back, and put aside", func(t *testing.T) { // theirs from the undo on, whatever they do with it
		t.Parallel()
		r := newRig(t)
		p := history(r)
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		r.write("after")
		mark(r, Stays)
		mine := r.doc().Resources[r.id["api"]].Volumes[0].Volume
		r.is(r.undo(x.ID), Undone)
		r.edit(func(doc *domain.Document) { doc.Resources[r.id["api"]].Volumes = nil })
		r.deploy("api")
		must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
		r.week(x.ID)
		if s := r.v.read(deploy.VolumeKey(r.env.ID, mine)); s != "after" || r.doc().Resources[mine] == nil {
			t.Fatalf("a volume that was theirs has %q", s)
		}
	})
	t.Run("until it went back", func(t *testing.T) { // the run did not touch it, so there is nothing of it to undo
		t.Parallel()
		r := newRig(t)
		p := history(r)
		mark(r, Stays)
		mine := of(r)
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		r.same("after going back", r.here(), strings.Replace(wantThen, "runs api:1 /files=one", "runs api:2 /files=three", 1))
		if n, err := r.m.Newer(r.ctx, x.ID); err != nil || len(n.Stays) != 0 {
			t.Fatalf("%+v, %v", n, err)
		}
		r.write("after")
		mark(r, nil)
		r.is(r.undo(x.ID), Undone)
		want := strings.Replace(wantNow, "/files=three", "/files=after", 1)
		r.same("after the undo", r.here(), want)
		if of(r) != mine {
			t.Fatal("it was started again")
		}
		must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
		r.week(x.ID)
		r.same("a week later", r.world(r.env.ID), want)
	})
}

// TestRevokedTokens: somebody revoked the tokens of a key-value store, and the
// one with which a service starts workflows, since.
// Going back does not make them valid again, and neither does the undo. What runs
// again gets those of now (core/api, TestTravelRenewsTokens).
func TestRevokedTokens(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	revoke := func(n int) {
		r.edit(func(doc *domain.Document) {
			for _, name := range []string{"cache", "api"} {
				configure(doc.Resources[r.id[name]], "tokenGeneration", n)
			}
		})
	}
	want := func(n int64) {
		t.Helper()
		for _, name := range []string{"cache", "api"} {
			if g := r.doc().Resources[r.id[name]].TokenGeneration(); g != n {
				t.Fatalf("%s: tokens of generation %d are valid, want %d", name, g, n)
			}
		}
	}
	r.edit(func(doc *domain.Document) {
		doc.Resources[r.id["api"]].Variables = map[string]domain.Variable{"TOKEN": {Value: "${{ cache.KV_TOKEN }}"}}
	})
	r.deploy("api")
	p := r.point()
	revoke(1)
	r.deploy("api")
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	want(1)
	revoke(2)
	r.is(r.undo(x.ID), Undone)
	want(2)
	if api, db := r.active(r.env.ID, r.id["api"]), r.active(r.env.ID, r.id["db"]); api.RollbackOf == "" || db.RollbackOf == "" { // each as it ran, whatever the settings say by now
		t.Fatalf("api is a rollback of %q, db of %q", api.RollbackOf, db.RollbackOf)
	}

	gone := func() { // revoked, and deleted later
		r.edit(func(doc *domain.Document) {
			delete(doc.Resources, r.id["cache"])
			delete(doc.Resources, r.id["api"])
		})
	}
	revoke(3)
	gone()
	x = r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	want(3)
	revoke(4)
	gone()
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Done)
	want(4)
}

// TestRevokedThenDeleted: what the undo brings back was revoked and deleted after the switch.
func TestRevokedThenDeleted(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	x := r.drive(r.start(r.point().At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["cache"]], "tokenGeneration", 1) })
	r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["cache"]) })
	r.is(r.undo(x.ID), Undone)
	if g := r.doc().Resources[r.id["cache"]].TokenGeneration(); g != 1 {
		t.Fatalf("the revoked tokens of generation %d are valid again", g)
	}
}
