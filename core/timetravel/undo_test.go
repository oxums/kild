package timetravel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// Ways back that don't go as they should.

// TestUndoGivenUp: an undo that can't be done leaves the environment as it was
// before somebody asked for it, and they can ask again.
func TestUndoGivenUp(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		breaks, mends func(r *rig)
		code          string
	}{
		"in stop":  {func(r *rig) { r.h.stuck["db"] = true }, func(r *rig) { r.h.stuck["db"] = false }, "not_stopped"},
		"in apply": {func(r *rig) { r.h.commit = noUndo }, func(r *rig) { r.h.commit = nil }, "undo_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.set("timetravel.stop.timeout", 1000)
			p := history(r)
			done := r.drive(r.start(p.At, ModeBack, Everything).ID)
			r.is(done, Done)
			r.write("after")
			r.ahead.Store(int64(24 * time.Hour))
			c.breaks(r)
			x := r.undo(done.ID)
			r.is(x, Done)
			r.same("the environment", r.here(), strings.ReplaceAll(wantThen, "one", "after"))
			r.problem(x.Error, c.code)
			if !x.UndoUntil.After(*done.UndoUntil) || !x.DoneAt.Equal(*done.DoneAt) || !x.DownFrom.Equal(*done.DownFrom) || !x.DownTo.Equal(*done.DownTo) || x.UndoneBy != "" {
				t.Fatalf("%+v", x)
			}
			n := r.said[len(r.said)-1]
			if n.Event != "timetravel.failed" || !n.Bad || !strings.HasSuffix(n.Title, "was not undone in production") || !strings.HasPrefix(n.Body, "It is as it was before the undo.") || !strings.Contains(n.Body, "It can be undone until") {
				t.Fatalf("%+v", n)
			}
			if s, err := r.m.Newer(r.ctx, x.ID); err != nil || s.Problem != nil || len(s.Resources) != 0 { // what it started again is not somebody's change
				t.Fatalf("%+v, %v", s, err)
			}
			c.mends(r)
			r.is(r.undo(done.ID), Undone)
			r.same("after the undo", r.here(), wantNow)
		})
	}
}

// TestLostAnswer: a switch, its undo and a copy went through, and only the
// answer of the database was lost. They go on, and the key-value stores hear of it.
func TestLostAnswer(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	r.h.lies = true
	c := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(c, Done)
	r.same("the copy", r.world(c.Into), wantThen)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("after going back", r.here(), wantThen)
	x = r.undo(x.ID)
	r.is(x, Undone)
	r.same("after the undo", r.here(), wantNow)
	if r.kv.told != 2 || len(x.Notes) != 0 {
		t.Fatalf("the stores heard of %d changes, notes %q", r.kv.told, x.Notes)
	}
}

// TestUndoDoesNotFit: the settings from before don't go with what is there by
// now. The undo says so before anything stops for it.
func TestUndoDoesNotFit(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	refused := func(code string, words ...string) {
		t.Helper()
		log := len(r.h.log)
		n, err := r.m.Newer(r.ctx, x.ID)
		if must(t, err); n.Problem == nil {
			t.Fatalf("it would try, want %s", code)
		}
		r.problem(n.Problem, code, words...)
		r.problem(second(r.m.Undo(r.ctx, x.ID, "", nil)), code, words...)
		y, err := r.m.Get(r.ctx, x.ID)
		must(t, err)
		if r.is(y, Done); len(r.h.log) != log {
			t.Fatalf("it stopped something: %q", r.h.log[log:])
		}
	}
	r.h.misfit = problem("port_taken", "The public port 5432 is taken", "Another project has it.", "Take it from the other one, then try again.", nil)
	refused("port_taken", "Another project has it.")
	r.h.misfit = nil

	r.edit(func(doc *domain.Document) { r.add(doc, domain.KindVM, "box", "") })
	refused("machine_would_go", "box is a virtual machine that did not exist then", "mark it in its Settings")
	r.edit(func(doc *domain.Document) { r.mark(doc.Resources[r.id["box"]]) })

	r.edit(func(doc *domain.Document) {
		team := r.add(doc, domain.KindDatabase, "team", "postgres:16.1", "data1")
		team.HA = &domain.HAPart{Of: r.id["team"], Part: domain.HADatabase}
	})
	refused("group", "team is a high-availability group")
	r.edit(func(doc *domain.Document) { r.mark(doc.Resources[r.id["team"]]) })

	r.edit(func(doc *domain.Document) { doc.Resources[r.id["box"]].Name = "later" }) // as a service from before
	refused("settings_do_not_fit", "later", "Rename or remove")
	if n, err := r.m.Newer(r.ctx, x.ID); err != nil || strings.Contains(n.Problem.Error(), "res_") {
		t.Fatalf("%+v, %v: ids instead of names", n.Problem, err)
	}
	r.edit(func(doc *domain.Document) { doc.Resources[r.id["box"]].Name = "box" })

	r.is(r.undo(x.ID), Undone)
	got := r.here()
	for _, line := range append(strings.Split(wantNow, "\n"), "box: stopped", "team: stopped") {
		if !strings.Contains(got, line) {
			t.Fatalf("%q is missing after the undo:\n%s", line, got)
		}
	}
}

