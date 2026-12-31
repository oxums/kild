package timetravel

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Older settings on the data of today, whatever people did with the volumes in
// between. TestRestored has the rules, these have the runs that write down what
// took the place of what.

// later is the settings of a day as the API gives them today, and what gets another volume.
func (r *rig) later(day int64) (*domain.Document, []string) {
	r.t.Helper()
	rev, err := r.st.GetRevision(r.ctx, r.env.ID, day)
	must(r.t, err)
	doc, swapped, err := Restore(r.ctx, r.st, r.env.ID, rev, r.doc())
	must(r.t, err)
	must(r.t, doc.Validate())
	return doc, swapped
}

// restore is somebody who restores the settings of a day, and deploys them.
func (r *rig) restore(day int64) {
	r.t.Helper()
	next, _ := r.later(day)
	r.edit(func(doc *domain.Document) { *doc = *next.Clone() })
	for _, n := range []string{"api", "db", "web"} {
		must(r.t, r.h.Stop(r.ctx, r.env.ID, r.id[n], true))
	}
	for _, n := range []string{"db", "api", "web"} {
		if next.Resources[r.id[n]] != nil {
			r.deploy(n)
		}
	}
}

func (r *rig) read(volume string) string { return r.v.read(deploy.VolumeKey(r.env.ID, volume)) }

// volume is what a service has at a path today.
func (r *rig) volume(service, path string) string {
	r.t.Helper()
	return at(r.doc().Resources[r.id[service]], path)
}

func (r *rig) attach(service, volume, path string) {
	r.t.Helper()
	r.edit(func(doc *domain.Document) {
		x := doc.Resources[r.id[service]]
		x.Volumes = append(x.Volumes, domain.VolumeAttachment{Volume: volume, MountPath: path})
	})
}

// mounts gives a service exactly these (a path, its volume, …), and deploys it.
func (r *rig) mounts(service string, list ...string) {
	r.t.Helper()
	r.edit(func(doc *domain.Document) {
		x := doc.Resources[r.id[service]]
		x.Volumes = nil
		for l := range slices.Chunk(list, 2) {
			x.Volumes = append(x.Volumes, domain.VolumeAttachment{MountPath: l[0], Volume: l[1]})
		}
	})
	r.deploy(service)
}

// extra is a volume of its own, as somebody makes it from a backup.
func (r *rig) extra(name string) string {
	r.t.Helper()
	r.edit(func(doc *domain.Document) {
		r.add(doc, domain.KindService, "helper", "", name)
		delete(doc.Resources, r.id["helper"])
	})
	return r.id[name]
}

// detach takes the volumes of a service off. They stay in the project.
func (r *rig) detach(service string) { r.t.Helper(); r.mounts(service) }

func (r *rig) remove(service string) {
	r.t.Helper()
	r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id[service]) })
}

