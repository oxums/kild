package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/store"
)

// Memory policy (P2b, docs/17 "Memory pressure policy" and "OOM kill
// threshold"). Two service settings meet here:
//
//   - memoryPriority (critical, normal, low; default by environment:
//     memory.priority.default, PR environments memory.priority.preview)
//     maps to the cgroup v2 memory.low protection and the kernel's
//     oom_score_adj, as Kubernetes maps QoS classes to oom_score_adj
//     (kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/,
//     Guaranteed -997 … BestEffort 1000) and systemd's MemoryLow= protects a
//     unit from reclaim (systemd.resource-control(5)).
//   - memoryKillThreshold: memoryLimit becomes memory.high (throttle and
//     reclaim, never kill) and memoryKillAt the hard memory.max, with
//     memory.oom.group so a kill takes the whole workload (kernel
//     Documentation/admin-guide/cgroup-v2.rst; Kubernetes MemoryQoS
//     KEP-2570; systemd MemoryHigh=/MemoryMax=).
//   - memorySizeRuntimes: what programs are told about their memory
//     (memory_runtimes.go).

// Priority classes.
const (
	PriorityCritical = "critical"
	PriorityNormal   = "normal"
	PriorityLow      = "low"
)

// Priorities lists the classes from most to least protected.
var Priorities = []string{PriorityCritical, PriorityNormal, PriorityLow}

