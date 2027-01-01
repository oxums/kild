package deploy_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

var nvme = hostmem.NewArea(hostmem.SwapArea{Name: "/swapfile", Device: "nvme", SizeBytes: 4 << 30})

const (
	unset = -2 // no swap limit was given
	any_  = -1
)

// swap is what each replica of a deployment may have in swap, in MiB.
func (w *world) swap(depID string) (out []int64) {
	w.t.Helper()
	for _, x := range w.workloads(depID) {
		switch r := x.Spec.Resources; {
		case r == nil || r.MemorySwapBytes == nil:
			out = append(out, unset)
		case *r.MemorySwapBytes < 0:
			out = append(out, any_)
		default:
			out = append(out, *r.MemorySwapBytes>>20)
		}
	}
	return out
}

func (w *world) limited() int {
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	return w.spy.limited
}

// TestSwapShares: who may have how much in swap follows the machine, the choice for it and
// the service's own setting, on running services and without a deployment (D408, D409).
func TestSwapShares(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":2,"memoryLimit":2147483648}}`)
	w.boot(nil)
	w.eng.SwapIs()
	d := w.up("v1")
	is := func(what string, want int64, changes int) {
		t.Helper()
		if got := w.swap(d.ID); !slices.Equal(got, []int64{want, want}) {
			t.Errorf("%s: %v MiB, want %d", what, got, want)
		}
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		if w.spy.limited != changes {
			t.Errorf("%s: %d changes, want %d", what, w.spy.limited, changes)
		}
		w.spy.limited = 0
	}
	sec := 0
	look := func(total int) { // a minute later
		h := w.reading(sec, 9000, total, 0)
		h.SwapTotalBytes = uint64(total) * mib //nolint:gosec // small
		w.eng.Memory(w.ctx, h)
		sec += 60
	}
	is("the server did not look yet", unset, 0)
	look(0)
	is("no swap", unset, 0)
	w.eng.SwapIs(nvme)
	look(4096)
	is("somebody turned it on", 460, 2) // an eighth of the memory, so an eighth of the 90% that is given out
	look(4096)
	is("nothing changed", 460, 0)
	look(8192)
	is("there is more now", 921, 2)

	w.set("memory.swap.server", "system")
	w.eng.SwapChanged("")
	sec -= 58 // at once, not at the next look
	look(8192)
	is("left to the system", any_, 2)
	w.set("memory.swap.server", "default")
	w.set("memory.swap.manage", "system")
	look(8192)
	is("the default for machines says the same", any_, 0)
	w.set("memory.swap.server", "kild")
	look(8192)
	is("Kild's again", 921, 2)
	look(0)
	is("turned off: what was given stays, and means nothing", 921, 0)

	for setting, want := range map[string]int64{"off": 0, "512MiB": 512, "": 921} {
		look(8192)
		w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":2,"memoryLimit":2147483648,"memorySwap":"` + setting + `"}}`)
		d = w.up("swap " + setting)
		is(fmt.Sprintf("a new version with %q starts with it", setting), want, 0)
		if on, err := w.eng.SwapOf(w.ctx, d.ResourceID); err != nil || len(on) != 1 || on[0].Node != "server" || on[0].AutoBytes == nil || *on[0].AutoBytes>>20 != 921 {
			t.Errorf("with %q auto would be %+v (%v)", setting, on, err)
		}
		if setting == "" {
			continue
		}
		w.eng.Relist()
		w.set("memory.swap.server", "system")
		look(8192)
		is(fmt.Sprintf("%q is the service's own, whoever manages the machine's", setting), want, 0)
		w.set("memory.swap.server", "kild")
	}
}

