package deploy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// Stuck is what of the memory may not go to swap.
func (e *Engine) Stuck(n uint64) { e.press.stuck = func() uint64 { return n } }

// Tell hears what the services' logs are told. Call it before anything is deployed.
func (e *Engine) Tell(f func(string)) {
	e.logs = func(_, _, _ string, lines ...string) { f(strings.Join(lines, "\n") + "\n") }
}

// SwapShareOf is what a replica of a resource may have in the server's swap, in MiB.
func (e *Engine) SwapShareOf(ctx context.Context, r *domain.Resource, envID string) int64 {
	plan := e.planMemory(ctx, &Snapshot{Resource: r}, envID)
	e.press.mu.Lock()
	defer e.press.mu.Unlock()
	n := e.want(&e.press, e.SwapBy(""), &plan, 0, &containerv1.SwapLimit{Ready: true}, false)
	if n == nil {
		return -2
	}
	return *n >> 20
}

// Relist has the next look ask the database which services run, as it does after a minute.
func (e *Engine) Relist() { e.awake.at, e.press.listed = time.Time{}, time.Time{} }

// SwapIs says what the server's swap is made of.
func (e *Engine) SwapIs(areas ...hostmem.SwapArea) { e.press.area = &hostmem.Swap{Areas: areas} }

// Remembers says whether something is known of a node's memory.
func (e *Engine) Remembers(node string) bool {
	e.pressesMu.Lock()
	defer e.pressesMu.Unlock()
	return e.presses[node] != nil
}

// SeenOn is what one look at a machine asks and finds: whether each service there also runs elsewhere,
// and how many of its network's members have a count.
func (e *Engine) SeenOn(ctx context.Context, node string) (elsewhere []bool, counted int) {
	cs, _ := e.servicesOn(ctx, nodeID(node), 0)
	for i := range cs {
		elsewhere = append(elsewhere, cs[i].svc.Elsewhere)
		counted += len(e.trafficOn(ctx, nodeID(node), cs[i].snap.Bindings[KindNetwork]))
	}
	return elsewhere, counted
}

// MemoryOn looks once at the memory of a node, and waits for what that sets off.
func (e *Engine) MemoryOn(ctx context.Context, node string) MemoryState {
	p := e.pressOf(node)
	for wait := true; wait; wait = p.owed {
		e.checkMemory(ctx, p)
		p.work.Wait()
	}
	p.mu.Lock()
	h := p.host
	p.mu.Unlock()
	return e.MemoryState(node, h)
}

// LookOn looks once at the memory of a node, and waits for nothing.
func (e *Engine) LookOn(ctx context.Context, node string) { e.checkMemory(ctx, e.pressOf(node)) }

// Memory looks once at a host whose memory is h, and waits for what that sets off.
func (e *Engine) Memory(ctx context.Context, h HostMemory) MemoryState {
	for wait := true; wait; wait = e.press.owed { // what its services use came late: the next reading takes it
		e.Look(ctx, h)
		e.press.work.Wait()
	}
	return e.MemoryState("", h)
}

// Look looks once and waits for nothing.
func (e *Engine) Look(ctx context.Context, h HostMemory) {
	e.press.mu.Lock()
	e.press.read = func() (HostMemory, error) { return h, nil } // what the look before set off may still ask
	e.press.mu.Unlock()
	e.checkMemory(ctx, &e.press)
}

