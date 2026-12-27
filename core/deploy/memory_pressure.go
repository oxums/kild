package deploy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Host memory pressure (docs/17 "Memory pressure policy"): before the kernel
// starts killing processes, Kild puts the least important services to sleep,
// one at a time. Pressure is MemAvailable under a share of the host's memory
// (after the memory reserved for Kild), or memory PSI "full" avg10 over a
// threshold, held for a while: the triggers of systemd-oomd
// (ManagedOOMMemoryPressureLimit=, …DurationSec=, freedesktop.org
// systemd-oomd.service(8)) and Facebook's oomd, with sleeping instead of
// killing. The order is memory.pressure.order: services over their soft
// limit first, then low, then normal priority; never critical. Inside a
// class PR environments go first, then the largest users. Each action is in
// the activity feed and notified ("Stopped X to protect …").
//
// shortcut: reads the host this server runs on; workloads on remote agents
// are protected by their own kernel only. Upgrade when agents report memory
// pressure (kild.agent) and the loop runs per node.

var (
	setPressureOn = config.NewBool("memory.pressure.enabled", true, memGroup,
		config.Desc("Protect the host from memory pressure", "When the host runs short of memory, put the least important services to sleep before the kernel kills processes."))
	setPressureEvery = config.NewDuration("memory.pressure.check_interval", 10*time.Second, memGroup, config.IsAdvanced(),
		config.Desc("Memory pressure check", "How often host memory and pressure are read."), config.UnitOf("ms"), config.Range(1000, 600_000))
	setPressureAvail = config.NewInt("memory.pressure.available_percent", 5, memGroup, config.UnitOf("%"), config.Range(0, 90),
		config.Desc("Low memory threshold", "Pressure when available memory (MemAvailable, minus the memory reserved for Kild) drops under this share of the host's memory. 0: off."))
	setPressurePSI = config.NewFloat("memory.pressure.psi_full_percent", 20, memGroup, config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Memory stall threshold", "Pressure when every task waited on memory for more than this share of the last 10 s (PSI full avg10). 0: off."))
	setPressureHold = config.NewDuration("memory.pressure.sustain", 30*time.Second, memGroup,
		config.Desc("Pressure must last", "How long pressure must hold before a service is put to sleep (systemd-oomd waits 30 s)."), config.UnitOf("ms"), config.Range(0, 3_600_000))
	setPressureCool = config.NewDuration("memory.pressure.cooldown", time.Minute, memGroup,
		config.Desc("Between actions", "After putting a service to sleep, wait this long for memory to come back before the next one."), config.UnitOf("ms"), config.Range(1000, 3_600_000))
	setPressureOrder = config.NewString("memory.pressure.order", "over_limit,low,normal", memGroup,
		config.Desc("Who sleeps first", "Comma-separated classes in order: over_limit (services above their soft memory limit, any priority but critical), low, normal. Leave a class out to never sleep it; critical services never sleep."))
	setReserveKild = config.NewInt("memory.reserve.kild_bytes", 256<<20, memGroup, config.UnitOf("bytes"), config.Range(0, 64<<30),
		config.Desc("Memory reserved for Kild", "Counted as used when deciding whether the host is short of memory, so Kild itself keeps room to work."))
	setKildOOMScore = config.NewInt("memory.reserve.kild_oom_score_adj", -900, memGroup, config.IsAdvanced(), config.Range(-1000, 0), config.NeedsRestart(),
		config.Desc("Kild's kill priority", "oom_score_adj of the Kild server: the kernel kills it last. Lowering it needs root or CAP_SYS_RESOURCE."))
	setPressureStats = config.NewDuration("memory.pressure.stats_timeout", 10*time.Second, memGroup, config.IsAdvanced(),
		config.Desc("Memory use read timeout", "How long reading the services' memory use may take when choosing who sleeps."), config.UnitOf("ms"), config.Range(500, 120_000))
)

// PressureNotify tells people about a pressure action (core/notify via the API); nil: not notified.
var PressureNotify func(ctx context.Context, projectID, envID, resID, title, body string)

// PressureLoop watches host memory until ctx ends.
func (e *Engine) PressureLoop(ctx context.Context) {
	if err := protectSelf(setKildOOMScore.Get(e.cfg, config.Instance)); err != nil {
		e.log.Info("could not lower Kild's own kill priority; run as root or grant CAP_SYS_RESOURCE to keep Kild alive under memory pressure", "err", err)
	}
	var since, last time.Time
	warned := false
	for sleep(ctx, setPressureEvery.Get(e.cfg, config.Instance)) {
		if !setPressureOn.Get(e.cfg, config.Instance) {
			since = time.Time{}
			continue
		}
		h, err := ReadHostMemory()
		if err != nil {
			if !warned {
				e.log.Info("memory pressure policy off", "why", err)
				warned = true
			}
			continue
		}
		why := e.pressured(h)
		if why == "" {
			since = time.Time{}
			continue
		}
		now := time.Now()
		if since.IsZero() {
			since = now
		}
		if now.Sub(since) < setPressureHold.Get(e.cfg, config.Instance) || now.Sub(last) < setPressureCool.Get(e.cfg, config.Instance) {
			continue
		}
		last = now
		if err := e.relieve(ctx, why); err != nil && ctx.Err() == nil {
			e.log.Warn("memory pressure: no service could be put to sleep", "why", why, "err", err)
		}
	}
}

// pressured says why the host is short of memory ("" when it is not).
func (e *Engine) pressured(h HostMemory) string {
	if h.TotalBytes == 0 {
		return ""
	}
	reserve := uint64(setReserveKild.Get(e.cfg, config.Instance)) //nolint:gosec // bounded by the range
	avail := h.AvailableBytes - min(reserve, h.AvailableBytes)
	if pct := setPressureAvail.Get(e.cfg, config.Instance); pct > 0 && avail*100 < h.TotalBytes*uint64(pct) { //nolint:gosec // 0..90
		return fmt.Sprintf("host memory available %s of %s (under %d%%, %s reserved for Kild)", humanBytes(avail), humanBytes(h.TotalBytes), pct, humanBytes(reserve))
	}
	if th := setPressurePSI.Get(e.cfg, config.Instance); th > 0 && h.PSI && h.PressureFull >= th {
		return fmt.Sprintf("tasks stalled on memory %.0f%% of the last 10 s (over %.0f%%)", h.PressureFull, th)
	}
	return ""
}

// pressureCandidate is a running service that may be put to sleep.
type pressureCandidate struct {
	d        *domain.Deployment
	snap     Snapshot
	plan     memoryPlan
	use      uint64
	preview  bool
	overSoft bool
}

// pressureCandidates lists running services that may be put to sleep, with their memory use.
func (e *Engine) pressureCandidates(ctx context.Context) ([]pressureCandidate, error) {
	var out []pressureCandidate
	bindings := map[string]bool{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive}}, page)
		if err != nil {
			return nil, err
		}
		for _, d := range list.Items {
			snap := ReadSnapshot(d)
			if snap.Resource == nil || snap.Foreign || isVM(&snap) || specOf(snap.Resource).Config.CronSchedule != "" || !e.hasServerReplica(d.ID) {
				continue // a machine does not sleep: it would stay the first in line, and nothing else be stopped
			}
			c := pressureCandidate{d: d, snap: snap, plan: e.planMemory(ctx, &snap, d.EnvironmentID), preview: e.isPreview(ctx, d.EnvironmentID)}
			if c.plan.Priority == PriorityCritical {
				continue
			}
			bindings[snap.Bindings[KindContainer]] = true
			out = append(out, c)
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	use := e.memoryUse(ctx, bindings)
	for i := range out {
		c := &out[i]
		c.use = use[c.d.ID]
		c.overSoft = c.plan.KillAt > 0 && c.use > c.plan.Limit
	}
	return out, nil
}

