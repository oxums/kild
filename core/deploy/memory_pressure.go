package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// Host memory pressure (docs/17 "Memory pressure policy", D417, D418): before
// the kernel starts killing processes, Kild makes room, gentlest first, and in
// the end puts the least important service to sleep, one at a time.
//
// core/hostmem decides, from the readings of the last minute: whether the
// machine is short (little room and somebody who waits, or room that is about to
// run out), what to try, and who sleeps. This file gives it the numbers and does
// what it says (memory_ladder.go). The triggers are those of systemd-oomd
// (freedesktop.org systemd-oomd.service(8)) and of Facebook's oomd, which also
// asks for two signs at once, with sleeping instead of killing. Each action is
// in the activity feed and notified.
//
// Each machine has a loop of its own here. A node says how its memory is
// (kild.node.v1 ReadMemory), and what is done about it is decided for that machine
// alone. While a node is away it has its kernel, with the priorities and the swap
// limits that were written to its services.

var (
	setPressureOn = config.NewBool("memory.pressure.enabled", true, memGroup,
		config.Desc("Protect the host from memory pressure", "When the host runs short of memory, make room before the kernel kills processes: take back memory nobody uses, pause unused sandboxes, and in the end put the least important service to sleep."))
	setPressureEvery = config.NewDuration("memory.pressure.check_interval", 2*time.Second, memGroup, config.IsAdvanced(),
		config.Desc("Memory pressure check", "How often host memory and pressure are read. That takes far less than a millisecond, and a leak can fill a machine within seconds."), config.UnitOf("ms"), config.Range(1000, 600_000))
	setPressureStep = config.NewDuration("memory.pressure.step_interval", 10*time.Second, memGroup, config.IsAdvanced(),
		config.Desc("Between steps", "While the host has little memory left, how long one step, such as taking back unused memory, has to show before the next one. Steps come sooner when memory runs out before that."), config.UnitOf("ms"), config.Range(1000, 600_000))
	setPressureAvail = config.NewInt("memory.pressure.available_percent", 5, memGroup, config.UnitOf("%"), config.Range(0, 90),
		config.Desc("Low memory threshold", "Little room: when what programs can still get (MemAvailable and what ZFS gives back, less the memory reserved for Kild) is under this share of the host's memory. A service sleeps only if programs also wait for memory, or if it is about to run out. 0: off."))
	setPressurePSI = config.NewFloat("memory.pressure.psi_full_percent", 20, memGroup, config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Memory stall threshold", "Every task waited on memory for more than this share of the last 10 s (PSI full avg10). With room left, this has to last for memory.pressure.stall_sustain. 0: off."))
	setPressureHold = config.NewDuration("memory.pressure.sustain", 30*time.Second, memGroup,
		config.Desc("Pressure must last", "How long the host must be short before a service is put to sleep (systemd-oomd waits 30 s). Sooner when memory runs out before that."), config.UnitOf("ms"), config.Range(0, 3_600_000))
	setPressureFast = config.NewDuration("memory.pressure.sustain_fast", 10*time.Second, memGroup, config.IsAdvanced(),
		config.Desc("When memory runs out", "How long the host must be short instead of memory.pressure.sustain when its memory will be used up within that time. A build that takes a lot for some seconds is over by then."), config.UnitOf("ms"), config.Range(0, 3_600_000))
	setPressureCool = config.NewDuration("memory.pressure.cooldown", time.Minute, memGroup,
		config.Desc("Between actions", "After putting a service to sleep, wait this long for memory to come back before the next one."), config.UnitOf("ms"), config.Range(1000, 3_600_000))
	setPressureOrder = config.NewString("memory.pressure.order", "over_limit,low,normal", memGroup,
		config.Desc("Who sleeps first", "Comma-separated classes in order: over_limit (services above their soft memory limit, any priority but critical), low, normal. Leave a class out to never sleep it; critical services never sleep."))
	setReserveKild = config.NewInt("memory.reserve.kild_bytes", 256<<20, memGroup, config.UnitOf("bytes"), config.Range(0, 64<<30),
		config.Desc("Memory reserved for Kild", "Counted as used when deciding whether the host is short of memory, so Kild itself keeps room to work."))
	setKildOOMScore = config.NewInt("memory.reserve.kild_oom_score_adj", -900, memGroup, config.IsAdvanced(), config.Range(-1000, 0), config.NeedsRestart(),
		config.Desc("Kild's kill priority", "oom_score_adj of the Kild server: the kernel kills it last. Lowering it needs root or CAP_SYS_RESOURCE."))
	setPressureStats = config.NewDuration("memory.pressure.stats_timeout", 10*time.Second, memGroup, config.IsAdvanced(),
		config.Desc("Memory use read timeout", "How long reading the services' memory use, or taking memory back from them, may take."), config.UnitOf("ms"), config.Range(500, 120_000))
	setPressureSome = config.NewFloat("memory.pressure.psi_some_percent", 10, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Memory wait threshold", "With little room, the host is short when some task waited on memory for this share of the last 10 s (PSI some avg10). 0: only the stall threshold counts."))
	setPressureCritical = config.NewInt("memory.pressure.critical_percent", 2, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 50),
		config.Desc("Critical memory", "Below this share of the host's memory (on a small host memory.pressure.critical_bytes), with no swap left that services may use, a service sleeps at once: the kernel would kill next. 0: off."))
	setPressureCriticalBytes = config.NewInt("memory.pressure.critical_bytes", 128<<20, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(0, 64<<30),
		config.Desc("Critical memory at least", "The critical line is not below this, since 2% of a small host is next to nothing, and not above memory.pressure.available_percent."))
	setPressureCoolCritical = config.NewDuration("memory.pressure.critical_cooldown", 15*time.Second, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 3_600_000),
		config.Desc("Between actions when it is critical", "Below the critical line the next service sleeps this long after the last one stopped, not after memory.pressure.cooldown."))
	setPressureAtLimit = config.NewInt("memory.pressure.at_limit_percent", 90, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(1, 100),
		config.Desc("At its own limit", "A service that waits for memory and holds this share of its own memory limit waits because of that limit. No other service sleeps for it."))
	setPressureRefresh = config.NewDuration("memory.pressure.refresh_interval", time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 24*3_600_000),
		config.Desc("Keep memory use known", "How often the services' memory use is read while the host is fine. That is what counts when a container component does not answer any more on a host that is out of memory. 0: only when memory is low."))
	setPressureAhead = config.NewDuration("memory.pressure.lookahead", 10*time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 24*3_600_000),
		config.Desc("Look ahead", "With little room, the host also counts as short when memory and swap will be used up within this time at their present pace. 0: off."))
	setPressureStall = config.NewDuration("memory.pressure.stall_sustain", time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 3_600_000),
		config.Desc("Stall must last", "With room left, how long every task must wait on memory before a service is put to sleep."))
	setPressureGain = config.NewInt("memory.pressure.min_gain", 5, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Least a sleep must free", "A service is put to sleep only when that frees this share of the host's memory, unless it is a leak, or one of many small services that free as much together. File cache does not count, since the kernel takes that back by itself."))
	setPressureSpare = config.NewDuration("memory.pressure.spare", 10*time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("Leave a woken service alone", "A service that was put to sleep for memory and is awake again is not the next one for this long, if there is another. It doubles each time, up to memory.pressure.spare_max."))
	setPressureOutside = config.NewDuration("memory.pressure.outside_wait", 10*time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("When something else takes the memory", "When what grows is a program outside Kild, or a service that never sleeps, one service makes room and the admins are told. No other service sleeps for this long, since that would only feed it."))
	setPressureSpareMax = config.NewDuration("memory.pressure.spare_max", 24*time.Hour, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 30*24*3_600_000),
		config.Desc("Leave it alone at most", "The most memory.pressure.spare grows to."))
	setPressureBuilds = config.NewDuration("memory.pressure.build_wait", 10*time.Minute, memGroup, config.UnitOf("ms"), config.Range(0, 24*3_600_000),
		config.Desc("Builds wait for memory", "While the host is short of memory, a build on it waits this long at most before it starts anyway. 0: builds never wait."))
	setPressureSandbox = config.NewDuration("memory.pressure.sandbox_idle", 5*time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("Pause unused sandboxes", "Before a service sleeps, a sandbox that nobody has used for this long is paused, unless it is on Run forever. Its memory and files are kept."))
	setReclaimOn = config.NewBool("memory.reclaim.enabled", true, memGroup,
		config.Desc("Take back unused memory", "When the host has little memory left, ask the kernel to move what services have not used for long to swap, the least important services first. They run on. Needs swap, Linux 5.19 and a container component that can do it (c/container, not c/docker). No service gets more there than its Swap setting allows."))
	setReclaimStep = config.NewInt("memory.reclaim.step", 64<<20, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(1<<20, 4<<30),
		config.Desc("Take back at a time", "How much of a service's unused memory is taken in one step. Between two steps Kild looks whether the service waits for it."))
	setReclaimLow = config.NewInt("memory.reclaim.low_priority_steps", 4, memGroup, config.IsAdvanced(), config.Range(1, 64),
		config.Desc("Take back more from low priority", "When that is not enough, services of low priority or over their soft limit give this many times memory.reclaim.step at once, also of what they use."))
	setReclaimStall = config.NewFloat("memory.reclaim.stall_percent", 1, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Stop when it waits", "No more is taken from a service that waited on memory for this share of the last 10 s."))
)

