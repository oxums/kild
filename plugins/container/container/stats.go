package container

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"

	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

type statSample struct {
	cg  cgroup.Sample
	net cgroup.NetCounters
}

// sampleOne reads a running workload's cgroup and network counters.
func (b *backend) sampleOne(ctx context.Context, c containerd.Container) (*containerv1.WorkloadStats, statSample, bool) {
	t, err := c.Task(ctx, nil)
	if err != nil {
		return nil, statSample{}, false
	}
	st, err := t.Status(ctx)
	if err != nil || st.Status != containerd.Running && st.Status != containerd.Paused { // a paused one keeps its memory
		return nil, statSample{}, false
	}
	spec, err := c.Spec(ctx)
	if err == nil && spec.Linux == nil {
		err = errors.New("its OCI spec has no linux section, so it names no cgroup")
	}
	if err != nil {
		b.statFailed(c.ID(), "reading its spec", "", err)
		return nil, statSample{}, false
	}
	cg, err := cgroup.Read(spec.Linux.CgroupsPath)
	if err != nil {
		b.statFailed(c.ID(), "reading its cgroup", spec.Linux.CgroupsPath, err)
		return nil, statSample{}, false
	}
	s := &containerv1.WorkloadStats{Handle: c.ID(), MemoryBytes: cg.MemoryBytes, MemoryLimitBytes: cg.MemoryLimitBytes,
		Pids: uint32(cg.Pids), OomKills: cg.OOMKills, CpuThrottledUs: cg.CPUThrottledUsec, //nolint:gosec // pid counts fit
		MemoryHighBytes: cg.MemoryHighBytes, MemoryHighEvents: cg.MemoryHighEvents, MemoryPressure: cg.MemoryPressure,
		SwapBytes: cg.SwapBytes, MemoryAnonBytes: &cg.AnonBytes, MemoryFileBytes: cg.FileBytes, Refaults: cg.RefaultBytes}
	if b.fl.VM != nil { // the host's cgroup knows a VM's time and I/O, the guest what its workload does with the memory
		rx, tx, err := b.fl.VM.Stats(ctx, c.ID(), t.Pid(), s)
		if err != nil {
			b.statFailed(c.ID(), "asking its VM", spec.Linux.CgroupsPath, err)
			return nil, statSample{}, false
		}
		return s, statSample{cg: cg, net: cgroup.NetCounters{RxBytes: rx, TxBytes: tx}}, true
	}
	if info, err := c.Info(ctx, containerd.WithoutRefreshedMetadata); err == nil && info.Labels[gpu.Label] != "" {
		s.Gpus = b.gpus().Use(ctx, c.ID(), gpu.Labelled(info.Labels[gpu.Label]))
	}
	net, _ := cgroup.NetDev(int(t.Pid()))
	return s, statSample{cg: cg, net: net}, true
}

// statFailed warns once per workload and distinct error that a running
// workload reports no stats (every stats stream samples each interval).
func (b *backend) statFailed(handle, step, cgroupPath string, err error) {
	if prev, ok := b.statErrs.Swap(handle, err.Error()); ok && prev == err.Error() {
		return
	}
	b.env.Logger.Warn("a running workload reports no CPU, memory or I/O stats: "+step+" failed. "+
		"Check its cgroup exists (ls /sys/fs/cgroup<cgroup>; with the systemd cgroup driver it is a slice name), and the backend's runtime log",
		"handle", handle, "cgroup", cgroupPath, "err", err)
}

func (b *backend) Stats(ctx context.Context, req *connect.Request[containerv1.StatsRequest], stream *connect.ServerStream[containerv1.StatsResponse]) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, h := range req.Msg.Handles {
		want[h] = true
	}
	prev := map[string]statSample{} // per stream, so two streams never skew each other's rates
	sample := func() *containerv1.StatsResponse {
		out := &containerv1.StatsResponse{TimeMs: time.Now().UnixMilli()}
		cs, err := cl.Containers(ctx, b.managedFilter())
		if err != nil {
			return out
		}
		seen := map[string]bool{}
		b.statErrs.Range(func(h, _ any) bool { // forget warnings about deleted workloads
			if !slices.ContainsFunc(cs, func(c containerd.Container) bool { return c.ID() == h }) {
				b.statErrs.Delete(h)
			}
			return true
		})
		type one struct {
			s   *containerv1.WorkloadStats
			cur statSample
			ok  bool
		}
		all := make([]one, len(cs))
		var wg sync.WaitGroup
		for i, c := range cs {
			if len(want) > 0 && !want[c.ID()] {
				continue
			}
			read := func() { all[i].s, all[i].cur, all[i].ok = b.sampleOne(ctx, c) }
			if b.fl.VM == nil {
				read()
				continue
			}
			wg.Go(read) // a VM that does not answer holds up nobody else's numbers
		}
		wg.Wait()
		for i, c := range cs {
			s, cur, ok := all[i].s, all[i].cur, all[i].ok
			if !ok {
				continue
			}
			seen[c.ID()] = true
			if p, had := prev[c.ID()]; had {
				r := cgroup.Rates(p.cg, cur.cg)
				s.Cpu, s.IoReadBps, s.IoWriteBps = r.CPU, r.IOReadBps, r.IOWriteBps
				if dt := cur.cg.Time.Sub(p.cg.Time).Seconds(); dt > 0 {
					s.NetRxBps = rate(p.net.RxBytes, cur.net.RxBytes, dt)
					s.NetTxBps = rate(p.net.TxBytes, cur.net.TxBytes, dt)
				}
			}
			prev[c.ID()] = cur
			out.Stats = append(out.Stats, s)
		}
		for h := range prev {
			if !seen[h] {
				delete(prev, h)
			}
		}
		return out
	}
	if req.Msg.IntervalMs == 0 {
		// One sample: measure twice a short moment apart so CPU and IO rates are real.
		sample()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(max(50, b.cfg.Get().MinStatsMs)) * time.Millisecond):
		}
		return stream.Send(sample())
	}
	interval := time.Duration(max(int(req.Msg.IntervalMs), b.cfg.Get().MinStatsMs)) * time.Millisecond
	if err := stream.Send(sample()); err != nil {
		return err
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.ctx.Done():
			return nil
		case <-t.C:
			if err := stream.Send(sample()); err != nil {
				return err
			}
		}
	}
}

func rate(a, b uint64, dt float64) uint64 {
	if b < a {
		return 0
	}
	return uint64(float64(b-a) / dt)
}

// cgroupPathFor is where a workload's cgroup lives under the configured parent.
func cgroupPathFor(parent, handle string) string {
	return path.Join("/", strings.Trim(parent, "/"), handle)
}