// memoryUse sums each deployment's replicas' memory (one stats sample per container backend).
func (e *Engine) memoryUse(ctx context.Context, bindings map[string]bool) map[string]uint64 {
	out := map[string]uint64{}
	ctx, cancel := context.WithTimeout(ctx, setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	for b := range bindings {
		c, err := e.comps.Container(b)
		if err != nil {
			continue
		}
		lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelManaged: "1"}}))
		if err != nil {
			continue
		}
		dep := map[string]string{}
		for _, w := range lr.Msg.Workloads {
			dep[w.Handle] = w.Spec.GetLabels()[LabelDeployment]
		}
		st, err := c.Stats(ctx, connect.NewRequest(&containerv1.StatsRequest{}))
		if err != nil {
			continue
		}
		if st.Receive() { // one sample
			for _, w := range st.Msg().Stats {
				out[dep[w.Handle]] += w.MemoryBytes
			}
		}
		_ = st.Close()
	}
	return out
}

// orderCandidates sorts by memory.pressure.order, then PR environments, then memory use.
func orderCandidates(cs []pressureCandidate, order []string) []pressureCandidate {
	class := func(c pressureCandidate) int {
		for i, o := range order {
			if (o == "over_limit" && c.overSoft) || o == c.plan.Priority {
				return i
			}
		}
		return -1
	}
	var out []pressureCandidate
	for _, c := range cs {
		if class(c) >= 0 {
			out = append(out, c)
		}
	}
	slices.SortStableFunc(out, func(a, b pressureCandidate) int {
		if ca, cb := class(a), class(b); ca != cb {
			return ca - cb
		}
		if a.preview != b.preview {
			if a.preview {
				return -1
			}
			return 1
		}
		switch {
		case a.use > b.use:
			return -1
		case a.use < b.use:
			return 1
		}
		return 0
	})
	return out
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

// relieve puts the first service in order to sleep, records and notifies it.
func (e *Engine) relieve(ctx context.Context, why string) error {
	ctx = store.WithActor(ctx, "system")
	cs, err := e.pressureCandidates(ctx)
	if err != nil {
		return err
	}
	cs = orderCandidates(cs, pressureOrder(setPressureOrder.Get(e.cfg, config.Instance)))
	if len(cs) == 0 {
		return fmt.Errorf("every running service is critical or outside memory.pressure.order (%s); add a class there or lower a service's memoryPriority", setPressureOrder.Get(e.cfg, config.Instance))
	}
	c := cs[0]
	name := resName(&c.snap)
	reason := c.plan.Priority + " priority"
	if c.overSoft {
		reason = fmt.Sprintf("over its %s memory limit", humanBytes(c.plan.Limit))
	}
	msg := fmt.Sprintf("Stopped %s to protect the host's other services: %s. It was %s, using %s. The next request wakes it; set its memoryPriority higher to keep it running.",
		name, why, reason, humanBytes(c.use))
	// Short: the panel shows all of it. The numbers are in the logs, the activity and the notification.
	if err := e.Sleep(ctx, c.d, "Sleeping: the host ran low on memory. The next request wakes it; a higher memory priority keeps it running"); err != nil {
		return err
	}
	e.logs(c.d.ResourceID, c.d.ID, "system", msg)
	e.log.Warn("memory pressure: put a service to sleep", "deployment", c.d.ID, "service", name, "why", why)
	if err := e.st.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		return tx.Emit(activity.Event(ctx, c.snap.ProjectID, activity.Entry{Kind: "memory.pressure", EnvironmentID: c.d.EnvironmentID, ResourceID: c.d.ResourceID,
			DeploymentID: c.d.ID, ActorID: "system", Text: "Stopped " + name + " to protect the host (memory pressure)", Message: msg}))
	}); err != nil {
		e.log.Warn("recording a memory pressure action", "err", err)
	}
	if PressureNotify != nil {
		PressureNotify(ctx, c.snap.ProjectID, c.d.EnvironmentID, c.d.ResourceID, "Stopped "+name+" to protect the host", msg)
	}
	return nil
}