// TestWrittenMeanwhile: a run went back because one service did not start. What
// the others had written by then stays for a while: in a point, and in the volumes.
func TestWrittenMeanwhile(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	left := r.left()
	r.h.fails["web"] = "It crashed." // the last one that starts
	var files string
	r.m.crash = func(step string) error {
		if step == "deployed web" {
			files = deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id["api"]].Volumes[0].Volume)
			r.v.write(files, "meanwhile")
			r.kv.write(r.id["cache"], "meanwhile")
		}
		return nil
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.same("the environment", r.here(), wantNow)
	l := r.points()
	last, has := l[len(l)-1], []string{}
	for _, part := range last.Parts {
		if s := r.v.snaps[part.Snapshot]; s != nil {
			has = append(has, part.VolumeName+" "+s.data)
		} else {
			has = append(has, part.Name+" "+r.kv.keys[part.Store])
		}
	}
	slices.Sort(has)
	if last.Reason != ByUndo || last.Run != x.ID || !slices.Equal(has, []string{"cache meanwhile", "files meanwhile", "pgdata one"}) {
		t.Fatalf("%+v has %q", last, has)
	}
	r.drive(x.ID)
	if r.v.read(files) != "meanwhile" || x.KeptUntil == nil {
		t.Fatalf("it is gone, kept until %v: %q", x.KeptUntil, r.v.all())
	}
	r.week(x.ID)
	r.same("a week later", r.left(), left)
	if l := r.points(); len(l) != 1 || l[0].ID != p.ID {
		t.Fatalf("points: %+v", l)
	}
}

// TestUndoneAndDown: the settings and the data are back, one service does not
// start and another one was paused. Everybody hears which is which.
func TestUndoneAndDown(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["later"], false))
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.h.back = map[string]string{"api": "Its image is gone."}
	x = r.undo(x.ID)
	r.is(x, Undone)
	r.same("the environment", r.here(), strings.NewReplacer("api: active runs api:2 /files=three", "api: stopped", "later: active", "later: paused").Replace(wantNow))
	is := map[string]string{}
	for _, s := range x.Services {
		is[s.Name] = s.State
	}
	if is["db"] != "running" || is["later"] != "paused" || is["api"] != "failed" || is["web"] != "gone" {
		t.Fatalf("%v", is)
	}
	n := r.said[len(r.said)-1]
	if !n.Bad || !strings.HasPrefix(n.Body, "The undo is done. api did not start, and the logs of the deployment say why.") || !strings.Contains(n.Body, "stays in volumes beside the rest until") {
		t.Fatalf("%+v", n)
	}
}