// PressureNotify tells people about a pressure action (core/notify via the API); nil: not notified.
// Without a project it is for the people who run this Kild.
var PressureNotify func(ctx context.Context, projectID, envID, resID, title, body string)

// IdleSandbox finds the sandbox on a machine ("": the server's own) that nobody has used
// for longest, at least idle, and how to pause it. nil: there is none (core/sandbox via the API).
var IdleSandbox func(ctx context.Context, node string, idle time.Duration) (name string, pause func(context.Context) error)

// PressureLoop watches the memory of every machine until ctx ends.
func (e *Engine) PressureLoop(ctx context.Context) {
	if err := protectSelf(setKildOOMScore.Get(e.cfg, config.Instance)); err != nil {
		e.log.Info("could not lower Kild's own kill priority; run as root or grant CAP_SYS_RESOURCE to keep Kild alive under memory pressure", "err", err)
	}
	var loops sync.WaitGroup
	defer loops.Wait()
	loops.Go(func() { e.watchMemory(ctx, &e.press) })
	for watched := map[string]chan struct{}{}; ; { // a node that joined, or came back
		e.forgetRemoved()
		for _, n := range e.nodesNow() {
			select {
			case <-watched[n]:
			default:
				if watched[n] != nil {
					continue
				}
			}
			done := make(chan struct{})
			watched[n] = done
			loops.Go(func() { defer close(done); e.watchMemory(ctx, e.pressOf(n)) })
		}
		if !sleep(ctx, setPressureStep.Get(e.cfg, config.Instance)) {
			return
		}
	}
}

