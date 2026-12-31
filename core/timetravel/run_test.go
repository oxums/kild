package timetravel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
)

// here is the world of the environment without the volumes that lie beside it.
func (r *rig) here() string {
	r.t.Helper()
	return strings.Join(slices.DeleteFunc(strings.Split(r.world(r.env.ID), "\n"), func(s string) bool { return strings.HasSuffix(s, ": beside") }), "\n")
}

func (r *rig) beside() (out []string) {
	r.t.Helper()
	for _, s := range strings.Split(r.world(r.env.ID), "\n") {
		if n, ok := strings.CutSuffix(s, ": beside"); ok {
			out = append(out, n)
		}
	}
	return out
}

// left are the volumes and stores that exist, but for what a point has.
func (r *rig) left() string {
	r.t.Helper()
	points, err := r.m.Points(context.Background(), r.env.ID)
	must(r.t, err)
	var of []string
	for _, p := range points {
		for _, x := range p.Parts {
			of = append(of, x.Store)
		}
	}
	out := r.v.all()
	r.kv.mu.Lock()
	defer r.kv.mu.Unlock()
	for id := range r.kv.keys {
		if !slices.Contains(of, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// history is a point and a day of work after it: other data, a new version, a
// service that did not exist, and one that is gone.
func history(r *rig) *Point {
	r.t.Helper()
	p := r.point()
	r.write("two")
	r.image("api", "api:2")
	r.edit(func(doc *domain.Document) {
		r.add(doc, domain.KindService, "later", "later:1", "junk")
		delete(doc.Resources, r.id["web"])
	})
	r.deploy("later")
	r.write("three")
	return p
}

const wantThen = `api: active runs api:1 /files=one
assets: bucket
cache: keys one
db: active runs postgres:16.1 /pgdata=one
web: active runs web:1`

const wantNow = `api: active runs api:2 /files=three
assets: bucket
cache: keys three
db: active runs postgres:16.1 /pgdata=three
later: active runs later:1 /junk=three`

func (r *rig) is(x *Run, state string) {
	r.t.Helper()
	if x.State != state {
		raw, _ := json.MarshalIndent(x, "", " ")
		r.t.Fatalf("the run is %s, want %s: %s", x.State, state, raw)
	}
}

func (r *rig) undo(id string) *Run {
	r.t.Helper()
	_, err := r.m.Undo(r.ctx, id, "usr_test", nil)
	must(r.t, err)
	return r.drive(id)
}

// TestGoBack: everything back to a point in place, undone, and nothing left when its time is over.
func TestGoBack(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.same("before", r.here(), wantThen)
	p := history(r)
	r.same("after a day", r.here(), wantNow)
	first := r.left()
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("after going back", r.here(), wantThen)
	if b := r.beside(); len(b) != 3 || !strings.HasPrefix(b[0], "files (before ") || !strings.HasPrefix(b[1], "junk (before ") || !strings.HasPrefix(b[2], "pgdata (before ") {
		t.Fatalf("beside it: %q", b)
	}
	if len(r.h.empty) != 3 { // files, pgdata and junk when they were deployed first
		t.Fatalf("something started empty: %q", r.h.empty)
	}
	if x.DownFrom == nil || x.DownTo == nil || x.UndoUntil == nil || x.DownTo.Before(*x.DownFrom) {
		t.Fatalf("%+v", x)
	}
	if len(x.Removes) != 1 || x.Removes[0].Name != "later" || !x.Removes[0].Data {
		t.Fatalf("what goes with its data: %+v", x.Removes)
	}
	points, err := r.m.Points(r.ctx, r.env.ID)
	must(t, err)
	if last := points[len(points)-1]; last.Reason != BySwitch || last.Run != x.ID || len(last.Parts) != 4 {
		t.Fatalf("the last moment before the switch: %+v", last)
	}
	r.write("after")
	if n, err := r.m.Newer(r.ctx, x.ID); err != nil || n.Revisions != 0 || len(n.Resources) != 0 {
		t.Fatalf("%+v, %v", n, err)
	}
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), wantNow)
	if b := r.beside(); len(b) != 2 || !strings.HasPrefix(b[0], "files (from ") || !strings.HasPrefix(b[1], "pgdata (from ") {
		t.Fatalf("what was written after going back: %q", b)
	}
	r.drive(x.ID)
	if len(r.v.all()) != 5 {
		t.Fatalf("something was deleted before its time: %v", r.v.all())
	}
	r.week(x.ID)
	r.same("what is left", r.left(), first)
	r.same("the environment", r.world(r.env.ID), wantNow)
	if len(r.said) != 2 || r.said[0].Event != "timetravel.done" || !strings.Contains(r.said[0].Body, "undone until") {
		t.Fatalf("%+v", r.said)
	}
}

// TestNoWayBackIsKept: nobody undoes it. The data from before goes when the window is over, with the point from right before the switch, and that of then stays.
func TestNoWayBackIsKept(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	if b := r.beside(); len(b) != 3 {
		t.Fatalf("beside it: %q", b)
	}
	r.week(x.ID)
	if l := r.points(); len(l) != 1 || l[0].ID != p.ID {
		t.Fatalf("points: %+v", l)
	}
	if b := r.beside(); len(b) != 2 || !strings.HasPrefix(b[0], "files ") || !strings.HasPrefix(b[1], "pgdata ") { // the point it went back to has snapshots of them, and none of junk
		t.Fatalf("beside it: %q", b)
	}
	must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
	r.drive(x.ID)
	r.same("the environment", r.world(r.env.ID), wantThen)
	if v := r.v.all(); len(v) != 2 {
		t.Fatalf("volumes: %v", v)
	}
	r.problem(second(r.m.Undo(r.ctx, x.ID, "", nil)), "undo_over")
}

func second[T any](_ T, err error) error { return err }

// over lets time pass until the undo of the run id is over, and the server see that twice.
func (r *rig) over(id string, after time.Duration) {
	r.t.Helper()
	r.ahead.Store(int64(after))
	r.drive(id)
	r.ahead.Add(int64(2 * time.Hour))
}

// week lets the time for an undo pass, and lets the server clean up after the run id.
func (r *rig) week(id string) {
	r.t.Helper()
	r.over(id, 8*24*time.Hour)
	for range 3 { // the points of a run go beside it, and it waits for their snapshots
		r.drive(id)
	}
}

func TestOnlyData(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.write("two")
	r.image("api", "api:2")
	r.edit(func(doc *domain.Document) { r.add(doc, domain.KindService, "later", "later:1", "junk") })
	r.deploy("later")
	r.setVar("db", "POSTGRES_PASSWORD", "of now", nil)
	now := r.here()
	pl := r.plan(p.At, OnlyData)
	if a, l := pl.row("api"), pl.row("later"); a.Does != DoesReturn || a.Runs != "same" || l.Does != DoesStay {
		t.Fatalf("%+v %+v", a, l)
	}
	r.in(pl.Copy, "only_everything")
	x := r.drive(r.start(p.At, ModeBack, OnlyData).ID)
	r.is(x, Done)
	r.same("the settings of now, the data of then", r.here(), `api: active runs api:2 /files=one
assets: bucket
cache: keys one
db: active runs postgres:16.1 /pgdata=one
later: active runs later:1 /junk=empty
web: active runs web:1`)
	if !r.bk.checked[0].Login {
		t.Fatal("the password of now is not put into the data of then")
	}
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), now)
	r.problem(second(r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: OnlyData}, Mode: ModeCopy, Token: r.plan(p.At, OnlyData).Token})), "only_everything")
}

// restores checks which data api and db would have with the settings of older revisions.
func (r *rig) restores(when, want string, revisions ...int64) {
	r.t.Helper()
	for _, n := range revisions {
		doc, _ := r.later(n)
		for name, path := range map[string]string{"api": "/files", "db": "/pgdata"} {
			if got := r.read(at(doc.Resources[r.id[name]], path)); got != want {
				r.t.Fatalf("%s: with the settings of revision %d %s has %q, want %q", when, n, name, got, want)
			}
		}
	}
}

func (r *rig) head() int64 {
	r.t.Helper()
	rev, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(r.t, err)
	return rev.Number
}

// TestRestoredAfterRuns: with what the runs wrote down, settings of any day have
// the data of today, however often it went back and forth since.
func TestRestoredAfterRuns(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	days := []int64{1, r.head()}
	next := func(when, text string) {
		t.Helper()
		r.write(text)
		days = append(days, r.head())
		r.restores(when, text, days...)
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	next("after going back", "four")
	doc, _ := r.later(days[1])
	if got := r.read(at(doc.Resources[r.id["later"]], "/junk")); got != "three" { // it goes with the run, and nothing took its place
		t.Fatalf("what was added since comes back with %q", got)
	}
	r.is(r.undo(x.ID), Undone)
	next("after the undo", "five")
	y := r.drive(r.start(p.At, ModeBack, OnlyData).ID)
	r.is(y, Done)
	next("after only the data went back", "six")
	z := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(z, Done)
	next("after going back again", "seven")
	r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["web"]) }) // so the next one has to start it
	r.h.fails["web"] = "It crashed."
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Failed) // and back by itself
	delete(r.h.fails, "web")
	next("after a run that failed", "eight")

	r.edit(func(doc *domain.Document) { doc.Resources[r.id["api"]].Volumes = nil })
	r.restores("with its volume taken off", "eight", days...)
	r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["api"]) })
	r.restores("with api deleted", "eight", days...)
	must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
	for _, id := range []string{z.ID, y.ID, x.ID} {
		r.week(id)
	}
	r.restores("a week later", "eight", days...)
}

