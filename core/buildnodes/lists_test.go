package buildnodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// flaky is a database that does not answer, or whose answer to a write gets lost.
type flaky struct {
	store.Store
	down, lost atomic.Bool
}

var errDown = errors.New("the database does not answer")

func (s *flaky) ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error) {
	if s.down.Load() {
		return store.List[*store.Record]{}, errDown
	}
	return s.Store.ListRecords(ctx, f, p)
}

func (s *flaky) Tx(ctx context.Context, f func(store.Tx) error) error {
	if s.down.Load() {
		return errDown
	}
	err := s.Store.Tx(ctx, f)
	if err == nil && s.lost.Load() {
		return errDown
	}
	return err
}

func newDB(t *testing.T) *flaky {
	t.Helper()
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &flaky{Store: db}
}

// listed is a fleet that goes by the Build Lists in db.
func listed(t *testing.T, db store.Store, set map[string]any) *fleet {
	t.Helper()
	f := newFleet(t, set)
	f.o.Lists = NewLists(db, f.o.Config, f.o.Log, f)
	return f
}

// save keeps a list of the instance.
func (f *fleet) save(l BuildList) BuildList {
	f.t.Helper()
	l.Scope = "instance"
	out, err := f.o.Lists.Save(f.t.Context(), l)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// begin has somebody wait for the image of a deployment by a list, and returns how that ends.
func (f *fleet) begin(ctx context.Context, deployment, list string) (*order, <-chan error) {
	o := f.order(deployment, mine)
	o.Job.List, o.ctx = list, ctx
	end := make(chan error, 1)
	go func() { end <- f.Build(ctx, o.Job) }()
	return o, end
}

// hold is a machine's build that lasts until somebody lets it go.
type hold chan struct{}

func (g hold) build(ctx context.Context, c *call) error {
	select {
	case <-g:
		return good(ctx, c)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func ended(t *testing.T, what string, end <-chan error) error {
	t.Helper()
	select {
	case err := <-end:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal(what + " does not end")
		return nil
	}
}

// A pool that is only busy is waited for, also when its own build is what takes its
// memory. Its fallbacks build once it cannot, in their order.
func TestBusyPoolIsWaitedFor(t *testing.T) {
	f := listed(t, newDB(t), nil)
	g := hold(make(chan struct{}))
	a, b, c := f.add("a", mine, g.build), f.add("b", mine, nil), f.add("c", mine, nil)
	var short atomic.Bool
	f.o.Short = func(node string) string {
		if node == a.id && short.Load() {
			return "it has little memory left"
		}
		return ""
	}
	l := f.save(BuildList{Name: "Fast", Pool: []string{a.id}, Strategy: placement.BuildAuto, Fallbacks: []string{c.id, b.id, placement.Server}})

	_, first := f.begin(t.Context(), "dep_1", l.ID)
	eventually(t, "a builds", func() bool { return a.count() == 1 })
	short.Store(true)
	f.change(a.id, func(p *nodes.BuildPlace) { p.MemoryFree = 1 << 20 })
	o, second := f.begin(t.Context(), "dep_2", l.ID)
	eventually(t, "the second one waits", func() bool { return strings.Contains(o.said(), "in the queue") })
	time.Sleep(300 * time.Millisecond) // it looks around three times meanwhile
	if b.count()+c.count()+f.Here() != 0 {
		t.Fatalf("it did not wait:\n%s", o.said())
	}
	short.Store(false)
	f.change(a.id, func(p *nodes.BuildPlace) { p.MemoryFree = 6 << 30 })
	close(g)
	if err := errors.Join(ended(t, "the first", first), ended(t, "the second", second)); err != nil || a.count() != 2 {
		t.Fatalf("%v, a built %d", err, a.count())
	}

	for i, next := range []*machine{c, b, nil} {
		f.change([]string{a.id, c.id, b.id}[i], func(p *nodes.BuildPlace) { p.Role = nodes.RoleServices })
		o, end := f.begin(t.Context(), fmt.Sprintf("dep_f%d", i), l.ID)
		if err := ended(t, "a fallback", end); err != nil {
			t.Fatal(err)
		}
		if next != nil && next.count() != 1 || next == nil && !strings.Contains(o.said(), "built by the server") {
			t.Errorf("fallback %d did not build:\n%s", i+1, o.said())
		}
	}
}

// The server has a number of builds at once of its own, and as a member of a pool it
// is waited for like any other machine.
func TestServerInAPool(t *testing.T) {
	f := listed(t, newDB(t), nil)
	f.o.Settings = func(context.Context, string) (json.RawMessage, error) {
		return json.RawMessage(`{"maxParallel":2}`), nil
	}
	spare := f.add("spare", mine, nil)
	l := f.save(BuildList{Name: "Here", Pool: []string{placement.Server}, Strategy: placement.BuildRoom, Fallbacks: []string{spare.id}})
	g := make(chan struct{})
	var at, most atomic.Int32
	var ends []<-chan error
	var last *order
	for i := range 3 {
		o := f.order(fmt.Sprintf("dep_%d", i), mine)
		o.Job.List, last = l.ID, o
		o.Job.Server = func() error {
			most.Store(max(most.Load(), at.Add(1)))
			defer at.Add(-1)
			<-g
			return nil
		}
		end := make(chan error, 1)
		ends = append(ends, end)
		go func() { end <- f.Build(t.Context(), o.Job) }()
		eventually(t, o.Deployment+" is where it should be", func() bool {
			return i < 2 && f.Here() == i+1 || i == 2 && strings.Contains(o.said(), "Waiting for the server")
		})
	}
	close(g)
	for _, end := range ends {
		if err := ended(t, "a build", end); err != nil {
			t.Error(err)
		}
	}
	if most.Load() != 2 || spare.count() != 0 || f.Here() != 0 {
		t.Errorf("%d at once on the server, %d on the fallback, %d still counted\n%s", most.Load(), spare.count(), f.Here(), last.said())
	}
}

// A build is cancelled in the moment it gets its machine. That machine is free again
// for the next one, whoever of the two is faster.
func TestCancelledAsItGetsAMachine(t *testing.T) {
	for _, on := range []string{placement.Server, "nd_a"} {
		f := listed(t, newDB(t), nil)
		f.o.Settings = func(context.Context, string) (json.RawMessage, error) {
			return json.RawMessage(`{"maxParallel":1}`), nil
		}
		f.add("a", mine, nil)
		l := f.save(BuildList{Name: "One", Pool: []string{on}, Strategy: placement.BuildTurns})
		for i := range 40 {
			ctx, cancel := context.WithCancel(t.Context())
			if i%2 == 0 {
				cancel()
			} else {
				go cancel()
			}
			_, end := f.begin(ctx, fmt.Sprintf("dep_%d", i), l.ID)
			_ = ended(t, "a cancelled build", end) // it may have been faster
			cancel()
		}
		eventually(t, "nothing is left of them", func() bool { return f.Here() == 0 && len(f.Running()) == 0 && f.left() == 0 })
		_, end := f.begin(t.Context(), "dep_next", l.ID)
		if err := ended(t, "the next build on "+on, end); err != nil {
			t.Error(err)
		}
	}
}

// Builds that wait go by what the list is now, and by the one they inherit once it is gone.
func TestListChangesWhileABuildWaits(t *testing.T) {
	f := listed(t, newDB(t), nil)
	g := hold(make(chan struct{}))
	a, b, c := f.add("a", mine, g.build), f.add("b", mine, nil), f.add("c", mine, nil)
	l := f.save(BuildList{Name: "Fast", Pool: []string{a.id}, Strategy: placement.BuildAuto})
	f.save(BuildList{ID: DefaultList, Name: "Default", Pool: []string{c.id}, Strategy: placement.BuildSpare})
	_, first := f.begin(t.Context(), "dep_1", l.ID)
	eventually(t, "a builds", func() bool { return a.count() == 1 })

	wait := func(id string) <-chan error {
		o, end := f.begin(t.Context(), id, l.ID)
		eventually(t, id+" waits", func() bool { return strings.Contains(o.said(), "in the queue") })
		return end
	}
	changed := wait("dep_2")
	l.Pool = []string{b.id}
	l = f.save(l)
	if err := ended(t, "the one that waited for a", changed); err != nil || b.count() != 1 {
		t.Errorf("%v, b built %d", err, b.count())
	}

	l.Pool = []string{a.id}
	l = f.save(l)
	gone := wait("dep_3")
	if err := f.o.Lists.Remove(t.Context(), l.ID); err != nil {
		t.Fatal(err)
	}
	if err := ended(t, "the one without a list", gone); err != nil || c.count() != 1 || f.Here() != 0 {
		t.Errorf("%v, c built %d", err, c.count())
	}
	close(g)
	if err := ended(t, "the one that ran all the time", first); err != nil || a.count() != 1 {
		t.Errorf("%v, a built %d", err, a.count())
	}
}

// Turns go on where they were after a restart, and a fallback in between takes none.
func TestTurnsGoOnAfterARestart(t *testing.T) {
	db, l, built := newDB(t), BuildList{}, []string{}
	for run := range 3 {
		f := listed(t, db, nil)
		for _, n := range []string{"a", "b", "c", "spare"} {
			f.add(n, mine, func(ctx context.Context, c *call) error { built = append(built, c.m.id[3:]); return good(ctx, c) })
		}
		if run == 0 {
			l = f.save(BuildList{Name: "Turns", Pool: []string{"nd_a", "nd_b", "nd_c"}, Strategy: placement.BuildTurns, Fallbacks: []string{"nd_spare"}})
		}
		pool := func(role string) {
			for _, id := range l.Pool {
				f.change(id, func(p *nodes.BuildPlace) { p.Role = role })
			}
		}
		one := func(n int) {
			_, end := f.begin(t.Context(), fmt.Sprintf("dep_%d_%d", run, n), l.ID)
			if err := ended(t, "a build", end); err != nil {
				t.Fatal(err)
			}
		}
		one(0)
		pool(nodes.RoleServices)
		one(1)
		pool(nodes.RoleBuilds)
		if run == 2 {
			one(2)
		}
	}
	if got := strings.Join(built, " "); got != "a spare b spare c spare a" {
		t.Error(got)
	}
}

// A list keeps the server free. That holds while the database does not say so, and
// when no other machine builds any more.
func TestServerThatAListKeepsFree(t *testing.T) {
	db := newDB(t)
	before := listed(t, db, nil)
	before.add("a", mine, nil)
	l := before.save(BuildList{Name: "Not here", Pool: []string{"nd_a"}, Strategy: placement.BuildAuto})
	f := listed(t, db, nil) // the server started again, and no machine is there yet
	db.down.Store(true)
	if !f.Offers() {
		t.Fatal("nobody would ask where it may build")
	}
	o, end := f.begin(t.Context(), "dep_1", l.ID)
	a := f.add("a", mine, nil)
	eventually(t, "it says what it waits for", func() bool { return strings.Contains(o.said(), errDown.Error()) })
	time.Sleep(300 * time.Millisecond)
	if a.count()+f.Here() != 0 || strings.Contains(o.said(), "built by") {
		t.Fatalf("it was built although nobody knew where it may be:\n%s", o.said())
	}
	db.down.Store(false)
	if err := ended(t, "the build", end); err != nil || a.count() != 1 {
		t.Fatalf("%v, a built %d", err, a.count())
	}

	for _, what := range []string{"for services only", "removed"} {
		if what == "removed" {
			f.mu.Lock()
			f.places = nil
			f.mu.Unlock()
			if err := f.o.Lists.Forget(t.Context(), a.id); err != nil {
				t.Fatal(err)
			}
		}
		f.change(a.id, func(p *nodes.BuildPlace) { p.Role = nodes.RoleServices })
		if !f.Offers() {
			t.Errorf("a is %s: nobody would ask whether the server may", what)
		}
		o, end := f.begin(t.Context(), "dep_2", l.ID)
		var none *Nothing
		if err := ended(t, "a build without a machine", end); !errors.As(err, &none) || strings.Contains(o.said(), "built by") {
			t.Errorf("a is %s: %v\n%s", what, err, o.said())
		}
	}
}

// Nobody's change to a list is lost: not with two at once, not when the list Default
// was reset in between, and not for ever when the database's answer got lost.
func TestTwoChangeOneList(t *testing.T) {
	db := newDB(t)
	f := listed(t, db, nil)
	f.add("a", mine, nil)
	l := f.save(BuildList{Name: "Fast", Pool: []string{"nd_a"}, Strategy: placement.BuildAuto})
	change := func(l BuildList, name string) error {
		l.Name = name
		_, err := f.o.Lists.Save(t.Context(), l)
		return err
	}
	refused := func(err error) bool { var p *Problem; return errors.As(err, &p) && p.Code == "list_changed" }

	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = change(l, fmt.Sprintf("Fast %d", i)) })
	}
	wg.Wait()
	won := -1
	for i, err := range errs {
		if err == nil && won < 0 {
			won = i
		} else if !refused(err) {
			t.Errorf("%d: %v", i, err)
		}
	}
	if now, err := f.o.Lists.Get(t.Context(), l.ID); err != nil || won < 0 || now.Name != fmt.Sprintf("Fast %d", won) || now.Revision != l.Revision+1 {
		t.Errorf("%d won, and it is %+v, %v", won, now, err)
	}

	d, _ := f.o.Lists.Get(t.Context(), DefaultList)
	d.Strategy = placement.BuildRoom
	old := f.save(d)
	if err := f.o.Lists.Remove(t.Context(), DefaultList); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // nobody is faster, and a clock may be this coarse
	f.save(d)                         // somebody else's
	if err := change(old, "Default"); !refused(err) {
		t.Errorf("the change of a list from before it was reset: %v", err)
	}

	l, _ = f.o.Lists.Get(t.Context(), l.ID)
	db.lost.Store(true)
	if err := change(l, "Lost"); err == nil {
		t.Fatal("it did not notice")
	}
	db.lost.Store(false)
	if err := change(l, "Again"); !refused(err) {
		t.Errorf("it was saved already: %v", err)
	}
	l, _ = f.o.Lists.Get(t.Context(), l.ID)
	if err := change(l, "Again"); l.Name != "Lost" || err != nil {
		t.Errorf("%+v, %v", l, err)
	}
}

// A machine was removed while the database did not answer, so it is still in the
// list. That one can be changed all the same, and the machine is gone with it.
func TestListWithARemovedMachine(t *testing.T) {
	db := newDB(t)
	f := listed(t, db, nil)
	f.add("a", mine, nil)
	f.add("b", mine, nil)
	l := f.save(BuildList{Name: "Fast", Pool: []string{"nd_a", "nd_b"}, Strategy: placement.BuildAuto})
	f.mu.Lock()
	f.places = f.places[1:]
	f.mu.Unlock()
	db.down.Store(true)
	if f.o.Lists.Forget(t.Context(), "nd_a") == nil {
		t.Fatal("it did not notice")
	}
	db.down.Store(false)
	l.Name = "Faster"
	if l = f.save(l); len(l.Pool) != 1 || l.Pool[0] != "nd_b" {
		t.Errorf("%+v", l)
	}
	l.Pool = []string{"nd_a", "nd_b"}
	if _, err := f.o.Lists.Save(t.Context(), l); err == nil {
		t.Error("a machine that is not there was added")
	}
}