// nodesNow are the machines beside the server that are connected.
func (e *Engine) nodesNow() (ids []string) {
	if e.fleet == nil || !e.fleet.Exists() {
		return nil
	}
	for _, n := range e.fleet.List() {
		if id := nodeID(n.ID); id != "" && !n.Gone {
			ids = append(ids, id)
		}
	}
	return ids
}

// watchMemory watches one machine until ctx ends, or a node is away. What is known of it is kept for when it is back.
func (e *Engine) watchMemory(ctx context.Context, p *press) {
	defer p.work.Wait()
	for sleep(ctx, setPressureEvery.Get(e.cfg, config.Instance)) {
		if p.node != "" && e.fleet.Reach(p.node) != nil && !slices.Contains(e.nodesNow(), p.node) {
			return
		}
		e.checkMemory(ctx, p)
	}
}

// forgetRemoved drops what is known of machines that were removed.
func (e *Engine) forgetRemoved() {
	if e.fleet == nil {
		return
	}
	e.pressesMu.Lock()
	ids := slices.Collect(maps.Keys(e.presses))
	e.pressesMu.Unlock()
	if len(ids) == 0 {
		return
	}
	health := e.fleet.Health(ids)
	e.pressesMu.Lock()
	defer e.pressesMu.Unlock()
	maps.DeleteFunc(e.presses, func(id string, _ *press) bool { return health[id].Removed })
}

// pressOf is what is known of a machine's memory.
func (e *Engine) pressOf(node string) *press {
	if node = nodeID(node); node == "" {
		return &e.press
	}
	e.pressesMu.Lock()
	defer e.pressesMu.Unlock()
	if e.presses[node] == nil {
		if e.presses == nil {
			e.presses = map[string]*press{}
		}
		e.presses[node] = &press{node: node}
	}
	return e.presses[node]
}

