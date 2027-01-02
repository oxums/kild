package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// What programs are told about their memory (D419).
//
// With a memory limit, runtimes that plan their heap hear of it: Go reads no cgroup at all, Node
// takes half of a small limit, Java a quarter, and .NET three quarters, which is right unless there
// is a kill line above the limit. Sources: go.dev/doc/gc-guide#Memory_limit (leave 5 to 10% beside
// it), Red Hat's "Node.js memory management in containers", OpenJDK JDK-8378319 (-XX:MaxRAM is gone in
// 28, so the heap is a percentage), learn.microsoft.com on GCHeapHardLimit.
//
// Without one a program takes the whole machine for its own. It hears how much of it is there for it,
// and only Go is given that number: its limit is the one that is soft (past it the collector works
// harder, for half of the processor time at most). Node, Java and .NET would end there.
//
// Swap is never in a number: a heap that counts on it is a slow one.
//
// A heap that is smaller than what a service grew to without a number would end it, and a larger one
// can push what it has beside the heap over the limit. So a service that ran within its limit without
// being told a size is not told one until somebody asks for it. Its numbers are made once for each
// deployment and kept with it (settleHeaps), or one that wakes could hear others than when it was deployed.

var (
	setGoPercent = config.NewInt("memory.runtime.go_percent", 90, memGroup, config.IsAdvanced(), config.Range(10, 100), config.UnitOf("%"),
		config.Desc("GOMEMLIMIT share", "With Size runtimes to the limit, GOMEMLIMIT is this share of the memory limit, or of what an unlimited service can count on. The rest is for memory that Go does not manage."))
	setNodePercent = config.NewInt("memory.runtime.node_percent", 75, memGroup, config.IsAdvanced(), config.Range(10, 100), config.UnitOf("%"),
		config.Desc("Node.js heap share", "With Size runtimes to the limit, --max-old-space-size is this share of the memory limit. On small services memory.runtime.node_beside counts first."))
	setNodeBeside = config.NewInt("memory.runtime.node_beside", 128<<20, memGroup, config.IsAdvanced(), config.Range(0, 4<<30), config.UnitOf("bytes"),
		config.Desc("Node.js: room beside the heap", "This much of the memory limit is left for code, buffers and stacks, but never more than half of it. With an OOM kill threshold there is room above the limit, and this does not count."))
	setJavaPercent = config.NewInt("memory.runtime.java_percent", 50, memGroup, config.IsAdvanced(), config.Range(5, 95), config.UnitOf("%"),
		config.Desc("Java heap share", "With Size runtimes to the limit, the largest Java heap (-XX:MaxRAMPercentage) is this share of the memory limit. Java's own default is 25. An -Xmx in the command wins."))
	setDotnetPercent = config.NewInt("memory.runtime.dotnet_percent", 75, memGroup, config.IsAdvanced(), config.Range(10, 100), config.UnitOf("%"),
		config.Desc(".NET heap share", "With Size runtimes to the limit and an OOM kill threshold, DOTNET_GCHeapHardLimit is this share of the memory limit. Without the threshold .NET takes 75% by itself."))
	setUnlimited = map[string]config.IntSetting{
		PriorityCritical: config.NewInt("memory.priority.critical.available_percent", 75, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Told to unlimited services: critical", "A critical service without a memory limit is told that it can count on this share of what the machine has free (KILD_MEMORY_AVAILABLE, and GOMEMLIMIT for Go). It is advice: nothing is killed for using more. 0: it is told nothing.")),
		PriorityNormal: config.NewInt("memory.priority.normal.available_percent", 50, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Told to unlimited services: normal", "The same for a normal service.")),
		PriorityLow: config.NewInt("memory.priority.low.available_percent", 25, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Told to unlimited services: low", "The same for a low-priority service.")),
	}
	setUnlimitedMin = config.NewInt("memory.runtime.available_min", 256<<20, memGroup, config.IsAdvanced(), config.Range(0, 64<<30), config.UnitOf("bytes"),
		config.Desc("Told to unlimited services: at least", "With less than this to count on, or less than twice what the service has used before, it is told nothing, since that would only slow it down."))
)

// tellRuntimes puts on a workload what its programs are told. What sizes a runtime is advice: a
// variable of the service or its image wins, and no running workload is replaced for another value.
func (e *Engine) tellRuntimes(ctx context.Context, d *domain.Deployment, snap *Snapshot, node string, p *memoryPlan, spec *containerv1.WorkloadSpec) {
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	env, advice, told := spec.Env, map[string]string{}, map[string]string{}
	defer func() {
		if len(advice) > 0 {
			spec.EnvDefaults = advice
			for k, v := range advice {
				if _, own := env[k]; !own {
					told[k] = v
				}
			}
		}
		if len(told) == 0 || d.State != domain.DeployDeploying || spec.WorkloadId != workloadID(d.ID, e.firstOf(d.ID)) { // once is enough
			return
		}
		say := []string{}
		for _, k := range slices.Sorted(maps.Keys(told)) {
			say = append(say, k+"="+told[k])
		}
		e.logs(d.ResourceID, d.ID, "system", "Told about its memory, where the image does not say otherwise: "+strings.Join(say, ", "))
	}()
	if p.Limit == 0 && snap.Foreign { // nobody here knows the cluster's machines
		return
	}
	if p.Limit == 0 {
		if n := e.canCountOn(ctx, d, snap, node, p); n > 0 && n >= 2*e.most(d.EnvironmentID, d.ResourceID) {
			advice["KILD_MEMORY_AVAILABLE"] = strconv.FormatUint(n, 10)
			if p.Runtimes {
				advice["GOMEMLIMIT"] = strconv.FormatUint(e.share(n, setGoPercent), 10)
			}
		}
		return
	}
	set := func(k string, n uint64) {
		if _, ok := env[k]; !ok {
			env[k] = strconv.FormatUint(n, 10)
		}
	}
	set("KILD_MEMORY_LIMIT", p.Limit)
	if p.KillAt > 0 {
		set("KILD_MEMORY_KILL_AT", p.KillAt)
	}
	if !p.Runtimes || snap.Foreign { // a cluster does not say what its image sets, or what it uses
		return
	}
	advice["GOMEMLIMIT"] = strconv.FormatUint(e.share(p.Limit, setGoPercent), 10)
	for k, v := range e.toldHeaps(snap, p) {
		switch own, ok := env[k]; {
		case hasHeap(k, env):
		case ok, snap.Heaps == nil: // it holds many flags: where the service has its own, this one is added to them. And the old Kild set them all
			env[k] = strings.TrimSpace(own + " " + v)
			told[k] = v
		default:
			advice[k] = v
		}
	}
}

// heapIn is what a service's own variable has in it when that says how large a heap may grow.
var heapIn = map[string][]string{
	"NODE_OPTIONS":      {"max-old-space-size", "max_old_space_size"},
	"JAVA_TOOL_OPTIONS": {"MaxRAM", "-Xmx", "MaxHeapSize"},
	dotnetKey:           {""}, // any value is a size
	"GOMEMLIMIT":        {""},
}

const dotnetKey = "DOTNET_GCHeapHardLimit"

func hasHeap(key string, env map[string]string) bool {
	v, ok := env[key]
	return ok && slices.ContainsFunc(heapIn[key], func(x string) bool { return strings.Contains(v, x) })
}

// heaps are the sizes that go with a memory limit.
func (e *Engine) heaps(p *memoryPlan) map[string]string {
	node := e.share(p.Limit, setNodePercent)
	if p.KillAt == 0 { // with one there is room above the limit, and a small service would get less than the old Kild gave it
		node = min(node, p.Limit-min(uint64(setNodeBeside.Get(e.cfg, config.Instance)), p.Limit/2)) //nolint:gosec // bounded by the range
	}
	// Java takes its share of what the kernel holds it to, the kill line where there is one. An
	// old Java 8 does not know the flag and would not start without the second one.
	percent := float64(setJavaPercent.Get(e.cfg, config.Instance)) * float64(p.Limit) / float64(max(p.Limit, p.KillAt))
	out := map[string]string{
		"NODE_OPTIONS":      fmt.Sprintf("--max-old-space-size=%d", max(1, node>>20)),
		"JAVA_TOOL_OPTIONS": fmt.Sprintf("-XX:MaxRAMPercentage=%.1f -XX:+IgnoreUnrecognizedVMOptions", percent),
	}
	if p.KillAt > 0 {
		out[dotnetKey] = e.dotnetHeap(p)
	}
	return out
}

func (e *Engine) dotnetHeap(p *memoryPlan) string {
	return "0x" + strconv.FormatUint(e.share(p.Limit, setDotnetPercent), 16)
}

func (e *Engine) share(n uint64, s config.IntSetting) uint64 {
	return n * uint64(s.Get(e.cfg, config.Instance)) / 100 //nolint:gosec // a percentage
}

// toldHeaps are the sizes that the programs of a deployment are told. One from before Kild kept them
// was told these with a kill line, as variables of its own, and none without.
func (e *Engine) toldHeaps(snap *Snapshot, p *memoryPlan) map[string]string {
	if snap.Heaps != nil || !p.Runtimes || p.KillAt == 0 || snap.Foreign {
		return snap.Heaps
	}
	return map[string]string{
		"NODE_OPTIONS":      fmt.Sprintf("--max-old-space-size=%d", e.share(p.Limit, setNodePercent)>>20),
		"JAVA_TOOL_OPTIONS": fmt.Sprintf("-XX:MaxRAM=%d", p.Limit),
		"GOMEMLIMIT":        strconv.FormatUint(e.share(p.Limit, setGoPercent), 10),
		dotnetKey:           e.dotnetHeap(p),
	}
}

// settleHeaps makes the heap sizes that a deployment's programs are told, before anything of it starts,
// and keeps them with it: each later start, on any machine, and each rollback to it hears the same.
func (e *Engine) settleHeaps(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	p := e.planMemory(ctx, snap, d.EnvironmentID)
	if snap.Heaps != nil || p.Limit == 0 || !p.Runtimes || snap.Foreign || snap.Trigger == TriggerPlacement {
		return nil
	}
	// What ran already hears what it heard then, and toldHeaps knows that: one that was paused, or that is rolled back to.
	for _, id := range []string{d.ID, d.RollbackOf} {
		if id == "" {
			continue
		}
		if ran, err := e.wentLive(ctx, &domain.Deployment{ID: id}); ran || err != nil {
			return err
		}
	}
	// The last version that served within a limit: without one there is nothing to be told, and a new limit makes
	// each runtime plan for less anyway. One that somebody asked to be told, and took that back, does not count.
	var before *domain.Deployment
	var was Snapshot
	if err := e.eachLive(ctx, d.EnvironmentID, d.ResourceID, func(o *domain.Deployment) (bool, error) {
		s := ReadSnapshot(o)
		if memoryOf(s.Resource).MemoryLimit <= 0 || len(s.Heaps) > 0 && asksHeaps(&s) && !asksHeaps(snap) {
			return false, nil
		}
		ran, err := e.wentLive(ctx, o)
		if ran {
			before, was = o, s
		}
		return ran, err
	}); err != nil {
		return err
	}
	if p.KillAt > 0 {
		if ok, _, err := e.softLimit(ctx, e.instanceFor(workloadID(d.ID, e.firstOf(d.ID)), snap.Bindings[KindContainer])); err == nil && !ok {
			p.KillAt = 0
		}
	}
	all := before == nil || asksHeaps(snap) && !asksHeaps(&was)
	var old memoryPlan
	var told map[string]string
	if before != nil {
		old = e.planMemory(ctx, &was, d.EnvironmentID)
		if was.Heaps == nil && old.KillAt > 0 { // from before Kild kept them: it was told nothing where the backend had no such line
			keeps, at, b := false, before.ID, was.Bindings[KindContainer]
			if b == snap.Bindings[KindContainer] { // its machine can be gone, and the new one's has to be there
				at = d.ID
			}
			_ = retryUnavailable(ctx, e.retry(&was), func() (err error) { // one that is gone counts as no
				keeps, _, err = e.softLimit(ctx, e.instanceFor(workloadID(at, e.firstOf(at)), b))
				return err
			})
			if !keeps {
				old.KillAt = 0
			}
		}
		told = e.toldHeaps(&was, &old)
	}
	var left []string
	snap.Heaps = map[string]string{}
	for k, v := range e.heaps(&p) {
		_, sealed := snap.SecretEnv[k]
		switch {
		case all, told[k] != "", hasHeap(k, was.Env), k == dotnetKey && old.KillAt == 0: // .NET took as much by itself
			snap.Heaps[k] = v
		case !hasHeap(k, snap.Env) && !sealed:
			left = append(left, k)
		}
	}
	if slices.Sort(left); len(left) > 0 {
		how := "off and on again"
		if asksHeaps(snap) { // on already, so only a deployment without it makes a difference
			how = "off and deploy, then on and deploy again"
		}
		e.logs(d.ResourceID, d.ID, "system", "Not told "+strings.Join(left, ", ")+": this service ran with its memory limit and without a heap size, and a smaller heap could end it. To have Kild choose one, switch Size runtimes to the limit "+how+" (Settings, Resources)")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return e.st.Tx(ctx, func(tx store.Tx) error { return tx.SetDeploymentSnapshot(ctx, d.ID, raw) })
}

// asksHeaps: somebody switched it on, and it is not only the default.
func asksHeaps(s *Snapshot) bool {
	on := memoryOf(s.Resource).MemorySizeRuntimes
	return on != nil && *on
}

// canCountOn is how much memory each replica of a service without a limit can plan with on its machine:
// a share, by its priority, of what is free there and what the service itself has now. 0: that is not
// known, or too little to be worth saying.
func (e *Engine) canCountOn(ctx context.Context, d *domain.Deployment, snap *Snapshot, node string, p *memoryPlan) uint64 {
	percent := uint64(setUnlimited[p.Priority].Get(e.cfg, config.Instance)) //nolint:gosec // 0..100
	if percent == 0 {
		return 0
	}
	here := uint64(0) // replicas on this machine
	for _, i := range e.replicaSet(d.ID, specOf(snap.Resource).Config) {
		if e.fleet.Node(workloadID(d.ID, i)) == node {
			here++
		}
	}
	m := e.pressOf(node)
	a, err := e.ask(ctx, m, hostmem.Ask{})
	if err != nil || a.TotalBytes == 0 {
		return 0
	}
	room := a.AvailableBytes + a.ARCBytes - min(a.ARCBytes, a.ARCMinBytes)
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.list {
		if c := &m.list[i]; c.d.ResourceID == d.ResourceID && c.d.EnvironmentID == d.EnvironmentID { // the version before this one
			for _, w := range m.uses[c.container].of[c.d.ID] {
				room += own(w.WorkloadStats)
			}
		}
	}
	n := min(room, a.TotalBytes) / 100 * percent / max(1, here)
	if n < uint64(setUnlimitedMin.Get(e.cfg, config.Instance)) { //nolint:gosec // bounded by the range
		return 0
	}
	return n
}

// most is the most memory that one replica of a service used since Kild started, on any machine that is
// or was there. 0: nobody looked yet.
func (e *Engine) most(envID, resID string) (n uint64) {
	e.pressesMu.Lock()
	all := append(slices.Collect(maps.Values(e.presses)), &e.press)
	e.pressesMu.Unlock()
	for _, p := range all {
		p.mu.Lock()
		n = max(n, p.most[inEnv(envID, resID)])
		p.mu.Unlock()
	}
	return n
}
