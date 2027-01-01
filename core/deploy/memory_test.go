package deploy_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

const mib = 1 << 20

// uses says how much memory each replica of a service has, by its image.
func (w *world) uses(of map[string]int) {
	w.spy.onSpec = func(s *containerv1.WorkloadSpec) {
		for image, n := range of {
			if strings.Contains(s.Image.GetRef(), image) {
				s.RuntimeHints["fake/memoryBytes"] = strconv.Itoa(n * mib)
			}
		}
	}
}

// host is this server, of 16 GiB, at a second of the last quarter of an hour:
// what is left beside Kild's reserve and in swap, and for how much of the last 10 s somebody waited.
func (w *world) host(sec, left, swap int, some float64) deploy.MemoryState {
	return w.engine().Memory(w.ctx, w.reading(sec, left, swap, some))
}

func (w *world) reading(sec, left, swap int, some float64) deploy.HostMemory {
	return deploy.HostMemory{At: w.from.Add(time.Duration(sec) * time.Second), TotalBytes: 16 << 30,
		AvailableBytes: uint64(left+256) * mib, SwapTotalBytes: 4 << 30, SwapFreeBytes: uint64(swap) * mib, PSI: true, PressureSome: some} //nolint:gosec // small
}

func (w *world) state() *domain.Deployment {
	w.t.Helper()
	list, err := w.st.ListDeployments(w.ctx, store.DeploymentFilter{ResourceID: w.resID}, store.Page{Limit: 1})
	must(w.t, err)
	return list.Items[0]
}

// TestMemoryLadder: gentle first. A step at a time, each with time to show, and
// a service sleeps only when all of them were not enough.
func TestMemoryLadder(t *testing.T) {
	w := newWorld(t)
	w.set("memory.priority.default", "low")
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":2,"domains":[{"host":"` + host + `","port":8080}]}}`)
	w.uses(map[string]int{"alpine": 1024})
	paused, told := 0, []string{}
	deploy.IdleSandbox = func(_ context.Context, node string, idle time.Duration) (string, func(context.Context) error) {
		if node != "" || idle != 5*time.Minute {
			t.Errorf("on %q, idle for %s", node, idle)
		}
		if paused > 0 {
			return "", nil // there was one
		}
		return "scratch", func(context.Context) error { paused++; return nil }
	}
	deploy.PressureNotify = func(_ context.Context, projectID, _, resID, title, body string) {
		told = append(told, projectID+" "+resID+" "+title+": "+body)
	}
	t.Cleanup(func() { deploy.IdleSandbox, deploy.PressureNotify = nil, nil })
	w.boot(nil)
	w.up("v1")

	kinds := func(s deploy.MemoryState) (out []string) {
		for _, x := range slices.Backward(s.Steps) {
			out = append(out, x.Kind+" "+strconv.FormatUint(x.FreedBytes/mib, 10))
		}
		return out
	}
	for _, c := range []struct {
		sec, left int
		some      float64
		state     string
		steps     []string
	}{
		{0, 9000, 0, "fine", nil},
		{10, 400, 0, "tight", []string{"reclaim 64"}},
		{12, 400, 0, "tight", []string{"reclaim 64"}}, // the next step has its time
		{20, 400, 15, "short", []string{"reclaim 128"}},
		{30, 400, 15, "short", []string{"reclaim 384"}}, // low priority: more than its cold memory
		{40, 400, 15, "short", []string{"reclaim 384", "sandbox 0"}},
		{50, 400, 15, "short", []string{"reclaim 384", "sandbox 0", "sleep 1497"}},
	} {
		if s := w.host(c.sec, c.left, 4096, c.some); s.State != c.state || !slices.Equal(kinds(s), c.steps) {
			t.Fatalf("after %d s: %s %v, want %s %v (%s)", c.sec, s.State, kinds(s), c.state, c.steps, s.Reason)
		}
		if w.state().State == domain.DeploySleeping != (c.sec == 50) {
			t.Fatalf("after %d s it is %s", c.sec, w.state().State)
		}
	}
	if d := w.state(); paused != 1 || !strings.Contains(d.Message, "The next request wakes it") {
		t.Errorf("%d sandboxes paused, and the service says %q", paused, d.Message)
	}
	if len(told) != 1 || !strings.HasPrefix(told[0], w.proj.ID+" "+w.resID+" Stopped web to protect the host: ") ||
		!strings.Contains(told[0], "programs waited for memory 15% of the last 10 s. Kild first took back 384 MiB of unused memory and paused an unused sandbox, which was not enough. It was low priority, and stopping it frees 1.") {
		t.Errorf("people hear %q", told)
	}
	if order, err := w.eng.PressureOrder(w.ctx, ""); err != nil || len(order) != 0 {
		t.Errorf("it sleeps, and is in line again: %+v %v", order, err)
	}

	_, err := w.eng.WakeResource(w.ctx, w.env.ID, w.resID)
	must(t, err)
	order, err := w.eng.PressureOrder(w.ctx, "")
	if err != nil || len(order) != 1 || order[0].SparedUntil == nil || time.Until(*order[0].SparedUntil) < 9*time.Minute || order[0].FreesBytes >= order[0].MemoryBytes || !order[0].Wakes {
		t.Fatalf("somebody woke it, so others go first: %+v %v", order, err)
	}
	if s := w.host(60, 400, 4096, 15); w.state().State != domain.DeployActive || strings.Count(strings.Join(kinds(s), " "), "sleep") != 1 {
		t.Errorf("one sleep needs time to show: %v", kinds(s))
	}
}

