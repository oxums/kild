package docker

import (
	"slices"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Memory policy (P2b). Docker has no memory.high setting, so there is no
// soft limit here (capability memory_soft_limit false, the core sends one
// hard limit). Podman's --cgroup-conf memory.high is not in its Docker-compatible
// API either. Protection and kill priority map to MemoryReservation
// (memory.low on cgroup v2) and OomScoreAdj.
const softLimitReason = "Docker has no memory.high setting, so a service here gets one hard memory limit and no separate kill line. " +
	"Run it on c/container (containerd with crun, cgroup v2) to use the OOM kill threshold"

// swapLimit says whether this engine limits swap. Docker counts it together with
// memory (docs.docker.com/engine/containers/resource_constraints), so it takes
// no swap limit without a memory limit.
func swapLimit(e engineInfo) *containerv1.SwapLimit {
	l := &containerv1.SwapLimit{Ready: e.SwapLimit, Live: e.Engine == "docker", NeedsMemoryLimit: true}
	noMemory := slices.Contains(e.NoLimits, "memory")
	if e.Engine == "podman" && e.CgroupVersion == "2" {
		// Its Docker API says no there and sets the limit all the same (podman, pkg/specgen/generate/validate_linux.go).
		l.Ready = !noMemory
	}
	switch {
	case l.Ready:
	case noMemory:
		l.Reason = "this host limits no memory for " + e.Engine + ", and so no swap either. The result of its Test connection says how to change that"
	default:
		l.Reason = "this Docker host does not limit swap (docker info warns: No swap limit support). Boot it with cgroup_enable=memory swapaccount=1 and restart Docker"
	}
	return l
}

// withSwap is Docker's MemorySwap: memory and swap together, -1 for any amount. The caller has a memory limit.
func withSwap(r *containerv1.Resources) int64 {
	if s := r.GetMemorySwapBytes(); s >= 0 { // unset: none
		return int64(r.GetMemoryBytes()) + s //nolint:gosec // bounded by validation
	}
	return -1
}

// swapNow is withSwap for a container that runs: an update takes no -1 (moby, daemon/update_linux.go), so any amount is
// one no machine has.
func swapNow(r *containerv1.Resources) int64 {
	if s := withSwap(r); s >= 0 {
		return s
	}
	return anySwap
}

const anySwap = 1 << 60

// memoryPolicy sets the reclaim protection and kill priority.
func memoryPolicy(r *containerv1.Resources, hc *hostConfig) {
	if l := int64(r.GetMemoryLowBytes()); l > 0 && (hc.Memory == 0 || l < hc.Memory) { //nolint:gosec // bounded by the core
		hc.MemoryReservation = l
	}
	hc.OomScoreAdj = int(max(-1000, min(1000, r.GetOomScoreAdj())))
}

func validateMemory(r *containerv1.Resources, bad func(p, code, msg string)) {
	if r.GetMemoryHighBytes() > 0 {
		bad("/resources/memoryHighBytes", "unsupported", softLimitReason)
	}
}