// TestSwapByPriority: critical services and databases get none, unless a database is of low priority.
func TestSwapByPriority(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind     domain.ResourceKind
		priority string
		want     int64
	}{
		{domain.KindService, "critical", 0}, {domain.KindService, "normal", 256}, {domain.KindService, "low", 460},
		{domain.KindDatabase, "normal", 0}, {domain.KindDatabase, "low", 460}, {domain.KindKV, "normal", 0},
	} {
		w := newWorld(t)
		w.set("memory.priority.normal.swap_percent", 12) // of 2 GiB: less than what is fair
		w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1,"memoryLimit":2147483648,"memoryPriority":"` + c.priority + `"}}`)
		w.boot(nil)
		w.eng.SwapIs(nvme)
		w.host(0, 9000, 4096, 0)
		r := *w.doc.Resources[w.resID]
		r.Kind = c.kind
		res := w.eng.SwapShareOf(w.ctx, &r, w.env.ID)
		if c.priority == "normal" && c.kind == domain.KindService {
			c.want = 245 // 12% of 2 GiB
		}
		if res != c.want {
			t.Errorf("%s of %s priority gets %d MiB, want %d", c.kind, c.priority, res, c.want)
		}
	}
}

// TestSwapWithoutLimit: a service without a memory limit gets its share by what it used at
// most, not by what it uses now, and small changes are left alone.
func TestSwapWithoutLimit(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1}}`)
	w.uses(map[string]int{"alpine": 2048})
	w.boot(nil)
	w.eng.SwapIs(nvme)
	d := w.up("v1")
	if got := w.swap(d.ID); got[0] != unset {
		t.Fatalf("it starts with %d MiB, and nobody knows the machine's swap yet", got[0])
	}
	w.host(0, 9000, 4096, 0)
	first := w.swap(d.ID)[0]
	if first < 100 || first > 460 {
		t.Fatalf("it gets %d MiB for what it uses", first)
	}
	w.host(60, 9000, 4096, 0)
	if n := w.limited(); n != 1 || w.swap(d.ID)[0] != first {
		t.Errorf("%d changes, and %d MiB now", n, w.swap(d.ID)[0])
	}
}

// TestSwapStates: what the page shows, with the reasons where something does not work.
func TestSwapStates(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":2,"memoryLimit":2147483648}}`)
	w.boot(nil)
	w.eng.SwapIs(nvme)
	d := w.up("v1")
	state := func() (*deploy.SwapState, deploy.SwapService) {
		t.Helper()
		h := w.reading(0, 9000, 3072, 0)
		s, err := w.eng.SwapState(w.ctx, "", hostmem.Answer{HostMemory: h, Swap: &hostmem.Swap{Areas: []hostmem.SwapArea{nvme}}})
		if err != nil || len(s.Services) != 1 {
			t.Fatalf("%+v %v", s, err)
		}
		return s, s.Services[0]
	}
	if on, err := w.eng.SwapOf(w.ctx, d.ResourceID); err != nil || len(on) != 1 || on[0].TotalBytes != nil || on[0].AutoBytes != nil || on[0].Problem != "" {
		t.Errorf("before the first look the machine's swap is not known: %+v %v", on, err)
	}
	none := w.reading(0, 9000, 0, 0)
	none.SwapTotalBytes = 0
	w.engine().Memory(w.ctx, none)
	if s, x := state(); x.Later != "" || s.TotalBytes == 0 {
		t.Errorf("the swap is new, and Kild did not look since: %q", x.Later)
	}
	w.host(30, 9000, 3072, 0)
	if on, _ := w.eng.SwapOf(w.ctx, d.ResourceID); len(on) != 1 || on[0].TotalBytes == nil || *on[0].TotalBytes != 4<<30 || *on[0].AutoBytes != 460*mib {
		t.Errorf("%+v", on)
	}
	s, x := state()
	if s.ManagedBy != "kild" || s.Chosen || s.TotalBytes != 4<<30 || s.FreeBytes != 3<<30 || s.Percent != 50 || s.SharedOut != 2*460*mib || s.Suggestion != nil {
		t.Errorf("%+v", s)
	}
	if x.Name != "web" || x.Priority != "normal" || x.Setting != "auto" || x.LimitBytes == nil || *x.LimitBytes != 460*mib || x.ShareBytes != 460*mib || x.Later != "" || x.ResourceID != d.ResourceID || x.ProjectID != w.proj.ID {
		t.Errorf("%+v", x)
	}

	// The backend refuses: the service says since when that is so, and it is tried again.
	w.spy.mu.Lock()
	w.spy.noLimit = connect.NewError(connect.CodeFailedPrecondition, errors.New("the kernel said no"))
	w.spy.mu.Unlock()
	w.set("memory.swap.server", "system")
	w.host(90, 9000, 3072, 0)
	if s, x = state(); s.ManagedBy != "system" || !s.Chosen || *x.LimitBytes != 460*mib || x.ShareBytes != 460*mib || !strings.Contains(x.Later, "the kernel said no") {
		t.Errorf("%+v %+v", s, x)
	}
	w.spy.mu.Lock()
	w.spy.noLimit = nil
	w.spy.mu.Unlock()
	w.host(150, 9000, 3072, 0)
	if _, x = state(); *x.LimitBytes != -1 || x.Later != "" {
		t.Errorf("%+v", x)
	}
}

