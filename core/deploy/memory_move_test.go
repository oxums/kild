package deploy_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// Paused services give their memory to swap in a quiet moment (D467, memory_move.go).

// mover looks at the server's memory as its loop does, and sees each step that takes some from a paused service.
type mover struct {
	w *world

	looking sync.Mutex // only one looks at a time, as the loop does
	sec     int        // of the next reading

	disk time.Duration // that requests took since it started

	mu    sync.Mutex
	hold  bool     // a step stands in the middle until somebody ends it
	on    int      // steps under way
	began []string // the deployments they took from
}

// moves makes the world's machine one where a paused service may give its memory at once. Call it before boot.
func (w *world) moves() *mover {
	w.t.Helper()
	w.set("deploy.sleep.pause_quiet", 200)
	w.set("memory.paused.after", 1)
	w.set("memory.quiet.learn", 0)
	w.set("memory.quiet.for", 10_000)
	m := &mover{w: w, sec: 1000} // after everything that the test pauses
	w.spy.mu.Lock()
	w.spy.onReclaim = func(ctx context.Context, r *containerv1.ReclaimRequest) error {
		w.spy.mu.Lock()
		dep := w.spy.handles[r.Handle]
		w.spy.mu.Unlock()
		return m.step(ctx, dep)
	}
	w.spy.mu.Unlock()
	return m
}

func (m *mover) step(ctx context.Context, workload string) error {
	m.mu.Lock()
	m.began = append(m.began, workload)
	m.on++
	hold := m.hold
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.on--
	}()
	if hold {
		<-ctx.Done()
	}
	return ctx.Err()
}

func (m *mover) holds(yes bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hold = yes
}

// quiet is a reading of a machine that has nothing to do, 10 s after the last one.
func (m *mover) quiet() deploy.HostMemory {
	h := m.w.reading(m.sec, 9000, 4096, 0)
	h.Waits = hostmem.Waits{KnowsDisk: true, KnowsCPU: true}
	m.sec += 10
	return h
}

func (m *mover) look(n int) {
	m.looking.Lock()
	defer m.looking.Unlock()
	for range n {
		m.w.engine().Look(m.w.ctx, m.quiet())
		time.Sleep(5 * time.Millisecond) // for what it sets off
	}
}

// steps is how many took from a deployment, or from any.
func (m *mover) steps(dep string) (n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.began {
		if strings.HasPrefix(id, dep) {
			n++
		}
	}
	return n
}

func (m *mover) running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.on > 0
}

// inStep looks until a step that takes from d is under way.
func (m *mover) inStep(d *domain.Deployment) {
	m.w.t.Helper()
	before := m.steps(d.ID)
	m.w.eventually("a step takes from it", func() bool { m.look(1); return m.steps(d.ID) > before && m.running() })
}

// free says that the disk belongs to somebody else now: what was under way ends at once, and nothing begins.
func (m *mover) free(why string) {
	m.w.t.Helper()
	for end := time.Now().Add(time.Second); m.running(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			m.w.t.Errorf("%s, and a step takes its memory on", why)
			break
		}
	}
	before := m.steps("")
	m.look(8)
	if n := m.steps("") - before; n > 0 {
		m.w.t.Errorf("%s, and %d more steps began", why, n)
	}
}

// TestWakeWhileMemoryMoves: who wakes up needs the disk. A step that takes from it, or from another service
// on the machine, ends before its processes go on, and none begins until it is awake.
func TestWakeWhileMemoryMoves(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	m := w.moves()
	web, api := w.two()
	w.eng.SwapIs(nvme)
	web, api = w.frozenNow(web), w.frozenNow(api)
	m.holds(true)
	w.onPause(func(_ string, on bool) error {
		if !on {
			m.free("one wakes up")
		}
		return nil
	})
	wake := func(d *domain.Deployment) {
		t.Helper()
		m.inStep(web) // the longest paused one
		if _, err := w.engine().WakeNow(w.ctx, w.env.ID, d.ResourceID); err != nil || w.starts() != 0 {
			t.Fatalf("%v, %d starts", err, w.starts())
		}
		w.waitState(d.ID, domain.DeployActive, time.Second)
	}
	wake(api)
	wake(web)
	m.free("nobody is paused any more")
}