// ask reads a machine's memory, and what else is asked for.
func (e *Engine) ask(ctx context.Context, p *press, a hostmem.Ask) (hostmem.Answer, error) {
	p.mu.Lock()
	read, area := p.read, p.area
	p.mu.Unlock()
	switch {
	case read != nil:
		h, err := read()
		return hostmem.Answer{HostMemory: h, Swap: area}, err
	case p.node == "":
		return hostmem.Look(a)
	}
	ctx, cancel := context.WithTimeout(ctx, setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	return e.fleet.Memory(ctx, p.node, a)
}

// machineName is a machine as a sentence names it.
func (e *Engine) machineName(node string) string {
	if node == "" {
		return "the server"
	}
	return firstOf(e.fleet.Health([]string{node})[node].Name, node)
}

// backendOn is the client of a binding for what runs on one machine alone: a node that
// does not answer keeps nobody waiting for another.
func (e *Engine) backendOn(node, binding string) (containerv1connect.ContainerServiceClient, error) {
	c, err := e.comps.Container(instanceOn(node, binding))
	return onServer(c), err
}

func (e *Engine) pressureRules(p *press) hostmem.Rules {
	on := config.Instance
	p.mu.Lock()
	swap := p.of.Percent(setSwapFast.Get(e.cfg, on), setSwapSlow.Get(e.cfg, on))
	p.mu.Unlock()
	return hostmem.Rules{LowPercent: setPressureAvail.Get(e.cfg, on), CriticalPercent: setPressureCritical.Get(e.cfg, on),
		CriticalBytes: uint64(setPressureCriticalBytes.Get(e.cfg, on)), Reserve: uint64(setReserveKild.Get(e.cfg, on)), //nolint:gosec // bounded by the range
		SomePercent: setPressureSome.Get(e.cfg, on), FullPercent: setPressurePSI.Get(e.cfg, on),
		Hold: setPressureHold.Get(e.cfg, on), HoldFast: setPressureFast.Get(e.cfg, on), StallHold: setPressureStall.Get(e.cfg, on), Lookahead: setPressureAhead.Get(e.cfg, on),
		SwapPercent: swap, NoSwap: e.SwapBy(p.node) == SwapSystem}
}

// pressureCandidate is a service that runs, or is paused while it sleeps, as one machine sees it.
type pressureCandidate struct {
	d         *domain.Deployment
	snap      Snapshot
	plan      memoryPlan
	awake     bool // nothing puts it to sleep: a machine, a cron service, or one that sleeps already and is only paused
	container string
	handles   []string // its replicas here
	use       uint64
	overSoft  bool // a replica holds more than its soft limit
	guess     bool // nobody could say what it uses
	svc       hostmem.Service
}

// class is its place in memory.pressure.order, -1 when it never sleeps.
func (c *pressureCandidate) class(order []string) int {
	if c.awake || c.plan.Priority == PriorityCritical {
		return -1
	}
	return slices.IndexFunc(order, func(o string) bool { return o == "over_limit" && c.overSoft || o == c.plan.Priority })
}

// listed are the services that run anywhere or are paused while they sleep, as the database had them last. All machines look at the same list.
type listed struct {
	mu   sync.Mutex
	at   time.Time
	list []pressureCandidate
}

// servicesOn lists the services that run on a machine or are paused there, without their memory use, as they were at most old ago.
func (e *Engine) servicesOn(ctx context.Context, node string, old time.Duration) ([]pressureCandidate, error) {
	l := &e.awake
	l.mu.Lock()
	defer l.mu.Unlock()
	if old == 0 || time.Since(l.at) > old {
		now, err := e.services(ctx, "")
		if err != nil {
			return nil, err
		}
		l.list, l.at = now, time.Now()
	}
	here := slices.DeleteFunc(slices.Clone(l.list), func(c pressureCandidate) bool { return !e.runsAt(c.d.ID, node) })
	for i := range here {
		here[i].svc.Elsewhere = e.fleet != nil && slices.ContainsFunc(e.fleet.Book.Of(here[i].d.ID), func(r store.Placement) bool { return r.Node != "" && r.Node != nodeName(node) })
	}
	return here, nil
}

// services lists the services that run, and those that are paused while they sleep, which hold their memory and swap too. Or one of them.
func (e *Engine) services(ctx context.Context, resID string) ([]pressureCandidate, error) {
	previews := map[string]bool{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListRecords(ctx, store.RecordFilter{Kind: "preview"}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			previews[r.ID] = true
		}
		if page.After = list.Next; page.After == "" {
			break
		}
	}
	away := map[string]bool{} // public ports that are open on another server
	for _, list := range e.CarriedPorts() {
		for _, p := range list {
			away[l4ID(p.ResourceID, p.Kind, p.Port)] = true
		}
	}
	var out []pressureCandidate
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{ResourceID: resID, States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping}}, page)
		if err != nil {
			return nil, err
		}
		for _, d := range list.Items {
			if d.State == domain.DeploySleeping && !Frozen(d) {
				continue
			}
			snap := ReadSnapshot(d)
			if snap.Resource == nil || snap.Foreign {
				continue
			}
			cfg := specOf(snap.Resource).Config
			preview := previews[d.EnvironmentID]
			c := pressureCandidate{d: d, snap: snap, plan: e.memoryPlanIn(&snap, d.EnvironmentID, func() bool { return preview }), container: snap.Bindings[KindContainer],
				awake: isVM(&snap) || cfg.CronSchedule != "" || Frozen(d)} // a machine does not sleep: it would stay the first in line, and nothing else be stopped
			c.svc = hostmem.Service{ID: d.ID, Name: resName(&snap), Preview: preview, Wakes: startsAgain(snap.Resource, d.ResourceID, away)}
			c.svc.Fixed = holdsData(snap.Resource) && c.plan.Priority != PriorityLow
			if Frozen(d) {
				c.svc.Paused = d.UpdatedAt
			}
			out = append(out, c)
		}
		if page.After = list.Next; page.After == "" {
			return out, nil
		}
	}
}