// TestSwapOfOtherBackends: Docker takes a swap limit only together with a memory limit, some
// change it only with a deployment, and some never (edge cases 4, 5 and 7). A service that asked for
// a limit hears why it has none.
func TestSwapOfOtherBackends(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, config string
		can          *containerv1.SwapLimit
		start, later int64 // MiB when it starts, and once the machine is known
		log, page    string
	}{
		{"Docker without a memory limit", `,"memorySwap":"off"`, &containerv1.SwapLimit{Ready: true, Live: true, NeedsMemoryLimit: true}, unset, unset, "limits swap only together with memory. Set a memory limit", "Set a memory limit"},
		{"Docker with one", `,"memorySwap":"1GiB","memoryLimit":2147483648`, &containerv1.SwapLimit{Ready: true, Live: true, NeedsMemoryLimit: true}, 1024, 1024, "", ""},
		{"Podman, by itself", `,"memoryLimit":2147483648`, &containerv1.SwapLimit{Ready: true, NeedsMemoryLimit: true}, unset, unset, "", "only with a deployment"},
		{"a cluster", `,"memorySwap":"1GiB","memoryLimit":2147483648`, &containerv1.SwapLimit{Reason: "the cluster decides"}, unset, unset, "Swap setting not applied: the cluster decides", "The cluster decides"},
		{"an older component", `,"memoryLimit":2147483648`, nil, unset, unset, "", "cannot limit swap for one service"},
		{"off, where there is none anyway", `,"memorySwap":"off","memoryLimit":2147483648`, nil, unset, unset, "", "cannot limit swap"},
		{"a typo", `,"memorySwap":"lots","memoryLimit":2147483648`, &containerv1.SwapLimit{Ready: true, Live: true}, unset, 460, "use auto, off, or a size", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.spy.can = func(x *containerv1.Capabilities) { x.SwapLimit = proto.CloneOf(c.can) }
			w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1` + c.config + `}}`)
			w.boot(nil)
			w.eng.SwapIs(nvme)
			var mu sync.Mutex
			logs := ""
			w.eng.Tell(func(l string) { mu.Lock(); defer mu.Unlock(); logs += l })
			d := w.up("v1")
			if got := w.swap(d.ID)[0]; got != c.start {
				t.Errorf("it starts with %d MiB, want %d", got, c.start)
			}
			mu.Lock()
			if (c.log == "") == strings.Contains(logs, "Swap setting not applied") || !strings.Contains(logs, c.log) {
				t.Errorf("the log says %q, want %q", logs, c.log)
			}
			mu.Unlock()
			w.host(0, 9000, 4096, 0)
			if got := w.swap(d.ID)[0]; got != c.later {
				t.Errorf("later it has %d MiB, want %d", got, c.later)
			}
			s, err := w.eng.SwapState(w.ctx, "", hostmem.Answer{HostMemory: w.reading(0, 9000, 4096, 0)})
			if err != nil || len(s.Services) != 1 || !strings.Contains(s.Services[0].Later, c.page) || (c.page == "") != (s.Services[0].Later == "") {
				t.Errorf("the page says %+v (%v), want %q", s, err, c.page)
			}
			if known := s.Services[0].UsedBytes != nil; known == c.can.GetNeedsMemoryLimit() {
				t.Errorf("how much is in swap is known: %v", known)
			}
		})
	}
}

// TestSwapLimitLater: a component that cannot limit swap when Kild starts, since its engine is not
// there yet, is asked again and not taken at that word until the next start.
func TestSwapLimitLater(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1,"memoryLimit":2147483648}}`)
	var ready atomic.Bool
	w.spy.can = func(x *containerv1.Capabilities) {
		if x.SwapLimit = nil; ready.Load() {
			x.SwapLimit = &containerv1.SwapLimit{Ready: true, Live: true}
		}
	}
	w.boot(nil)
	w.eng.SwapIs(nvme)
	d := w.up("v1")
	w.host(0, 9000, 4096, 0)
	if got := w.swap(d.ID)[0]; got != unset {
		t.Fatalf("it has %d MiB", got)
	}
	ready.Store(true)
	w.host(60, 9000, 4096, 0)
	if got := w.swap(d.ID)[0]; got != 460 {
		t.Errorf("it has %d MiB", got)
	}

	// It goes away, and comes back as one that cannot.
	ready.Store(false)
	fails := func(f func(context.Context) error) { w.spy.mu.Lock(); defer w.spy.mu.Unlock(); w.spy.onStats = f }
	fails(func(context.Context) error {
		return connect.NewError(connect.CodeUnavailable, errors.New("it starts again"))
	})
	w.host(120, 9000, 4096, 0)
	fails(nil)
	w.host(180, 9000, 4096, 0)
	s, err := w.eng.SwapState(w.ctx, "", hostmem.Answer{HostMemory: w.reading(180, 9000, 4096, 0)})
	if err != nil || len(s.Services) != 1 || !strings.Contains(s.Services[0].Later, "cannot limit swap") {
		t.Errorf("%+v %v", s, err)
	}
}