// A machine that thrashes is slow to answer even this. The loop goes on with
// the last reading, asks only once, and takes the answer when it comes.
func TestSlowReadings(t *testing.T) {
	var e Engine
	p := &e.press
	gate, asked := make(chan struct{}), 0
	p.read = func() (HostMemory, error) {
		if asked++; asked != 2 {
			<-gate
		}
		return HostMemory{At: time.Now(), AvailableBytes: uint64(asked), Waits: hostmem.Waits{KnowsDisk: true, KnowsCPU: true}}, nil //nolint:gosec // small
	}
	if _, err := e.readHost(t.Context(), p, time.Millisecond); err == nil || !strings.Contains(err.Error(), "could not be read within 1ms") {
		t.Fatalf("nothing was ever read: %v", err)
	}
	gate <- struct{}{}
	first, err := e.readHost(t.Context(), p, time.Minute)
	if err != nil || first.AvailableBytes != 1 {
		t.Fatalf("%+v %v", first, err)
	}
	p.hs = append(p.hs, first)
	h, err := e.readHost(t.Context(), p, time.Minute)
	if err != nil || h.AvailableBytes != 2 {
		t.Fatalf("%+v %v", h, err)
	}
	p.hs = append(p.hs, h)
	for range 3 {
		again, err := e.readHost(t.Context(), p, time.Millisecond)
		if err != nil || again.AvailableBytes != 2 || !again.At.After(h.At) {
			t.Fatalf("the last one counts again: %+v %v", again, err)
		}
		if again.Waits != (hostmem.Waits{}) { // its counters did not move, which would be a moment without any work
			t.Fatalf("it says how busy the machine is now: %+v", again.Waits)
		}
		p.hs = append(p.hs, again)
	}
	close(gate)
	if h, err = e.readHost(t.Context(), p, time.Minute); err != nil || h.AvailableBytes != 3 || h.At.Before(p.hs[len(p.hs)-1].At) {
		t.Fatalf("the late one: %+v %v", h, err)
	}
}

func TestSpareGrows(t *testing.T) {
	var p press
	now := time.Now()
	for i, c := range []struct {
		after, keep time.Duration
	}{{0, 10 * time.Minute}, {time.Hour, 20 * time.Minute}, {time.Hour, 40 * time.Minute}, {time.Hour, time.Hour}, {time.Hour - 1, time.Hour}, {time.Hour, 10 * time.Minute}} {
		if i == 1 || i == 2 || i == 3 {
			c.after = 30 * time.Minute
		}
		now = now.Add(c.after)
		if p.slept("web", now, 10*time.Minute, time.Hour); p.spares["web"].keep != c.keep {
			t.Errorf("%d: spared for %s, want %s", i, p.spares["web"].keep, c.keep)
		}
	}
}

// What a stop frees is its own memory, and a service that waits because of its
// own limit is told so once. The limits are those of each replica.
func TestOwnLimitIsSaid(t *testing.T) {
	own := uint64(300 << 20)
	c := pressureCandidate{d: &domain.Deployment{ID: "d1", ResourceID: "r1"}, plan: memoryPlan{Limit: 1 << 30, KillAt: 2 << 30, LowBytes: 7}, svc: hostmem.Service{ID: "d1", Name: "shop"}}
	add := func(w *containerv1.WorkloadStats, gives bool, limit uint64) {
		c.add(workloadUse{WorkloadStats: w, gives: gives, limit: limit}, 90)
	}
	add(&containerv1.WorkloadStats{MemoryBytes: 700 << 20, MemoryAnonBytes: &own, MemoryFileBytes: 200 << 20, MemoryLimitBytes: 500 << 20, SwapBytes: 5, MemoryPressure: 3}, true, 0)
	if s := c.svc; s.Gain != own || s.Swap != 5 || s.AtLimit || s.Fixed || s.Stall != 3 || s.Keep != 7 {
		t.Errorf("one replica: %+v", s)
	}
	add(&containerv1.WorkloadStats{MemoryBytes: 990 << 20, MemoryAnonBytes: &own, MemoryFileBytes: 690 << 20, MemoryPressure: 60}, false, 1<<30)
	if s := c.svc; s.Gain != 2*own || !s.AtLimit || !s.Fixed || s.Stall != 60 || s.Keep != 14 || c.use != 1690<<20 || c.overSoft {
		t.Errorf("the second is at its limit with files, and neither is over it: %+v", s)
	}
	c.svc.Fixed = false
	add(&containerv1.WorkloadStats{MemoryBytes: 1100 << 20}, false, 0)
	if s := c.svc; s.Gain != 2*own+1100<<20 || !s.Fixed || !c.overSoft {
		t.Errorf("a backend that cannot tell them apart, nor take back, and a replica over its limit: %+v", s)
	}
	var said []string
	e := &Engine{logs: func(_, _, _ string, l ...string) { said = append(said, l...) }}
	e.hintLimit(&e.press, "d1", []pressureCandidate{c}, true)
	e.hintLimit(&e.press, "d1", []pressureCandidate{c}, true)
	e.press.hinted = ""
	e.hintLimit(&e.press, "d1", []pressureCandidate{c}, false)
	if len(said) != 2 || !strings.Contains(said[0], "shop is at its own limit of 1 GiB, and the host has room. Raise memoryLimit") || !strings.Contains(said[1], "limit of 1 GiB. Raise") {
		t.Errorf("%q", said)
	}
}