// TestRestoredUnusedThen: at the moment it went back to, nothing used the volume
// that api had right before. That somebody attached it is a setting: with the
// settings of that day it comes back with what was in it last, and is named.
func TestRestoredUnusedThen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.edit(func(doc *domain.Document) { // by hand, for example from a backup
		api := doc.Resources[r.id["api"]]
		api.Volumes = r.add(doc, domain.KindService, "helper", "", "restored").Volumes
		api.Volumes[0].MountPath = "/files"
		delete(doc.Resources, r.id["helper"])
	})
	r.deploy("api")
	r.write("two")
	day := r.head()
	r.restores("by hand", "two", day)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.write("three")
	r.restores("after going back", "three", 1)
	if doc, swapped := r.later(day); r.read(at(doc.Resources[r.id["api"]], "/files")) != "two" || !slices.Contains(swapped, "api") {
		t.Fatalf("after going back: %s, and the question names %q", at(doc.Resources[r.id["api"]], "/files"), swapped)
	}
	r.is(r.undo(x.ID), Undone)
	r.write("four")
	r.restores("after the undo", "four", day)
}

// ---- stopped in every step ----

type scenario struct {
	name  string
	setup func(r *rig) func() string // what happened before, and what the server is asked; it returns the run
	state string
	world string
}

func scenarios() []scenario {
	return []scenario{
		{"going back", func(r *rig) func() string {
			p := history(r)
			return func() string { return r.start(p.At, ModeBack, Everything).ID }
		}, Done, wantThen},
		{"only the data", func(r *rig) func() string {
			p := history(r)
			return func() string { return r.start(p.At, ModeBack, OnlyData).ID }
		}, Done, strings.ReplaceAll(strings.ReplaceAll(wantNow, "three", "one"), "/junk=one", "/junk=three")},
		{"what did not run then", func(r *rig) func() string {
			must(r.t, r.h.Stop(r.ctx, r.env.ID, r.id["api"], true))
			p := history(r)
			return func() string { return r.start(p.At, ModeBack, Everything).ID }
		}, Done, strings.Replace(wantThen, "active runs api:1 /files=one", "stopped", 1)},
		{"a service that does not start", func(r *rig) func() string {
			p := history(r)
			r.h.fails["web"] = "It crashed."
			return func() string { return r.start(p.At, ModeBack, Everything).ID }
		}, Failed, wantNow},
		{"the undo", func(r *rig) func() string {
			p := history(r)
			x := r.drive(r.start(p.At, ModeBack, Everything).ID)
			r.is(x, Done)
			r.write("after")
			return func() string { must(r.t, second(r.m.Undo(r.ctx, x.ID, "usr_test", nil))); return x.ID }
		}, Undone, wantNow},
		{"an undo that can't be done", func(r *rig) func() string {
			p := history(r)
			x := r.drive(r.start(p.At, ModeBack, Everything).ID)
			r.is(x, Done)
			r.write("after")
			r.h.commit = noUndo
			return func() string { must(r.t, second(r.m.Undo(r.ctx, x.ID, "usr_test", nil))); return x.ID }
		}, Done, strings.ReplaceAll(wantThen, "one", "after")},
		{"a copy", func(r *rig) func() string {
			p := history(r)
			return func() string { return r.start(p.At, ModeCopy, Everything).ID }
		}, Done, wantNow},
	}
}

// noUndo: the settings can't be written, but only those of an undo.
func noUndo(c Commit) error {
	if strings.HasPrefix(c.Message, "Undo") {
		return errors.New("the database is locked")
	}
	return nil
}

// oneMoment fails unless the data the settings of now point at, whether it runs
// or not, is all from one moment: never some of it from then and some from now.
func (r *rig) oneMoment(where string) {
	r.t.Helper()
	doc := r.doc()
	var out, all []string
	for _, id := range sortedIDs(doc) {
		x := doc.Resources[id]
		if x.Kind == domain.KindKV {
			out = append(out, strings.TrimPrefix(r.kv.read(id), "keys "))
		}
		for _, v := range x.Volumes {
			if s := r.v.read(deploy.VolumeKey(r.env.ID, v.Volume)); v.MountPath != "/junk" { // it has nothing from before
				out = append(out, s)
			}
		}
	}
	for _, s := range out {
		all = appendOnce(all, s)
	}
	if len(all) != 1 {
		r.t.Fatalf("%s: the settings point at data of several moments: %q", where, out)
	}
}

// TestRunSurvivesRestart: the server dies in every step there is, and starts
// again. What the settings point at is of one moment at any time, and in the end
// everything is as it is without the crash.
func TestRunSurvivesRestart(t *testing.T) {
	t.Parallel()
	for _, s := range scenarios() {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			play := func(t *testing.T, n int) (steps int, at string) {
				r := newRig(t)
				act := s.setup(r)
				where, all := r.dieAt(n)
				id := act()
				x := r.drive(id)
				if at = where(); at != "" {
					r.oneMoment(at)
					r.restart()
					x = r.drive(id)
				}
				r.oneMoment("in the end")
				r.is(x, s.state)
				r.same("the environment", r.here(), s.world)
				if x.Mode == ModeCopy {
					r.same("the copy", r.world(x.Into), wantThen)
				}
				if x.State == Failed { // what was written before it went back stays for a while
					r.drive(id)
					if b := r.beside(); len(b) != 2 || !strings.HasPrefix(b[0], "files (from ") || !strings.HasPrefix(b[1], "pgdata (from ") || len(r.v.all()) != 5 {
						t.Fatalf("a run that failed left %q and %q", b, r.v.all())
					}
				}
				r.keepAll()
				r.over(id, 8*24*time.Hour) // and when its time is over all of the rest goes, whatever was half done
				clean := func() {
					must(t, ignore(r.m.tend(r.ctx, r.place()), errCrash, context.Canceled)) // the points first and alone, so that the steps are the same each time
					for _, p := range r.points() {
						must(t, ignore(r.m.DeletePoint(r.ctx, r.env.ID, p.ID), errCrash, context.Canceled))
					}
					r.drive(id)
					r.drive(id)
				}
				clean()
				if n > 0 && at == "" {
					if at = where(); at == "" {
						t.Fatalf("there is no step %d", n)
					}
					r.oneMoment(at)
					r.restart()
					clean()
				}
				r.oneMoment("after the undo")
				if b := r.beside(); len(b) != 0 || len(r.v.shots()) != 0 {
					t.Fatalf("beside it: %q, snapshots %q", b, r.v.shots())
				}
				want := 0
				for _, env := range slices.Compact([]string{r.env.ID, x.Into}) {
					if rev, err := r.st.GetRevision(r.ctx, env, 0); err == nil {
						for _, y := range rev.Document.Resources {
							want += len(y.Volumes)
						}
					}
				}
				if got := r.v.all(); len(got) != want {
					t.Fatalf("%d volumes, want %d: %q", len(got), want, got)
				}
				return int(all.Load()), at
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
		})
	}
}

// TestFollow: who waits for a run hears of it when it is over or waits for them,
// and no later than they asked for or the server allows. A server that stops does
// not wait for them.
func TestFollow(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	follow := func(wait time.Duration) *Run {
		t.Helper()
		x, err := r.m.Follow(r.ctx, x.ID, wait)
		must(t, err)
		return x
	}
	r.set("timetravel.poll_interval", 60_000)
	r.is(follow(50*time.Millisecond), Preparing) // nobody works on it yet
	r.set("timetravel.follow.max", 50)
	r.is(follow(time.Hour), Preparing)
	r.set("timetravel.follow.max", 3_600_000)
	ends, stop := context.WithCancel(r.ctx)
	stop()
	was := r.m
	r.m = New(r.options())
	r.m.Run(ends)
	r.is(follow(time.Hour), Preparing)
	r.m = was
	r.set("timetravel.poll_interval", 20)
	ready := make(chan *Run, 1)
	go func() {
		x, err := r.m.Follow(r.ctx, x.ID, time.Hour)
		if err != nil {
			t.Error(err)
		}
		ready <- x
	}()
	r.drive(x.ID)
	r.is(<-ready, Ready) // it waits for somebody, because auto is false
	must(t, second(r.m.Abort(r.ctx, x.ID, nil)))
	r.is(follow(time.Hour), Aborted)
	r.problem(second(r.m.Follow(r.ctx, "trv_nobody", time.Hour)), "run_gone")
}

// counting is a store that counts how often a run is read.
type counting struct {
	store.Store
	n *atomic.Int64
}

func (s counting) GetRecord(ctx context.Context, kind, id string) (*store.Record, error) {
	if kind == KindRun {
		s.n.Add(1)
	}
	return s.Store.GetRecord(ctx, kind, id)
}

// TestFollowTogether: however many wait for a run, it is read once per look.
func TestFollowTogether(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	r.set("timetravel.poll_interval", 50)
	var n atomic.Int64
	r.m.Store = counting{r.st, &n}
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			if x, err := r.m.Follow(r.ctx, x.ID, time.Second); err != nil || x.State != Preparing {
				t.Errorf("%+v, %v", x, err)
			}
		})
	}
	wg.Wait()
	if n := n.Load(); n < 30 || n > 60 { // each once when it comes, then at most once in 50 ms for all
		t.Fatalf("30 waited for a second, and it was read %d times", n)
	}
}