// forgets deletes every point that somebody took, and lets every undo end.
func (r *rig) forgets() {
	r.t.Helper()
	for _, p := range r.points() {
		if p.Run == "" {
			must(r.t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
		}
	}
	r.weeks()
}

// weeks is the end of every undo there is.
func (r *rig) weeks() {
	r.t.Helper()
	runs, err := all[run](r.ctx, r.st, KindRun, r.env.ID)
	must(r.t, err)
	slices.SortFunc(runs, func(a, b *run) int { return b.CreatedAt.Compare(a.CreatedAt) })
	for _, x := range runs {
		r.week(x.ID)
	}
}

func (r *rig) back(p *Point) string {
	r.t.Helper()
	x := r.drive(r.start(p.At, ModeBack, Everything).ID)
	r.is(x, Done)
	return x.ID
}

// TestRestoredLater: after going back, or its undo, somebody looks into a volume
// that is out of use, takes one off, or goes back again. The settings of before
// and of between have the data of today, also when the service is deleted, and
// when the volumes that are out of use are.
func TestRestoredLater(t *testing.T) {
	t.Parallel()
	files := func(r *rig) string { return r.volume("api", "/files") }
	for name, do := range map[string]func(r *rig, p *Point) (days []int64){
		"looks into the one from before": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.write("today")
			r.attach("api", r.id["files"], "/old")
			return []int64{day}
		},
		"undone, and looks into the one of between": func(r *rig, p *Point) []int64 {
			x := r.back(p)
			r.write("between")
			between, v := r.head(), files(r)
			r.is(r.undo(x), Undone)
			r.write("today")
			r.attach("api", v, "/between")
			return []int64{between}
		},
		"twice, and looks into the one of between": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.write("between")
			between, v := r.head(), files(r)
			r.back(p)
			r.write("today")
			r.attach("api", v, "/old")
			return []int64{day, between}
		},
		"twice, and both undone": func(r *rig, p *Point) []int64 {
			day := r.head()
			x := r.back(p)
			r.write("first")
			first := r.head()
			y := r.back(p)
			r.write("second")
			second := r.head()
			r.is(r.undo(y), Undone)
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{day, first, second}
		},
		"undone, after another one that failed": func(r *rig, p *Point) []int64 {
			x := r.back(p)
			r.write("between")
			between := r.head()
			r.remove("web") // so the next one has to start it
			r.h.fails["web"] = "It crashed."
			r.is(r.drive(r.start(p.At, ModeBack, Everything).ID), Failed)
			delete(r.h.fails, "web")
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{between}
		},
		"its volume was taken off before, and it is undone": func(r *rig, p *Point) []int64 {
			r.write("today")
			day := r.head()
			r.detach("api")
			x := r.back(p)
			r.write("between")
			between := r.head()
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{day, between}
		},
		"the same, and it stays as it is since": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.detach("api")
			x := r.back(p)
			r.write("today")
			between := r.head()
			r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{day, between}
		},
		"its volume was taken off between two": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.write("between")
			between := r.head()
			r.detach("api")
			r.back(p)
			r.write("today")
			return []int64{day, between}
		},
		"the same, and the second is undone": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.write("today")
			between := r.head()
			r.detach("api")
			x := r.back(p)
			r.write("second")
			second := r.head()
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{day, between, second}
		},
		"looks into it, and goes back again": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			between := r.head()
			r.mounts("api", "/files", files(r), "/old", r.id["files"])
			looks := r.head()
			r.back(r.point())
			r.write("today")
			return []int64{day, between, looks}
		},
		"the same, with the new one at another path": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.mounts("api", "/data", files(r), "/old", r.id["files"])
			r.back(r.point())
			r.write("today")
			return []int64{day}
		},
		"looks into it at a point, undone, and back to that point": func(r *rig, p *Point) []int64 {
			day := r.head()
			x := r.back(p)
			r.mounts("api", "/files", files(r), "/old", r.id["files"])
			looks, q := r.head(), r.point()
			r.is(r.undo(x), Undone)
			r.back(q)
			r.write("today")
			return []int64{day, looks}
		},
		"nothing used it on a day, and somebody restores that": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.detach("api")
			off := r.head()
			r.back(p)
			between := r.head()
			r.write("today")
			r.restore(off)
			return []int64{day, between}
		},
		"to when nothing used it, which was before another run": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.detach("api")
			off := r.point()
			r.mounts("api", "/files", r.id["files"])
			r.write("today")
			r.back(p)
			between := r.head()
			r.write("between")
			r.back(off) // it is in the project again, with what is in it
			r.write("today")
			return []int64{day, between}
		},
		"the same, and the settings of that moment had it again": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.detach("api")
			r.attach("api", r.id["files"], "/files")
			off := r.point() // it runs without it
			r.deploy("api")
			r.write("today")
			r.back(p)
			between := r.head()
			r.write("between")
			r.back(off)
			r.write("today")
			return []int64{day, between}
		},
		"the one from before by hand in its place": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.mounts("api", "/files", r.id["files"])
			r.write("today")
			return []int64{day}
		},
		"the same, and taken off": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.mounts("api", "/files", r.id["files"])
			r.write("today")
			r.detach("api")
			return []int64{day}
		},
		"the same, and at another path": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.write("between")
			r.mounts("api", "/files", r.id["files"])
			r.mounts("api", "/data", r.id["files"])
			r.write("today")
			return []int64{day}
		},
		"undone, and the one of between by hand, at another path": func(r *rig, p *Point) []int64 {
			x := r.back(p)
			between, v := r.head(), files(r)
			r.is(r.undo(x), Undone)
			r.mounts("api", "/files", v)
			r.mounts("api", "/data", v)
			r.write("today")
			return []int64{between}
		},
		"a backup in its place before that, and the new one at another path": func(r *rig, _ *Point) []int64 {
			r.mounts("api", "/files", r.extra("backup"))
			day := r.head()
			r.back(r.point())
			r.mounts("api", "/data", files(r))
			r.write("today")
			return []int64{day}
		},
		"looks into the one from before, stays as it is, and undone": func(r *rig, p *Point) []int64 {
			day := r.head()
			x := r.back(p)
			r.mounts("api", "/files", files(r), "/old", r.id["files"])
			r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{day}
		},
		"deleted, and a run that brought it back is undone": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.write("today")
			r.remove("api")
			x := r.back(p)
			r.write("between")
			between := r.head()
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{day, between}
		},
		"exchanged and deleted, and the same": func(r *rig, p *Point) []int64 {
			r.mounts("api", "/files", r.extra("backup"))
			day := r.head()
			r.write("today")
			r.remove("api")
			r.is(r.undo(r.back(p)), Undone)
			r.write("today")
			return []int64{day}
		},
		"taken off before, undone, and it looks into the one of between": func(r *rig, p *Point) []int64 {
			r.back(p)
			r.write("today")
			r.detach("api")
			x := r.back(p)
			r.write("between")
			between, made := r.head(), files(r)
			r.is(r.undo(x), Undone)
			r.mounts("web", "/old", made)
			r.write("today")
			return []int64{between}
		},
		"a backup that a run went on from, both out of use, and somebody uses the backup elsewhere": func(r *rig, p *Point) []int64 {
			backup := r.extra("backup")
			r.mounts("api", "/files", backup)
			day := r.head()
			r.back(r.point())
			r.back(p)
			r.mounts("web", "/else", backup)
			r.write("today")
			r.v.write(deploy.VolumeKey(r.env.ID, backup), "today")
			return []int64{day}
		},
		"its data is deleted, and the one from before goes on": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			gone := files(r)
			r.mounts("api", "/files", r.extra("backup"))
			r.edit(func(doc *domain.Document) { delete(doc.Resources, gone) })
			r.mounts("api", "/files", r.id["files"])
			r.back(r.point())
			r.write("today")
			return []int64{day}
		},
		"another service had it last, and stays as it is": func(r *rig, p *Point) []int64 {
			r.back(p)
			day, v := r.head(), files(r)
			r.write("two")
			r.detach("api")
			r.mounts("web", "/x", v)
			r.detach("web")
			r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["web"]], "timeTravel", Stays) })
			r.back(p)
			r.write("today")
			return []int64{day}
		},
		"somebody compares both, and swaps them back": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			made := files(r)
			r.mounts("api", "/files", r.id["files"], "/old", made)
			r.mounts("api", "/files", made, "/old", r.id["files"])
			r.write("today")
			return []int64{day}
		},
		"looks into it where the new one was for a while": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			made := files(r)
			r.mounts("api", "/old", made)
			r.mounts("api", "/files", made, "/old", r.id["files"])
			r.write("today")
			return []int64{day}
		},
		"stays as it is, taken off, and it looks into the one from before": func(r *rig, p *Point) []int64 {
			day := r.head()
			r.back(p)
			r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
			r.deploy("api")
			r.write("today")
			q := r.point()
			r.mounts("api", "/old", r.id["files"])
			r.back(q)
			return []int64{day}
		},
		"the one from before by hand, beside the new one, and undone": func(r *rig, p *Point) []int64 {
			x := r.back(p)
			r.mounts("api", "/old", files(r), "/files", r.id["files"])
			day := r.head()
			r.is(r.undo(x), Undone)
			r.write("today")
			return []int64{day}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := r.point()
			r.write("two")
			days := do(r, p)
			r.restores("as it is", "today", days...)
			right := r.head()
			r.remove("api")
			if _, swapped := r.later(right); len(swapped) > 0 {
				t.Fatalf("api comes back as it was, and the question names %q", swapped)
			}
			r.restores("with api deleted", "today", days...)
			for _, q := range r.points() {
				if q.Run == "" { // those of runs go with them
					must(t, r.m.DeletePoint(r.ctx, r.env.ID, q.ID))
				}
			}
			r.weeks()
			r.restores("a week later", "today", days...)
		})
	}
}

