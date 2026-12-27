package build

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// Holder makes the cgroups builds are limited with, which only root may: the
// kild agent (agent.Client), or this process when it is root (LocalHolder).
type Holder interface {
	LimitBuild(ctx context.Context, b cgroup.Build) error
	EndBuild(ctx context.Context, id string) error
}

// LocalHolder is the Holder of a server that runs as root.
type LocalHolder struct {
	Config *config.Resolver
	builds cgroup.Builds
}

// LimitBuild implements Holder.
func (h *LocalHolder) LimitBuild(_ context.Context, b cgroup.Build) error {
	b.Owner = os.Geteuid()
	if err := h.builds.Limit(b, setLimitStop.Get(h.Config, config.Instance)); err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return nil
}

// EndBuild implements Holder.
func (h *LocalHolder) EndBuild(_ context.Context, id string) error {
	return h.builds.End(id, setLimitStop.Get(h.Config, config.Instance))
}

// Limiter holds builds to their limits on this machine.
type Limiter struct {
	Config *config.Resolver
	Holder Holder        // nil: nothing here can
	Memory func() uint64 // of this machine, 0 when that is not known
	Log    *slog.Logger
	Read   func(dir string) (cgroup.Sample, error) // nil: cgroup.Read
	// Install is this Kild's id: two of them on one machine leave each other's
	// builds alone. nil, or "" while it is not known: "kild".
	Install func() string

	mu   sync.Mutex // also while the Holder works: it ends every build that is not in live
	live map[string]*Limited
}

// StopTimeout is how long to wait for a build to be put under its limits, or to be gone.
func (l *Limiter) StopTimeout() time.Duration { return setLimitStop.Get(l.Config, config.Instance) }

// Machine is what this machine has.
func (l *Limiter) Machine() Machine {
	m := Machine{CPUMillis: uint32(runtime.NumCPU() * 1000)} //nolint:gosec // a machine's processors
	if l.Memory != nil {
		m.MemoryBytes = l.Memory()
	}
	return m
}

// Problem is why no build can be held to a limit here, "" when one can.
func (l *Limiter) Problem() string {
	switch {
	case runtime.GOOS != "linux" && l.Holder == nil:
		return "limits need cgroups, which only Linux has. Run Kild on a Linux machine"
	case l.Holder == nil:
		return "limits need cgroups, which only root may make. Kild's server runs as another user, and it has no kild agent to do it (deploy.agent). Install Kild with the installer, which sets the agent up, or check that it runs: kild doctor"
	}
	return ""
}

// Limited is one try of a build with limits. End ends it.
type Limited struct {
	ID string // new for every try, so a builder never replays the try before
	cg string // the id of its cgroup

	l      *Limiter
	limits Limits
	asked  bool  // the Holder, so there may be something to end
	err    error // why it could not be put under its limits

	stop  chan struct{} // ends the sampling
	done  chan struct{}
	began cgroup.Sample
	last  cgroup.Sample
	peak  uint64
}

// Start gives req its limits and a new id.
func (l *Limiter) Start(req *builderv1.BuildRequest, deployment string, limits Limits) *Limited {
	h := &Limited{ID: deployment + "." + domain.NewID("lim"), l: l, limits: limits}
	h.cg = "kild." + h.ID
	if l.Install != nil {
		h.cg = cmp.Or(l.Install(), "kild") + "." + h.ID
	}
	req.BuildId = h.ID
	if req.Resources == nil {
		req.Resources = &builderv1.BuildResources{}
	}
	req.Resources.CpuMillis, req.Resources.MemoryBytes, req.Resources.Cgroup = uint32(limits.CPU.Value), limits.Memory.Value, cgroup.BuildDir(h.cg) //nolint:gosec // bounded by config
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.live == nil {
		l.live = map[string]*Limited{}
	}
	l.live[h.ID] = h
	return h
}

