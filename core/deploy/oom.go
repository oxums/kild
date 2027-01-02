package deploy

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// OOM kill threshold (docs/17): applying the memory plan to a workload, and
// telling a kill over the kill line apart from running out of a plain limit.

var setCapsTimeout = config.NewDuration("memory.capabilities_timeout", 5*time.Second, memGroup, config.IsAdvanced(),
	config.Desc("Backend capability check", "How long asking the container backend whether it supports a soft memory limit may take before the service starts with a hard limit only."),
	config.UnitOf("ms"), config.Range(500, 60_000))

// applyMemory puts the memory plan on a workload spec (seam in workloadSpec):
// priority, protection, the soft limit and kill line where the backend has
// them, and what its programs are told (memory_runtimes.go).
func (e *Engine) applyMemory(d *domain.Deployment, snap *Snapshot, spec *containerv1.WorkloadSpec) {
	ctx, cancel := context.WithTimeout(context.Background(), setCapsTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	p := e.planMemory(ctx, snap, d.EnvironmentID)
	res := spec.Resources
	res.OomScoreAdj, res.MemoryLowBytes = p.OOMScore, p.LowBytes
	if p.KillAtErr != nil {
		e.logs(d.ResourceID, d.ID, "stderr", "OOM kill threshold not applied: "+p.KillAtErr.Error()+". The memory limit is a hard limit until then")
	}
	if p.KillAt > 0 {
		if ok, why, _ := e.softLimit(ctx, e.instanceFor(spec.WorkloadId, snap.Bindings[KindContainer])); ok {
			res.MemoryHighBytes, res.MemoryBytes, res.MemoryOomGroup = p.Limit, p.KillAt, p.OOMGroup
		} else {
			e.logs(d.ResourceID, d.ID, "stderr", fmt.Sprintf("OOM kill threshold not applied: %s. The service is held to %s as a hard limit", why, hostmem.Size(p.Limit)))
			p.KillAt = 0
		}
	}
	var problem string
	node := ""
	if e.fleet != nil {
		node = e.fleet.Node(spec.WorkloadId)
	}
	if res.MemorySwapBytes, problem = e.startSwap(ctx, node, snap.Bindings[KindContainer], &p); problem != "" {
		e.logs(d.ResourceID, d.ID, "stderr", "Swap setting not applied: "+problem)
	}
	e.tellRuntimes(ctx, d, snap, node, &p, spec)
}

// softLimit asks a container backend whether it holds a soft memory limit, and why not. err: it did not say.
func (e *Engine) softLimit(ctx context.Context, binding string) (ok bool, why string, err error) {
	ctx, cancel := context.WithTimeout(ctx, setCapsTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	c, err := e.comps.Container(binding)
	if err != nil {
		return false, "the container backend is not available (" + err.Error() + ")", err
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil {
		return false, "the container backend did not say whether it supports a soft memory limit (" + connectMsg(err) + ")", err
	}
	caps := res.Msg.GetCapabilities()
	if !caps.GetMemorySoftLimit() {
		return false, firstOf(caps.GetMemorySoftLimitReason(), "this container backend does not support a soft memory limit (capability memorySoftLimit)"), nil
	}
	return true, "", nil
}

// oomText says why a replica was killed for memory: over its kill line
// (OOM kill threshold on) or out of its plain limit.
func oomText(w *containerv1.Workload, limit float64) string {
	if r := w.GetSpec().GetResources(); r.GetMemoryHighBytes() > 0 {
		return fmt.Sprintf("Killed: over the %s kill line (limit %s)", hostmem.Size(r.GetMemoryBytes()), hostmem.Size(r.GetMemoryHighBytes()))
	}
	return fmt.Sprintf("Killed for running out of memory (limit %s)", bytesStr(limit))
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return string(s[0]|0x20) + s[1:]
}