// TestRestoredKept: what stays as it is has a history of its own. Going back
// since then left nothing of that out, also when the service is deleted.
func TestRestoredKept(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
	r.deploy("api")
	day, p := r.head(), r.point()
	r.mounts("api", "/files", r.extra("backup"))
	r.write("today")
	r.remove("api")
	r.back(p)
	if _, swapped := r.later(day); !slices.Equal(swapped, []string{"api"}) {
		t.Fatalf("api comes back with what it had before the backup, and the question names %q", swapped)
	}
}

// TestNothingLeftOver: what runs put aside goes in the end, also when a later one
// went back to a moment when it lay there.
func TestNothingLeftOver(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	aside := []string{r.extra("backup")}
	r.mounts("api", "/files", aside[0])
	r.back(p)
	aside = append(aside, r.volume("api", "/files"))
	r.back(p)
	aside = append(aside, r.volume("api", "/files"))
	r.back(r.point())
	r.forgets()
	for n, v := range aside {
		if got := r.read(v); got != "NO VOLUME" {
			t.Errorf("volume %d is still there, with %q", n, got)
		}
	}
	if got := r.read(r.volume("api", "/files")); got != "one" {
		t.Errorf("api has %q", got)
	}
}

// TestLiesThereAgain: what nothing used at a moment lies in the project again
// after going back to it, and no clean-up takes it: not when somebody else had
// it last, who stays as they are, and not when Kild did not write down yet
// where data is.
func TestLiesThereAgain(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"plain", "of what stays", "before this version"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := r.point()
			r.back(p)
			v := r.volume("api", "/files")
			r.detach("api")
			r.mounts("web", "/x", v)
			r.detach("web")
			q := r.point()
			r.mounts("api", "/files", v)
			r.write("today")
			x := r.back(p)
			if name == "of what stays" {
				r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["web"]], "timeTravel", Stays) })
			}
			for _, id := range []string{x, r.back(q)} {
				if name == "before this version" {
					_, err := r.m.step(r.ctx, id, Done, func(x *run) { x.Work.Data = nil })
					must(t, err)
				}
			}
			r.forgets()
			if got := r.read(v); got != "today" || !spare(r.doc(), v) {
				t.Fatalf("it has %q, and is in the project: %t", got, r.doc().Resources[v] != nil)
			}
		})
	}
}

// TestAddedLiesThereAgain: the same for a volume that somebody added after going
// back, when that was undone.
func TestAddedLiesThereAgain(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"in use at the undo", "taken off before it"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := r.point()
			x := r.back(p)
			v := r.extra("added")
			r.mounts("api", "/files", v)
			if name == "taken off before it" {
				r.detach("api")
			}
			r.is(r.undo(x), Undone)
			if !spare(r.doc(), v) {
				t.Fatal("the undo took it out of the project")
			}
			q := r.point()
			r.mounts("api", "/files", v)
			r.write("today")
			r.back(p)
			r.back(q)
			r.forgets()
			if got := r.read(v); got != "today" || !spare(r.doc(), v) {
				t.Fatalf("it has %q, and is in the project: %t", got, r.doc().Resources[v] != nil)
			}
		})
	}
}

// TestUsedByHandStays: what a run took out of use and somebody used by hand since
// is theirs, also when that is undone and what had it before stays as it is.
func TestUsedByHandStays(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"in use at the undo", "taken off before it"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			x := r.back(r.point())
			r.mounts("web", "/x", r.id["files"])
			r.write("by hand")
			if name == "taken off before it" {
				r.detach("web")
			}
			r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
			r.is(r.undo(x), Undone)
			r.forgets()
			if got := r.read(r.id["files"]); got != "by hand" {
				t.Fatalf("it has %q", got)
			}
		})
	}
}