var (
	memGroup = config.GroupOf("Memory")

	setPriorityDefault = config.NewEnum("memory.priority.default", PriorityNormal, Priorities, scoped, memGroup,
		config.Desc("Memory priority", "The memory priority of services that don't set their own. Set it per environment (production higher than the rest)."))
	setPriorityPreview = config.NewEnum("memory.priority.preview", PriorityLow, Priorities, scoped, memGroup,
		config.Desc("Memory priority of PR environments", "PR environments' services that don't set their own priority get this one, below production's by default."))
	setOOMScore = map[string]config.IntSetting{
		PriorityCritical: config.NewInt("memory.priority.critical.oom_score_adj", -900, memGroup, config.IsAdvanced(), config.Range(-1000, 1000),
			config.Desc("Kill priority: critical", "oom_score_adj of critical services: the kernel kills them last when the host runs out of memory (-1000 never).")),
		PriorityNormal: config.NewInt("memory.priority.normal.oom_score_adj", 0, memGroup, config.IsAdvanced(), config.Range(-1000, 1000),
			config.Desc("Kill priority: normal", "oom_score_adj of normal services.")),
		PriorityLow: config.NewInt("memory.priority.low.oom_score_adj", 800, memGroup, config.IsAdvanced(), config.Range(-1000, 1000),
			config.Desc("Kill priority: low", "oom_score_adj of low-priority services: the kernel kills them first (1000 always first).")),
	}
	setProtect = map[string]config.IntSetting{
		PriorityCritical: config.NewInt("memory.priority.critical.protect_percent", 100, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Reclaim protection: critical", "Share of a critical service's memory limit kept from reclaim under host pressure (cgroup memory.low).")),
		PriorityNormal: config.NewInt("memory.priority.normal.protect_percent", 25, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Reclaim protection: normal", "Share of a normal service's memory limit kept from reclaim under host pressure (cgroup memory.low).")),
		PriorityLow: config.NewInt("memory.priority.low.protect_percent", 0, memGroup, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"),
			config.Desc("Reclaim protection: low", "Share of a low-priority service's memory limit kept from reclaim under host pressure (cgroup memory.low).")),
	}
	setKillAtDefault = config.NewString("memory.kill_at.default", "+25%", scoped, memGroup,
		config.Desc("Default kill line", "Where the kill line goes when a service turns on the OOM kill threshold without its own: a size (2GiB) or a percentage over the memory limit (+25%)."))
	setOOMGroup = config.NewBool("memory.oom_group", true, memGroup, config.IsAdvanced(),
		config.Desc("Kill the whole workload", "When a service crosses its kill line, the kernel kills all of its processes together (memory.oom.group) instead of one at random."))
)

// memorySettings are the memory keys of a service's config.
type memorySettings struct {
	MemoryLimit         float64 `json:"memoryLimit"`
	MemoryPriority      string  `json:"memoryPriority"`      // "" or "auto" = the environment's default
	MemoryKillThreshold bool    `json:"memoryKillThreshold"` // soft limit with a separate kill line
	MemoryKillAt        string  `json:"memoryKillAt"`        // "+25%" or a size; "" = memory.kill_at.default
	MemorySizeRuntimes  *bool   `json:"memorySizeRuntimes"`  // nil = on
	MemorySwap          string  `json:"memorySwap"`          // "auto", "off" or a size (memory_swap.go)
}

func memoryOf(r *domain.Resource) memorySettings {
	var s struct {
		Config memorySettings `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s) // a malformed spec reads as defaults, as everywhere
	}
	return s.Config
}

// ParseKillAt reads a kill line: "+25%" over limit, or a size ("1.5GiB", "1610612736").
func ParseKillAt(s string, limit uint64) (uint64, error) {
	s = strings.TrimSpace(s)
	if pct, ok := strings.CutPrefix(s, "+"); ok && strings.HasSuffix(pct, "%") {
		p, err := strconv.ParseFloat(strings.TrimSuffix(pct, "%"), 64)
		if err != nil || p <= 0 || p > 1000 {
			return 0, fmt.Errorf("kill line %q: use a percentage over the limit between +1%% and +1000%%, e.g. +25%%", s)
		}
		return uint64(math.Round(float64(limit) * (1 + p/100))), nil
	}
	n, ok := hostmem.ParseSize(s)
	if !ok {
		return 0, fmt.Errorf("kill line %q: use a size such as 1.5GiB or 1536MiB, or a percentage over the limit such as +25%%", s)
	}
	return n, nil
}

var decimalRe = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*([kmgt])b\s*$`)

// decimalKillAt is a kill line as Kild read it before kb, mb, gb and tb counted
// in steps of 1024 like everywhere else (Snapshot.Units1024). Others stay as they are.
func decimalKillAt(s string) string {
	m := decimalRe.FindStringSubmatch(s)
	if m == nil {
		return s
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	return strconv.FormatUint(uint64(n*math.Pow(1000, float64(1+strings.Index("kmgt", strings.ToLower(m[2]))))), 10)
}

// killAtOf is the kill line of a service as somebody wrote it, or the default.
func killAtOf(cfg *config.Resolver, chain config.Chain, ms memorySettings) string {
	if at := strings.TrimSpace(ms.MemoryKillAt); at != "" {
		return at
	}
	return setKillAtDefault.Get(cfg, chain)
}

// sayUnits tells the first new deployment of a service whose kill line is
// written in gb or mb that it means more than it did.
func (e *Engine) sayUnits(ctx context.Context, tx store.Tx, d *domain.Deployment, snap *Snapshot) error {
	ms := memoryOf(snap.Resource)
	at := killAtOf(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID), ms)
	was := decimalKillAt(at)
	if !ms.MemoryKillThreshold || ms.MemoryLimit <= 0 || was == at {
		return nil
	}
	list, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID}, store.Page{Limit: 2})
	if err != nil {
		return err
	}
	for _, o := range list.Items {
		if o.ID != d.ID && !ReadSnapshot(o).Units1024 {
			now, _ := hostmem.ParseSize(at)
			e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Kill at %s is %d bytes from this deployment on (%s), as sizes are everywhere in Kild. It was %s bytes until now. To keep that, set Kill at to %s in Settings → Resources", at, now, hostmem.Size(now), was, was))
			return nil
		}
	}
	return nil
}

// memoryPlan is what a service's memory settings resolve to.
type memoryPlan struct {
	Priority  string
	OOMScore  int32
	LowBytes  uint64
	Limit     uint64 // what the service may use (memory.high with a kill line, else memory.max)
	KillAt    uint64 // memory.max with a kill line; 0 without
	OOMGroup  bool
	Runtimes  bool  // its variables are set from the limit (memorySizeRuntimes)
	KillAtErr error // a kill line that does not parse or is not above the limit
	Swap      swapPlan
}

// isPreview reports whether an environment is a PR environment (core/previews record).
func (e *Engine) isPreview(ctx context.Context, envID string) bool {
	_, err := e.st.GetRecord(ctx, "preview", envID)
	return err == nil
}

// planMemory resolves a deployment's memory settings.
func (e *Engine) planMemory(ctx context.Context, snap *Snapshot, envID string) memoryPlan {
	return e.memoryPlanIn(snap, envID, func() bool { return e.isPreview(ctx, envID) })
}

// memoryPlanIn is planMemory for who knows whether it is a PR environment.
func (e *Engine) memoryPlanIn(snap *Snapshot, envID string, preview func() bool) memoryPlan {
	ms := memoryOf(snap.Resource)
	chain := e.chain(snap.ProjectID, envID)
	p := memoryPlan{Priority: ms.MemoryPriority, Limit: uint64(max(0, ms.MemoryLimit)), Runtimes: ms.MemorySizeRuntimes == nil || *ms.MemorySizeRuntimes}
	if p.Priority == "" || p.Priority == "auto" {
		p.Priority = setPriorityDefault.Get(e.cfg, chain)
		if preview() {
			p.Priority = setPriorityPreview.Get(e.cfg, chain)
		}
	}
	if _, ok := setOOMScore[p.Priority]; !ok {
		p.Priority = PriorityNormal
	}
	p.Swap = e.swapPlanOf(ms, snap.Resource, p.Priority)
	p.OOMScore = int32(setOOMScore[p.Priority].Get(e.cfg, config.Instance)) //nolint:gosec // bounded by the setting's range
	if p.Limit > 0 {
		p.LowBytes = p.Limit * uint64(setProtect[p.Priority].Get(e.cfg, config.Instance)) / 100 //nolint:gosec // 0..100
	}
	if ms.MemoryKillThreshold && p.Limit > 0 {
		at := killAtOf(e.cfg, chain, ms)
		if !snap.Units1024 {
			at = decimalKillAt(at)
		}
		k, err := ParseKillAt(at, p.Limit)
		switch {
		case err != nil:
			p.KillAtErr = fmt.Errorf("%w. Fix Kill at in Settings → Resources", err)
		case k <= p.Limit:
			p.KillAtErr = fmt.Errorf("the kill line %s is not above the memory limit %s; set Kill at higher (e.g. +25%%) in Settings → Resources", hostmem.Size(k), hostmem.Size(p.Limit))
		default:
			p.KillAt = k
		}
		p.OOMGroup = setOOMGroup.Get(e.cfg, config.Instance)
	}
	return p
}