// TestStoppedAtEveryStep: somebody ends it, in every step before the switch. All is as it was, and nothing of it is left.
func TestStoppedAtEveryStep(t *testing.T) {
	t.Parallel()
	play := func(t *testing.T, n int) (steps int) {
		r := newRig(t)
		p := history(r)
		world, left, log := r.world(r.env.ID), r.left(), len(r.h.log)
		pl := r.plan(p.At, Everything)
		x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: pl.Token})
		must(t, err)
		var mu sync.Mutex
		r.m.crash = func(string) error {
			mu.Lock()
			defer mu.Unlock()
			if steps++; steps == n {
				if _, err := r.m.Abort(r.ctx, x.ID, nil); err != nil {
					t.Error(err)
				}
			}
			return nil
		}
		x = r.drive(x.ID)
		if n == 0 {
			defer func(before int) { steps = before }(steps) // what comes after it is no step of this
			r.is(x, Ready)
			r.same("while it is ready", r.world(r.env.ID), world)
			must(t, second(r.m.Abort(r.ctx, x.ID, nil)))
		}
		r.is(r.drive(x.ID), Aborted)
		r.drive(x.ID)
		r.same("the environment", r.world(r.env.ID), world)
		r.same("the volumes and stores", r.left(), left)
		if len(r.h.log) != log {
			t.Fatalf("something was stopped or started: %q", r.h.log[log:])
		}
		r.problem(second(r.m.Switch(r.ctx, x.ID, nil)), "too_late")
		return steps
	}
	steps := play(t, 0)
	for n := 1; n <= steps; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) { t.Parallel(); play(t, n) })
	}
}

// ---- it does not work ----

func TestOneFailsNothingMoves(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	world, left, log := r.world(r.env.ID), r.left(), len(r.h.log)
	r.bk.broken[r.id["db"]] = "PANIC: could not locate a valid checkpoint record"
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	if x.Error.Code != "copy_unreadable" || x.Items[slices.IndexFunc(x.Items, func(i *Item) bool { return i.Name == "db" })].State != ItemFailed {
		t.Fatalf("%+v", x.Error)
	}
	r.drive(x.ID)
	r.same("the environment", r.world(r.env.ID), world)
	r.same("the volumes and stores", r.left(), left)
	if len(r.h.log) != log {
		t.Fatalf("something was stopped or started: %q", r.h.log[log:])
	}
	if n := r.said[len(r.said)-1]; n.Event != "timetravel.failed" || !strings.HasPrefix(n.Body, "Nothing was changed.") {
		t.Fatalf("%+v", n)
	}
}

// TestPrepareDiskFull: the disk fills up at the first copy, half way, and right at the switch.
func TestPrepareDiskFull(t *testing.T) {
	t.Parallel()
	full := connect.NewError(connect.CodeInternal, errors.New("cannot clone: No space left on device"))
	for name, fill := range map[string]func(r *rig){
		"at once":  func(r *rig) { r.v.breaks("clone", full) },
		"half way": func(r *rig) { r.kv.fail = errors.New("database or disk is full") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := history(r)
			world, left := r.world(r.env.ID), r.left()
			fill(r)
			x := r.drive(r.start(p.At, ModeBack, Everything).ID)
			r.is(x, Failed)
			r.problem(x.Error, "disk_full", "Free space")
			r.drive(x.ID)
			r.same("the environment", r.world(r.env.ID), world)
			r.same("the volumes and stores", r.left(), left)
		})
	}
	t.Run("at the switch", func(t *testing.T) { // the last point is a courtesy: the volumes stay anyway
		t.Parallel()
		r := newRig(t)
		p := history(r)
		r.v.breaks("group", full)
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		r.same("the environment", r.here(), wantThen)
		r.is(r.undo(x.ID), Undone)
		r.same("after the undo", r.here(), wantNow)
	})
}

// TestNotStartedGoesBack: a service of then does not start any more, so all of it runs again as before.
func TestNotStartedGoesBack(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	r.h.fails["db"] = "It did not answer in time."
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "not_started", "db did not start", "It did not answer in time")
	if n := x.NotStarted; n == nil || n.Name != "db" { // the way back gave it another deployment, and its logs don't say why
		t.Fatalf("%+v", n)
	} else if d, err := r.st.GetDeployment(r.ctx, n.Deployment); err != nil || d.State != domain.DeployFailed {
		t.Fatalf("%+v, %v", d, err)
	}
	r.same("the environment", r.here(), wantNow)
	r.drive(x.ID)
	if len(r.v.all()) != 5 {
		t.Fatalf("volumes: %q", r.v.all())
	}
	if n := r.said[len(r.said)-1]; n.Event != "timetravel.failed" || !strings.HasPrefix(n.Body, "It has the settings and the data from before again. db did not start") || !strings.Contains(n.Body, "stays in volumes beside the rest until") {
		t.Fatalf("%+v", n)
	}
	r.week(x.ID)
	if len(r.v.all()) != 3 || x.KeptUntil == nil {
		t.Fatalf("a week later: %q", r.v.all())
	}
	r.problem(second(r.m.Undo(r.ctx, x.ID, "", nil)), "nothing_to_undo")
}

// TestHeldIsNotMade: what was paused then can't be made, for example because its
// image can't be pulled. Nobody finds a paused service there that has other data.
func TestHeldIsNotMade(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["api"], false))
	time.Sleep(3 * time.Millisecond)
	p := r.point()
	must(t, r.h.Start(r.ctx, r.env.ID, r.id["api"], r.paused1("api"), false))
	r.write("two")
	now := r.here()
	r.h.fails["api"] = "Its image can't be pulled."
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "not_started", "Its image can't be pulled.")
	r.same("the environment", r.here(), now)
}

// TestWaits: a deployment that can't go on yet holds an environment down only so
// long, and a copy not at all.
func TestWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	r.h.waits["api"] = 3
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("the environment", r.here(), wantThen)
	r.is(r.undo(x.ID), Undone)

	r.set("timetravel.wait.timeout", 1000)
	r.h.waits["api"] = 1 << 20
	r.m.crash = func(step string) error { // it goes back once this is noticed, and then there is room
		if step == "undo start" {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.h.waits["api"] = 0
		}
		return nil
	}
	x = r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "not_started", "api did not start", "still waited after 1 second (timetravel.wait.timeout): no machine has room.")
	r.same("the environment", r.here(), wantNow)

	r.m.crash = nil
	r.h.waits["web"] = 1
	x = r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(x, Done)
	for _, s := range x.Services {
		if want := map[bool]string{true: "waiting", false: "running"}[s.Name == "web"]; s.State != want && s.State != "gone" && s.Deployment != "" {
			t.Fatalf("%+v, want %s", s, want)
		}
	}
	if !slices.Contains(x.Notes, "web does not run yet. no machine has room. It starts by itself after that.") {
		t.Fatalf("%q", x.Notes)
	}
}

// TestNeverStops: one service does not stop, so the others start again and nothing is changed.
func TestNeverStops(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	r.set("timetravel.stop.timeout", 1000)
	r.h.stuck["db"] = true
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "not_stopped", "db could not be stopped", "timetravel.stop.timeout")
	r.same("the environment", r.world(r.env.ID), wantNow)
}

// TestSilentMachine: a machine that does not answer may still run what was on
// it. Nothing switches under that, a short silence is waited out, and the way
// back does not wait for it.
func TestSilentMachine(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	r.h.silent["db"] = 3
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("the environment", r.here(), wantThen)
	r.h.silent["db"] = 1 << 20
	r.is(r.undo(x.ID), Undone)
	r.same("the environment", r.here(), wantNow)

	r.set("timetravel.stop.timeout", 1000)
	x = r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "not_stopped", "db could not be stopped", "machine b does not answer", "Bring that machine back")
	r.same("the environment", r.here(), wantNow)
}

// TestRefuse: a run in place keeps everybody away from the settings and from
// what it stops, and nobody from what stays as it is. A copy keeps nobody away.
func TestRefuse(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	refuse := func(name string) error { return r.m.Refuse(r.ctx, r.st, r.env.ID, r.id[name]) }
	must(t, errors.Join(refuse(""), refuse("api")))
	c, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeCopy, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	must(t, errors.Join(refuse(""), refuse("api")))
	must(t, second(r.m.Abort(r.ctx, c.ID, nil)))
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	for _, name := range []string{"", "api", "db", "cache"} {
		r.problem(refuse(name), "time_travel_running", "production is travelling in time", "kild environment travel stop "+x.ID)
	}
	must(t, refuse("assets")) // it is marked
	must(t, second(r.m.Abort(r.ctx, x.ID, nil)))
	must(t, errors.Join(refuse(""), refuse("api")))
}

// ---- what a plan says ----

// TestCopyNotes: what a copy leaves out is said before anybody opens one.
func TestCopyNotes(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		doc.Resources[r.id["web"]].Spec = json.RawMessage(`{"source":{"image":"web:1"},"config":{"domains":[{"host":"shop.example.com","kind":"custom"},{"host":"web.kild.test","kind":"generated"}]}}`)
	})
	r.deploy("web")
	pl := r.plan(r.point().At, Everything)
	if len(pl.CopyNotes) != 1 || !strings.Contains(pl.CopyNotes[0], "shop.example.com") {
		t.Fatalf("%q", pl.CopyNotes)
	}
}