// TestStopWhileMemoryMoves: a program that is to stop needs its memory, and has only so long for it. What takes
// some of it ends before it is asked to, and nothing begins until it is gone.
func TestStopWhileMemoryMoves(t *testing.T) {
	t.Parallel()
	for why, does := range map[string]func(w *world, m *mover, d *domain.Deployment){
		"somebody stops it": func(w *world, _ *mover, d *domain.Deployment) {
			_, err := w.engine().PauseResource(w.ctx, w.env.ID, d.ResourceID, "", nil)
			must(w.t, err)
		},
		"a new version takes its place": func(w *world, _ *mover, _ *domain.Deployment) { w.up("v2") },
		"the setting is switched off": func(w *world, _ *mover, _ *domain.Deployment) {
			w.setSpec(strings.Replace(string(w.doc.Resources[w.resID].Spec), `"pauseWhenSleeping":true`, `"pauseWhenSleeping":false`, 1))
			w.saved()
		},
		"the machine runs out of memory": func(w *world, m *mover, _ *domain.Deployment) {
			m.looking.Lock()
			defer m.looking.Unlock()
			w.engine().Look(w.ctx, w.reading(m.sec, 0, 0, 40))
			m.sec += 10
		},
	} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.t = t
			m := w.moves()
			w.set("deploy.sleep.check_interval", 1000) // who looks at the setting
			w.uses(map[string]int{"grafana": 1024})
			w.boot(nil)
			w.eng.SwapIs(nvme)
			d := w.frozen()
			m.holds(true)
			m.inStep(d)
			var once sync.Once
			w.spy.mu.Lock()
			w.spy.noStop = func(id string) error {
				if strings.HasPrefix(id, d.ID) {
					once.Do(func() { m.free("it is about to be told to stop") })
				}
				return nil
			}
			w.spy.mu.Unlock()
			does(w, m, d)
			w.eventually("nothing of it is left", func() bool { return len(w.workloads(d.ID)) == 0 })
		})
	}
}

// TestQuietMoments: a day of a machine with one service that is paused and one that runs. Nothing moves before Kild
// knows what is usual, nor while others need the disk. What Kild itself writes is not taken for others. A machine
// that is short of memory has no time for that: what is paused gives first then, and nobody who runs has to sleep.
func TestQuietMoments(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	m := w.moves()
	w.set("memory.quiet.learn", 3*3_600_000)
	w.set("memory.quiet.for", 60_000)
	web, api := w.two()
	w.eng.SwapIs(nvme)
	web = w.frozenNow(web)
	left, swap := 9000, 4096
	knows := true
	// goes lets time go by with the disk so busy, and says how many steps took from web in it.
	goes := func(long time.Duration, busy int) int {
		t.Helper()
		before := m.steps(web.ID)
		wrote := false
		for range long / (10 * time.Second) {
			h := w.reading(m.sec, left, swap, 0)
			m.sec += 10
			load := busy
			if wrote { // since the last reading
				load = 95
			}
			m.disk += 10 * time.Second * time.Duration(load) / 100
			if knows {
				h.Waits = hostmem.Waits{Disk: m.disk, KnowsDisk: true, KnowsCPU: true}
			}
			n := m.steps(web.ID)
			w.eng.Memory(w.ctx, h)
			wrote = m.steps(web.ID) > n
		}
		if n := m.steps(api.ID); n > 0 {
			t.Fatalf("%d steps took from one that runs", n)
		}
		return m.steps(web.ID) - before
	}
	is := func(what string, n int, want bool) {
		t.Helper()
		if n > 0 != want {
			t.Fatalf("%s: %d steps", what, n)
		}
	}
	is("nobody knows what is usual", goes(175*time.Minute, 5), false)
	goes(6*time.Minute, 5)
	if n := goes(10*time.Minute, 5); n < 25 {
		t.Fatalf("its own writes keep it from going on: %d steps in 60 readings", n)
	}
	goes(20*time.Second, 60)
	is("a backup runs", goes(30*time.Minute, 60), false)
	is("it is over for half a minute", goes(30*time.Second, 5), false)
	is("it is over", goes(2*time.Minute, 5), true)
	knows = false
	is("nobody knows how busy it is now", goes(10*time.Minute, 0), false)
	knows = true
	goes(20*time.Second, 5)
	swap = 1050
	is("the rest of the swap is for those that run", goes(10*time.Minute, 5), false)

	swap, left = 4096, 400
	is("busy, and the machine has little memory left", goes(2*time.Minute, 90), true)
	if d := w.state(); d.State != domain.DeployActive {
		t.Errorf("one that runs was put to sleep: %q", d.Message)
	}
	if d, err := w.st.GetDeployment(w.ctx, web.ID); err != nil || !deploy.Frozen(d) {
		t.Errorf("what is paused was stopped, and there was room in swap: %+v %v", d, err)
	}
}

