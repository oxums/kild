package deploy

import (
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

// ReservedMemory is the memory one replica of r keeps from reclaim
// (memory.low), as applyMemory sets it: the limit times its priority's
// protect percentage. The capacity planner (core/insight, D214) sums it per
// node. preview: the environment is a PR environment (memory.priority.preview).
func ReservedMemory(cfg *config.Resolver, projectID, envID string, r *domain.Resource, preview bool) uint64 {
	ms := memoryOf(r)
	if ms.MemoryLimit <= 0 {
		return 0
	}
	chain := (&Engine{}).chain(projectID, envID)
	p := ms.MemoryPriority
	if p == "" || p == "auto" {
		p = setPriorityDefault.Get(cfg, chain)
		if preview {
			p = setPriorityPreview.Get(cfg, chain)
		}
	}
	s, ok := setProtect[p]
	if !ok {
		s = setProtect[PriorityNormal]
	}
	return uint64(ms.MemoryLimit) * uint64(s.Get(cfg, config.Instance)) / 100 //nolint:gosec // limit ≥ 0, percentage 0..100
}

// KillLine is the memory one replica of r may reach before it is killed:
// its kill line when the OOM kill threshold is on and valid, else its limit
// (0: none). "Will it fit" counts this line (D214).
func KillLine(cfg *config.Resolver, projectID, envID string, r *domain.Resource) uint64 {
	ms := memoryOf(r)
	limit := uint64(max(0, ms.MemoryLimit))
	if !ms.MemoryKillThreshold || limit == 0 {
		return limit
	}
	at := ms.MemoryKillAt
	if at == "" {
		at = setKillAtDefault.Get(cfg, (&Engine{}).chain(projectID, envID))
	}
	if k, err := ParseKillAt(at, limit); err == nil && k > limit {
		return k
	}
	return limit
}

// IsOOMText says whether a [kild:killed] line or crash message is about
// memory (oomText's two forms). Right-sizing counts such kills (D214).
func IsOOMText(s string) bool {
	return strings.Contains(s, "running out of memory") || strings.Contains(s, "kill line")
}