// two deploys big, which a domain leads to, and small, which none does. The world's resource is small then.
func (w *world) two() (big, small *domain.Deployment) {
	w.setSpec(`{"source":{"image":"big"},"config":{"replicas":1,"domains":[{"host":"` + host + `","port":8080}]}}`)
	id := domain.NewID("res")
	r := *w.doc.Resources[w.resID]
	r.Name, r.Hostname, r.Spec = "api", "api", []byte(`{"source":{"image":"small"},"config":{"replicas":1}}`)
	w.doc.Resources[id] = &r
	w.uses(map[string]int{"big": 4096, "small": 2048})
	w.boot(nil)
	big = w.up("web")
	w.resID = id
	return big, w.up("api")
}

// stats makes the backend answer so before it says what its workloads use.
func (w *world) stats(f func(context.Context) error) {
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	w.spy.onStats = f
}

// TestMemoryStatsMissing: a backend that hangs with its machine is no reason to
// let the machine go. What it said last counts, and without that every service would help.
func TestMemoryStatsMissing(t *testing.T) {
	t.Parallel()
	for _, seen := range []bool{true, false} {
		w := newWorld(t)
		big, _ := w.two()
		if seen { // a fine machine keeps its numbers fresh
			w.host(0, 9000, 0, 0)
		}
		w.stats(func(context.Context) error { return errors.New("the backend does not answer") })
		s := w.host(10, 0, 0, 40)
		if len(s.Steps) != 1 || s.Steps[0].Kind != "sleep" || seen && s.Steps[0].ResourceID != big.ResourceID || (s.Steps[0].FreedBytes > 0) != seen {
			t.Errorf("seen before %t: %+v", seen, s)
		}
	}
}

// TestMemoryLoopGoesOn: while a backend hangs the loop goes on reading. It takes
// what comes late, and does not wait for it once a service has to sleep.
func TestMemoryLoopGoesOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.two()
	w.host(0, 600, 0, 0)
	gate, asked := make(chan struct{}), atomic.Int64{}
	w.stats(func(ctx context.Context) error {
		asked.Add(1)
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	look := func(sec, left int, some float64) deploy.MemoryState {
		h := w.reading(sec, left, 0, some)
		start := time.Now()
		w.eng.Look(w.ctx, h)
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("at %d s the loop stood still for %s", sec, d)
		}
		return w.eng.MemoryState("", h)
	}
	if s := look(10, 400, 15); s.State != "short" || len(s.Steps) != 0 {
		t.Errorf("it is short, and nobody has to sleep yet: %+v", s)
	}
	if s := look(12, 400, 15); s.State != "short" || asked.Load() != 1 {
		t.Errorf("asked %d times: %+v", asked.Load(), s)
	}
	look(14, 0, 40)
	for end := time.Now().Add(8 * time.Second); len(w.eng.MemoryState("", w.reading(14, 0, 0, 40)).Steps) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("nobody sleeps while the backend hangs")
		}
	}
	look(80, 400, 15)
	close(gate)
	if s := w.host(82, 9000, 0, 0); s.State != "fine" { // the step that waited for the backend is not due any more
		t.Errorf("%+v", s)
	}
}