// TestWhoKeepsItsMemory: some do not want it on a disk, and on some machines it would take minutes to come back.
// That holds as well on a machine with little memory left where nobody waits: it can stay so for days.
func TestWhoKeepsItsMemory(t *testing.T) {
	t.Parallel()
	hdd := hostmem.NewArea(hostmem.SwapArea{Name: "/swapfile", Device: "hdd", SizeBytes: 4 << 30})
	noLimits := func(w *world) { w.spy.can = func(x *containerv1.Capabilities) { x.SwapLimit = nil } }
	for why, c := range map[string]struct {
		config string
		area   hostmem.SwapArea
		set    func(w *world)
	}{
		"swap is on a hard disk":                        {area: hdd},
		"the system manages it":                         {area: nvme, set: func(w *world) { w.set("memory.swap.server", "system") }},
		"its Swap is off":                               {area: nvme, config: `,"memorySwap":"off"`},
		"its Swap is off, and its backend has no limit": {area: nvme, config: `,"memorySwap":"off"`, set: noLimits},
		"it is critical":                                {area: nvme, config: `,"memoryPriority":"critical"`},
	} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.t = t
			m := w.moves()
			w.uses(map[string]int{"grafana": 1024})
			if c.set != nil {
				c.set(w)
			}
			w.boot(nil)
			w.eng.SwapIs(c.area)
			w.pauseable(c.config)
			d := w.freeze(w.up("v1"))
			for range 13 { // two looks, and it has its limit. Nobody knows yet how busy the disk is
				w.host(m.sec, 9000, 4096, 0)
				m.sec += 10
			}
			for range 30 {
				w.eng.Memory(w.ctx, m.quiet())
			}
			if n := m.steps(d.ID); n > 0 {
				t.Errorf("%d steps in a quiet moment", n)
			}
			before := m.steps(d.ID)
			for range 12 {
				w.host(m.sec, 400, 4096, 0)
				m.sec += 10
			}
			if n := m.steps(d.ID) - before; n > 0 && c.config == "" { // else the kernel gives nothing, and it is not asked again for a while
				t.Errorf("%d steps, and nobody waits for memory", n)
			}
		})
	}
}

// swapped moves about half of what each replica of d has to swap, and looks at it.
func (m *mover) swapped(d *domain.Deployment) {
	m.w.t.Helper()
	c, err := m.w.spy.HostComponents.Container(m.w.inst["c"])
	must(m.w.t, err)
	for _, x := range m.w.workloads(d.ID) {
		for range 2 { // the fake gives a quarter at a time
			_, err := c.Reclaim(m.w.ctx, connect.NewRequest(&containerv1.ReclaimRequest{Handle: x.Handle, Bytes: 250 * mib}))
			must(m.w.t, err)
		}
	}
	m.w.engine().Relist()
	m.sec += 60
	m.w.engine().Memory(m.w.ctx, m.quiet())
}