// TestUndoneLook: somebody mounted the volume from before an earlier run, and
// that was undone. Where it was meanwhile says nothing about whose data is of
// today.
func TestUndoneLook(t *testing.T) {
	t.Parallel()
	t.Run("settings and data", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.mounts("api", "/data", r.id["files"])
		day, p := r.head(), r.point()
		r.back(r.point())
		made := r.volume("api", "/data")
		r.mounts("api", "/files", made)
		x := r.back(r.point())
		r.attach("api", r.id["files"], "/data")
		r.deploy("api")
		r.is(r.undo(x), Undone)
		if doc, swapped := r.later(day); at(doc.Resources[r.id["api"]], "/data") != made {
			t.Errorf("api gets the old data, and the question names %q", swapped)
		}
		if row := r.plan(p.At, OnlyData).row("api"); row.Does != DoesReturn {
			t.Errorf("only the data: %s, %s", row.Does, row.Why)
		}
	})
	t.Run("of what lay unused before it", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		p := r.point()
		r.detach("api")
		x := r.back(p)
		made := r.volume("api", "/files")
		r.mounts("api", "/data", made)
		day := r.head()
		r.is(r.undo(x), Undone)
		r.mounts("api", "/files", r.id["files"], "/data", made)
		if doc, swapped := r.later(day); at(doc.Resources[r.id["api"]], "/data") != r.id["files"] {
			t.Errorf("api gets what was undone, and the question names %q", swapped)
		}
	})
	t.Run("of what stays", func(t *testing.T) { // nothing of it is undone
		t.Parallel()
		r := newRig(t)
		day := r.head()
		x := r.back(r.point())
		r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["api"]], "timeTravel", Stays) })
		r.mounts("api", "/files", r.id["files"]) // by hand
		r.mounts("api", "/else", r.id["files"])
		r.is(r.undo(x), Undone)
		if doc, _ := r.later(day); at(doc.Resources[r.id["api"]], "/files") != r.id["files"] {
			t.Error("api gets another volume than it had then and has today")
		}
	})
	t.Run("rollback", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		first := r.active(r.env.ID, r.id["api"])
		r.back(r.point())
		q := r.point()
		r.detach("api")
		x := r.back(q)
		r.mounts("api", "/files", r.id["files"])
		r.is(r.undo(x), Undone)
		r.problem(r.m.OldDeployment(r.ctx, r.m.Store, first), "other_data")
	})
}

// TestMadeGoes: what a run made goes when that is undone and its time is over,
// also when nothing used it any more.
func TestMadeGoes(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"in use", "taken off", "deleted again", "last with what stays"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := r.point()
			r.remove("api")
			r.edit(func(doc *domain.Document) { delete(doc.Resources, r.id["files"]) })
			x := r.back(p)
			made := r.volume("api", "/files")
			switch name {
			case "taken off":
				r.detach("api")
			case "deleted again":
				r.remove("api")
			case "last with what stays":
				r.detach("api")
				r.mounts("web", "/x", made)
				r.detach("web")
				r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["web"]], "timeTravel", Stays) })
			}
			r.is(r.undo(x), Undone)
			r.forgets()
			if got := r.read(made); got != "NO VOLUME" {
				t.Fatalf("it is still there, with %q", got)
			}
		})
	}
}

// TestNoVolumesLeft: a later run that found no volumes at all is not one from
// before Kild wrote down where data is.
func TestNoVolumesLeft(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.back(r.point())
	r.detach("api")
	r.detach("db")
	r.edit(func(doc *domain.Document) {
		for _, id := range sortedIDs(doc) {
			if doc.Resources[id].Kind == domain.KindVolume {
				delete(doc.Resources, id)
			}
		}
	})
	r.back(r.point())
	r.forgets()
	if got := r.read(r.id["files"]); got != "NO VOLUME" {
		t.Fatalf("what the first one took out of use is still there, with %q", got)
	}
}

// TestUndoneAfterAnother: api has its own data after an undo, also when a service
// that stays as it is had that last.
func TestUndoneAfterAnother(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.back(r.point()) // from here on Kild writes down who had what
	files, day, p := r.volume("api", "/files"), r.head(), r.point()
	r.detach("api")
	r.mounts("web", "/x", files)
	r.detach("web")
	r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["web"]], "timeTravel", Stays) })
	r.is(r.undo(r.back(p)), Undone)
	if doc, _ := r.later(day); at(doc.Resources[r.id["api"]], "/files") != files {
		t.Fatal("api gets what was undone")
	}
}

// TestTodayLeftOut: somebody put the volume of a day back at its place, and has
// today's data beside it. The settings of that day do without that, and the
// question says so.
func TestTodayLeftOut(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	day := r.head()
	r.back(r.point())
	made := r.volume("api", "/files")
	r.mounts("api", "/files", r.id["files"], "/new", made)
	doc, swapped := r.later(day)
	if got := at(doc.Resources[r.id["api"]], "/files"); got != r.id["files"] || !spare(doc, made) || !slices.Equal(swapped, []string{"api"}) {
		t.Fatalf("api gets %s, today's lies there: %t, and the question names %q", got, spare(doc, made), swapped)
	}
}

// TestLookWhereItWas: somebody looks into the one from before at a path that it
// had once. The data of today goes there with the settings of that day, and only
// that is taken back with the data of then.
func TestLookWhereItWas(t *testing.T) {
	t.Parallel()
	for _, before := range []string{"", OnlyData, Everything} { // another run
		t.Run("before: "+before, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			if before != "" {
				r.is(r.drive(r.start(r.point().At, ModeBack, before).ID), Done)
			}
			v := r.volume("api", "/files")
			r.mounts("api", "/data", v)
			day, p := r.head(), r.point()
			r.mounts("api", "/files", v)
			r.is(r.drive(r.start(r.point().At, ModeBack, cmp.Or(before, Everything)).ID), Done)
			made := r.volume("api", "/files")
			r.mounts("api", "/files", made, "/data", v)
			if doc, swapped := r.later(day); at(doc.Resources[r.id["api"]], "/data") != made {
				t.Errorf("api gets the old data, and the question names %q", swapped)
			}
			r.is(r.drive(r.start(p.At, ModeBack, OnlyData).ID), Done)
			if r.volume("api", "/files") == made || r.volume("api", "/data") != v {
				t.Error("the data of then went to where somebody looks into the old one")
			}
		})
	}
}

// TestNamedByWhatItHadLast: what a deleted service had last is in the settings
// that those of today come from, and not in what was undone.
func TestNamedByWhatItHadLast(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	day, p := r.head(), r.point()
	r.mounts("api", "/files", r.extra("backup"))
	r.remove("api")
	x := r.back(p)
	r.mounts("api", "/files", r.id["files"])
	r.is(r.undo(x), Undone)
	if _, swapped := r.later(day); !slices.Equal(swapped, []string{"api"}) {
		t.Fatalf("api had the backup last, and the question names %q", swapped)
	}
}