// TestStuckAfterUndo: something from the run can't be ended. Everything else
// runs meanwhile, and it is tried again until all is as it was.
func TestStuckAfterUndo(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"api", "old"} { // what took the place of another version, and what did not run before
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.edit(func(doc *domain.Document) { r.add(doc, domain.KindService, "old", "old:1") })
			r.deploy("old")
			p := history(r)
			must(t, r.h.Stop(r.ctx, r.env.ID, r.id["old"], true)) // it was in the settings, and ran no more
			now := r.here()
			x := r.drive(r.start(p.At, ModeBack, Everything).ID)
			r.is(x, Done)
			r.set("timetravel.stop.timeout", 1000)
			tries := 0
			r.m.crash = func(at string) error {
				switch at {
				case "undo applied":
					r.h.stuck[name] = true
				case "undo start":
					if tries++; tries == 2 {
						if db, web := r.active(r.env.ID, r.id["db"]), r.active(r.env.ID, r.id["web"]); db == nil || web != nil {
							t.Errorf("the others wait for it: db %v, web %v", db, web)
						}
						delete(r.h.stuck, name)
					}
				}
				return nil
			}
			x = r.undo(x.ID)
			r.is(x, Undone)
			r.same("after the undo", r.here(), now)
			if tries != 2 || !slices.ContainsFunc(x.Notes, func(s string) bool { return strings.HasPrefix(s, "It tries again: "+name+" could not be stopped") }) {
				t.Fatalf("%d tries: %q", tries, x.Notes)
			}
		})
	}
}

// TestWayBackGoesOn: a run goes back by itself, and one service can't be stopped
// for a while. The others run meanwhile, people hear of it once, and what that one
// kept from starting gets one more go. In the end everything is as it was.
func TestWayBackGoesOn(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	r.set("timetravel.stop.timeout", 1000)
	r.h.fails["web"] = "It crashed."
	tries := 0
	r.m.crash = func(at string) error {
		switch at {
		case "deployed web":
			r.h.stuck["db"], r.h.back = true, map[string]string{"later": "db still has its port."}
		case "ended db":
			delete(r.h.back, "later")
		case "undo start":
			if tries++; tries == 3 {
				if api := r.active(r.env.ID, r.id["api"]); api == nil || deploy.ReadSnapshot(api).Image != "api:2" {
					t.Errorf("api waits for db: %+v", api)
				}
				delete(r.h.stuck, "db")
			}
		}
		return nil
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "not_started", "web did not start")
	r.same("the environment", r.here(), wantNow)
	told := 0
	for _, n := range r.said {
		if n.Title == "production is not back yet" {
			if told++; !n.Bad || !strings.Contains(n.Body, "db could not be stopped") || !strings.Contains(n.Body, "Kild goes on by itself after that.") {
				t.Fatalf("%+v", n)
			}
		}
	}
	if tries != 4 || told != 1 {
		t.Fatalf("%d tries, people heard of it %d times", tries, told)
	}
}

// TestMachineDiesAfterSwitch: the machine of one service dies while the
// environment starts. It goes back without that one: the rest runs, also what is
// in a size group with it, and nobody is locked out. What is left there goes once
// the machine is back, or was removed from Kild.
func TestMachineDiesAfterSwitch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, step string // api starts after db and before web
		group      string // where the new volume of api is by then
		api        string // what is left of it: the old deployment, or one that failed in the place of the new one
		removed    bool
	}{
		{"before it started, and is back later", "started db", "", "api: paused runs api:2 /files=three", false},
		{"before it started, and is removed", "started db", "", "api: paused runs api:2 /files=three", true},
		{"after it started, and is back later", "started api", "vgr_1", "api: stopped", false},
		{"after it started, and is removed", "started api", "vgr_1", "api: stopped", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.set("timetravel.stop.timeout", 1000)
			r.edit(func(doc *domain.Document) {
				doc.VolumeGroups = map[string]domain.VolumeGroup{"vgr_1": {Name: "all", MaxBytes: 5 << 30}}
				doc.Resources[r.id["pgdata"]].VolumeGroup, doc.Resources[r.id["files"]].VolumeGroup = "vgr_1", "vgr_1"
			})
			r.deploy("db", "api")
			p := history(r)
			left, files := r.left(), ""
			r.m.crash = func(at string) error {
				if at == c.step && files == "" {
					files = deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id["api"]].Volumes[0].Volume)
					r.v.dies(files, errAway)
					r.h.fails["api"], r.h.silent["api"], r.h.back = "Machine b does not answer.", 1<<20, map[string]string{"api": "Machine b does not answer."}
					r.h.fails["web"] = "It needs api."
				}
				return nil
			}
			x := r.drive(r.start(p.At, ModeBack, Everything).ID)
			r.is(x, Failed)
			r.same("the environment", r.here(), strings.Replace(wantNow, "api: active runs api:2 /files=three", c.api, 1))
			if !slices.ContainsFunc(x.Notes, func(s string) bool {
				return strings.Contains(s, "api") && strings.Contains(s, "Machine b does not answer")
			}) {
				t.Fatalf("nobody hears why api does not run: %q", x.Notes)
			}
			must(t, r.m.Refuse(r.ctx, r.st, r.env.ID, r.id["db"]))
			r.drive(x.ID)
			rec := func() work {
				x, err := get[run](r.ctx, r.st, KindRun, x.ID)
				must(t, err)
				return x.Work
			}
			if rec().Grouped == nil || r.v.group(files) != c.group {
				t.Fatalf("somebody has to look at the volume there again: since %v, its size group is %q", rec().Grouped, r.v.group(files))
			}
			if c.removed {
				r.v.dies(files, errRemoved)
			} else {
				r.v.dies(files, nil)
				if r.drive(x.ID); rec().Grouped != nil || r.v.group(files) != "" {
					t.Fatalf("its machine is back, and it still fills its size group %q", r.v.group(files))
				}
			}
			r.week(x.ID)
			if !rec().Clean || len(r.beside()) != 0 {
				t.Fatalf("something of it is left: %q", r.beside())
			}
			if !c.removed {
				r.same("a week later", r.left(), left)
			}
		})
	}
}

