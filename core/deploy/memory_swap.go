package deploy

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Swap (D408, D409): each machine's is shared out by Kild or left to the system,
// and a service can have none or an amount of its own (memorySwap).
//
// A share is worked out again whenever the machine's services are looked at
// (lookAt), and a running workload is told only where it is off. So a machine
// that got swap, another choice for it, or a setting needs no deployment.

// Who manages a machine's swap.
const (
	SwapKild   = "kild"
	SwapSystem = "system"
)

var (
	setSwapManage = config.NewEnum("memory.swap.manage", SwapKild, []string{SwapKild, SwapSystem}, memGroup,
		config.Desc("Who manages swap", "For machines that have no choice of their own (Nodes, Manage swap). kild: shared out by memory priority, and counted when deciding whether a machine is short of memory. system: Kild sets no limits and goes by the memory alone, so it may put services to sleep while swap is still free."))
	// SetSwapServer is the choice for the server's own machine. Nodes have it in their record.
	SetSwapServer = config.NewEnum("memory.swap.server", "default", []string{"default", SwapKild, SwapSystem}, memGroup, config.IsAdvanced(),
		config.Desc("Who manages the server's swap", "The choice for the server's own machine. default: as memory.swap.manage says."))
	setSwapKeep = config.NewInt("memory.swap.keep_percent", 10, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Swap kept for the system", "This share of a machine's swap is not shared out to services."))
	setSwapMin = config.NewInt("memory.swap.min_share", 64<<20, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(0, 64<<30),
		config.Desc("Least swap for a service", "A small service on a large machine gets at least this much, if its priority gives it any and its limit is not smaller."))
	setSwapSlowShare = config.NewInt("memory.swap.slow_percent", 25, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Swap on slow disks", "On a hard disk, a memory card or a network disk services get this part of what they would get on a fast one."))
	setSwapFast = config.NewInt("memory.swap.discount.fast", 50, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Fast swap as room", "How much of the free swap on an SSD counts as room for memory. With enough room a little waiting puts no service to sleep: it is what moving memory there looks like."))
	setSwapSlow = config.NewInt("memory.swap.discount.slow", 10, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Slow swap as room", "The same for a hard disk, a memory card or a network disk. Compressed memory (zram) never counts, since it takes memory itself."))
	setSwapChange = config.NewInt("memory.swap.change_percent", 25, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 1000),
		config.Desc("Change a share when it is off by", "A service without a memory limit gets its share by what it used at most. It is changed only once it is off by this much."))
	// SetSwapSize is what the command for a machine without swap makes.
	SetSwapSize = config.NewInt("memory.swap.suggest_size", 4<<30, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(256<<20, 1<<40),
		config.Desc("Suggested swap file", "The size in the command Kild shows for a machine without swap: at most this, the machine's memory, and a quarter of what is free on its disk."))
	// SetSwapKeepFree and SetSwapSpare are for the swap file that Kild makes (D475).
	SetSwapKeepFree = config.NewInt("memory.swap.keep_free", 5<<30, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(0, 1<<50),
		config.Desc("Disk kept free by the swap file", "A swap file that Kild makes leaves at least this much on its disk, so that images, builds and backups still have room."))
	SetSwapSpare = config.NewInt("memory.swap.remove_spare_percent", 10, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(1, 90),
		config.Desc("Memory kept free when swap goes", "When Kild's swap file is taken away, what is in it goes back into memory. This share of the machine's memory has to stay available all the while, or the file stays."))
	setSwapNeeds = config.NewInt("memory.swap.needs_percent", 95, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(50, 100),
		config.Desc("A service needs its swap from", "When what a service has in memory and in swap together is more than this share of its memory limit, Kild does not take the swap file away, since the kernel would kill it. The rest is for memory that the kernel holds for it and that nobody counts."))
	setSwapPercent = map[string]config.IntSetting{
		PriorityCritical: config.NewInt("memory.priority.critical.swap_percent", 0, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Swap: critical", "How much of a critical service's memory limit may be in swap.")),
		PriorityNormal: config.NewInt("memory.priority.normal.swap_percent", 50, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Swap: normal", "How much of a normal service's memory limit may be in swap. Databases, key-value stores and queues get none.")),
		PriorityLow: config.NewInt("memory.priority.low.swap_percent", 100, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Swap: low", "How much of a low-priority service's memory limit may be in swap. Databases too.")),
	}
)

// SwapBy is who manages a machine's swap, "" for the server's own.
func (e *Engine) SwapBy(node string) string {
	by := ""
	if node = nodeID(node); node != "" && e.fleet != nil {
		by = e.fleet.SwapBy(node)
	} else if s := SetSwapServer.Get(e.cfg, config.Instance); s != "default" {
		by = s
	}
	return cmp.Or(by, setSwapManage.Get(e.cfg, config.Instance))
}

// SwapChanged has the shares of a machine worked out again at once.
func (e *Engine) SwapChanged(node string) { e.pressOf(node).swapNew.Store(true) }

// swapPlan is what a service's settings say about swap.
type swapPlan struct {
	Own     bool   // Off or an amount: the service's own choice, whoever manages the machine's
	Bytes   uint64 // that amount
	Percent int    // else at most this much of its limit
	Err     error  // an amount that does not parse
}

// ParseSwap reads memorySwap: "auto" or nothing, "off", or a size ("512MiB").
func ParseSwap(s string) (own bool, n uint64, err error) {
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "", "auto":
		return false, 0, nil
	case "off":
		return true, 0, nil
	}
	n, ok := parseSize(s)
	if !ok || n > math.MaxInt64>>1 {
		return false, 0, fmt.Errorf("swap %q: use auto, off, or a size such as 512MiB or 1.5GiB", s)
	}
	return true, n, nil
}

func (e *Engine) swapPlanOf(ms memorySettings, r *domain.Resource, priority string) (p swapPlan) {
	if p.Own, p.Bytes, p.Err = ParseSwap(ms.MemorySwap); !p.Own && (priority == PriorityLow || !holdsData(r)) {
		p.Percent = setSwapPercent[priority].Get(e.cfg, config.Instance)
	}
	return p
}

// holdsData is for a database, a key-value store or a queue: a page that comes back from disk is a slow query.
func holdsData(r *domain.Resource) bool {
	return r != nil && r.Kind != domain.KindService && r.Kind != domain.KindFunction && r.Kind != domain.KindStatic
}

// swaps is what a machine's loop knows about its swap. The mutex of press guards all of it.
type swaps struct {
	area  *hostmem.Swap     // tests: what ask answers
	of    hostmem.Swap      // what it is made of
	total uint64            // how much there was at the last look
	host  HostMemory        // the reading of that
	peaks map[string]uint64 // by deployment: the most one replica used
	most  map[string]uint64 // the same by environment and resource, kept until Kild starts again
	given map[string]given  // by handle: what a running workload was told (not every backend can say it back)
	fails map[string]string // by deployment: why it could not be told
}

type given struct {
	since int64
	n     int64
}

// swapOf is how much of a workload's memory may be in swap, -1 for any amount. The caller has the mutex.
func (p *press) swapOf(w *workloadUse) int64 {
	if g, ok := p.given[w.Handle]; ok && g.since == w.since {
		return g.n
	}
	switch {
	case w.res != nil && w.res.MemorySwapBytes != nil:
		return *w.res.MemorySwapBytes
	case w.res.GetMemoryBytes() > 0: // what every backend does then
		return 0
	}
	return -1
}

// left is how much more of its memory may go to swap.
func (w *workloadUse) left() uint64 {
	if w.swap < 0 {
		return math.MaxUint64
	}
	return uint64(w.swap) - min(uint64(w.swap), w.SwapBytes)
}

// want is how much of the memory of each of a service's replicas may be in swap on a
// machine: -1 any amount, nil when that is not known or its backend cannot. peak is the
// most one of them used, for a service without a limit. still: it is paused while it sleeps, so
// all of its memory may go there, whatever its share is when it runs (D467), unless its priority
// gives it none or the disk is a slow one. The caller has the mutex of p.
func (e *Engine) want(p *press, by string, plan *memoryPlan, peak uint64, can *containerv1.SwapLimit, still bool) *int64 {
	s := plan.Swap
	switch {
	case cannotLimit(can, plan):
		return nil
	case s.Own:
		return proto.Int64(int64(s.Bytes)) //nolint:gosec // ParseSwap bounds it
	case by == SwapSystem:
		return proto.Int64(-1)
	case p.host.SwapTotalBytes == 0:
		return nil
	}
	on := config.Instance
	if _, slow := p.swapOn(); still && !slow && setMoveAfter.Get(e.cfg, on) > 0 && setSwapPercent[plan.Priority].Get(e.cfg, on) > 0 {
		return proto.Int64(-1)
	}
	r := hostmem.ShareRules{KeepPercent: setSwapKeep.Get(e.cfg, on), MinShare: uint64(setSwapMin.Get(e.cfg, on)), SlowPercent: setSwapSlowShare.Get(e.cfg, on)} //nolint:gosec // bounded by the range
	limit := cmp.Or(plan.Limit, peak, r.MinShare*2)
	return proto.Int64(int64(r.Share(limit, s.Percent, p.host, p.of))) //nolint:gosec // no more than the machine's swap
}

// cannotLimit says whether a backend has no way to limit the swap of such a service (noSwapLimit says why).
func cannotLimit(can *containerv1.SwapLimit, plan *memoryPlan) bool {
	return !can.GetReady() || can.GetNeedsMemoryLimit() && plan.Limit == 0
}

// startSwap is the swap limit a workload starts with.
func (e *Engine) startSwap(ctx context.Context, node, binding string, plan *memoryPlan) (limit *int64, problem string) {
	if plan.Swap.Err != nil {
		return nil, plan.Swap.Err.Error() + ". Fix Swap in Settings → Resources. Kild shares it out until then"
	}
	p := e.pressOf(node)
	c, err := e.backendOn(p.node, binding)
	if err != nil {
		return nil, ""
	}
	caps := e.capsOf(ctx, p, instanceOn(p.node, binding), c)
	can, by := caps.GetSwapLimit(), e.SwapBy(node)
	p.mu.Lock()
	limit = e.want(p, by, plan, 0, can, false)
	p.mu.Unlock()
	if plan.Swap.Own && limit == nil && (plan.Limit == 0 || plan.Swap.Bytes > 0) { // with a limit and nothing said, there is none anyway
		problem = noSwapLimit(caps)
	}
	return limit, problem
}

// noSwapLimit says why a service's own swap limit does not work.
func noSwapLimit(caps *containerv1.Capabilities) string {
	switch can := caps.GetSwapLimit(); {
	case caps == nil:
		return "the container component did not say whether it can limit swap"
	case can.GetReady():
		return "this container component limits swap only together with memory. Set a memory limit"
	default:
		return firstOf(can.GetReason(), "this container component cannot limit swap for one service")
	}
}

// shareSwap gives every service of a machine the swap that is due to it now.
func (e *Engine) shareSwap(ctx context.Context, p *press, h HostMemory, cs []pressureCandidate) {
	a, err := e.ask(ctx, p, hostmem.Ask{Swap: true})
	by := e.SwapBy(p.node)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.host = h; err == nil && a.Swap != nil {
		p.of = *a.Swap
	}
	peaks, before := map[string]uint64{}, p.given
	p.given = map[string]given{}
	type change struct {
		c    *pressureCandidate
		w    workloadUse
		want int64
	}
	var todo []change
	for i := range cs {
		c := &cs[i]
		u := p.uses[c.container]
		peak := p.peaks[c.d.ID]
		for _, w := range u.of[c.d.ID] {
			peak = max(peak, own(w.WorkloadStats)+w.SwapBytes)
			if g, ok := before[w.Handle]; ok && g.since == w.since { // the others are gone
				p.given[w.Handle] = g
			}
		}
		peaks[c.d.ID] = peak
		if p.most == nil {
			p.most = map[string]uint64{}
		}
		of := c.d.EnvironmentID + "/" + c.d.ResourceID // a service has the same id in every environment
		p.most[of] = max(p.most[of], peak)
		can := u.can.GetSwapLimit()
		want := e.want(p, by, &c.plan, peak, can, e.stands(c.d.ID))
		if want == nil || u.old || !can.GetLive() {
			continue
		}
		for _, w := range u.of[c.d.ID] {
			if w.swap = p.swapOf(&w); !e.near(w.swap, *want, c.plan.Swap.Own || c.plan.Limit > 0) {
				todo = append(todo, change{c, w, *want})
			}
		}
	}
	p.peaks = peaks
	fails := map[string]string{}
	p.mu.Unlock()
	for _, x := range todo {
		if ctx.Err() != nil {
			break // the next look goes on
		}
		r := proto.CloneOf(x.w.res)
		if r == nil {
			r = &containerv1.Resources{}
		}
		r.MemorySwapBytes = proto.Int64(x.want)
		c, err := e.backendOn(p.node, x.c.container)
		if err == nil {
			_, err = c.Update(ctx, connect.NewRequest(&containerv1.UpdateRequest{Handle: x.w.Handle, Resources: r}))
		}
		if err != nil {
			if connect.CodeOf(err) != connect.CodeNotFound && ctx.Err() == nil { // it stopped meanwhile
				fails[x.c.d.ID] = connectMsg(err)
			}
			continue
		}
		p.mu.Lock()
		p.given[x.w.Handle] = given{since: x.w.since, n: x.want}
		p.mu.Unlock()
	}
	p.mu.Lock()
	for id, why := range fails {
		if p.fails[id] != why {
			e.log.Warn("the swap limit of a running service could not be changed, so it is as before until its next deployment", "node", nodeName(p.node), "deployment", id, "err", why)
		}
	}
	p.fails = fails
}

// near says whether a workload can keep the limit it has. fixed: what it should be does not
// move by itself, so any difference counts.
func (e *Engine) near(has, want int64, fixed bool) bool {
	if has == want || fixed || has < 0 || want < 0 {
		return has == want
	}
	d := max(has, want) - min(has, want)
	return d <= has/100*int64(setSwapChange.Get(e.cfg, config.Instance))
}

// SwapState is a machine's swap, and who may use it.
type SwapState struct {
	ManagedBy  string `json:"managedBy" enum:"kild,system" doc:"kild: shared out by memory priority. system: Kild leaves it alone and goes by the memory."`
	Chosen     bool   `json:"chosen" doc:"Somebody chose that for this machine. False: it is the default (memory.swap.manage)."`
	TotalBytes uint64 `json:"totalBytes" doc:"0: no swap."`
	FreeBytes  uint64 `json:"freeBytes"`
	hostmem.Swap
	Percent    int               `json:"countsPercent" doc:"How much of what is free counts as room (memory.swap.discount)."`
	SharedOut  uint64            `json:"sharedOutBytes" doc:"What Kild gives, or would give, all services here together. It can be more than there is, since they do not need it at the same moment. Without paused ones that may have any amount."`
	Services   []SwapService     `json:"services" nullable:"false" doc:"The services that run here or are paused while they sleep, the ones with most in swap first."`
	Suggestion *hostmem.SwapHint `json:"suggestion,omitempty" doc:"How to add swap, on a machine without."`
	Paused     *PausedMemory     `json:"pausedMemory,omitempty" doc:"The memory of the services that sleep here and are only paused. It moves to swap in a quiet moment (memory.paused.*). Missing: there is none."`
}

// SwapService is a service and its swap on one machine.
type SwapService struct {
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	Name          string `json:"name"`
	Priority      string `json:"priority" enum:"critical,normal,low"`
	Setting       string `json:"setting" example:"auto" doc:"Its memorySwap: auto, off, or a size."`
	UsedBytes     *int64 `json:"usedBytes,omitempty" doc:"Missing: its container component does not say (Docker)."`
	MemoryBytes   uint64 `json:"memoryBytes" doc:"What its replicas hold in memory that could go there: their own and shared memory, without files."`
	LimitBytes    *int64 `json:"limitBytes,omitempty" doc:"What each replica may have there now. -1: any amount. Missing: nobody could say."`
	ShareBytes    uint64 `json:"shareBytes" doc:"What each replica gets while Kild manages the swap here."`
	Over          bool   `json:"over" doc:"More is there than it may have now. It stays until it is used again. Not said of a paused one, which uses nothing."`
	Paused        bool   `json:"paused" doc:"It sleeps and is only paused (pauseWhenSleeping), so what it has there stays until it wakes or is stopped."`
	Later         string `json:"later,omitempty" doc:"Why it gets what is due to it only with its next deployment."`
	NeedsSwap     bool   `json:"needsSwap" doc:"With what it has there, one of its replicas holds more than its memory limit, or nearly as much (memory.swap.needs_percent). Without swap the kernel would kill it."`
}

// inSwap is what a service's replicas have in swap, nil when nobody says.
func inSwap(ws []workloadUse, can *containerv1.SwapLimit) *int64 {
	if can.GetNeedsMemoryLimit() {
		return nil
	}
	var n int64
	for _, w := range ws {
		n += int64(w.SwapBytes) //nolint:gosec // no more than the machine's
	}
	return &n
}

// inMemory is what of a service's replicas' own memory is not in swap.
func inMemory(ws []workloadUse) (n uint64) {
	for _, w := range ws {
		n += own(w.WorkloadStats)
	}
	return n
}

// stands says whether a deployment is paused while it sleeps, and does not wake up right now.
func (e *Engine) stands(depID string) bool { return e.sleep.isFrozen(depID) && !e.Waking(depID) }

// SwapState is what the swap of a machine is made of and who uses it, as of the last look at its services.
func (e *Engine) SwapState(ctx context.Context, node string, a hostmem.Answer) (*SwapState, error) {
	p := e.pressOf(node)
	cs, err := e.servicesOn(ctx, p.node, time.Minute)
	if err != nil {
		return nil, err
	}
	on := config.Instance
	needs := uint64(setSwapNeeds.Get(e.cfg, on)) //nolint:gosec // 50..100
	out := &SwapState{ManagedBy: e.SwapBy(node), TotalBytes: a.SwapTotalBytes, FreeBytes: a.SwapFreeBytes, Services: []SwapService{}}
	if a.Swap != nil {
		out.Swap = *a.Swap
	}
	if out.Areas == nil {
		out.Areas = []hostmem.SwapArea{}
	}
	if node = nodeID(node); node == "" {
		out.Chosen = SetSwapServer.Get(e.cfg, on) != "default"
	} else {
		out.Chosen = e.fleet.SwapBy(node) != ""
	}
	out.Percent = out.Swap.Percent(setSwapFast.Get(e.cfg, on), setSwapSlow.Get(e.cfg, on))
	if a.SwapTotalBytes == 0 {
		out.Suggestion = out.Suggest(uint64(SetSwapSize.Get(e.cfg, on)), a.TotalBytes) //nolint:gosec // bounded by the range
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range cs {
		c := &cs[i]
		x := SwapService{ProjectID: c.snap.ProjectID, EnvironmentID: c.d.EnvironmentID, ResourceID: c.d.ResourceID, Name: c.svc.Name, Priority: c.plan.Priority,
			Setting: cmp.Or(strings.ToLower(strings.TrimSpace(memoryOf(c.snap.Resource).MemorySwap)), "auto"), Later: p.fails[c.d.ID], Paused: e.stands(c.d.ID)}
		u := p.uses[c.container]
		can := u.can.GetSwapLimit()
		if share := e.want(p, SwapKild, &c.plan, p.peaks[c.d.ID], can, false); share != nil {
			x.ShareBytes = uint64(max(0, *share)) //nolint:gosec // not negative
		}
		x.UsedBytes, x.MemoryBytes = inSwap(u.of[c.d.ID], can), inMemory(u.of[c.d.ID])
		if x.Paused {
			if out.Paused == nil {
				out.Paused = &PausedMemory{State: cmp.Or(p.move.state, moveWaiting), Why: p.move.why}
			}
			out.Paused.Services++
			out.Paused.MemoryBytes += x.MemoryBytes
			if x.UsedBytes != nil {
				out.Paused.SwapBytes += uint64(*x.UsedBytes) //nolint:gosec // not negative
			}
		}
		want := e.want(p, out.ManagedBy, &c.plan, p.peaks[c.d.ID], can, x.Paused)
		for _, w := range u.of[c.d.ID] {
			if !x.Paused || want == nil || *want >= 0 { // else it may have any amount until it wakes
				out.SharedOut += x.ShareBytes
			}
			has := p.swapOf(&w)
			x.LimitBytes = &has
			x.Over = x.Over || !x.Paused && has >= 0 && w.SwapBytes > uint64(has)
			x.NeedsSwap = x.NeedsSwap || w.SwapBytes > 0 && w.res.GetMemoryBytes() > 0 && own(w.WorkloadStats)+w.SwapBytes > w.res.GetMemoryBytes()/100*needs
			if want != nil && x.Later == "" && !can.GetLive() && !e.near(has, *want, c.plan.Swap.Own || c.plan.Limit > 0) {
				x.Later = "Its container component changes limits only with a deployment"
			}
		}
		if u.can != nil && cannotLimit(can, &c.plan) && (c.plan.Swap.Own || a.SwapTotalBytes > 0) {
			x.Later = upperFirst(noSwapLimit(u.can))
		}
		out.Services = append(out.Services, x)
	}
	used := func(x SwapService) int64 {
		if x.UsedBytes == nil {
			return -1
		}
		return *x.UsedBytes
	}
	slices.SortStableFunc(out.Services, func(a, b SwapService) int { return cmp.Compare(used(b), used(a)) })
	return out, nil
}

// SwapHere is how much of its memory a service may move to swap on one machine it runs on.
type SwapHere struct {
	Node        string `json:"node" doc:"server, or a node's name."`
	ManagedBy   string `json:"managedBy" enum:"kild,system"`
	TotalBytes  *int64 `json:"totalBytes,omitempty" doc:"The machine's swap. 0: it has none. Missing: nobody looked yet, or its agent is older."`
	AutoBytes   *int64 `json:"autoBytes,omitempty" doc:"What auto means for each replica there now. -1: any amount, since the system manages it. Missing: its container component cannot limit swap, or nobody looked yet."`
	UsedBytes   *int64 `json:"usedBytes,omitempty" doc:"What its replicas there have in swap. Missing: its container component does not say (Docker)."`
	MemoryBytes uint64 `json:"memoryBytes" doc:"What they hold in memory that could go there: their own and shared memory, without files."`
	Paused      bool   `json:"paused" doc:"It sleeps and is only paused there (pauseWhenSleeping)."`
	Problem     string `json:"problem,omitempty" doc:"Why it has another amount than the one its settings say."`
}

// SwapOf is the swap of a service on each machine it runs on now, or is paused on. How much is there is as of the last look at them.
func (e *Engine) SwapOf(ctx context.Context, resID string) ([]SwapHere, error) {
	out := []SwapHere{}
	cs, err := e.services(ctx, resID)
	if err != nil {
		return nil, err
	}
	for _, node := range append([]string{""}, e.nodesNow()...) {
		i := slices.IndexFunc(cs, func(c pressureCandidate) bool { return e.runsAt(c.d.ID, nodeID(node)) })
		if i < 0 {
			continue
		}
		c, p, x := cs[i], e.pressOf(node), SwapHere{Node: nodeName(node), ManagedBy: e.SwapBy(node)}
		if node != "" {
			x.Node = e.machineName(node)
		}
		set := memoryOf(c.snap.Resource)
		set.MemorySwap = ""
		auto := c.plan
		auto.Swap = e.swapPlanOf(set, c.snap.Resource, auto.Priority)
		p.mu.Lock()
		u := p.uses[c.container]
		if x.Problem = p.fails[c.d.ID]; !p.host.At.IsZero() {
			x.TotalBytes = proto.Int64(int64(p.host.SwapTotalBytes)) //nolint:gosec // a machine's swap
		}
		can := u.can.GetSwapLimit()
		x.UsedBytes, x.MemoryBytes, x.Paused = inSwap(u.of[c.d.ID], can), inMemory(u.of[c.d.ID]), e.stands(c.d.ID)
		switch x.AutoBytes = e.want(p, x.ManagedBy, &auto, p.peaks[c.d.ID], can, false); {
		case u.can == nil || x.AutoBytes != nil:
		case cannotLimit(can, &auto):
			x.Problem = upperFirst(noSwapLimit(u.can))
		case x.TotalBytes != nil: // a machine without swap
			x.AutoBytes = proto.Int64(0)
		}
		p.mu.Unlock()
		out = append(out, x)
	}
	return out, nil
}