// startsAgain says whether the next request or connection starts a service again. Nothing
// does from UDP, nor from a port in away, by L4 route id (as route_status.go says).
func startsAgain(r *domain.Resource, id string, away map[string]bool) bool {
	for _, dm := range specOf(r).Config.Domains {
		if dm.Kind != "udp" && !away[l4ID(id, dm.Kind, dm.PublicPort)] {
			return true
		}
	}
	return r.Kind == domain.KindFunction
}

// uses is what the workloads of a container backend used when it was last asked.
type uses struct {
	old   bool // it was asked again and did not answer
	can   *containerv1.Capabilities
	of    map[string][]workloadUse // the services' by deployment
	stuck uint64                   // what those with a limit hold: it may not go to swap
}

type workloadUse struct {
	*containerv1.WorkloadStats
	res   *containerv1.Resources
	since int64  // when it was made: a new one can have the same handle
	swap  int64  // how much of it may be in swap, -1: any amount
	gives bool   // its memory can be taken back
	limit uint64 // it has this much of its own, 0: no limit. For that Docker's numbers name all of the machine's memory
}

// own is a workload's own and shared memory, or all of it from a backend that cannot tell it from cache.
func own(w *containerv1.WorkloadStats) uint64 {
	if w.MemoryAnonBytes != nil {
		return *w.MemoryAnonBytes
	}
	return w.MemoryBytes
}