// A build waits while the machine is short of memory. That takes nothing of its
// own time, and it does not wait for ever.
func TestBuildWaitsForMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{st: noStore{}, cfg: config.NewResolver(config.NewMemStore(), nil), log: slog.New(slog.DiscardHandler), logs: func(string, string, string, ...string) {}}
		short := func(is bool) {
			e.press.mu.Lock()
			defer e.press.mu.Unlock()
			v := hostmem.Verdict{State: hostmem.Tight, Reason: "little memory is left"}
			if is {
				v.State = hostmem.Short
			}
			e.press.settle(v, time.Now())
		}
		shortFor := func(d time.Duration) { // as the loop finds it, every 2 s
			short(true)
			go func() {
				for range d / (2 * time.Second) {
					short(true)
					time.Sleep(2 * time.Second)
				}
				short(false)
			}()
		}
		ctx, clock, stop := startClock(t.Context(), time.Minute)
		defer stop()
		snap := &Snapshot{BuiltOn: &BuiltOn{Wait: "it waited when the server stopped"}}
		at, _, over := e.placed(ctx, &domain.Deployment{ID: "d1"}, snap, clock)
		if snap.BuiltOn != nil {
			t.Errorf("the page still says that it waits: %+v", snap.BuiltOn)
		}
		var here build.Place
		var said []string
		in := build.IsolatedBuild{Log: func(l string) { said = append(said, l) }, At: func(p build.Place) {
			at(p)
			on := over()
			if here == (build.Place{}) && p.Wait == "" {
				if on != nil {
					t.Errorf("with one machine the page shows %+v", on)
				}
				return
			}
			if on == nil || on.Wait != p.Wait || on.Name != here.Name || on.Emulated != here.Emulated {
				t.Errorf("the page shows %+v", on)
			}
		}}
		wait := func(what string, want time.Duration) {
			t.Helper()
			start := time.Now()
			if err := e.waitToBuild(ctx, in, here, time.Now()); err != nil || time.Since(start) != want {
				t.Errorf("%s: waited %s, want %s: %v", what, time.Since(start), want, err)
			}
		}
		wait("with room", 0)
		shortFor(5 * time.Minute)
		wait("until it was not short for as long as a step takes", 5*time.Minute+8*time.Second)
		if len(said) != 1 || !strings.HasPrefix(said[0], "Waiting for memory on the server: little memory is left. It starts when there is room, and in 10m0s at the latest") {
			t.Errorf("the log says %q", said)
		}
		here = build.Place{Node: "server", Name: "server", Arch: "amd64", Emulated: true}
		shortFor(10 * time.Minute)
		wait("as long as it may", 10*time.Minute)
		short(true)
		page := in.At
		in.At = nil
		wait("somebody sits in front of it", 0)
		in.At = page
		time.Sleep(59 * time.Second)
		if synctest.Wait(); ctx.Err() != nil {
			t.Fatalf("waiting took its time: %v", context.Cause(ctx))
		}
		time.AfterFunc(time.Second/2, stop)
		short(true)
		if err := e.waitToBuild(ctx, in, here, time.Now()); !errors.Is(err, context.Canceled) {
			t.Errorf("it was cancelled: %v", err)
		}

		var fresh Engine // it only just started, and its loop did not look yet
		fresh.cfg = e.cfg
		fresh.press.read = func() (HostMemory, error) {
			return HostMemory{At: time.Now(), TotalBytes: 16 << 30, AvailableBytes: 1 << 20, PSI: true}, nil
		}
		if why := fresh.memoryShort(""); !strings.Contains(why, "almost no memory is left") {
			t.Errorf("after a restart: %q", why)
		}
	})
}