// TestMachineDiesBeforeUndo: what the new data is on does not answer when
// somebody undoes it. The old data is elsewhere, so the undo gets done.
func TestMachineDiesBeforeUndo(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"db", "api"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := history(r)
			left := r.left()
			x := r.drive(r.start(p.At, ModeBack, Everything).ID)
			r.is(x, Done)
			r.write("after")
			volume := deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id[name]].Volumes[0].Volume)
			r.v.dies(volume, errAway)
			r.h.silent[name] = 1 << 20
			if n, err := r.m.Newer(r.ctx, x.ID); err != nil || n.Problem != nil {
				t.Fatalf("%+v, %v", n, err)
			}
			r.is(r.undo(x.ID), Undone)
			r.same("after the undo", r.here(), wantNow)
			r.week(x.ID)
			if v := r.v.all(); len(v) != 4 || !slices.Contains(v, volume) { // the other volume of the run is gone, and that one waits for its machine
				t.Fatalf("volumes: %q", v)
			}
			r.v.dies(volume, nil)
			r.drive(x.ID)
			r.same("when it is back", r.left(), left)
		})
	}
}

// TestLooseVolumeOnASilentMachine: a volume that nothing uses after going back is
// kept, and only leaves its size group. When its machine does not answer, that is
// not forgotten once everything else of the run is gone.
func TestLooseVolumeOnASilentMachine(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) { // nothing uses it then, and something does later
		doc.VolumeGroups = map[string]domain.VolumeGroup{"vgr_1": {Name: "all", MaxBytes: 5 << 30}}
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
	extra := deploy.VolumeKey(r.env.ID, r.id["extra"])
	r.m.crash = func(at string) error {
		if at == "start" {
			r.v.dies(extra, errAway)
		}
		return nil
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	is := func(clean bool, group string) {
		t.Helper()
		if rec, err := get[run](r.ctx, r.st, KindRun, x.ID); err != nil || rec.Work.Clean != clean || (rec.Work.Grouped == nil) != clean || r.v.group(extra) != group {
			t.Fatalf("nothing is left to do: %t, its size group is %q (%v)", rec.Work.Clean, r.v.group(extra), err)
		}
	}
	must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID)) // it would keep the volumes from before
	r.week(x.ID)
	is(false, "vgr_1")
	r.v.dies(extra, nil)
	r.drive(x.ID)
	is(true, "")
}