// measure asks the backends of these services what they use now, one stats
// sample each, all at once: one that hangs does not hide the others. some and all
// say who answered.
func (e *Engine) measure(ctx context.Context, p *press, cs []pressureCandidate) (some, all bool) {
	var work sync.WaitGroup
	asked := map[string]bool{}
	all = true
	for i := range cs {
		b := cs[i].container
		if asked[b] {
			continue
		}
		asked[b] = true
		work.Go(func() {
			now, err := e.usesOn(ctx, p, b)
			left := errors.Is(ctx.Err(), context.Canceled) // nobody waits for the answer any more, which says nothing about the backend
			if err != nil && !left {
				e.log.Info("memory pressure: a container backend does not say what its services use, so what it said last counts", "node", nodeName(p.node), "backend", b, "err", err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if err != nil {
				all = false
				if left {
					return
				}
				delete(p.caps, instanceOn(p.node, b)) // it may start again as another version
				now = p.uses[b]
				now.old = true
			} else {
				some = true
			}
			if p.uses == nil {
				p.uses = map[string]uses{}
			}
			p.uses[b] = now
		})
	}
	work.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.uses, func(b string, _ uses) bool { return !asked[b] }) // none of its services runs here any more
	return some, all
}

// MeasureNow looks at once at what the services of a machine use, for what must not go by an old number.
// An error: not all of them are known.
func (e *Engine) MeasureNow(ctx context.Context, node string) error {
	p := e.pressOf(node)
	cs, err := e.servicesOn(ctx, p.node, 0)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	if _, all := e.measure(ctx, p, cs); !all {
		return errors.New("it did not answer within memory.pressure.stats_timeout, or not with numbers")
	}
	return nil
}

// count adds what the services used when they were last measured. On a machine
// that thrashes a backend may not answer in time. Then one nobody measured is
// taken to free just enough: one asleep too many is better than a machine that
// hangs because nobody slept. The caller has p.mu.
func (e *Engine) count(p *press, cs []pressureCandidate, short bool) {
	order, near := pressureOrder(setPressureOrder.Get(e.cfg, config.Instance)), setPressureAtLimit.Get(e.cfg, config.Instance)
	now := time.Now()
	maps.DeleteFunc(p.dry, func(_ string, until time.Time) bool { return now.After(until) })
	_, slow := p.swapOn()
	for i := range cs {
		c := &cs[i]
		u := p.uses[c.container]
		if !e.stands(c.d.ID) {
			c.svc.Paused = time.Time{} // it goes on this moment, or does not stand still yet
		} else { // a database that answers nobody is not slowed down. From a slow disk it would take minutes to wake, so only when that saves others from worse
			c.svc.Fixed = slow && !short
		}
		_, dry := p.dry[c.d.ID]
		c.svc.Fixed = c.svc.Fixed || dry || e.staysIn(&c.plan, u.can.GetSwapLimit())
		for _, w := range u.of[c.d.ID] {
			c.add(w, near)
		}
		if u.old || u.of == nil {
			c.svc.Stall, c.svc.AtLimit, c.svc.Fixed = 0, false, true // that it waited then says nothing about now
			if len(c.handles) == 0 {
				c.svc.Gain, c.guess = p.enough, true
			}
		}
		c.svc.Class = c.class(order)
		c.svc.Pushed = c.plan.Priority == PriorityLow || c.overSoft
	}
}

// usesOn asks a container backend for one sample of what runs on a machine.
func (e *Engine) usesOn(ctx context.Context, p *press, b string) (u uses, err error) {
	c, err := e.backendOn(p.node, b)
	if err != nil {
		return u, err
	}
	lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelManaged: "1"}}))
	if err != nil {
		return u, err
	}
	runs := map[string]*containerv1.Workload{}
	for _, w := range lr.Msg.Workloads {
		runs[w.Handle] = w
	}
	st, err := c.Stats(ctx, connect.NewRequest(&containerv1.StatsRequest{}))
	if err != nil {
		return u, err
	}
	defer func() { _ = st.Close() }()
	if !st.Receive() { // one sample
		if err := st.Err(); err != nil {
			return u, err
		}
		return u, errors.New("it sent no sample")
	}
	u.can = e.capsOf(ctx, p, instanceOn(p.node, b), c)
	u.of = map[string][]workloadUse{}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range st.Msg().Stats {
		r := runs[w.Handle].GetSpec().GetResources()
		x := workloadUse{WorkloadStats: w, res: r, since: runs[w.Handle].GetCreatedAtMs(), limit: cmp.Or(r.GetMemoryHighBytes(), r.GetMemoryBytes())}
		x.swap = p.swapOf(&x)
		more := x.left()
		x.gives = u.can.GetReclaim() && more > 0
		u.stuck += own(w) - min(own(w), more)
		if id := runs[w.Handle].GetSpec().GetLabels()[LabelDeployment]; id != "" {
			u.of[id] = append(u.of[id], x)
		}
	}
	return u, nil
}

