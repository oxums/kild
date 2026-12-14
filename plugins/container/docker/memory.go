package docker

import containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"

// Memory policy (P2b). Docker has no memory.high setting, so there is no
// soft limit here (capability memory_soft_limit false, the core sends one
// hard limit). Podman's --cgroup-conf memory.high is not in its Docker-compatible
// API either. Protection and kill priority map to MemoryReservation
// (memory.low on cgroup v2) and OomScoreAdj.
const softLimitReason = "Docker has no memory.high setting, so a service here gets one hard memory limit and no separate kill line. " +
	"Run it on c/container (containerd with crun, cgroup v2) to use the OOM kill threshold"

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