// TestTwoForOne: one new volume took the place of two, is taken off, and then
// both come back: what db had goes on in what db gets.
func TestTwoForOne(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.mounts("db", "/pgdata", r.extra("backup"))
	r.mounts("web", "/old", r.id["pgdata"])
	both := r.point()
	r.back(p)
	r.back(both)
	r.detach("db")
	day := r.head()
	r.back(both)
	r.write("today")
	if doc, _ := r.later(day); doc.Resources[r.volume("db", "/pgdata")] == nil {
		t.Fatal("the data of today leaves the project")
	}
}

// TestRestoreTakenBack: somebody restores older settings and gets other data. The
// settings from right before that bring today's back, also when a run had taken
// that volume out of use before somebody attached it again.
func TestRestoreTakenBack(t *testing.T) {
	t.Parallel()
	for name, do := range map[string]func(r *rig, p *Point) (other int64){
		"nothing went back": func(r *rig, _ *Point) int64 {
			day := r.head()
			r.mounts("api", "/files", r.extra("backup"))
			return day
		},
		"the one from before by hand": func(r *rig, p *Point) int64 {
			r.back(p)
			between := r.head()
			r.mounts("api", "/files", r.id["files"])
			return between
		},
		"undone, and the one of between by hand": func(r *rig, p *Point) int64 {
			day := r.head()
			x := r.back(p)
			made := r.volume("api", "/files")
			r.is(r.undo(x), Undone)
			r.mounts("api", "/files", made)
			return day
		},
		"another one at another path": func(r *rig, _ *Point) int64 {
			day := r.head()
			r.detach("api")
			r.mounts("api", "/else", r.extra("backup"))
			return day
		},
		"a backup in its place, which is looked into, and undone": func(r *rig, p *Point) int64 {
			r.mounts("api", "/files", r.extra("backup"), "/old", r.id["files"])
			x := r.back(p)
			between := r.head()
			r.mounts("api", "/else", r.volume("api", "/files")) // so that no path says any more what was there
			r.is(r.undo(x), Undone)
			return between
		},
		"the same, and back to when it had both": func(r *rig, p *Point) int64 {
			r.mounts("api", "/files", r.extra("backup"), "/old", r.id["files"])
			both := r.point()
			r.back(p)
			between := r.head()
			r.back(both)
			return between
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := r.point()
			r.write("two")
			other := do(r, p)
			r.write("today")
			right, was := r.head(), r.doc()
			named := func(when string) {
				t.Helper()
				if doc, swapped := r.later(other); !slices.Equal(swapped, []string{"api"}) || r.read(at(doc.Resources[r.id["api"]], "/files")) == "today" {
					t.Fatalf("%s: a volume that somebody attached is a setting, and the question names %q", when, swapped)
				}
			}
			named("as it is")
			r.remove("api")
			named("with api deleted")
			r.edit(func(doc *domain.Document) { *doc = *was.Clone() })
			r.restore(other)
			taken := func(when string) {
				t.Helper()
				doc, _ := r.later(right)
				for _, n := range []string{"api", "db"} {
					if got, want := doc.Resources[r.id[n]].Volumes, was.Resources[r.id[n]].Volumes; !slices.Equal(got, want) {
						t.Fatalf("%s: with the settings from right before that %s has %v, want %v", when, n, got, want)
					}
				}
			}
			taken("as it is")
			r.remove("api")
			taken("with api deleted")
			must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
			r.weeks()
			taken("a week later")
		})
	}
}

// TestOnlyDataWithALook: the data of then goes to where the data of now is, and
// not to where somebody looks into the one it came from.
func TestOnlyDataWithALook(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	p := r.point()
	r.write("two")
	r.back(p)
	r.mounts("api", "/files", r.volume("api", "/files"), "/old", r.id["files"])
	r.write("today")
	r.is(r.drive(r.start(p.At, ModeBack, OnlyData).ID), Done)
	if got := r.read(r.volume("api", "/files")); got != "one" || r.volume("api", "/old") != r.id["files"] {
		t.Fatalf("/files has %q, and /old is another one: %t", got, r.volume("api", "/old") != r.id["files"])
	}
}

// TestRestoredInAnyOrder goes on at random: points, also while a change is not
// deployed yet, back to them, undone, or that is given up, volumes taken off,
// moved, looked into and deleted, services marked and deleted, older settings
// restored, and in every second walk volumes exchanged by hand. The data of each
// place has a number, and only an exchange by hand begins another one. After each
// step this holds for the settings of every day so far:
//   - With the number of today a place gets the data of today. With another one
//     it may get other data, and then the question names it.
//   - The volume with the data of today stays in the project.
//   - The settings from right before take that restore back.
//
// And an old deployment can come back only with the data of today. A failure names
// its walk, which is the same every time. TT_WALKS=400 walks further, TT_WALK=7
// is only that one.
func TestRestoredInAnyOrder(t *testing.T) {
	t.Parallel()
	walks, _ := strconv.Atoi(os.Getenv("TT_WALKS"))
	for n := range cmp.Or(walks, 32) {
		if only := os.Getenv("TT_WALK"); only == "" || only == strconv.Itoa(n) {
			t.Run(strconv.Itoa(n), func(t *testing.T) { t.Parallel(); walk(t, n) })
		}
	}
}

// state is an environment as a walk knows it: by the name of each place where
// its data is mounted, in which volume ("": nobody knows), what is in it, and
// its number.
type state struct {
	number     int64
	doc        *domain.Document
	at         map[string]mount
	main, text map[string]string
	line       map[string]int
	last       map[string]*domain.Resource // all services there were, as they were last
}