// add counts one replica. near is how much of its own limit it holds when that is what makes it wait, percent.
func (c *pressureCandidate) add(w workloadUse, near int) {
	mine := own(w.WorkloadStats)
	held := mine
	if w.MemoryAnonBytes != nil {
		held += w.MemoryFileBytes
	}
	c.handles = append(c.handles, w.Handle)
	c.use += w.MemoryBytes
	c.overSoft = c.overSoft || c.plan.KillAt > 0 && w.MemoryBytes > c.plan.Limit
	s := &c.svc
	s.Gain += mine
	s.Swap += w.SwapBytes
	s.Keep += c.plan.LowBytes
	s.Stall = max(s.Stall, w.MemoryPressure)
	s.Refaults += w.Refaults
	s.AtLimit = s.AtLimit || w.limit > 0 && held >= w.limit/100*uint64(near) //nolint:gosec // bounded by the range
	s.Fixed = s.Fixed || !w.gives
}

func pressureOrder(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p == "over_limit" || p == PriorityLow || p == PriorityNormal {
			out = append(out, p)
		}
	}
	return out
}

// relievePaused stops a service that is paused while it sleeps. It served nobody and sleeps on, so nobody is told.
func (e *Engine) relievePaused(ctx context.Context, p *press, now func() time.Time, c *pressureCandidate) {
	ctx = store.WithActor(ctx, "system")
	refuse := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.refuse(c.d.ID, now())
	}
	if _, on := p.stopping.LoadOrStore(c.d.ID, true); on { // the last try still goes on after its cooldown, perhaps for ever: others have to make room
		refuse()
		return
	}
	defer p.stopping.Delete(c.d.ID)
	l := e.sleep.lock(c.d.ID)
	e.sleep.hurry(c.d.ID, 1) // one that is about to be paused does not wait for its rest then
	defer e.sleep.hurry(c.d.ID, -1)
	for end := time.Now().Add(setPressureStep.Get(e.cfg, config.Instance) + e.stopGrace(c.d, &c.snap)); !l.TryLock(); { // another machine may be stopping it just now
		if e.Waking(c.d.ID) || !sleep(ctx, 20*time.Millisecond) {
			return
		}
		if time.Now().After(end) { // longer than a stop takes
			refuse()
			return
		}
	}
	defer l.Unlock()
	d, err := e.st.GetDeployment(ctx, c.d.ID)
	if err == nil && !Frozen(d) {
		return // it woke up, or was stopped meanwhile
	}
	if err == nil {
		err = e.settleLocked(ctx, c.d.ID, "the host ran low on memory")
	}
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("memory pressure: a paused service could not be stopped, so another one is next", "node", nodeName(p.node), "service", c.svc.Name, "err", err)
		}
		refuse()
		return
	}
	s := MemoryStep{Kind: "stop", Text: "Stopped " + c.svc.Name + ", which slept and was only paused", FreedBytes: c.svc.Gain + c.svc.Swap, ProjectID: c.snap.ProjectID, EnvironmentID: c.d.EnvironmentID, ResourceID: c.d.ResourceID, services: 1}
	if c.guess {
		s.FreedBytes = 0
	}
	p.noteStep(s)
	e.log.Info("memory pressure: stopped a service that was paused while it slept", "node", nodeName(p.node), "deployment", c.d.ID, "service", c.svc.Name)
}