// ---- nodes ----

// TestLookAtOneMachine: a look asks the machine it is about and no other, and knows which services would
// stop elsewhere too when they sleep.
func TestLookAtOneMachine(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "berlin", "tokyo")
	c.service(map[string]any{"replicas": 2, "placement": map[string]any{"nodes": []string{"nd_berlin", "nd_tokyo"}}}, false)
	c.boot(nil)
	if at := c.on(c.up("v1").ID); at != "berlin tokyo" && at != "tokyo berlin" {
		t.Fatalf("it runs on %s", at)
	}
	for _, node := range []string{"berlin", "tokyo"} {
		if also, n := c.eng.SeenOn(c.ctx, "nd_"+node); !slices.Equal(also, []bool{true}) || n != len(c.attached(node)) || n == 0 {
			t.Errorf("%s: also elsewhere %v, %d counted", node, also, n)
		}
	}
	if also, _ := c.eng.SeenOn(c.ctx, ""); len(also) != 0 {
		t.Errorf("nothing runs on the server: %v", also)
	}
	c.service(c.only("nd_berlin"), false)
	c.up("v2")
	c.until("only berlin has it", 15*time.Second, func() bool { also, _ := c.eng.SeenOn(c.ctx, "nd_berlin"); return slices.Equal(also, []bool{false}) })
}

