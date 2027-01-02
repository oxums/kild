package fake

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/gpu"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

// Made-up GPUs (the setting gpus), given out as c/container gives real ones
// (core/gpu): each to one workload, from its start until it has ended, and a
// start that finds none free fails with core/gpu's own words. What is missing
// here is all that needs a machine: drivers, device files and claims.
// The hint fake/gpuIdle=true has a workload do nothing with its card.

// devices are the cards of the settings: "nvidia/GeForce RTX 4090/24", and what is wrong with one as a fourth part.
func (b *backend) devices() (out []gpu.Device) {
	c := b.cfg.Get()
	for i, text := range c.GPUs {
		f := strings.SplitN(text, "/", 4)
		if len(f) < 3 {
			continue // the schema does not let it through
		}
		gib, _ := strconv.ParseUint(f[2], 10, 64)
		d := gpu.Device{Vendor: f[0], UUID: fmt.Sprintf("GPU-%s-%d", c.NodeName, i), Model: f[1], Memory: gib << 30, Driver: "fake"}
		if len(f) > 3 {
			d.Reason = f[3]
		}
		out = append(out, d)
	}
	return out
}

func gpuID(d gpu.Device) string { return d.Vendor + ".com/gpu=" + d.UUID }

func (b *backend) gpuSupport() *containerv1.GpuSupport {
	all := b.devices()
	if len(all) == 0 {
		return nil
	}
	s := &containerv1.GpuSupport{Reason: "every made-up GPU of this node is broken"}
	for _, d := range all {
		if d.Reason == "" && !slices.Contains(s.Vendors, d.Vendor) {
			s.Ready, s.Reason, s.Vendors = true, "", append(s.Vendors, d.Vendor)
		}
	}
	return s
}

// holders says which workload has each card. Callers hold b.mu.
func (b *backend) holders(now time.Time, without *workload) map[string]string {
	out := map[string]string{}
	for _, w := range b.workloads {
		if st, _ := w.state(now); w == without || st == containerv1.WorkloadState_WORKLOAD_STATE_EXITED || st == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
			continue
		}
		for _, id := range w.GPUs {
			out[id] = w.WorkloadID
		}
	}
	return out
}

func (b *backend) listGPUs(now time.Time) (out []*containerv1.Gpu) {
	b.mu.Lock()
	defer b.mu.Unlock()
	has := b.holders(now, nil)
	for _, d := range b.devices() {
		out = append(out, &containerv1.Gpu{Id: gpuID(d), Uuid: d.UUID, Vendor: d.Vendor, Model: d.Model, MemoryBytes: d.Memory, Driver: d.Driver,
			Holder: has[d.UUID], Healthy: d.Reason == "", Reason: d.Reason, ByName: d.ByName()})
	}
	return out
}

// takeGPU gives w the cards its spec asks for, or has it fail with the reason. Callers hold b.mu.
func (b *backend) takeGPU(w *workload, spec *containerv1.WorkloadSpec, now time.Time) {
	w.GPUs = nil
	r := gpu.RequestOf(spec.GetResources())
	if r.Count == 0 {
		return
	}
	held := map[string]bool{}
	for id := range b.holders(now, w) {
		held[id] = true
	}
	got, err := gpu.Choose(b.devices(), held, r)
	if err != nil {
		w.Broken = err.Error()
		return
	}
	for _, d := range got {
		w.GPUs = append(w.GPUs, d.UUID)
	}
}

// check is validate with what the settings say about GPUs.
func (b *backend) check(spec *containerv1.WorkloadSpec) *componentv1.Diagnostics {
	d := validate(spec, b.cfg.Get().MaxMounts)
	if spec.GetResources().GetGpus() > 0 && len(b.cfg.Get().GPUs) == 0 {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/resources/gpus", Code: "unsupported", Message: "fake nodes have no GPUs, unless the setting gpus makes some up"})
	}
	return d
}

// gpuStats are made-up numbers of the cards w has. Callers hold b.mu.
func (b *backend) gpuStats(w *workload, now time.Time) (out []*containerv1.GpuStats) {
	for i, d := range b.devices() {
		if !slices.Contains(w.GPUs, d.UUID) {
			continue
		}
		s := w.seed() ^ uint64(i+1)<<20 //nolint:gosec // a small index
		load := sim.Bursty(s, now, 50*time.Second)
		if w.hint("gpuIdle") == "true" {
			load = 0
		}
		out = append(out, &containerv1.GpuStats{Id: gpuID(d), Percent: float32(100 * load), MemoryTotalBytes: d.Memory,
			MemoryBytes: uint64(float64(d.Memory) * (0.1 + 0.6*load)), Temperature: float32(38 + 40*load)})
	}
	return out
}