func TestMomentInGap(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.v.noGroup = true
	base := time.Now().UTC().Truncate(time.Second)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	time.Sleep(50 * time.Millisecond)
	r.arch[r.id["db"]] = &pitr.Timeline{Windows: []pitr.Window{{ChainID: "arc_1", From: at(-3000), To: at(20)}, {ChainID: "arc_2", From: time.Now().Add(-time.Millisecond), To: time.Now().Add(time.Hour)}}}
	ask := time.Now().Add(-20 * time.Millisecond).UTC().Truncate(time.Millisecond)
	before, after := r.arch[r.id["db"]].Windows[0].To, r.arch[r.id["db"]].Windows[1].From
	if !ask.After(before) || !ask.Before(after) {
		t.Skip("the clock of this machine is too coarse")
	}
	row := r.plan(ask, Everything).row("db")
	if row.Before == nil || row.After == nil || !row.Before.Equal(before) || !row.After.Equal(*whole(&after)) {
		t.Fatalf("%+v, want the nearest moments %s and %s", row, before, after)
	}
	if row := r.plan(*row.After, Everything).row("db"); row.Source != FromMoment || row.Does != DoesReturn {
		t.Fatalf("the moment it offers does not work either: %+v", row)
	}
	// The start of an archive as a browser has it, without what is less than a millisecond.
	st, err := r.m.State(r.ctx, r.env.ID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(st.Abilities, func(a Ability) bool { return a.Name == "db" })
	from := st.Abilities[i].Windows[1].From.Truncate(time.Millisecond)
	if row := r.plan(from, Everything).row("db"); row.At == nil || !row.At.Equal(from) {
		t.Fatalf("the archive begins at %s, and then its data is %+v", from, row)
	}
}

func TestResourceDidNotExist(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	if row := r.plan(p.At, Everything).row("later"); row.Does != DoesRemove || row.InCopy != "absent" || row.Why == "" || len(row.Volumes) != 1 {
		t.Fatalf("%+v", row)
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	if d := r.active(r.env.ID, r.id["later"]); d != nil {
		t.Fatalf("it still runs: %s", d.ID)
	}
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), wantNow)
}

func TestDeletedResourceReturns(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.write("two")
	r.edit(func(doc *domain.Document) {
		delete(doc.Resources, r.id["api"])
		delete(doc.Resources, r.id["files"])
	})
	now := r.here()
	pl := r.plan(p.At, Everything)
	if row := pl.row("api"); row.Does != DoesRevive || row.Source != FromPoint {
		t.Fatalf("%+v", row)
	}
	if row := r.plan(p.At, OnlyData).row("api"); row.Does != DoesLeave {
		t.Fatalf("%+v", row)
	}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("after going back", r.here(), wantThen)
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), now)
}

// TestArchiveOfDeleted: the archive of a database that was deleted ended with it,
// and nobody has to find that out when they need it.
func TestArchiveOfDeleted(t *testing.T) {
	t.Parallel()
	for _, volumes := range []int{1, 2} { // of several it fills only one, so it brings back none of them
		r := newRig(t)
		if volumes == 2 {
			r.edit(func(doc *domain.Document) {
				id := domain.NewID(domain.PrefixResource)
				doc.Resources[id] = &domain.Resource{Kind: domain.KindVolume, Name: "log", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
				db := doc.Resources[r.id["db"]]
				db.Volumes = append(db.Volumes, domain.VolumeAttachment{Volume: id, MountPath: "/log"})
			})
			r.deploy("db")
		}
		from := time.Now().Add(-time.Minute)
		p := r.point()
		r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["db"]) })
		for live, want := range map[bool]int{true: 0, false: 1} { // it is live while an undo may still bring the database back
			r.arch[r.id["db"]] = &pitr.Timeline{Windows: []pitr.Window{{ChainID: "arc_1", From: from, To: time.Now(), Live: live}}}
			notes := slices.DeleteFunc(slices.Clone(r.plan(p.At, Everything).row("db").Notes), func(s string) bool { return !strings.Contains(s, `kild backup pitr on "db" --env "production"`) })
			if len(notes) != want {
				t.Fatalf("%d volumes, live %v: %q", volumes, live, notes)
			}
		}
	}
}

// TestBeforeUpgrade: the database runs another major version since, on another volume.
func TestBeforeUpgrade(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.edit(func(doc *domain.Document) {
		id := domain.NewID(domain.PrefixResource)
		doc.Resources[id] = &domain.Resource{Kind: domain.KindVolume, Name: "pgdata (Postgres 18)", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
		db := doc.Resources[r.id["db"]]
		db.Volumes[0].Volume, db.Spec = id, json.RawMessage(`{"source":{"image":"postgres:18.1"}}`)
	})
	r.deploy("db")
	r.write("eighteen")
	now := r.here()
	r.in(r.plan(p.At, OnlyData).Back, "data_does_not_fit", "postgres:16.1", "postgres:18.1")
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("the version and the data of then", r.here(), wantThen)
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), now)
}

func TestPlanStale(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	old := r.plan(p.At, Everything)
	r.image("api", "api:3")
	ask := Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}
	r.problem(second(r.m.Start(r.ctx, Request{Ask: ask, Mode: ModeBack, Token: old.Token})), "plan_stale")
	old = r.plan(p.At, Everything)
	must(t, r.cfg.Set(environment(r), "timetravel.undo.keep", 60_000, "")) // whoever read that an undo stays for a week has not agreed to a minute
	r.problem(second(r.m.Start(r.ctx, Request{Ask: ask, Mode: ModeBack, Token: old.Token})), "plan_stale")
	x, err := r.m.Start(r.ctx, Request{Ask: ask, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	r.is(r.drive(x.ID), Ready)
	log := len(r.h.log)
	r.edit(func(doc *domain.Document) { doc.Resources[r.id["api"]].Name = "API" }) // the locks keep people from it; whatever gets past them must not be lost
	r.problem(second(r.m.Switch(r.ctx, x.ID, nil)), "plan_stale", "kild environment travel stop "+x.ID)
	if len(r.h.log) != log {
		t.Fatalf("it stopped something: %q", r.h.log[log:])
	}
}

func TestVolumeNodeGone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	r.is(r.drive(x.ID), Ready)
	r.h.lost = "The machine m2 does not answer"
	r.in(r.plan(p.At, Everything).Back, "machine_away", "m2")
	log := len(r.h.log)
	r.problem(second(r.m.Switch(r.ctx, x.ID, nil)), "machine_away", "m2")
	r.same("the environment", r.world(r.env.ID), wantNow)
	if len(r.h.log) != log {
		t.Fatalf("it stopped something: %q", r.h.log[log:])
	}
	r.h.lost = ""
	must(t, second(r.m.Switch(r.ctx, x.ID, nil)))
	r.is(r.drive(x.ID), Done)
	r.v.breaks("get", connect.NewError(connect.CodeUnavailable, errors.New("m2 does not answer")))
	r.problem(second(r.m.Undo(r.ctx, x.ID, "", nil)), "machine_away", "m2 does not answer", "Bring back the machine")
	r.same("the environment", r.here(), wantThen)
}

func TestSleepingStaysAsleep(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	must(t, second(r.st.TransitionDeployment(r.ctx, r.active(r.env.ID, r.id["api"]).ID, domain.DeployActive, domain.DeploySleeping, "", "")))
	x, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
	must(t, err)
	r.is(r.drive(x.ID), Ready)
	if d := r.active(r.env.ID, r.id["api"]); d.State != domain.DeploySleeping {
		t.Fatalf("preparing woke it: %s", d.State)
	}
}

func TestImageGone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	then := r.active(r.env.ID, r.id["api"])
	p := history(r)
	r.h.images[then.ID] = ImageGone
	pl := r.plan(p.At, Everything)
	r.in(pl.Back, "image_gone", "api")
	if row := pl.row("api"); row.Runs != "missing" || row.InCopyRuns != "stopped" || !pl.Copy.OK {
		t.Fatalf("%+v %+v", row, pl.Copy)
	}
	r.problem(second(r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: pl.Token})), "image_gone")
	x := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(x, Done)
	r.same("the copy", r.world(x.Into), strings.Replace(wantThen, "active runs api:1 /files=one", "stopped", 1))
	r.h.images[then.ID] = ImageBuild
	if row := r.plan(p.At, Everything).row("api"); row.Runs != "build" {
		t.Fatalf("%+v", row)
	}
	x = r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.same("built again", r.here(), strings.Replace(wantThen, "api:1", "built ", 1))
}

func TestOneRunPerEnvironment(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	token := r.plan(p.At, Everything).Token
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Go(func() {
			mode := ModeBack
			if i%2 == 1 {
				mode = ModeCopy
			}
			_, errs[i] = r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: mode, Token: token})
		})
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
			continue
		}
		r.problem(err, "time_travel_running", "kild environment travel stop trv_")
	}
	if ok != 1 {
		t.Fatalf("%d runs started at once: %v", ok, errs)
	}
}

// TestSharedVolumeAcrossEnvironments: a copy shares nothing with its original.
// Settings can't name a volume of another environment, and its data has the
// environment's id in its name.
func TestSharedVolumeAcrossEnvironments(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	mine := r.v.all()
	x := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(x, Done)
	rev, err := r.st.GetRevision(r.ctx, x.Into, 0)
	must(t, err)
	for id, y := range rev.Document.Resources {
		for _, v := range y.Volumes {
			key := deploy.VolumeKey(x.Into, v.Volume)
			if slices.Contains(mine, key) || r.v.read(key) != "one" {
				t.Fatalf("%s has the volume %s", id, key)
			}
		}
	}
	doc := r.doc()
	for id, y := range rev.Document.Resources { // a volume that is not in the settings can't be mounted by them
		if y.Kind == domain.KindVolume {
			doc.Resources[r.id["api"]].Volumes = []domain.VolumeAttachment{{Volume: id, MountPath: "/theirs"}}
		}
	}
	if doc.Validate() == nil {
		t.Fatal("settings may mount a volume of another environment")
	}
	r.same("the original", r.world(r.env.ID), wantNow)
}