// TestNodeMemory: every machine is looked at by itself. A node that is short of memory puts one
// of its own services to sleep, and its choice about swap is its own.
func TestNodeMemory(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "berlin", "tokyo")
	c.world.set("memory.priority.default", "low")
	c.world.set("memory.pressure.min_gain", 0) // what the fakes hold is little
	c.boot(nil)
	here := func(left uint64) hostmem.Answer {
		return hostmem.Answer{HostMemory: hostmem.HostMemory{At: time.Now(), TotalBytes: 16 << 30, AvailableBytes: left, AnonBytes: 8 << 30, SwapTotalBytes: 4 << 30, PSI: true}, Swap: &hostmem.Swap{Areas: []hostmem.SwapArea{nvme}}}
	}
	c.change("berlin", func(m *machine) { m.memory = here(9 << 30) })
	c.change("tokyo", func(m *machine) { m.memory, m.swapBy = here(9<<30), "system" })
	c.service(c.only("nd_berlin"), false)
	b := c.up("on berlin")
	if at := c.on(b.ID); at != "berlin" {
		t.Fatalf("it runs on %s", at)
	}
	if s := c.eng.MemoryOn(c.ctx, "nd_berlin"); s.State != "fine" || len(s.Steps) != 0 {
		t.Errorf("%+v", s)
	}
	limit := func(node string) *int64 {
		s, err := c.eng.SwapState(c.ctx, node, c.of(node).memory)
		if err != nil || len(s.Services) == 0 {
			t.Fatalf("%s: %+v %v", node, s, err)
		}
		return s.Services[0].LimitBytes
	}
	if n := limit("nd_berlin"); n == nil || *n <= 0 || *n > 1<<30 {
		t.Errorf("on berlin it may have %v in swap", n)
	}
	if by := c.eng.SwapBy("nd_tokyo"); by != "system" || c.eng.SwapBy("nd_berlin") != "kild" {
		t.Errorf("tokyo's swap is managed by %s", by)
	}

	c.change("tokyo", func(m *machine) { m.memory = here(1 << 20) })
	if s := c.eng.MemoryOn(c.ctx, "nd_tokyo"); s.State != "short" || slices.ContainsFunc(s.Steps, func(x deploy.MemoryStep) bool { return x.Kind == "sleep" }) {
		t.Errorf("nothing runs on tokyo: %+v", s)
	}
	if why := c.eng.NoBuilds("nd_tokyo"); !strings.Contains(why, "almost no memory is left") || c.eng.NoBuilds("nd_berlin") != "" {
		t.Errorf("builds stay away from tokyo: %q, and from berlin: %q", why, c.eng.NoBuilds("nd_berlin"))
	}
	if d, _ := c.st.GetDeployment(c.ctx, b.ID); d.State != domain.DeployActive {
		t.Fatalf("what runs on berlin is %s", d.State)
	}
	a := here(1 << 20)
	a.SwapTotalBytes = 0
	c.change("berlin", func(m *machine) { m.memory = a })
	s := c.eng.MemoryOn(c.ctx, "nd_berlin")
	if len(s.Steps) != 1 || s.Steps[0].Kind != "sleep" || s.Steps[0].ResourceID != b.ResourceID {
		t.Fatalf("berlin runs out: %+v", s)
	}
	if d, _ := c.st.GetDeployment(c.ctx, b.ID); d.State != domain.DeploySleeping {
		t.Errorf("it is %s", d.State)
	}
}

// TestAgentAlone: while a node cannot be reached nothing there is decided, and nothing is forgotten
// that was given to its services. An older agent that does not know the question is no error either (edge cases 18 and 19).
func TestAgentAlone(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "berlin")
	c.service(c.only("nd_berlin"), false)
	c.boot(nil)
	d := c.up("v1")
	if s := c.eng.MemoryOn(c.ctx, "nd_berlin"); s.State != "fine" || len(s.Steps) != 0 { // an older agent
		t.Errorf("%+v", s)
	}
	c.change("berlin", func(m *machine) {
		m.memory = hostmem.Answer{HostMemory: hostmem.HostMemory{At: time.Now(), TotalBytes: 16 << 30, AvailableBytes: 1 << 20, PSI: true}}
	})
	c.lose("berlin", time.Minute)
	if s := c.eng.MemoryOn(c.ctx, "nd_berlin"); len(s.Steps) != 0 {
		t.Errorf("%+v", s)
	}
	if d, _ = c.st.GetDeployment(c.ctx, d.ID); d.State != domain.DeployActive {
		t.Errorf("it is %s", d.State)
	}
}

// TestMemoryLoopPerNode: a loop runs for each connected node, ends with it, and starts again when it is back.
func TestMemoryLoopPerNode(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "berlin")
	c.world.set("memory.pressure.check_interval", 1000)
	c.world.set("memory.pressure.step_interval", 1000)
	c.boot(nil)
	reads := func() int {
		c.mmu.Lock()
		defer c.mmu.Unlock()
		n := c.asked
		c.asked = 0
		return n
	}
	ctx, stop := context.WithCancel(c.ctx)
	done := make(chan struct{})
	go func() { defer close(done); c.eng.PressureLoop(ctx) }()
	c.until("berlin is asked", 10*time.Second, func() bool { return reads() > 0 })
	c.lose("berlin", time.Hour)
	c.until("and not while it is away", 20*time.Second, func() bool { reads(); time.Sleep(2500 * time.Millisecond); return reads() == 0 })
	if !c.eng.Remembers("nd_berlin") {
		t.Error("what was known of berlin is gone")
	}
	c.comeBack("berlin")
	c.until("and again when it is back", 10*time.Second, func() bool { return reads() > 0 })
	c.change("berlin", func(m *machine) { m.cut, m.removed = true, true })
	c.until("and it is forgotten once it is removed", 10*time.Second, func() bool { return !c.eng.Remembers("nd_berlin") })
	stop()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("the loops do not end with the server")
	}
}