// Hold puts a process of the build id under its limits (builder.v1 Hold).
func (l *Limiter) Hold(ctx context.Context, id string, pid uint32) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.live[id]
	if h == nil || h.stop != nil {
		return nil // no build of ours, or held already
	}
	b := cgroup.Build{ID: h.cg, PID: int(pid), CPUMillis: uint32(h.limits.CPU.Value), MemoryBytes: h.limits.Memory.Value, Pids: uint32(setLimitPids.Get(l.Config, config.Instance))} //nolint:gosec // bounded by config
	for _, x := range l.live {
		b.Live = append(b.Live, x.cg)
	}
	h.asked = true
	limit := l.StopTimeout()
	hctx, cancel := context.WithTimeout(ctx, limit) // all other builds with limits wait meanwhile
	err := l.Holder.LimitBuild(hctx, b)
	cancel()
	if err != nil {
		h.err = err
		if hctx.Err() != nil && ctx.Err() == nil {
			h.err = connect.NewError(connect.CodeUnavailable, fmt.Errorf("the kild agent did not put this build under its limits within %s (builder.limits.stop_timeout), so nothing was built. See what it does: kild doctor", limit))
		}
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			h.err = h.limits.Refuse(message(err))
		}
		return h.err
	}
	h.stop, h.done = make(chan struct{}), make(chan struct{})
	h.sample()
	h.began = h.last
	go func() {
		defer close(h.done)
		t := time.NewTicker(setLimitSample.Get(l.Config, config.Instance))
		defer t.Stop()
		for {
			select {
			case <-t.C:
				h.sample()
			case <-h.stop:
				h.sample()
				return
			}
		}
	}()
	return nil
}

func (h *Limited) sample() {
	read := h.l.Read
	if read == nil {
		read = cgroup.Read
	}
	if s, err := read(cgroup.BuildDir(h.cg)); err == nil {
		h.last, h.peak = s, max(h.peak, s.MemoryBytes)
	}
}

// End ends what is left of the build. It returns the last line for its log,
// "" when nothing is known, and err with why it failed when that was a limit.
func (h *Limited) End(ctx context.Context, err error) (used string, _ error) {
	h.l.mu.Lock()
	held, asked := h.stop != nil, h.asked
	h.l.mu.Unlock()
	if held {
		close(h.stop)
		<-h.done
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.l.StopTimeout())
	defer cancel()
	if asked {
		if eerr := h.l.Holder.EndBuild(ctx, h.cg); eerr != nil {
			h.l.Log.Warn("what is left of a build with limits could not be ended; it is tried again before the next one", "build", h.ID, "err", eerr)
		}
	}
	h.l.mu.Lock()
	delete(h.l.live, h.ID)
	h.l.mu.Unlock()
	if h.err != nil { // the builder only knows that it waited
		return "", h.err
	}
	if !held {
		return "", err
	}
	if h.last.OOMKills > 0 {
		why := machineFull
		if h.limits.Memory.Value > 0 && h.last.OOMs > 0 {
			why, h.peak = h.limits.OutOfMemory(h.l.Config, h.l.Machine().MemoryBytes), h.limits.Memory.Value // it had all of it, for less than a sample
		}
		if err == nil {
			return strings.TrimPrefix(h.used()+". Warning: the build went on, but one of its processes was ended. "+why, ". "), nil
		}
		return h.used(), connect.NewError(connect.CodeAborted, errors.New(strings.TrimRight(message(err), ". ")+". "+why)) // not Unavailable: trying again ends the same way
	}
	return h.used(), err
}

func (h *Limited) used() string {
	if h.peak == 0 {
		return ""
	}
	of := func(l Limit, text func(uint64) string) string {
		if l.Value == 0 {
			return ""
		}
		return " of " + text(l.Value)
	}
	s := "The build used at most " + size(h.peak) + of(h.limits.Memory, size) + " of memory"
	if d := h.last.Time.Sub(h.began.Time); d > 0 && h.last.CPUUsageUsec > h.began.CPUUsageUsec {
		avg := uint64(cgroup.Rates(h.began, h.last).CPU * 1000)
		s += fmt.Sprintf(", and %s on average", cpus(avg/10*10)+of(h.limits.CPU, func(v uint64) string { return fmt.Sprintf("%g", float64(v)/1000) }))
	}
	return s
}