// TestCopyStartsQuiet: what runs on a schedule, what was paused then and all
// workflows wait in a copy until somebody starts them.
func TestCopyStartsQuiet(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		x := r.add(doc, domain.KindCron, "nightly", "")
		x.Spec = json.RawMessage(`{"source":{"image":"nightly:1"},"config":{"cronSchedule":"0 3 * * *"}}`)
		x = r.add(doc, domain.KindFunction, "hourly", "")
		x.Spec = json.RawMessage(`{"source":{"image":"hourly:1"},"function":{"schedules":[{"cron":"0 * * * *"}]}}`)
		x = r.add(doc, domain.KindService, "flow", "")
		x.Spec = json.RawMessage(`{"source":{"image":"flow:1"},"config":{"workflows":true}}`)
	})
	r.deploy("nightly", "hourly", "flow")
	must(t, r.h.Stop(r.ctx, r.env.ID, r.id["web"], false))
	time.Sleep(3 * time.Millisecond)
	p := r.point()
	must(t, r.h.Start(r.ctx, r.env.ID, r.id["web"], r.paused1("web"), false))
	pl := r.plan(p.At, Everything)
	for _, name := range []string{"nightly", "hourly"} {
		if row := pl.row(name); row.InCopyRuns != "paused" || row.Starts != "running" {
			t.Fatalf("%+v", row)
		}
	}
	if n := len(pl.CopyNotes); n == 0 || pl.CopyNotes[n-1] != "Its workflows wait until you let them go on, so that nothing is done twice." {
		t.Fatalf("%q", pl.CopyNotes)
	}
	log := len(r.h.log)
	x := r.drive(r.start(p.At, ModeCopy, Everything).ID)
	r.is(x, Done)
	if first := r.h.log[log]; first != "hold "+x.Into || !slices.Contains(x.Notes, `Its workflows wait until you let them go on: kild workflows resume-environment --env "the copy"`) {
		t.Fatalf("it began with %q, notes %q", first, x.Notes)
	}
	got := r.world(x.Into)
	for _, w := range []string{"nightly: paused runs nightly:1", "hourly: paused runs hourly:1", "web: paused runs web:1", "flow: active runs flow:1", "db: active runs postgres:16.1 /pgdata=one"} {
		if !strings.Contains(got, w) {
			t.Fatalf("%q is not in the copy:\n%s", w, got)
		}
	}
	x = r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	if got := r.here(); !strings.Contains(got, "nightly: active") || !strings.Contains(got, "hourly: active") || !strings.Contains(got, "web: paused") { // in place it does what it did
		t.Fatal(got)
	}
	r.is(r.undo(x.ID), Undone)
	if got := r.here(); !strings.Contains(got, "web: active") {
		t.Fatal(got)
	}
}

func (r *rig) paused1(name string) string {
	r.t.Helper()
	l, err := r.st.ListDeployments(r.ctx, store.DeploymentFilter{EnvironmentID: r.env.ID, ResourceID: r.id[name], States: []domain.DeploymentState{domain.DeployPaused}}, store.Page{Limit: 1})
	must(r.t, err)
	return l.Items[0].ID
}

// TestCopyHoldsWorkflowsFirst: nothing starts in a copy while its workflows
// can't be told to wait. Once somebody let them go on, Kild does not stop them again.
func TestCopyHoldsWorkflowsFirst(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) {
		doc.Resources[r.id["api"]].Spec = json.RawMessage(`{"source":{"image":"api:1"},"config":{"workflows":true}}`)
	})
	r.deploy("api")
	p := r.point()
	r.h.flows = map[string]error{"hold": errors.New("the disk is full")}
	log, id := len(r.h.log), r.start(p.At, ModeCopy, Everything).ID
	for range 3 {
		must(t, r.m.pass(r.ctx))
		r.m.wg.Wait()
	}
	x, err := r.m.Get(r.ctx, id)
	must(t, err)
	r.is(x, Switching)
	if len(r.h.log) != log || !slices.Contains(x.Notes, "It waits: its workflows could not be paused, and must not run here by themselves. the disk is full.") {
		t.Fatalf("it did %q, notes %q", r.h.log[log:], x.Notes)
	}
	r.h.flows = nil
	stop, dead := r.stop, false
	r.m.crash = func(at string) error {
		if dead = dead || at == "deployed db"; dead {
			stop()
			return errCrash
		}
		return nil
	}
	r.drive(id)
	r.restart()
	r.is(r.drive(id), Done)
	if n := strings.Count(strings.Join(r.h.log, "\n"), "hold "); n != 1 || !dead {
		t.Fatalf("told to wait %d times", n)
	}
}

// TestWorkflowsPaused: the workflow runs wait before anything stops, and go on
// once all of it runs, however a run ends (drive looks at that every time). When
// it is not sure that they wait, nothing stops.
func TestWorkflowsPaused(t *testing.T) {
	t.Parallel()
	no := map[string]error{"pause": errors.New("An app has not taken its request")} //nolint:staticcheck // a sentence of the message
	r := newRig(t)
	r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "workflows", true) })
	r.deploy("api")
	p := history(r)
	r.h.active = map[string]int{r.id["api"]: 2, r.id["later"]: 1}
	pl := r.plan(p.At, Everything)
	if a, l := strings.Join(pl.row("api").Notes, "\n"), strings.Join(pl.row("later").Notes, "\n"); !strings.Contains(a, "Workflow runs in progress: 2. Going back in place, each waits meanwhile. The program of then is another one, or Kild can't tell, so each then stops and asks you, or moves to it (workflows.versions.on_gone).") ||
		!strings.Contains(l, "Workflow runs in progress: 1. Each waits for an undo") {
		t.Fatalf("api %q, later %q", a, l)
	}

	log := len(r.h.log)
	r.h.flows = no
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.problem(x.Error, "workflows_not_paused", "An app has not taken its request.", `kild workflows pause-environment --env "production"`)
	r.same("the environment", r.here(), wantNow)
	if did := r.h.log[log:]; !slices.Equal(did, []string{"resume"}) {
		t.Fatalf("it did %q", did)
	}

	r.h.flows, log = nil, len(r.h.log)
	x = r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	did := r.h.log[log:]
	if did[0] != "pause" || !strings.HasPrefix(did[1], "stop ") || did[len(did)-1] != "resume" || slices.Contains(did[:len(did)-1], "resume") {
		t.Fatalf("it did %q", did)
	}
	if first := slices.IndexFunc(did, func(s string) bool { return strings.HasPrefix(s, "start ") }); first < 0 || !slices.Contains(did[1:first], "pause") {
		t.Fatalf("the settings of then may be the first with workflows, and they would begin before all of it runs: %q", did)
	}

	r.h.flows = no // an undo by hand is given up, and can be tried again
	y := r.undo(x.ID)
	r.is(y, Done)
	r.problem(y.Error, "workflows_not_paused")
	r.same("the environment", r.here(), wantThen)
	r.h.flows = nil
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), wantNow)

	r.h.fails["db"] = "It did not answer in time."
	r.m.crash = func(at string) error { // the way back that nobody asked for does not wait for them
		if at == "applied" {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.h.flows = no
		}
		return nil
	}
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Failed)
	r.same("the environment", r.here(), wantNow)

}