func walk(t *testing.T, n int) {
	type then struct {
		*Point
		state
	}
	type undoable struct {
		id string
		state
	}
	type home struct{ name, service, path string }
	r, rnd, hand := newRig(t), rand.New(rand.NewPCG(uint64(n), 379)), n%2 == 1
	r.keepAll()
	r.mounts("api", "/files", r.id["files"], "/media", r.extra("media"))
	homes := []home{{"files", "api", "/files"}, {"media", "api", "/media"}, {"pgdata", "db", "/pgdata"}}
	main, line, last, count := map[string]string{}, map[string]int{}, map[string]*domain.Resource{}, 0
	for _, h := range homes {
		main[h.name] = r.id[h.name]
	}
	ever := map[string]bool{} // was one of them
	var did []string
	var days []state
	var points []then
	var runs []undoable

	fail := func(f string, args ...any) {
		t.Helper()
		t.Fatalf("%s: %s", strings.Join(did, "; "), fmt.Sprintf(f, args...))
	}
	now := func() state {
		s := state{r.head(), r.doc(), map[string]mount{}, maps.Clone(main), map[string]string{}, maps.Clone(line), maps.Clone(last)}
		for name, v := range main {
			if s.text[name] = r.read(v); mounted(s.doc, v) {
				s.at[name] = mountOf(s.doc, v)
			}
		}
		return s
	}
	day := func() {
		if s := now(); !slices.ContainsFunc(days, func(d state) bool { return d.number == s.number }) {
			days = append(days, s)
		}
	}
	works := func() { // every volume in use gets data of its own
		for id, x := range r.doc().Resources {
			last[id] = x
			if d := r.active(r.env.ID, id); d != nil {
				for _, v := range deploy.ReadSnapshot(d).Volumes {
					r.v.write(deploy.VolumeKey(r.env.ID, v.VolumeID), fmt.Sprintf("%d %s%s", len(did), x.Name, v.MountPath))
				}
			}
		}
		for _, v := range main {
			ever[v] = true
		}
		day()
	}
	another := func(name, volume string) { // data that has nothing to do with what was there
		count++
		main[name], line[name] = volume, count
	}
	loose := func(doc *domain.Document) (out []string) { // what nothing uses, but for the data of today
		for _, id := range sortedIDs(doc) {
			if doc.Resources[id].Kind == domain.KindVolume && spare(doc, id) && !slices.Contains(slices.Collect(maps.Values(main)), id) {
				out = append(out, id)
			}
		}
		return out
	}
	off := func(doc *domain.Document, volume string) {
		for _, x := range doc.Resources {
			x.Volumes = slices.DeleteFunc(x.Volumes, func(v domain.VolumeAttachment) bool { return v.Volume == volume })
		}
	}
	put := func(doc *domain.Document, service, path, volume string) {
		x := doc.Resources[r.id[service]]
		x.Volumes = append(x.Volumes, domain.VolumeAttachment{Volume: volume, MountPath: path})
	}
	kinds := []string{"point", "point", "pending", "back", "back", "back", "back", "fail", "undo", "undo", "give up", "off", "one off", "delete", "look", "look", "looked", "path", "path", "move", "restore", "restore", "week", "forget", "trash", "mark", "mark web"}
	if hand {
		kinds = append(kinds, "swap", "swap", "backup", "backup")
	}
	step := func() string { // "": that does not go now
		doc, h := r.doc(), homes[rnd.IntN(len(homes))]
		own, web := doc.Resources[r.id[h.service]], doc.Resources[r.id["web"]]
		has, used := at(own, h.path), mountOf(doc, main[h.name])
		there := has != "" && has == main[h.name] // it is where it belongs
		switch kind := kinds[rnd.IntN(len(kinds))]; kind {
		case "point":
			if len(points) > 4 {
				return ""
			}
			points = append(points, then{r.point(), now()})
			return fmt.Sprintf("point %d", len(points)-1)
		case "pending": // a point while the settings are ahead of what runs
			q, what := now(), "taken off"
			switch {
			case len(points) > 4 || own == nil || marked(own) || doc.Resources[main[h.name]] == nil:
				return ""
			case there:
				r.edit(func(doc *domain.Document) { off(doc, has) })
			case has == "" && used == mount{}:
				what = "attached"
				r.edit(func(doc *domain.Document) { put(doc, h.service, h.path, main[h.name]) })
			default:
				return ""
			}
			if day(); rnd.IntN(2) == 0 {
				r.crashes(h.service)
				what += ", which does not start"
			}
			points = append(points, then{r.point(), q})
			if rnd.IntN(2) == 0 {
				r.edit(func(now *domain.Document) { *now = *doc.Clone() })
				what += ", and it is taken back"
			}
			r.deploy(h.service)
			return fmt.Sprintf("point %d while %s is %s", len(points)-1, h.name, what)
		case "back", "fail":
			if len(points) == 0 {
				return ""
			}
			i := rnd.IntN(len(points))
			q, what, before, stays := points[i], []string{Everything, Everything, OnlyData}[rnd.IntN(3)], now(), map[string]bool{}
			for _, h := range homes {
				if id := r.id[h.service]; marked(doc.Resources[id]) || doc.Resources[id] == nil && marked(q.doc.Resources[id]) {
					stays[h.name] = true
					for _, at := range []map[string]mount{before.at, q.at} { // its data moved elsewhere: that is another matter
						if m, ok := at[h.name]; ok && m.Resource != id {
							return ""
						}
					}
				}
				if q.at[h.name] == (mount{}) && !stays[h.name] && doc.Resources[q.main[h.name]] == nil { // nothing used it then, and it is gone by now
					return ""
				}
			}
			if marked(web) || web == nil && marked(q.doc.Resources[r.id["web"]]) {
				for _, h := range homes { // the same for what web has of others
					if before.at[h.name].Resource == r.id["web"] || q.at[h.name].Resource == r.id["web"] {
						return ""
					}
				}
			}
			fails := kind == "fail" && !marked(web) && what == Everything && web != nil && len(web.Volumes) == 0 && q.doc.Resources[r.id["web"]] != nil
			if fails { // so that it has to start it
				r.remove("web")
			}
			if plan, err := r.m.Plan(r.ctx, Ask{EnvironmentID: r.env.ID, At: q.At, What: what}); err != nil || !plan.Back.OK {
				return ""
			}
			if fails {
				r.h.fails["web"] = "It crashed."
				defer delete(r.h.fails, "web")
			}
			to := maps.Clone(q.at)
			if what == OnlyData { // where it is, and only if the point has any for that
				to = maps.Clone(before.at)
				maps.DeleteFunc(to, func(name string, m mount) bool { return m.Resource != q.at[name].Resource })
			}
			maps.DeleteFunc(to, func(name string, _ mount) bool { return stays[name] })
			x := r.drive(r.start(q.At, ModeBack, what).ID)
			if x.State != Done {
				return fmt.Sprintf("back to point %d (%s): %s", i, what, x.State)
			}
			runs, doc = append(runs, undoable{x.ID, before}), r.doc()
			for name, m := range to {
				if main[name] = cmp.Or(at(doc.Resources[m.Resource], m.Path), main[name]); !hand && r.read(main[name]) != q.text[name] {
					fail("back to point %d (%s): %s has %q, want %q", i, what, name, r.read(main[name]), q.text[name])
				}
			}
			if what == Everything {
				last = maps.Clone(q.last)
				for _, h := range homes {
					if stays[h.name] {
						last[r.id[h.service]] = before.last[r.id[h.service]]
					} else if line[h.name] = q.line[h.name]; q.at[h.name] == (mount{}) { // it is in the project again, with what is in it
						main[h.name] = q.main[h.name]
					}
				}
			}
			return fmt.Sprintf("back to point %d (%s)", i, what)
		case "undo", "give up":
			if len(runs) == 0 {
				return ""
			}
			x, here := runs[len(runs)-1], now()
			kept := keptBy(x.doc, doc)
			for _, h := range homes {
				for _, at := range []map[string]mount{here.at, x.at} {
					if m, ok := at[h.name]; ok && m.Resource != r.id[h.service] && (kept(r.id[h.service]) || kept(m.Resource)) {
						return ""
					}
				}
			}
			if kind == "give up" {
				r.h.commit = noUndo
				defer func() { r.h.commit = nil }()
			}
			if _, err := r.m.Undo(r.ctx, x.id, "usr_test", nil); err != nil {
				return ""
			}
			if kind == "give up" {
				r.is(r.drive(x.id), Done)
				return "an undo that is given up"
			}
			r.is(r.drive(x.id), Undone)
			runs, last = runs[:len(runs)-1], maps.Clone(x.last)
			for _, h := range homes {
				if kept(r.id[h.service]) {
					last[r.id[h.service]] = here.last[r.id[h.service]]
				} else {
					main[h.name], line[h.name] = x.main[h.name], x.line[h.name]
				}
			}
			return "undo"
		case "off":
			if own == nil || len(own.Volumes) == 0 {
				return ""
			}
			r.detach(h.service)
			return h.service + " without volumes"
		case "one off":
			if !there {
				return ""
			}
			r.edit(func(doc *domain.Document) { off(doc, has) })
			r.deploy(h.service)
			return h.name + " taken off"
		case "delete":
			if own == nil {
				return ""
			}
			r.remove(h.service)
			return h.service + " deleted"
		case "look": // into one that is out of use, in the same service or in another
			in, list := []string{h.service, h.service, "web"}[rnd.IntN(3)], loose(doc)
			if doc.Resources[r.id[in]] == nil || at(doc.Resources[r.id[in]], "/old") != "" || len(list) == 0 {
				return ""
			}
			v := list[rnd.IntN(len(list))]
			r.edit(func(doc *domain.Document) { put(doc, in, "/old", v) })
			r.deploy(in)
			return in + " looks into " + doc.Resources[v].Name
		case "looked":
			for _, in := range []string{"api", "db", "web"} {
				if v := at(doc.Resources[r.id[in]], "/old"); v != "" {
					r.edit(func(doc *domain.Document) { off(doc, v) })
					r.deploy(in)
					return in + " looks no more"
				}
			}
			return ""
		case "path", "move": // to another path, or to another service
			to, path := h.service, []string{"/else", "/old"}[rnd.IntN(2)] // where somebody looks into another one too
			if kind == "move" {
				to, path = "web", h.path
			}
			if !there || doc.Resources[r.id[to]] == nil || at(doc.Resources[r.id[to]], path) != "" || kind == "move" && marked(own) {
				return ""
			}
			r.edit(func(doc *domain.Document) { off(doc, has); put(doc, to, path, has) })
			r.deploy(slices.Compact([]string{h.service, to})...)
			return fmt.Sprintf("%s goes to %s%s", h.name, to, path)
		case "restore":
			d := days[rnd.IntN(len(days))]
			r.restore(d.number)
			doc := r.doc()
			for _, h := range homes {
				m, ok := d.at[h.name]
				if got := at(doc.Resources[m.Resource], m.Path); ok && got != "" && got != main[h.name] {
					main[h.name], line[h.name] = got, d.line[h.name]
				} else if !ok && d.line[h.name] != line[h.name] {
					another(h.name, "")
				}
			}
			return fmt.Sprintf("the settings of %d", d.number)
		case "swap", "backup": // one that is out of use, its own again, or a new one
			if own == nil || used != (mount{}) && !there { // else two have data of this place
				return ""
			}
			var v string
			if kind == "backup" {
				v = r.extra(fmt.Sprintf("backup%d", len(did)))
			} else {
				list := loose(doc)
				if used == (mount{}) && doc.Resources[main[h.name]] != nil {
					list = append(list, main[h.name])
				}
				if len(list) == 0 {
					return ""
				}
				v = list[rnd.IntN(len(list))]
			}
			r.edit(func(doc *domain.Document) { off(doc, has); put(doc, h.service, h.path, v) })
			if r.deploy(h.service); v != main[h.name] {
				another(h.name, v)
			}
			return fmt.Sprintf("%s gets %s by hand", h.name, r.doc().Resources[v].Name)
		case "trash":
			list := loose(doc)
			if len(list) == 0 {
				return ""
			}
			v := list[rnd.IntN(len(list))]
			r.edit(func(doc *domain.Document) { delete(doc.Resources, v) })
			return "deletes the unused " + doc.Resources[v].Name
		case "mark web":
			if web == nil {
				return ""
			}
			var value any
			if !marked(web) {
				value = Stays
			}
			r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id["web"]], "timeTravel", value) })
			r.deploy("web")
			return fmt.Sprintf("web is marked: %v", value)
		case "mark":
			if own == nil || slices.ContainsFunc(homes, func(x home) bool {
				m := mountOf(doc, main[x.name])
				return x.service == h.service && m != (mount{}) && m.Resource != r.id[h.service]
			}) {
				return ""
			}
			var value any
			if !marked(own) {
				value = Stays
			}
			r.edit(func(doc *domain.Document) { configure(doc.Resources[r.id[h.service]], "timeTravel", value) })
			r.deploy(h.service)
			return fmt.Sprintf("%s is marked: %v", h.service, value)
		default: // week, forget
			if kind == "forget" {
				for _, p := range r.points() {
					if p.Run == "" {
						must(t, r.m.DeletePoint(r.ctx, r.env.ID, p.ID))
					}
				}
				points = nil
			} else if len(runs) == 0 {
				return ""
			}
			r.weeks()
			r.ahead.Store(0) // and the clocks agree again
			if runs = nil; len(points) == 0 {
				points = []then{{r.point(), now()}}
				return "a week without points, and point 0"
			}
			return "a week"
		}
	}

	works()
	points = append(points, then{r.point(), now()})
	works()
	for tries := 0; len(did) < 10 && tries < 120; tries++ {
		before := now()
		what := step()
		if what == "" {
			continue
		}
		did = append(did, what)
		for name, v := range main {
			if v != "" && r.doc().Resources[v] == nil {
				another(name, "")
			} else if v != "" && before.text[name] != "NO VOLUME" && r.read(v) == "NO VOLUME" {
				fail("the data of %s is gone from the disk", name)
			}
		}
		works()
		today, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
		must(t, err)
		for _, d := range days {
			doc, swapped := r.later(d.number)
			for _, h := range homes {
				want, same := main[h.name], d.line[h.name] == line[h.name]
				if want == "" || slices.ContainsFunc(homes, func(x home) bool { return x != h && main[x.name] == want }) { // or two places have it, one of them by hand
					continue
				}
				if same && doc.Resources[want] == nil {
					fail("the settings of %d take the volume of %s out of the project, and name %q", d.number, h.name, swapped)
				}
				m, ok := d.at[h.name]
				x := doc.Resources[m.Resource]
				got := at(x, m.Path)
				if !ok || got == want || r.read(got) == r.read(want) {
					continue
				}
				named := slices.Contains(swapped, x.Name) || today.Document.Resources[got] == nil // it says "maybe without their old data" then
				if same || !named && !has(last[m.Resource], domain.VolumeAttachment{Volume: got, MountPath: m.Path}) {
					fail("with the settings of %d %s%s has %q, want %q (the same data: %t, named: %t)", d.number, x.Name, m.Path, r.read(got), r.read(want), same, named)
				}
			}
			for id, x := range doc.Resources {
				for _, v := range x.Volumes {
					if today.Document.Resources[id] == nil && last[id] != nil && today.Document.Resources[v.Volume] != nil && !has(last[id], v) && !slices.Contains(swapped, x.Name) {
						fail("with the settings of %d %s comes back with other data at %s than it had last, and nobody says so: %q", d.number, x.Name, v.MountPath, r.read(v.Volume))
					}
				}
			}
			back, _, err := Restore(r.ctx, r.st, r.env.ID, today, doc)
			must(t, err)
			for id, x := range today.Document.Resources {
				for _, v := range x.Volumes {
					if got := at(back.Resources[id], v.MountPath); got != v.Volume {
						fail("the settings of %d can't be taken back: %s%s would have %q, and has %q", d.number, x.Name, v.MountPath, r.read(got), r.read(v.Volume))
					}
				}
			}
		}
		mains := slices.Collect(maps.Values(main))
		for _, h := range homes {
			if mountOf(today.Document, main[h.name]).Resource != r.id[h.service] {
				continue
			}
			l, err := r.st.ListDeployments(r.ctx, store.DeploymentFilter{EnvironmentID: r.env.ID, ResourceID: r.id[h.service]}, store.Page{Limit: 100})
			must(t, err)
			for _, d := range l.Items {
				vols := deploy.ReadSnapshot(d).Volumes
				if len(vols) == 0 || slices.ContainsFunc(vols, func(v deploy.Mount) bool { return v.MountPath == "/old" || !ever[v.VolumeID] }) {
					continue
				}
				i := slices.IndexFunc(days, func(x state) bool { return x.number == d.Revision })
				if i < 0 {
					continue
				}
				now := !slices.ContainsFunc(vols, func(v deploy.Mount) bool {
					return !slices.Contains(mains, v.VolumeID) || slices.ContainsFunc(homes, func(x home) bool { return main[x.name] == v.VolumeID && line[x.name] != days[i].line[x.name] })
				})
				mine := !slices.ContainsFunc(vols, func(v deploy.Mount) bool { return ownerOf(today.Document, v.VolumeID) != r.id[h.service] })
				if err := r.m.OldDeployment(r.ctx, r.st, d); err == nil && !now && !hand || err != nil && now && mine {
					fail("%s of revision %d, on the data of today: %t: %v", h.service, d.Revision, now, err)
				}
			}
		}
	}
}