// relieve puts a service to sleep to make room, records and notifies it.
func (e *Engine) relieve(ctx context.Context, p *press, why string, c *pressureCandidate) error {
	ctx = store.WithActor(ctx, "system")
	name := c.svc.Name
	reason := c.plan.Priority + " priority"
	if c.overSoft {
		reason = fmt.Sprintf("over its %s memory limit", hostmem.Size(c.plan.Limit))
	}
	wake, short := "The next request wakes it", "The next request wakes it"
	if !c.svc.Wakes {
		wake = "No request wakes it: start it with Wake in its menu, or `kild wake " + name + "`"
		short = "No request wakes it, so start it again when there is room"
	}
	tried := p.triedFirst() // before it stops, which may end this
	// Short: the panel shows all of it. The numbers are in the logs, the activity and the notification.
	if err := e.sleepAs(ctx, c.d, "Sleeping: the host ran low on memory. "+short+"; a higher memory priority keeps it running", false); err != nil {
		return err
	}
	if d, err := e.st.GetDeployment(ctx, c.d.ID); err != nil {
		return err
	} else if d.State != domain.DeploySleeping {
		return fmt.Errorf("it is %s now", d.State) // replaced meanwhile
	}
	frees, freed := ", and stopping it frees "+hostmem.Size(c.svc.Gain), c.svc.Gain
	if c.guess {
		frees, freed = ". How much memory it used is not known, since its container component does not answer", 0
	}
	others, host := "the host's other services", "the host"
	if p.node != "" {
		host = e.machineName(p.node)
		others = "the other services on " + host
	}
	msg := fmt.Sprintf("Stopped %s to protect %s: %s. %sIt was %s%s. %s. Set its memoryPriority higher to keep it running.",
		name, others, why, tried, reason, frees, wake)
	p.noteStep(MemoryStep{Kind: "sleep", Text: "Put " + name + " to sleep", FreedBytes: freed, ProjectID: c.snap.ProjectID, EnvironmentID: c.d.EnvironmentID, ResourceID: c.d.ResourceID})
	e.logs(c.d.ResourceID, c.d.ID, "system", msg)
	e.log.Warn("memory pressure: put a service to sleep", "node", nodeName(p.node), "deployment", c.d.ID, "service", name, "why", why)
	if err := e.st.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		return tx.Emit(activity.Event(ctx, c.snap.ProjectID, activity.Entry{Kind: "memory.pressure", EnvironmentID: c.d.EnvironmentID, ResourceID: c.d.ResourceID,
			DeploymentID: c.d.ID, ActorID: "system", Text: "Stopped " + name + " to protect " + host + " (memory pressure)", Message: msg}))
	}); err != nil {
		e.log.Warn("recording a memory pressure action", "err", err)
	}
	if PressureNotify != nil {
		PressureNotify(ctx, c.snap.ProjectID, c.d.EnvironmentID, c.d.ResourceID, "Stopped "+name+" to protect "+host, msg)
	}
	return nil
}

// PressureVictim is a service in the order the pressure policy would put it to sleep.
type PressureVictim struct {
	DeploymentID  string     `json:"deploymentId"`
	ProjectID     string     `json:"projectId"`
	EnvironmentID string     `json:"environmentId"`
	ResourceID    string     `json:"resourceId"`
	Name          string     `json:"name"`
	Priority      string     `json:"priority" enum:"normal,low"`
	MemoryBytes   uint64     `json:"memoryBytes"`
	FreesBytes    uint64     `json:"freesBytes" doc:"What comes free when it sleeps: its own memory, without the file cache that the kernel takes back anyway. Where the container backend cannot tell them apart, memoryBytes. 0: it does not answer."`
	OverLimit     bool       `json:"overLimit" doc:"Above its soft memory limit (OOM kill threshold on)."`
	Preview       bool       `json:"preview" doc:"In a PR environment."`
	Wakes         bool       `json:"wakes" doc:"The next request starts it again. False: it has no address that does, so a person has to."`
	SparedUntil   *time.Time `json:"sparedUntil,omitempty" doc:"It was put to sleep for memory before and is awake again, so until then others go first (memory.pressure.spare)."`
}

// PressureOrder lists the services the pressure policy would put to sleep on a machine, first first.
func (e *Engine) PressureOrder(ctx context.Context, node string) ([]PressureVictim, error) {
	p := e.pressOf(node)
	cs, err := e.servicesOn(ctx, p.node, 0)
	if err != nil {
		return nil, err
	}
	limit, cancel := context.WithTimeout(ctx, setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	e.measure(limit, p, cs)
	at := map[string]*pressureCandidate{}
	for i := range cs {
		at[cs[i].d.ID] = &cs[i]
	}
	now, plan := time.Now(), e.ladderPlan(0)
	p.mu.Lock()
	defer p.mu.Unlock()
	e.count(p, cs, p.v.State == hostmem.Short)
	out := []PressureVictim{}
	for _, s := range p.ladder.Order(now, p.remember(cs, now, plan.Cooldown), plan) {
		c := at[s.ID]
		v := PressureVictim{DeploymentID: c.d.ID, ProjectID: c.snap.ProjectID, EnvironmentID: c.d.EnvironmentID, ResourceID: c.d.ResourceID,
			Name: s.Name, Priority: c.plan.Priority, MemoryBytes: c.use, FreesBytes: s.Gain, OverLimit: c.overSoft, Preview: s.Preview, Wakes: s.Wakes}
		if c.guess {
			v.FreesBytes = 0
		}
		if s.SpareUntil.After(now) {
			v.SparedUntil = &s.SpareUntil
		}
		out = append(out, v)
	}
	return out, nil
}