// TestWhatRunsDo: what the plan says of the workflow runs in progress is what happens to them.
func TestWhatRunsDo(t *testing.T) {
	t.Parallel()
	const goes, asks = "each waits meanwhile and then goes on with the data of then.", "so each then stops and asks you"
	const again, turned = "each waits until the service runs again.", "each waits until you turn Workflows on in its settings and deploy it"
	set := func(name, key string, v any) func(r *rig) {
		return func(r *rig) { r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id[name]], key, v) }) }
	}
	all := func(list ...func(r *rig)) func(r *rig) {
		return func(r *rig) {
			for _, f := range list {
				f(r)
			}
		}
	}
	on, off, stays := set("api", "workflows", true), set("api", "workflows", nil), set("api", "timeTravel", Stays)
	up := func(r *rig) { r.deploy("api") }
	stopped := func(name string, forGood bool) func(r *rig) {
		return func(r *rig) { must(r.t, r.h.Stop(r.ctx, r.env.ID, r.id[name], forGood)) }
	}
	stop := func(forGood bool) func(r *rig) { return stopped("api", forGood) }
	image := func(name, image string) func(r *rig) { return func(r *rig) { r.version(name, image) } }
	same, tag, none := image("api", "api:3@sha256:aa"), image("api", "api:3"), func(*rig) {}
	// web has no volume, so its version of now stays beside the one of then, for its runs (D434).
	web, onWeb, upWeb := image("web", "web:1"), set("web", "workflows", true), func(r *rig) { r.deploy("web") }
	other := all(image("web", "web:2"), onWeb, upWeb)
	for name, c := range map[string]struct {
		what      string
		then, now func(r *rig) // before the moment, and after it
		says, of  string       // of "": api
	}{
		"it ran with them":                        {Everything, all(same, on, up), none, goes, ""},
		"another program":                         {Everything, all(same, on, up), all(image("api", "api:4@sha256:bb"), on, up), asks, ""},
		"nobody knows which program":              {Everything, all(tag, on, up), none, asks, ""},
		"stopped then":                            {Everything, all(same, on, stop(true)), up, again, ""},
		"paused then":                             {Everything, all(same, on, up, stop(false)), up, again, ""},
		"off then":                                {Everything, all(same, up), all(on, up), turned, ""},
		"stopped and off then":                    {Everything, all(same, stop(true)), all(on, up), turned, ""},
		"only the data":                           {OnlyData, all(same, on, up), none, goes, ""},
		"only the data, another program then":     {OnlyData, all(same, on, up), all(image("api", "api:4@sha256:bb"), on, up), goes, ""},
		"only the data, nobody knows":             {OnlyData, all(tag, on, up), none, asks, ""},
		"only the data, and it has none":          {OnlyData, all(web, onWeb, upWeb), none, goes, "web"},
		"only the data, paused now":               {OnlyData, all(same, on, up), stop(false), again, ""},
		"only the data, off now":                  {OnlyData, all(same, on, up), all(off, up), turned, ""},
		"only the data, off and not deployed":     {OnlyData, all(same, on, up), off, turned, ""},
		"only the data, on and not deployed":      {OnlyData, all(same, up), on, goes, ""},
		"it stays":                                {Everything, all(tag, on, stays, up), none, goes, ""},
		"it stays, paused now":                    {Everything, all(same, on, stays, up), stop(false), again, ""},
		"it stays, stopped now":                   {Everything, all(same, on, stays, up), stop(true), again, ""},
		"it stays, off now":                       {Everything, all(same, on, stays, up), all(off, up), turned, ""},
		"it stays as it runs, whatever is staged": {Everything, all(same, on, stays, up), off, goes, ""},
		"kept, another program":                   {Everything, all(web, onWeb, upWeb), other, goes, "web"},
		"kept, nobody knows which program":        {Everything, all(web, onWeb, upWeb), none, goes, "web"},
		"kept, off then":                          {Everything, all(web, upWeb), other, goes, "web"},
		"kept, stopped then":                      {Everything, all(web, onWeb, stopped("web", true)), other, again, "web"},
		"kept, paused then":                       {Everything, all(web, onWeb, upWeb, stopped("web", false)), other, again, "web"},
		"kept, stopped and off then":              {Everything, all(web, stopped("web", true)), other, again, "web"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			c.then(r)
			p := r.point()
			c.now(r)
			who := cmp.Or(c.of, "api")
			has := func() *domain.Deployment { // it runs or is paused
				l, err := r.st.ListDeployments(r.ctx, store.DeploymentFilter{EnvironmentID: r.env.ID, ResourceID: r.id[who], Unfinished: true}, store.Page{Limit: 2})
				must(t, err)
				return append(l.Items, nil)[0]
			}
			was := has() // the runs began in it
			r.h.active = map[string]int{r.id[who]: 2}
			row := r.plan(p.At, c.what).row(who)
			r.is(r.drive(r.start(p.At, ModeBack, c.what).ID), Done)

			// The engine asks for what serves, whether that has Workflows on, and whether it is the same program. When the
			// version they began in is kept, only whether something serves.
			d, happens, kept := has(), goes, false
			if was != nil {
				snap := deploy.ReadSnapshot(was)
				kept = deploy.KeepsRuns(&snap)
			}
			serves := d != nil && d.State != domain.DeployPaused
			if d != nil && !serves {
				must(t, r.h.Start(r.ctx, r.env.ID, r.id[who], d.ID, false))
			} else if d == nil {
				r.deploy(who)
			}
			switch d = has(); {
			case !kept && !flows(deploy.ReadSnapshot(d).Resource):
				happens = turned
			case !serves:
				happens = again
			case !kept && d.ID != was.ID && !deploy.SameCode(was, d):
				happens = asks
			}
			if says := strings.Join(row.Notes, "\n"); happens != c.says || !strings.Contains(says, "Workflow runs in progress: 2. Going back in place, ") || !strings.Contains(says, c.says) {
				t.Fatalf("it %s and starts %q. The plan says: %s\nWhat happens: %s, want %s", row.Does, row.Starts, says, happens, c.says)
			}
		})
	}
}

// TestRunsOfWhatIsLeftOut: an earlier run removed a service, so its workflow runs
// wait for that undo. Going back with only the data does not bring it back.
func TestRunsOfWhatIsLeftOut(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	q := r.point() // later is there
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Done)
	r.h.active = map[string]int{r.id["later"]: 1}
	if row := r.plan(q.At, OnlyData).row("later"); row.Does != DoesLeave || !strings.Contains(strings.Join(row.Notes, "\n"), "Workflow runs in progress: 1. Each waits for an undo") {
		t.Fatalf("it %s: %q", row.Does, row.Notes)
	}
}

// TestResumeWaits: a run whose workflows could not go on tries again. The next one
// says that it switches before it has the environment for itself, and pauses them
// after that: nothing may let them go on in between. An undo somebody wants
// meanwhile begins at once.
func TestResumeWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	held := func() *Run {
		t.Helper()
		r.h.flows = map[string]error{"resume": errors.New("the disk is full")}
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		r.h.flows = nil
		return x
	}
	resumed := func(log int) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Contains(r.h.log[log:], "resume")
	}
	x, log := held(), len(r.h.log)
	give, err := r.m.claim(r.ctx, r.env.ID)
	must(t, err)
	r.m.drive(r.ctx, x.ID)
	time.Sleep(100 * time.Millisecond)
	if resumed(log) {
		t.Fatal("the workflows go on while another run has the environment")
	}
	give()
	if r.m.wg.Wait(); !resumed(log) {
		t.Fatal("they never go on")
	}

	x = held()
	give, err = r.m.claim(r.ctx, r.env.ID)
	must(t, err)
	r.m.drive(r.ctx, x.ID)
	time.Sleep(100 * time.Millisecond)
	_, err = r.m.Undo(r.ctx, x.ID, "usr_test", nil)
	must(t, err)
	<-r.m.wake // the loop looks at once, and somebody works on it already
	r.m.drive(r.ctx, x.ID)
	give()
	r.m.wg.Wait()
	select {
	case <-r.m.wake:
	default:
		t.Fatal("nobody goes on with the undo before the next look (timetravel.check_interval)")
	}
	r.is(r.drive(x.ID), Undone)
}

// TestWorkflowsStayPaused: at its end a run can't tell the workflows to go on.
// That is no reason to go back. It says so and tries again, but not while another
// run has them wait. One that prepares, for hours perhaps, does not yet.
func TestWorkflowsStayPaused(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	full := errors.New("the disk is full")
	r.h.flows = map[string]error{"pause": full, "resume": full}
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Failed)
	r.drive(x.ID) // what it made is deleted by now
	noted := func(id string, want bool) {
		t.Helper()
		x, err := r.m.Get(r.ctx, id)
		must(t, err)
		if want != slices.Contains(x.Notes, "Its workflows stay paused: the disk is full. Kild tries again. To let them go on now: kild workflows resume-environment --force --env \"production\"") {
			t.Fatalf("notes %q", x.Notes)
		}
	}
	noted(x.ID, true)
	r.h.flows = nil
	r.drive(x.ID)
	noted(x.ID, false)

	r.h.flows = map[string]error{"resume": full}
	x = r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	noted(x.ID, true)
	r.h.flows = nil
	next, log := r.start(p.At, ModeBack, Everything), len(r.h.log)
	cur, err := get[run](r.ctx, r.st, KindRun, x.ID)
	must(t, err)
	for _, state := range []string{Switching, Preparing} {
		_, err := r.m.change(r.ctx, next.ID, func(_ store.Tx, r *run) error { r.State = state; return nil })
		must(t, err)
		must(t, r.m.letGo(r.ctx, cur))
		if on := slices.Contains(r.h.log[log:], "resume"); on != (state == Preparing) {
			t.Fatalf("they go on while another run is %s: %v", state, on)
		}
	}
	noted(x.ID, false)
	r.is(r.drive(next.ID), Done)
}

// ---- the undo ----

func TestUndoAfterDeploy(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	r.image("api", "api:9")
	later := r.id["later"]
	r.edit(func(doc *domain.Document) {
		r.add(doc, domain.KindService, "newest", "newest:1", "own")
		r.add(doc, domain.KindBucket, "uploads", "")
		doc.Resources[later] = &domain.Resource{Kind: domain.KindService, Name: "later", Icon: domain.Icon{Kind: domain.IconLucide, Value: "box"}, Spec: json.RawMessage(`{"source":{"image":"later:2"}}`)}
	})
	r.deploy("newest")
	n, err := r.m.Newer(r.ctx, x.ID)
	must(t, err)
	if n.Revisions != 2 || !slices.Equal(n.Resources, []string{"api", "later"}) || !slices.Equal(n.Added, []string{"newest"}) { // later was there before, and is again as it was
		t.Fatalf("%+v", n)
	}
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), strings.Replace(wantNow, "/junk=three", "/junk=three\nuploads: bucket", 1)) // buckets stay as they are
	if !slices.ContainsFunc(r.beside(), func(name string) bool { return strings.HasPrefix(name, "own (from ") }) {
		t.Fatalf("the volume of what was added since: %q", r.beside())
	}
}

func TestUndoGone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	log := len(r.h.log)
	r.v.mu.Lock()
	delete(r.v.vols, deploy.VolumeKey(r.env.ID, r.id["files"])) // somebody deleted it on the machine
	r.v.mu.Unlock()
	r.problem(second(r.m.Undo(r.ctx, x.ID, "", nil)), "undo_gone", "files")
	r.same("the environment", r.here(), wantThen)
	if len(r.h.log) != log {
		t.Fatalf("it stopped something: %q", r.h.log[log:])
	}
}

