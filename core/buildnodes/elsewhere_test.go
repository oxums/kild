package buildnodes

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
)

// send has somebody wait for the image of a deployment on the machine they chose for it.
func (f *fleet) send(deployment, machine string, anyway bool) (*order, <-chan error) {
	o := f.order(deployment, mine)
	o.On, o.Anyway, o.ctx = machine, anyway, f.t.Context()
	end := make(chan error, 1)
	go func() { end <- f.Build(o.ctx, o.Job) }()
	return o, end
}

// nobody expects that a build on a chosen machine came to nothing, and that no other one took it over.
func (f *fleet) nobody(what string, o *order, end <-chan error, others ...*machine) {
	f.t.Helper()
	err := ended(f.t, what, end)
	if n := new(Nothing); !errors.As(err, &n) {
		f.t.Errorf("%s: %v", what, err)
	}
	for _, m := range others {
		if m.count() != 0 {
			f.t.Errorf("%s: %s built it", what, m.id)
		}
	}
	if strings.Contains(o.said(), "built by the server") {
		f.t.Errorf("%s: the server built it", what)
	}
}

// The machine somebody chose has another build, which is what its memory went to. That
// may take longer than a build waits for a machine that is away, and idle ones are there.
func TestChosenMachineIsWaitedFor(t *testing.T) {
	f := newFleet(t, map[string]any{"build.nodes.wait": 300})
	g := hold(make(chan struct{}))
	a, b := f.add("a", mine, g.build), f.add("b", mine, nil)
	_, first := f.send("dep_1", a.id, false)
	eventually(t, "a builds", func() bool { return a.count() == 1 })
	f.change(a.id, func(p *nodes.BuildPlace) { p.MemoryFree = 1 << 20 })
	o, second := f.send("dep_2", a.id, false)
	eventually(t, "it waits", func() bool { return strings.Contains(o.said(), "in the queue") })
	time.Sleep(700 * time.Millisecond)
	select {
	case err := <-second:
		t.Fatalf("it did not wait: %v\n%s", err, o.said())
	default:
	}
	// Who wants just any machine does not wait behind it.
	if err := f.order("dep_3", mine).build(); err != nil || b.count() != 1 {
		t.Fatalf("%v, b built %d", err, b.count())
	}
	f.change(a.id, func(p *nodes.BuildPlace) { p.MemoryFree = 6 << 30 })
	close(g)
	if err := errors.Join(ended(t, "the first", first), ended(t, "the second", second)); err != nil || a.count() != 2 || b.count() != 1 {
		t.Errorf("%v, a built %d and b %d", err, a.count(), b.count())
	}
}

// What happens to the chosen machine while a build waits for it. The build fails then, and
// goes nowhere else: whoever chose may have had a reason that is not known here.
func TestChosenMachineIsLost(t *testing.T) {
	for what, lose := range map[string]func(*fleet, string){
		"it is away for too long": func(f *fleet, id string) {
			f.change(id, func(p *nodes.BuildPlace) { p.Out, p.Away = "It is unreachable", true })
		},
		"it is for services only now": func(f *fleet, id string) {
			f.change(id, func(p *nodes.BuildPlace) { p.Role = nodes.RoleServices })
		},
		"it was removed": func(f *fleet, id string) {
			f.mu.Lock()
			f.places = slices.DeleteFunc(f.places, func(p nodes.BuildPlace) bool { return p.ID == id })
			f.mu.Unlock()
			f.Kick()
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFleet(t, map[string]any{"build.nodes.wait": 300})
			g := hold(make(chan struct{}))
			a, b := f.add("a", mine, g.build), f.add("b", mine, nil)
			_, first := f.send("dep_1", a.id, false)
			eventually(t, "a builds", func() bool { return a.count() == 1 })
			o, end := f.send("dep_2", a.id, false)
			eventually(t, "it waits", func() bool { return strings.Contains(o.said(), "in the queue") })
			lose(f, a.id)
			f.nobody(what, o, end, b)
			if err := f.order("dep_3", mine).build(); err != nil || b.count() != 1 {
				t.Errorf("the next build: %v, b built %d", err, b.count())
			}
			close(g) // the one that had begun goes on
			if err := ended(t, "the first", first); err != nil || a.count() != 1 {
				t.Errorf("%v, a built %d", err, a.count())
			}
		})
	}
	t.Run("it does not manage it", func(t *testing.T) {
		f := newFleet(t, nil)
		a, b := f.add("a", mine, fails(trouble(buildhost.DiskFull, 1<<30, "x"))), f.add("b", mine, nil)
		o, end := f.send("dep_1", a.id, false)
		if f.nobody("its disk is full", o, end, b); a.count() != 1 {
			t.Errorf("a tried it %d times", a.count())
		}
	})
}

// Kild starts again between the choice and the build, and does not know its machines
// yet. That is no reason to build on the server, and not one to say that the machine is gone.
func TestChosenMachineAfterARestart(t *testing.T) {
	for what, stays := range map[string]bool{"the machine is there": true, "it is gone": false} {
		t.Run(what, func(t *testing.T) {
			f := newFleet(t, nil)
			f.unknown = nodes.ErrNotYet
			b := f.add("b", mine, nil)
			a := &machine{}
			if stays {
				a = f.add("a", mine, nil)
			}
			o, end := f.send("dep_1", "nd_a", false)
			eventually(t, "it waits", func() bool { return strings.Contains(o.said(), "Waiting for a machine") })
			time.Sleep(300 * time.Millisecond)
			f.mu.Lock()
			f.unknown = nil
			f.mu.Unlock()
			if !stays {
				f.nobody(what, o, end, b)
			} else if err := ended(t, "the build", end); err != nil || a.count() != 1 || b.count() != 0 {
				t.Errorf("%v, a built %d and b %d", err, a.count(), b.count())
			}
		})
	}
}

// A machine for services only gets the one build that an admin sent there, and no other.
func TestChosenMachineForServicesOnly(t *testing.T) {
	f := newFleet(t, map[string]any{"build.nodes.use_server": false})
	a, b := f.add("a", mine, nil), f.add("b", mine, nil)
	f.change(a.id, func(p *nodes.BuildPlace) { p.Role = nodes.RoleServices })
	for _, id := range []string{a.id, placement.Server} {
		o, end := f.send("dep_1", id, false)
		f.nobody("nobody allowed "+id, o, end, a, b)
	}
	if _, end := f.send("dep_2", a.id, true); ended(t, "on a", end) != nil || a.count() != 1 {
		t.Errorf("a built %d", a.count())
	}
	if o, end := f.send("dep_3", placement.Server, true); ended(t, "on the server", end) != nil || !strings.Contains(o.said(), "built by the server") {
		t.Errorf("the server did not build:\n%s", o.said())
	}
	if err := f.order("dep_4", mine).build(); err != nil || a.count() != 1 || b.count() != 1 {
		t.Errorf("the next build: %v, a built %d and b %d", err, a.count(), b.count())
	}
}