// Each build waits as long as it may, whenever the machine got short, and time in the queue counts. A
// machine that is short, a little better and short again does not start a wait over.
func TestBuildWaitsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{st: noStore{}, cfg: config.NewResolver(config.NewMemStore(), nil), log: slog.New(slog.DiscardHandler)}
		is := func(s hostmem.State) {
			e.press.mu.Lock()
			defer e.press.mu.Unlock()
			e.press.settle(hostmem.Verdict{State: s, Reason: "little memory is left"}, time.Now())
		}
		done := make(chan struct{})
		go func() { // never better for as long as a step takes
			defer close(done)
			for i := range 800 { // a reading each 3 s, and every sixth is better
				if i%6 == 5 {
					is(hostmem.Tight)
				} else {
					is(hostmem.Short)
				}
				time.Sleep(3 * time.Second)
			}
		}()
		time.Sleep(11*time.Minute + time.Second)
		if e.NoBuilds("") == "" {
			t.Error("it is short, and a build may start on it although others have room")
		}
		for _, queued := range []time.Duration{0, 8 * time.Minute, 20 * time.Minute} {
			start, want, said := time.Now(), max(0, 10*time.Minute-queued), ""
			waited, err := e.WaitForMemory(t.Context(), start.Add(-queued), func(s string) { said = s })
			if took := time.Since(start); waited != (want > 0) || err != nil || took != want || waited && !strings.Contains(said, "in "+want.String()+" at the latest") {
				t.Errorf("after %s in the queue it waited %s, want %s: %v, %q", queued, took, want, err, said)
			}
		}
		<-done
		is(hostmem.Tight)
		time.Sleep(time.Minute)
		if why := e.NoBuilds(""); why != "" {
			t.Errorf("it has been well for a minute: %s", why)
		}
	})
}

// backends are container backends by name. Each has one service of its own name.
type backends struct {
	Components
	gate  func(ctx context.Context, name string) error // it does not answer before this lets it
	waits map[string]float64                           // how much its service waits for memory
	gives map[string]uint64                            // what it takes back from its service
	limit map[string]uint64
}

type backend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	all  backends
	name string
}

func (b backends) Container(name string) (containerv1connect.ContainerServiceClient, error) {
	_, h := containerv1connect.NewContainerServiceHandler(backend{all: b, name: name})
	return containerv1connect.NewContainerServiceClient(&http.Client{Transport: noNetwork{h}}, "http://backend"), nil
}

type noNetwork struct{ http.Handler }

func (h noNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, r); r.Context().Err() != nil {
		return nil, r.Context().Err()
	}
	return w.Result(), nil
}

func (b backend) List(ctx context.Context, _ *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	if err := b.all.gate(ctx, b.name); err != nil {
		return nil, err
	}
	spec := &containerv1.WorkloadSpec{Labels: map[string]string{LabelDeployment: b.name}, Resources: &containerv1.Resources{MemoryBytes: b.all.limit[b.name]}}
	return connect.NewResponse(&containerv1.ListResponse{Workloads: []*containerv1.Workload{{Handle: "h", Spec: spec}}}), nil
}

func (b backend) Stats(_ context.Context, _ *connect.Request[containerv1.StatsRequest], s *connect.ServerStream[containerv1.StatsResponse]) error {
	return s.Send(&containerv1.StatsResponse{Stats: []*containerv1.WorkloadStats{{Handle: "h", MemoryBytes: 1 << 30, MemoryPressure: b.all.waits[b.name]}}})
}

func (b backend) GetCapabilities(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: &containerv1.Capabilities{Reclaim: true}}), nil
}

func (b backend) Reclaim(context.Context, *connect.Request[containerv1.ReclaimRequest]) (*connect.Response[containerv1.ReclaimResponse], error) {
	return connect.NewResponse(&containerv1.ReclaimResponse{Bytes: b.all.gives[b.name]}), nil
}

// brokenStore lists nothing, so what is known of the services stays.
type brokenStore struct{ noStore }

func (brokenStore) ListRecords(context.Context, store.RecordFilter, store.Page) (store.List[*store.Record], error) {
	return store.List[*store.Record]{}, errors.New("the database does not answer")
}