// TestSwapNobodyMayUse: free swap does not hold up the end of the memory when
// what holds that may not go there. Nothing is taken from a service with a limit either.
func TestSwapNobodyMayUse(t *testing.T) {
	t.Parallel()
	for i, limit := range []string{"", `,"memoryLimit":4294967296,"memorySwap":"off"`, `,"memoryLimit":4294967296,"memorySwap":"off"`} {
		w := newWorld(t)
		w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1` + limit + `}}`)
		w.uses(map[string]int{"alpine": 3072})
		w.boot(nil)
		w.up("v1")
		w.eng.Stuck(0)
		switch i {
		case 1:
			w.eng.Stuck(2800 * mib)
		case 2:
			w.host(-10, 9000, 4096, 0) // Kild runs in a container and sees no cgroups, but its backend names the limit
		}
		h := w.reading(0, 0, 4096, 0)
		h.AvailableBytes, h.AnonBytes = 100*mib, 2900*mib
		s := w.eng.Memory(w.ctx, h)
		if kind := s.Steps[0].Kind; len(s.Steps) != 1 || (kind == "sleep") != (limit != "") || (kind == "reclaim") != (limit == "") {
			t.Errorf("%d: %+v", i, s)
		}
	}
}

// TestOneServiceFillsTheMachine: without a limit of its own a service that holds
// nearly all memory is not at its limit, whatever number its backend gives.
func TestOneServiceFillsTheMachine(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1}}`)
	w.waits(15 * 1024)
	w.boot(nil)
	w.up("v1")
	for sec := range 20 {
		w.host(2*sec, 400, 0, 60)
	}
	if d := w.state(); d.State != domain.DeploySleeping {
		t.Errorf("it is %s: %+v", d.State, w.eng.MemoryState("", w.reading(40, 400, 0, 60)))
	}
}

// waits says how much memory each replica uses, and that it waits for more.
func (w *world) waits(n int) {
	w.spy.onSpec = func(s *containerv1.WorkloadSpec) {
		s.RuntimeHints["fake/memoryBytes"], s.RuntimeHints["fake/memoryPressure"] = strconv.Itoa(n*mib), "60"
	}
}

// TestOwnLimitIsNoAlarm: a service that waits because of its own limit is its own
// problem, however long. When its backend does not answer any more, nobody knows
// who waits, and then the machine does.
func TestOwnLimitIsNoAlarm(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1,"memoryLimit":4294967296}}`)
	w.waits(4096)
	w.boot(nil)
	w.up("v1")
	for sec := range 40 {
		if s := w.host(2*sec, 400, 0, 60); s.State != "tight" || len(s.Steps) != 0 || !strings.Contains(s.Reason, "at its own memory limit") {
			t.Fatalf("after %d s: %+v", 2*sec, s)
		}
	}
	if waited, err := w.eng.WaitForMemory(w.ctx, time.Now(), func(why string) { t.Error(why) }); waited || err != nil {
		t.Errorf("a build waits for it: %v", err)
	}
	w.stats(func(context.Context) error { return errors.New("the backend does not answer") })
	w.host(90, 400, 0, 60)
	if s := w.host(100, 400, 0, 60); s.State != "short" || w.state().State != domain.DeploySleeping {
		t.Errorf("%+v", s)
	}
}

// TestTellingTakesLong: the loop goes on while people are told that nothing helps.
func TestTellingTakesLong(t *testing.T) {
	gate := make(chan struct{})
	deploy.PressureNotify = func(context.Context, string, string, string, string, string) { <-gate }
	t.Cleanup(func() { deploy.PressureNotify = nil })
	w := newWorld(t)
	w.set("memory.priority.default", "critical")
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1}}`)
	w.uses(map[string]int{"alpine": 4096})
	w.boot(nil)
	w.up("v1")
	start := time.Now()
	w.eng.Look(w.ctx, w.reading(0, 0, 0, 40))
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it stood still for %s", d)
	}
	close(gate)
	if s := w.host(2, 0, 0, 40); len(s.Steps) != 1 || s.Steps[0].Kind != "none" {
		t.Errorf("%+v", s.Steps)
	}
}