// TestStopWithMemoryInSwap: what a program does when it is asked to stop (a dump, a last flush) needs its memory
// back first, one page after another, which takes far longer than deploy.stop.grace allows for. It is not killed
// in the middle of that.
func TestStopWithMemoryInSwap(t *testing.T) {
	t.Parallel()
	for why, does := range map[string]func(w *world, d *domain.Deployment){
		"somebody stops it": func(w *world, d *domain.Deployment) {
			_, err := w.engine().PauseResource(w.ctx, w.env.ID, d.ResourceID, "", nil)
			must(w.t, err)
		},
		"a new version takes its place": func(w *world, _ *domain.Deployment) { w.up("v2") },
	} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.t = t
			m := w.moves()
			w.uses(map[string]int{"grafana": 1024})
			w.boot(nil)
			w.eng.SwapIs(nvme)
			d := w.frozen()
			m.swapped(d)
			does(w, d)
			w.eventually("nothing of it is left", func() bool { return len(w.workloads(d.ID)) == 0 })
			w.spy.mu.Lock()
			defer w.spy.mu.Unlock()
			n := 0
			for _, r := range w.spy.stops {
				if strings.HasPrefix(w.spy.handles[r.Handle], d.ID) {
					if n++; r.GracePeriodMs <= 1000 { // 500 MiB at 16 MiB/s, and deploy.stop.grace is 100 ms here
						t.Errorf("with 500 MiB in swap it is killed after %d ms", r.GracePeriodMs)
					}
				}
			}
			if n == 0 {
				t.Error("the test means nothing: nobody asked it to stop")
			}
		})
	}
}

// TestReadyAfterSwap: one whose memory comes back from swap is slow to answer at first. It is waited for longer, and
// not started anew, which would lose all that it has in memory. So it is right after Kild itself started again.
func TestReadyAfterSwap(t *testing.T) {
	t.Parallel()
	for why, again := range map[string]bool{"Kild was there": false, "Kild started again": true} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.t = t
			m := w.moves()
			w.set("deploy.sleep.pause_ready", 300)
			w.uses(map[string]int{"grafana": 1024})
			w.boot(nil)
			w.eng.SwapIs(nvme)
			d := w.frozen()
			m.swapped(d)
			if again {
				w.kill()
				w.boot(nil)
			}
			var mu sync.Mutex
			var goesOn time.Time
			w.onPause(func(_ string, on bool) error {
				mu.Lock()
				defer mu.Unlock()
				if !on && goesOn.IsZero() {
					goesOn = time.Now()
				}
				return nil
			})
			w.reports(func(list []*containerv1.Workload) {
				mu.Lock()
				defer mu.Unlock()
				for _, x := range list {
					if x.PausedAtMs == 0 && !goesOn.IsZero() && time.Since(goesOn) < time.Second {
						x.Health = containerv1.Health_HEALTH_STARTING
					}
				}
			})
			if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err != nil || w.starts() != 0 {
				t.Errorf("%v, and %d replicas were started anew\n%s", err, w.starts(), w.logs.all())
			}
			w.spy.mu.Lock()
			defer w.spy.mu.Unlock()
			for _, r := range w.spy.unpaused {
				if r.ReadAhead == 0 {
					t.Error("nobody reads its memory back")
				}
			}
		})
	}
}

// TestShortNapsStay: one that always wakes after a moment keeps its memory for as long as that, and gives it
// once it stays paused for longer than it ever did.
func TestShortNapsStay(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	m := w.moves()
	w.uses(map[string]int{"grafana": 1024})
	w.boot(nil)
	w.eng.SwapIs(nvme)
	d := w.frozen()
	for range 2 {
		time.Sleep(1500 * time.Millisecond)
		_, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID)
		must(t, err)
		d = w.freeze(d)
	}
	since := w.engine().FrozenServices()[0].Since
	at := func(after time.Duration) deploy.HostMemory {
		h := m.quiet()
		h.At = since.Add(after)
		return h
	}
	for _, after := range []time.Duration{-20 * time.Second, -10 * time.Second, time.Second} {
		w.eng.Memory(w.ctx, at(after))
	}
	if n := m.steps(d.ID); n != 0 {
		t.Fatalf("it wakes again in a moment, and %d steps took its memory", n)
	}
	for _, after := range []time.Duration{11 * time.Second, 21 * time.Second, 31 * time.Second} {
		w.eng.Memory(w.ctx, at(after))
	}
	if m.steps(d.ID) == 0 {
		t.Error("it stays paused for longer than it ever was, and keeps its memory")
	}
}