// TestRemovedMachine: a machine was removed from Kild with the old data and a
// point on it. Both are gone: the undo says so, and nothing waits for them.
func TestRemovedMachine(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	files := deploy.VolumeKey(r.env.ID, r.id["files"])
	r.v.dies(files, errAway)
	n, err := r.m.Newer(r.ctx, x.ID)
	must(t, err)
	r.problem(n.Problem, "machine_away", "files", "machine b does not answer")
	r.v.dies(files, errRemoved)
	n, err = r.m.Newer(r.ctx, x.ID)
	must(t, err)
	r.problem(n.Problem, "undo_gone", "files")
	must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
	if l := r.points(); slices.ContainsFunc(l, func(x *Point) bool { return x.ID == p.ID }) {
		t.Fatalf("the point is still there: %+v", l)
	}
	r.week(x.ID)
	if b := r.beside(); len(b) != 0 {
		t.Fatalf("beside it: %q", b)
	}
}

// TestGroupStaysFull: a driver does not let what is out of use leave its size
// group. The undo waits for that a while and then goes on: one service without
// room is better than an environment nobody can change.
func TestGroupStaysFull(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		doc.VolumeGroups = map[string]domain.VolumeGroup{"vgr_1": {Name: "all", MaxBytes: 5 << 30}}
		doc.Resources[r.id["files"]].VolumeGroup = "vgr_1"
	})
	r.deploy("api")
	p := history(r)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	files := deploy.VolumeKey(r.env.ID, r.doc().Resources[r.id["api"]].Volumes[0].Volume)
	r.v.breaks("set group", errors.New("the dataset is busy"))
	r.h.tight = true
	must(t, second(r.m.Undo(r.ctx, x.ID, "", nil)))
	r.pass()
	x, err := r.m.Get(r.ctx, x.ID)
	must(t, err)
	r.is(x, Undoing)
	r.ahead.Store(int64(11 * time.Minute)) // timetravel.wait.timeout is over
	x = r.drive(x.ID)
	r.is(x, Undone)
	r.same("the environment", r.here(), strings.Replace(wantNow, "api: active runs api:2 /files=three", "api: stopped", 1))
	if !slices.ContainsFunc(x.Notes, func(s string) bool { return strings.Contains(s, "its size group is full") }) {
		t.Fatalf("nobody hears why: %q", x.Notes)
	}
	r.v.breaks("set group", nil)
	if r.drive(x.ID); r.v.group(files) != "" {
		t.Fatalf("it still fills its size group %q", r.v.group(files))
	}
}

// TestWayBackWaitsForRoom: a switch that took an hour goes back by itself, and a
// driver does not let go at once of what is in the size group. The wait for that
// has its own time, so the service in it does not start without room.
func TestWayBackWaitsForRoom(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		doc.VolumeGroups = map[string]domain.VolumeGroup{"vgr_1": {Name: "all", MaxBytes: 5 << 30}}
		doc.Resources[r.id["files"]].VolumeGroup = "vgr_1"
	})
	r.deploy("api")
	p := history(r)
	r.h.fails["web"] = "It crashed."
	tries := 0
	r.m.crash = func(at string) error {
		switch at {
		case "started api": // and web comes after it
			r.ahead.Store(int64(time.Hour))
			r.v.breaks("set group", errors.New("the dataset is busy"))
		case "undo start":
			if tries++; tries == 2 {
				r.v.breaks("set group", nil)
			}
		}
		return nil
	}
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Failed)
	r.same("the environment", r.here(), wantNow)
	if tries < 2 {
		t.Fatal("it did not wait")
	}
}

// TestGivenUpTwice: an undo is given up, the server starts again, it is given up
// once more, and then it works.
func TestGivenUpTwice(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	left := r.left()
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.write("after")
	want := r.here()
	for range 2 {
		r.h.commit = noUndo
		y := r.undo(x.ID)
		r.is(y, Done)
		r.same("given up", r.here(), want)
		if s, err := r.m.Newer(r.ctx, x.ID); err != nil || s.Problem != nil || len(s.Resources) != 0 {
			t.Fatalf("%+v %v", s, err)
		}
		if !y.DownFrom.Equal(*x.DownFrom) || !y.DownTo.Equal(*x.DownTo) || !y.DoneAt.Equal(*x.DoneAt) || y.UndoUntil.Before(*x.UndoUntil) {
			t.Fatalf("%+v", y)
		}
		pl := r.plan(r.moment(), Everything)
		for _, name := range []string{"db", "api", "cache"} {
			if row := pl.row(name); row.Does != DoesReturn {
				t.Fatalf("%+v %+v", row, pl.Back.Problems)
			}
		}
		r.restart()
	}
	r.h.commit = nil
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), wantNow)
	r.week(x.ID)
	r.same("a week later", r.left(), left)
}