// TestUndoAfterRestartInSwitch: the server dies in the middle of the switch, goes on with it, and it can be undone.
func TestUndoAfterRestartInSwitch(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"applied", "deployed db", "started api"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := history(r)
			dead := false
			stop := r.stop
			r.m.crash = func(at string) error {
				if dead = dead || at == step; dead {
					stop()
					return errCrash
				}
				return nil
			}
			id := r.start(p.At, ModeBack, Everything).ID
			if x := r.drive(id); x.State != Switching || !dead {
				t.Fatalf("it is %s", x.State)
			}
			r.restart()
			r.is(r.drive(id), Done)
			r.same("after going back", r.here(), wantThen)
			r.is(r.undo(id), Undone)
			r.same("after the undo", r.here(), wantNow)
		})
	}
}

// TestNewestUndoFirst: two runs, one after the other. Only the newer one can be undone, and then the older one.
func TestNewestUndoFirst(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	a := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(a, Done)
	r.write("four")
	r.set("timetravel.undo.keep", int64(24*3600*1000)) // a shorter one for the newer run would end the older one's too
	b := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(b, Done)
	if b.UndoUntil.Before(*a.UndoUntil) {
		t.Fatalf("the newer one can be undone until %s, the older one until %s", b.UndoUntil, a.UndoUntil)
	}
	r.same("went back twice", r.here(), wantThen)
	r.problem(second(r.m.Undo(r.ctx, a.ID, "", nil)), "undo_newer_first", b.ID)
	r.is(r.undo(b.ID), Undone)
	r.same("the newer one undone", r.here(), strings.ReplaceAll(wantThen, "one", "four"))
	r.is(r.undo(a.ID), Undone)
	r.same("both undone", r.here(), wantNow)
}

// ---- what may be deleted ----

func TestNothingNeededIsDeleted(t *testing.T) {
	t.Parallel()
	const week = 8 * 24 * time.Hour
	files := func(r *rig) string { return deploy.VolumeKey(r.env.ID, r.id["files"]) }
	went := func(t *testing.T) (*rig, *Point, *Run) {
		r := newRig(t)
		p := history(r)
		r.v.breaks("group", errors.New("no point before the switch")) // its snapshots would keep every volume
		r.v.breaks("snapshot", errors.New("no point before the switch"))
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		r.v.breaks("group", nil)
		r.v.breaks("snapshot", nil)
		must(t, second(r.m.Mark(r.ctx, r.env.ID, p.ID, nil, new(true))))
		return r, p, x
	}
	t.Run("a snapshot", func(t *testing.T) {
		t.Parallel()
		r, _, x := went(t)
		r.v.snaps["mine"] = &snap{vol: files(r), data: "three"}
		r.over(x.ID, week)
		r.drive(x.ID)
		if !slices.Contains(r.v.all(), files(r)) {
			t.Fatal("the volume went with somebody's snapshot of it")
		}
		delete(r.v.snaps, "mine")
		for id, s := range r.v.snaps { // the point's own, of the volumes from before
			if s.vol == files(r) {
				delete(r.v.snaps, id)
			}
		}
		r.drive(x.ID)
		if slices.Contains(r.v.all(), files(r)) {
			t.Fatal("it stays although nothing needs it")
		}
	})
	t.Run("a snapshot nobody lists", func(t *testing.T) { // somebody took it with the file system's own tools, and only the driver sees it
		t.Parallel()
		r, p, x := went(t)
		must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
		r.v.hidden = files(r)
		r.over(x.ID, week)
		r.drive(x.ID)
		if l := r.v.all(); !slices.Contains(l, files(r)) || slices.Contains(l, deploy.VolumeKey(r.env.ID, r.id["pgdata"])) {
			t.Fatalf("%q are left: that one stays, and the others go all the same", l)
		}
		r.v.hidden = ""
		r.drive(x.ID)
		if slices.Contains(r.v.all(), files(r)) {
			t.Fatal("it stays although nothing needs it")
		}
	})
	t.Run("a kept point", func(t *testing.T) {
		t.Parallel()
		r, p, x := went(t)
		r.over(x.ID, 400*24*time.Hour)
		r.drive(x.ID)
		r.drive(x.ID)
		if y, err := r.m.Point(r.ctx, r.st, r.env.ID, p.ID); err != nil || y.State != PointDone {
			t.Fatalf("%+v, %v", y, err)
		}
		r.write("later")
		z := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(z, Done)
		r.same("a year later", r.here(), wantThen)
	})
	t.Run("another run", func(t *testing.T) {
		t.Parallel()
		r, p, x := went(t)
		must(t, r.cfg.Set(environment(r), "timetravel.undo.keep", int64(30*24*3600*1000), ""))
		r.ahead.Store(int64(6 * 24 * time.Hour))
		y := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(y, Done)
		r.over(x.ID, week) // the first one's window is over, the second one's is not
		r.drive(x.ID)
		if !slices.Contains(r.v.all(), files(r)) {
			t.Fatal("a volume was deleted while a later run can still be undone")
		}
		r.is(r.undo(y.ID), Undone)
		r.same("after the undo", r.here(), wantThen)
	})
	t.Run("a point that an open run copies from", func(t *testing.T) {
		t.Parallel()
		r, p, _ := went(t)
		z, err := r.m.Start(r.ctx, Request{Ask: Ask{EnvironmentID: r.env.ID, At: p.At, What: Everything}, Mode: ModeBack, Token: r.plan(p.At, Everything).Token})
		must(t, err)
		r.problem(r.m.DeletePoint(r.ctx, r.env.ID, p.ID), "point_in_use")
		must(t, second(r.m.Abort(r.ctx, z.ID, nil)))
		must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
	})
	t.Run("somebody attached it", func(t *testing.T) {
		t.Parallel()
		r, _, x := went(t)
		r.edit(func(doc *domain.Document) {
			r.add(doc, domain.KindService, "rescue", "rescue:1").Volumes = []domain.VolumeAttachment{{Volume: r.id["files"], MountPath: "/rescue"}}
		})
		r.deploy("rescue")
		r.write("rescued")
		r.over(x.ID, week)
		for id, s := range r.v.snaps {
			if s.vol == files(r) {
				delete(r.v.snaps, id)
			}
		}
		r.drive(x.ID)
		r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["rescue"]) })
		r.drive(x.ID)
		if r.v.read(files(r)) != "rescued" {
			t.Fatal("a volume somebody used again was deleted")
		}
	})
	t.Run("somebody deployed on it for a while", func(t *testing.T) {
		t.Parallel()
		r, _, x := went(t)
		r.edit(func(doc *domain.Document) {
			r.add(doc, domain.KindService, "rescue", "rescue:1").Volumes = []domain.VolumeAttachment{{Volume: r.id["files"], MountPath: "/rescue"}}
		})
		r.deploy("rescue")
		r.write("rescued")
		r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["rescue"]) }) // before the window is over: nothing mounts it then
		r.over(x.ID, week)
		for id, s := range r.v.snaps {
			if s.vol == files(r) {
				delete(r.v.snaps, id)
			}
		}
		r.drive(x.ID)
		if r.v.read(files(r)) != "rescued" {
			t.Fatal("a volume somebody wrote to since was deleted")
		}
	})
	t.Run("the driver does not answer", func(t *testing.T) {
		t.Parallel()
		r, _, x := went(t)
		r.over(x.ID, week)
		r.v.breaks("list snapshots", errors.New("timeout"))
		r.drive(x.ID)
		if !slices.Contains(r.v.all(), files(r)) || len(r.beside()) != 3 {
			t.Fatal("it was deleted although nobody could say whether it has snapshots")
		}
	})
	t.Run("the key-value store of a deleted resource", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		p := r.point()
		r.edit(func(doc *domain.Document) { r.add(doc, domain.KindKV, "sessions", "") })
		r.kv.start(r.id["sessions"])
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		if held, err := r.m.Holds(r.ctx, r.env.ID, r.id["sessions"]); err != nil || held == "" {
			t.Fatalf("its keys may be erased although the undo brings it back: %v", err)
		}
		r.over(x.ID, week)
		if held, err := r.m.Holds(r.ctx, r.env.ID, r.id["sessions"]); err != nil || held != "" {
			t.Fatalf("held for ever: %v", err)
		}
	})
}