// Pressured says why the host counts as short of memory now ("" when it does not).
func (e *Engine) Pressured(h HostMemory) string { return e.pressured(h) }

// PressureVictim is a service in the order the pressure policy would put it to sleep.
type PressureVictim struct {
	DeploymentID  string `json:"deploymentId"`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	Name          string `json:"name"`
	Priority      string `json:"priority" enum:"normal,low"`
	MemoryBytes   uint64 `json:"memoryBytes"`
	OverLimit     bool   `json:"overLimit" doc:"Above its soft memory limit (OOM kill threshold on)."`
	Preview       bool   `json:"preview" doc:"In a PR environment."`
}

// PressureOrder lists the services the pressure policy would put to sleep, first first.
func (e *Engine) PressureOrder(ctx context.Context) ([]PressureVictim, error) {
	cs, err := e.pressureCandidates(ctx)
	if err != nil {
		return nil, err
	}
	out := []PressureVictim{}
	for _, c := range orderCandidates(cs, pressureOrder(setPressureOrder.Get(e.cfg, config.Instance))) {
		out = append(out, PressureVictim{DeploymentID: c.d.ID, ProjectID: c.snap.ProjectID, EnvironmentID: c.d.EnvironmentID, ResourceID: c.d.ResourceID,
			Name: resName(&c.snap), Priority: c.plan.Priority, MemoryBytes: c.use, OverLimit: c.overSoft, Preview: c.preview})
	}
	return out, nil
}