// TestMemoryMovesOnMachines: each machine does its own. One that hangs in the middle of a step holds up neither another
// machine nor a wake, and a wake that begins just before a step has the disk for itself.
func TestMemoryMovesOnMachines(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "berlin", "tokyo")
	w := c.world
	m := w.moves() // the calls to a machine are seen on the wire (onCall)
	w.set("deploy.sleep.pause_check", 100)
	c.boot(nil)
	c.inst["c"] = "agent:container"
	add := func(name, node string) *domain.Deployment {
		t.Helper()
		id, r := domain.NewID("res"), *c.doc.Resources[c.resID]
		r.Name, r.Hostname = name, name
		c.doc.Resources[id], c.resID = &r, id
		c.service(map[string]any{"domains": nil, "replicas": 1, "pauseWhenSleeping": true, "placement": map[string]any{"nodes": []string{node}}}, false)
		c.saved()
		return c.freeze(c.up(name))
	}
	var mu sync.Mutex
	began, gone := map[string]int{}, make(chan struct{})
	hangs := ""
	c.mmu.Lock()
	c.onCall = func(node string, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, containerv1connect.ContainerServiceReclaimProcedure) {
			return
		}
		mu.Lock()
		began[node]++
		hang := hangs == node
		mu.Unlock()
		if hang {
			<-r.Context().Done()
			close(gone)
		}
	}
	c.mmu.Unlock()
	look := func(node string) {
		c.change(node, func(x *machine) {
			x.memory = hostmem.Answer{HostMemory: m.quiet(), Swap: &hostmem.Swap{Areas: []hostmem.SwapArea{nvme}}}
		})
		c.eng.LookOn(c.ctx, "nd_"+node)
		time.Sleep(20 * time.Millisecond)
	}
	steps := func(node string) int {
		mu.Lock()
		defer mu.Unlock()
		return began["nd_"+node]
	}
	berlin := add("berlin", "nd_berlin")
	add("other", "nd_berlin")
	add("tokyo", "nd_tokyo")

	mu.Lock()
	hangs = "nd_berlin"
	mu.Unlock()
	c.eventually("a step on berlin", func() bool { look("berlin"); return steps("berlin") > 0 })
	c.eventually("berlin hangs, and tokyo waits for it", func() bool { look("tokyo"); return steps("tokyo") > 1 })
	if _, err := c.engine().WakeNow(c.ctx, c.env.ID, berlin.ResourceID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gone:
	case <-time.After(time.Second):
		t.Error("it is awake, and the step goes on")
	}
	mu.Lock()
	hangs = ""
	mu.Unlock()

	// The loop has looked who wakes up, and the step is about to begin.
	c.freeze(berlin) // the other one is paused for longer, so the next step is to take from that
	before := steps("berlin")
	c.eventually("the next step on berlin", func() bool { look("berlin"); return steps("berlin") > before })
	look("berlin") // this reading has the end of that one in it, so the step after it comes with the next
	before = steps("berlin")
	wakes, goOn, woke := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	c.change("berlin", func(x *machine) {
		x.onSwapBy = func() {
			once.Do(func() {
				go func() {
					_, err := c.engine().WakeNow(c.ctx, c.env.ID, berlin.ResourceID)
					woke <- err
				}()
				<-wakes
			})
		}
	})
	c.mmu.Lock()
	reclaim := c.onCall
	c.onCall = func(node string, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, containerv1connect.ContainerServiceUnpauseProcedure) {
			close(wakes)
			<-goOn
		}
		reclaim(node, r)
	}
	c.mmu.Unlock()
	look("berlin")
	time.Sleep(200 * time.Millisecond)
	if n := steps("berlin") - before; n > 0 {
		t.Errorf("%d steps began while one on that machine woke up", n)
	}
	close(goOn)
	must(t, <-woke)
	before = steps("berlin")
	c.eventually("it is awake, and the other one's memory goes on", func() bool { look("berlin"); return steps("berlin") > before })
}