// TestLeftBehind: what a service has outside of its volumes stays when going
// back removes it, because an undo brings it back. It goes with the volumes.
func TestLeftBehind(t *testing.T) {
	t.Parallel()
	for _, undone := range []bool{false, true} {
		r := newRig(t)
		p := history(r) // later was made since then, and web was deleted. The point stays, and with it the volumes from before.
		x := r.drive(r.start(p.At, ModeBack, Everything).ID)
		r.is(x, Done)
		for _, env := range []string{r.env.ID, ""} {
			if held, err := r.m.Holds(r.ctx, env, r.id["later"]); err != nil || held != r.env.ID {
				t.Fatalf("an undo brings it back to %q, %v", held, err)
			}
			if held, err := r.m.Holds(r.ctx, env, r.id["junk?"]); err != nil || held != "" {
				t.Fatalf("an undo brings back what was never there: %q, %v", held, err)
			}
		}
		if undone {
			r.is(r.undo(x.ID), Undone)
		}
		r.h.stays = errors.New("the disk is full")
		r.week(x.ID)
		cur, err := get[run](r.ctx, r.st, KindRun, x.ID)
		must(t, err)
		if cur.Work.Clean != undone || len(r.h.forgot) != 0 {
			t.Fatalf("undone %t: clean %t, gone %q", undone, cur.Work.Clean, r.h.forgot)
		}
		r.h.stays = nil
		r.drive(x.ID)
		r.drive(x.ID) // once is enough
		if held, err := r.m.Holds(r.ctx, "", r.id["later"]); err != nil || held != "" {
			t.Fatalf("still held for %q, %v", held, err)
		}
		if held, err := r.m.Holds(r.ctx, r.env.ID, r.id["later"]); err != nil || (held != "") != undone { // it is there again, so news that it was deleted is late
			t.Fatalf("undone %t: held for %q, %v", undone, held, err)
		}
		if !undone && !slices.Equal(r.h.forgot, []string{"later"}) || undone && len(r.h.forgot) != 0 {
			t.Fatalf("undone %t: gone %q", undone, r.h.forgot)
		}
	}
	r := newRig(t)
	p := history(r)
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Done)
	must(t, r.st.DeleteEnvironment(r.ctx, r.env.ID))
	for _, env := range []string{r.env.ID, ""} {
		if held, err := r.m.Holds(r.ctx, env, r.id["later"]); err != nil || held != "" {
			t.Fatalf("its environment is gone, and it is held for %q, %v", held, err)
		}
	}
}

// TestClockAheadForOneLook: the server's clock is a week ahead when it looks,
// and right again later. Nothing is deleted, and the undo works.
func TestClockAheadForOneLook(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := history(r)
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	there := r.left()
	look := func(after time.Duration) {
		t.Helper()
		r.ahead.Store(int64(after))
		r.drive(x.ID)
		r.drive(x.ID)
		r.same("the volumes and stores", r.left(), there)
	}
	const week = 8 * 24 * time.Hour
	look(week)
	look(0) // and that one is forgotten
	look(week + 2*time.Hour)
	look(week + 150*time.Minute)
	look(0)
	r.is(r.undo(x.ID), Undone)
	r.same("after the undo", r.here(), wantNow)
}

// TestSchedulesGoAlong: a backup schedule is set for a volume. The one that takes
// its place gets it too, and the old one keeps its own for the undo.
func TestSchedulesGoAlong(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	files := func() string { return r.doc().Resources[r.id["api"]].Volumes[0].Volume }
	set := func(id, schedule string) {
		must(t, r.st.PutBackupPolicy(r.ctx, &store.BackupPolicy{EnvironmentID: r.env.ID, ResourceID: id, Enabled: true, Schedule: schedule, Method: "auto"}))
	}
	want := func(when, id, schedule string) {
		t.Helper()
		if p, err := r.st.GetBackupPolicy(r.ctx, r.env.ID, id); err != nil || p.Schedule != schedule || !p.Enabled {
			t.Fatalf("%s: %+v, %v, want %q", when, p, err, schedule)
		}
	}
	set(files(), "0 1 * * *")
	p := history(r)
	first := files()
	set(first, "0 2 * * *")
	for _, what := range []string{Everything, OnlyData} {
		x := r.drive(r.start(p.At, ModeBack, what).ID)
		r.is(x, Done)
		if files() == first {
			t.Fatal("it has the volume from before")
		}
		want("after going back", files(), "0 2 * * *")
		set(files(), "0 3 * * *")
		want("the one from before", first, "0 2 * * *")
		r.is(r.undo(x.ID), Undone)
		if files() != first {
			t.Fatal("the undo has another volume")
		}
		want("after the undo", first, "0 2 * * *")
	}
}

// TestOldDeployment: a deployment from before the switch has the data that is out of use, so nobody rolls back to it.
func TestOldDeployment(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	first := r.active(r.env.ID, r.id["web"])
	p := history(r)
	before := r.active(r.env.ID, r.id["api"])
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, before))
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	mine := r.active(r.env.ID, r.id["api"])
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, before), "other_data", "files", "kild environment travel undo "+x.ID)
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, mine))
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, first)) // it has no data

	// Somebody looks into the old one, in the same service: the data of now is where it was.
	now := r.doc().Resources[r.id["api"]].Volumes[0]
	r.attach("api", r.id["files"], "/old")
	r.deploy("api")
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, before), "other_data", "had at /files.")
	// With another path, or places that were exchanged, a deployment from before that has the same data.
	more := r.extra("more")
	r.mounts("api", "/data", now.Volume, "/more", more)
	both := r.active(r.env.ID, r.id["api"])
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, mine))
	r.mounts("api", "/more", now.Volume, "/data", more)
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, both))
	// Another one is in its place by hand since both: that is a setting, and a rollback takes it back.
	r.mounts("api", "/files", more, "/data", now.Volume)
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, mine))
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, before), "other_data")
	r.mounts("api", "/else", now.Volume, "/old", r.id["files"]) // nothing is where before had its data
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, before), "other_data", "had at /files.")
	r.mounts("api", "/else", r.id["files"]) // by hand, and all it has
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, before))
	r.is(r.undo(x.ID), Undone)
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, before))
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, mine), "other_data", "deploy its commit or image")

	// Its volume was taken off by hand, so the next run does not put it aside. The data of now is on another one all the same.
	r.detach("api")
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Done)
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, before), "other_data", "had at /files.")

	// Its volume was attached by hand, and the run put it aside: it is the one with that data, and Kild deletes it.
	r.mounts("api", "/files", r.extra("backup"))
	by := r.active(r.env.ID, r.id["api"])
	r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Done)
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, by), "other_data", "is out of use")

	// One that lay there unused before, and does again: the data of now is on another one.
	spare := r.extra("spare")
	y := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(y, Done)
	r.mounts("api", "/files", spare)
	by = r.active(r.env.ID, r.id["api"])
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, by))
	r.is(r.undo(y.ID), Undone)
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, by), "other_data", "had at /files.")

	// Where the service has nothing again: what the run made is out of use, and what somebody added since then is theirs.
	r.detach("api")
	z := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(z, Done)
	made := r.active(r.env.ID, r.id["api"])
	r.mounts("api", "/files", r.extra("added"))
	by = r.active(r.env.ID, r.id["api"])
	r.is(r.undo(z.ID), Undone)
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, made), "other_data", "is out of use")
	must(t, r.m.OldDeployment(r.ctx, r.m.Store, by))

	// A run went back to when the service had nothing, and put that one aside.
	none := r.point()
	r.mounts("api", "/files", r.extra("last"))
	by = r.active(r.env.ID, r.id["api"])
	r.is(r.drive(r.start(none.At, ModeBack, Everything).ID), Done)
	r.problem(r.m.OldDeployment(r.ctx, r.m.Store, by), "other_data", "is out of use")
}

// TestOldDeploymentUnused: a run took a volume off, so nobody rolls back to it, also
// while somebody looks into it. One that a run found unused and left alone is
// as good as before, and so is one that is at another path since.
func TestOldDeploymentUnused(t *testing.T) {
	t.Parallel()
	for _, who := range []string{"api", "web"} {
		t.Run(who+" looks into it", func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			v := r.extra("spare")
			x := r.back(r.point())
			r.mounts("api", "/files", v)
			by := r.active(r.env.ID, r.id["api"])
			r.is(r.undo(x), Undone)
			r.attach(who, v, "/old")
			r.deploy(who)
			r.problem(r.m.OldDeployment(r.ctx, r.m.Store, by), "other_data", "had at /files.")
		})
	}
	for _, name := range []string{"undone", "stays"} { // what another run after that leaves as it is
		t.Run("looked into, and another run, "+name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p, v := r.point(), r.extra("backup")
			r.mounts("api", "/files", v)
			by := r.active(r.env.ID, r.id["api"])
			r.back(p)
			r.attach("api", v, "/old")
			if name == "stays" {
				r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
			}
			r.deploy("api")
			x := r.back(r.point())
			if name == "undone" {
				r.is(r.undo(x), Undone)
			}
			r.problem(r.m.OldDeployment(r.ctx, r.m.Store, by), "other_data")
		})
	}
	for _, name := range []string{"plain", "stays"} {
		t.Run("exchanged before, "+name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			if name == "stays" {
				r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
				r.deploy("api")
			}
			first := r.active(r.env.ID, r.id["api"])
			if name == "stays" { // one before that left it in use
				r.back(r.point())
			}
			r.mounts("api", "/files", r.extra("backup"))
			x := r.back(r.point())
			must(t, r.m.OldDeployment(r.ctx, r.m.Store, first))
			r.is(r.undo(x), Undone)
			must(t, r.m.OldDeployment(r.ctx, r.m.Store, first))
		})
	}
	t.Run("moved before, and it stays", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		first := r.active(r.env.ID, r.id["api"])
		r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
		r.mounts("api", "/else", r.id["files"], "/more", r.extra("more"))
		r.back(r.point())
		must(t, r.m.OldDeployment(r.ctx, r.m.Store, first))
	})
	t.Run("moved before, and two undone", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		first := r.active(r.env.ID, r.id["api"])
		r.mounts("api", "/else", r.id["files"], "/more", r.extra("more"))
		p := r.point()
		x := r.back(p)
		y := r.back(p)
		r.is(r.undo(y), Undone)
		r.is(r.undo(x), Undone)
		must(t, r.m.OldDeployment(r.ctx, r.m.Store, first))
	})
}