// TestReplacedMeanwhile: a new deployment took over while its memory was looked at. Nobody hears that it was stopped.
func TestReplacedMeanwhile(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1}}`)
	w.uses(map[string]int{"alpine": 4096})
	w.boot(nil)
	d := w.up("v1")
	w.stats(func(context.Context) error {
		return w.st.Tx(w.ctx, func(tx store.Tx) error {
			_, err := tx.TransitionDeployment(w.ctx, d.ID, d.State, domain.DeployDraining, "", "")
			return err
		})
	})
	if s := w.host(0, 0, 0, 40); len(s.Steps) != 0 {
		t.Errorf("%+v", s.Steps)
	}
}

// TestMemorySleepFails: one that cannot be stopped runs on and is not shown as
// asleep, and does not hold up the next, a step later. One that no request reaches says how it starts again.
func TestMemorySleepFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	web, api := w.two()
	w.set("placement.ask_timeout", 2000)
	hangs := atomic.Bool{}
	w.spy.mu.Lock()
	w.spy.noStop = func(id string) error {
		if strings.HasPrefix(id, web.ID) {
			hangs.Store(true)
			return errors.New("the backend does not answer")
		}
		return nil
	}
	w.spy.onList = func([]*containerv1.Workload) { // nor does it say in time what runs
		if hangs.Load() {
			time.Sleep(2200 * time.Millisecond)
		}
	}
	w.spy.mu.Unlock()

	if s := w.host(0, 0, 0, 40); len(s.Steps) != 0 || w.state().State != domain.DeployActive {
		t.Fatalf("web goes first, and does not stop: %+v", s)
	}
	hangs.Store(false)
	if d, err := w.st.GetDeployment(w.ctx, web.ID); err != nil || d.State != domain.DeployActive || !strings.Contains(d.Message, "did not stop it: the backend does not answer") {
		t.Errorf("web runs on: %s %q %v", d.State, d.Message, err)
	}
	if s := w.host(2, 0, 0, 40); len(s.Steps) != 0 {
		t.Errorf("one failure after another: %+v", s)
	}
	s := w.host(10, 0, 0, 40)
	if len(s.Steps) != 1 || s.Steps[0].ResourceID != api.ResourceID || !strings.Contains(s.Reason, "almost no memory is left") {
		t.Fatalf("api is next: %+v", s)
	}
	if d := w.state(); d.State != domain.DeploySleeping || !strings.Contains(d.Message, "No request wakes it, so start it again when there is room") {
		t.Errorf("%s: %q", d.State, d.Message)
	}
	w.spy.mu.Lock()
	w.spy.noStop = nil
	w.spy.mu.Unlock()
	if s := w.host(80, 0, 0, 40); len(s.Steps) != 2 || s.Steps[0].ResourceID != web.ResourceID {
		t.Errorf("web is asked again: %+v", s)
	}
}

// TestMemoryCleanupFails: a service that stopped sleeps, also when what is left of
// it cannot be cleaned up. Started again it would take back what it just freed. Its
// next wake starts it anew: what was left behind has ended, and is no crash.
func TestMemoryCleanupFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	web, _ := w.two()
	w.spy.mu.Lock()
	w.spy.noClean = errors.New("the backend does not answer")
	w.spy.mu.Unlock()
	s := w.host(0, 0, 0, 40)
	d, err := w.st.GetDeployment(w.ctx, web.ID)
	must(t, err)
	if len(s.Steps) != 1 || s.Steps[0].ResourceID != web.ResourceID || d.State != domain.DeploySleeping || len(w.workloads(web.ID)) != 1 {
		t.Errorf("it is %s: %+v", d.State, s)
	}
	w.spy.mu.Lock()
	w.spy.noClean = nil
	w.spy.mu.Unlock()
	if d, err := w.engine().WakeResource(w.ctx, w.env.ID, web.ResourceID); err != nil || d.State != domain.DeployActive || len(w.workloads(web.ID)) != 1 {
		t.Errorf("it wakes up: %+v %v", d, err)
	}
}

// TestReclaimGivesLess: what counts is what came back, not what was asked for.
func TestReclaimGivesLess(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1}}`)
	w.uses(map[string]int{"alpine": 100})
	w.boot(nil)
	w.up("v1")
	if s := w.host(0, 400, 4096, 0); len(s.Steps) != 1 || s.Steps[0].FreedBytes/mib != 22 { // a quarter of the 90 MiB that are its own
		t.Errorf("asked for 64 MiB: %+v", s.Steps)
	}
	w.set("memory.reclaim.enabled", false)
	if s := w.host(20, 400, 4096, 0); s.State != "tight" || len(s.Steps) != 1 {
		t.Errorf("it is off: %+v", s)
	}
}