// TestFailedAndAgain: runs go back by themselves before and on top of one that
// stays, and that one is undone while their windows are over. Nothing it needs is
// gone, and in the end nothing is left.
func TestFailedAndAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	left := r.left()
	fails := func(name, want string) *Run {
		t.Helper()
		r.h.fails[name] = "It crashed."
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		delete(r.h.fails, name)
		r.is(x, Failed)
		r.same("after a run that went back by itself", r.here(), want)
		return x
	}
	a := fails("web", wantNow)
	b := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(b, Done)
	r.write("after")
	fails("db", strings.ReplaceAll(wantThen, "one", "after"))
	fails("web", strings.ReplaceAll(wantThen, "one", "after"))
	r.over(a.ID, 8*24*time.Hour)
	r.ahead.Store(0) // the clock was wrong
	r.drive(b.ID)
	r.is(r.undo(b.ID), Undone)
	r.same("after the undo", r.here(), wantNow)
	r.week(b.ID)
	r.week(b.ID)
	r.same("a week later", r.left(), left)
	r.same("in the end", r.world(r.env.ID), wantNow)
}

// TestLateSurvivesRestart: a run goes back by itself, one service can't be
// stopped for a while, and the server dies in every step of that. In the end
// everything is as it was.
func TestLateSurvivesRestart(t *testing.T) {
	t.Parallel()
	play := func(t *testing.T, n int) (steps int, at string) {
		r := newRig(t)
		p := history(r)
		left := r.left()
		r.set("timetravel.stop.timeout", 1000)
		r.h.fails["web"] = "It crashed."
		tries, dead, back := 0, false, false
		hook := func(step string) error {
			if dead {
				return errCrash
			}
			switch step {
			case "deployed web":
				back, r.h.stuck["db"], r.h.back = true, true, map[string]string{"later": "db still has its port."}
			case "ended db":
				delete(r.h.back, "later")
			case "undo start":
				if tries++; tries == 2 {
					delete(r.h.stuck, "db")
				}
			}
			if !back { // TestRunSurvivesRestart has the steps before that
				return nil
			}
			if steps++; steps == n {
				at, dead = step, true
				r.stop()
				return errCrash
			}
			return nil
		}
		r.m.crash = hook
		id := r.start(p.At, ModeBack, Everything).ID
		x := r.drive(id)
		if at != "" {
			r.oneMoment(at)
			r.restart()
			dead, r.m.crash = false, hook
			x = r.drive(id)
		}
		r.is(x, Failed)
		r.oneMoment("in the end")
		r.same("the environment", r.here(), wantNow)
		r.m.crash = nil
		all := steps
		r.week(id)
		r.same("a week later", r.left(), left)
		return all, at
	}
	steps, _ := play(t, 0)
	if steps < 10 {
		t.Fatalf("only %d steps", steps)
	}
	for n := 1; n <= steps; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			_, at := play(t, n)
			t.Log("died at: " + at)
		})
	}
}

// TestDeletedInSwitch: somebody deletes the environment while it switches. What
// it had stays as long as an undo would have been possible.
func TestDeletedInSwitch(t *testing.T) {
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
	must(t, r.st.DeleteEnvironment(r.ctx, r.env.ID))
	x := r.drive(id)
	r.is(x, Failed)
	r.problem(x.Error, "environment_gone")
	r.drive(id)
	if x.KeptUntil == nil || len(r.v.all()) != 5 {
		t.Fatalf("kept until %v, volumes %q", x.KeptUntil, r.v.all())
	}
	// Another run came after it, from before Kild wrote down where data is.
	later, err := r.m.load(r.ctx, r.st, id)
	must(t, err)
	later.ID, later.Work.After, later.Work.Data, later.Work.Clean = id+"x", later.last()+1, nil, true
	must(t, put(r.ctx, r.st, KindRun, later.ID, r.env.ID, later))
	r.week(id)
	if v := r.v.all(); len(v) != 0 {
		t.Fatalf("volumes: %q", v)
	}
}