// twoBackends has a service in the backend a, and one in b that waits at its own
// limit. hang makes one of them hang from then on.
func twoBackends(t *testing.T) (e *Engine, hang func(string)) {
	var mu sync.Mutex
	hangs := ""
	e = &Engine{st: brokenStore{}, cfg: config.NewResolver(config.NewMemStore(), nil), log: slog.New(slog.DiscardHandler), logs: func(string, string, string, ...string) {}}
	e.comps = backends{waits: map[string]float64{"b": 50}, limit: map[string]uint64{"b": 1 << 30}, gate: func(ctx context.Context, name string) error {
		mu.Lock()
		stop := name == hangs
		mu.Unlock()
		if stop {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "memory.pressure.stats_timeout", 500, ""); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		e.press.list = append(e.press.list, pressureCandidate{d: &domain.Deployment{ID: n}, container: n, plan: memoryPlan{Priority: PriorityLow},
			snap: Snapshot{Resource: &domain.Resource{}}, svc: hostmem.Service{ID: n, Name: n}})
	}
	return e, func(name string) { mu.Lock(); defer mu.Unlock(); hangs = name }
}

// A backend that hangs does not hide what the others say. What it said last
// counts then, but not that somebody waited; and a request that is given up says nothing about it.
func TestOneBackendHangs(t *testing.T) {
	e, hang := twoBackends(t)
	look := func(ctx context.Context, what string, some, all bool) []hostmem.Service {
		t.Helper()
		cs := slices.Clone(e.press.list)
		if s, a := e.measure(ctx, &e.press, cs); s != some || a != all {
			t.Errorf("%s: some %t, all %t", what, s, a)
		}
		e.count(&e.press, cs, false)
		return services(cs)
	}
	if s := look(t.Context(), "both answer", true, true); s[0].Gain != 1<<30 || s[0].Stall != 0 || s[1].Stall != 50 || !s[1].AtLimit {
		t.Errorf("%+v", s)
	}
	hang("b")
	gone, stop := context.WithCancel(t.Context())
	delete(e.press.uses, "a")
	go func() { // until a has answered
		for in := false; !in; time.Sleep(time.Millisecond) {
			e.press.mu.Lock()
			_, in = e.press.uses["a"]
			e.press.mu.Unlock()
		}
		stop()
	}()
	if s := look(gone, "nobody waits for b any more", true, false); s[1].Stall != 50 {
		t.Errorf("that is no reason to forget it: %+v", s[1])
	}
	late, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if s := look(late, "b hangs", true, false); s[1].Gain != 1<<30 || s[1].Stall != 0 || s[1].AtLimit || !s[1].Fixed || s[0].Gain != 1<<30 {
		t.Errorf("%+v", s)
	}
	hang("")
	if s := look(t.Context(), "b answers again", true, true); s[1].Stall != 50 {
		t.Errorf("%+v", s[1])
	}
	e.press.list = e.press.list[:1]
	if look(t.Context(), "nothing of b runs here any more", true, true); len(e.press.uses) != 1 {
		t.Errorf("what it held still counts: %+v", e.press.uses)
	}
}

// A service that gives no memory back is left alone for a while. Asked at every
// step, it would keep the next class from being asked at all.
func TestGivesNothing(t *testing.T) {
	e, _ := twoBackends(t)
	gives := map[string]uint64{"a": 5}
	b := e.comps.(backends)
	b.gives = gives
	e.comps = b
	asked := func(ask bool) bool {
		cs := slices.Clone(e.press.list[:1])
		e.measure(t.Context(), &e.press, cs)
		e.press.mu.Lock()
		e.count(&e.press, cs, false)
		e.press.mu.Unlock()
		if ask {
			e.takeBack(t.Context(), &e.press, []*pressureCandidate{&cs[0]}, false)
		}
		return !cs[0].svc.Fixed
	}
	if !asked(true) || !asked(false) {
		t.Error("it gave something, and is not asked again")
	}
	if gives["a"] = 0; !asked(true) || asked(false) {
		t.Error("it gave nothing, and is asked again at once")
	}
	e.press.dry["a"] = time.Now().Add(-time.Second)
	if !asked(false) || len(e.press.dry) != 0 {
		t.Error("it is never asked again")
	}
}

// Who comes back by itself goes first, and people are told so.
func TestStartsAgain(t *testing.T) {
	away := map[string]bool{"r1:tcp:25565": true}
	for spec, want := range map[string]bool{
		`{}`: false,
		`{"config":{"domains":[{"host":"a.test","port":80}]}}`:                                   true,
		`{"config":{"domains":[{"kind":"udp","port":80,"publicPort":80}]}}`:                      false,
		`{"config":{"domains":[{"kind":"tcp","port":80,"publicPort":80}]}}`:                      true,
		`{"config":{"domains":[{"kind":"tcp","port":80,"publicPort":25565}]}}`:                   false, // open on another server, from where nothing wakes it
		`{"config":{"domains":[{"kind":"tcp","publicPort":25565},{"host":"a.test","port":80}]}}`: true,
	} {
		if got := startsAgain(&domain.Resource{Kind: domain.KindService, Spec: []byte(spec)}, "r1", away); got != want {
			t.Errorf("%s: %t", spec, got)
		}
	}
	if !startsAgain(&domain.Resource{Kind: domain.KindFunction}, "r1", nil) {
		t.Error("a function starts with its next request")
	}
}

// One service waits at its own limit. That explains the waiting only while
// everybody answers: a backend that hangs may have the services that wait.
func TestOwnLimitAndABackendHangs(t *testing.T) {
	e, hang := twoBackends(t)
	at := time.Now()
	is := func(sec int, want string) {
		t.Helper()
		s := e.Memory(t.Context(), HostMemory{At: at.Add(time.Duration(sec) * time.Second), TotalBytes: 16 << 30, AvailableBytes: 600 << 20, PSI: true, PressureSome: 60})
		if s.State != want || len(s.Steps) != 0 {
			t.Errorf("after %d s it is %s: %s %+v", sec, s.State, s.Reason, s.Steps)
		}
	}
	e.press.listed = at
	is(0, "tight")
	is(10, "tight")
	hang("a")
	is(20, "short")
	is(22, "short")
	hang("")
	is(32, "tight")
}

// slowStore answers when gate is closed: there is nothing in it.
type slowStore struct {
	noStore
	gate chan struct{}
}

func (s slowStore) ListRecords(context.Context, store.RecordFilter, store.Page) (store.List[*store.Record], error) {
	<-s.gate
	return store.List[*store.Record]{}, nil
}

func (s slowStore) ListDeployments(context.Context, store.DeploymentFilter, store.Page) (store.List[*domain.Deployment], error) {
	return store.List[*domain.Deployment]{}, nil
}

// The server starts on a machine that has no memory left, and its first list of
// services takes long. What is due is done when it is there, not a whole step later.
func TestFirstListTakesLong(t *testing.T) {
	gate := make(chan struct{})
	e := &Engine{st: slowStore{gate: gate}, cfg: config.NewResolver(config.NewMemStore(), nil), log: slog.New(slog.DiscardHandler)}
	h := HostMemory{At: time.Now(), TotalBytes: 16 << 30, AvailableBytes: 1 << 20, PSI: true}
	e.Look(t.Context(), h)
	if n := len(e.MemoryState("", h).Steps); n != 0 {
		t.Fatalf("%d steps without knowing any service", n)
	}
	close(gate)
	h.At = h.At.Add(2 * time.Second)
	if s := e.Memory(t.Context(), h); len(s.Steps) != 1 || s.Steps[0].Kind != "none" {
		t.Errorf("%+v", s)
	}
}

// Asking every cgroup can take long too. The loop goes on with what it knew.
func TestSlowWalk(t *testing.T) {
	var e Engine
	gate := make(chan uint64, 1)
	var asked atomic.Int64
	e.press.stuck = func() uint64 { asked.Add(1); return <-gate }
	h := HostMemory{AnonBytes: 1000, SwapFreeBytes: 900}
	ask := func(limit time.Duration, want uint64) {
		t.Helper()
		if e.useless(t.Context(), &e.press, &h, limit); h.UselessBytes != want {
			t.Errorf("%d are useless, want %d", h.UselessBytes, want)
		}
	}
	ask(time.Millisecond, 900) // nobody knows yet, and swap that nobody may use is the worse mistake
	h.AnonBytes = 2000
	gate <- 300
	ask(time.Minute, 200) // 700 could move when it was asked
	ask(time.Millisecond, 200)
	gate <- 2000
	ask(time.Minute, 900)
	if n := asked.Load(); n != 2 {
		t.Errorf("asked %d times", n)
	}
	e.press.uses = map[string]uses{"docker": {stuck: 1500}} // it sees no cgroups, and the backend knows of some
	gate <- 1000                                            // or it sees some of the same
	ask(time.Minute, 400)
}
