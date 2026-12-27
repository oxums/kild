package build

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

const gib = 1 << 30

var (
	inProject = config.Ref{Scope: config.ScopeProject, ID: "prj_a"}
	projChain = config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: "wrk_a"}, inProject, {Scope: config.ScopeEnvironment, ID: "env_a"}}
)

type at struct {
	ref   config.Ref
	key   string
	value any
}

func limitsConfig(t *testing.T, set ...at) *config.Resolver {
	t.Helper()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for _, s := range set {
		if err := cfg.Set(s.ref, s.key, s.value, "test"); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func TestLimitsFor(t *testing.T) {
	server, workspace, env := config.Ref{Scope: config.ScopeInstance}, projChain[1], projChain[3]
	machine := Machine{CPUMillis: 8000, MemoryBytes: 16 * gib}
	for name, c := range map[string]struct {
		set         []at
		m           Machine
		vm          bool
		cpu, memory uint64
		cpuKey      string
		memoryKey   string
		notes       []string
	}{
		"nothing set":           {m: machine},
		"the server's":          {set: []at{{server, setLimitCPU.Key, 2}, {server, setLimitMemory.Key, 4 * gib}}, m: machine, cpu: 2000, memory: 4 * gib, cpuKey: setLimitCPU.Key, memoryKey: setLimitMemory.Key},
		"the project's instead": {set: []at{{server, setLimitMemory.Key, 4 * gib}, {workspace, setLimitMemory.Key, 5 * gib}, {inProject, setLimitMemory.Key, 6 * gib}}, m: machine, memory: 6 * gib, memoryKey: setLimitMemory.Key},
		"the environment's":     {set: []at{{inProject, setLimitMemory.Key, 6 * gib}, {env, setLimitMemory.Key, 1 * gib}}, m: machine, memory: 1 * gib, memoryKey: setLimitMemory.Key},
		"a project without one": {set: []at{{server, setLimitMemory.Key, 4 * gib}, {inProject, setLimitMemory.Key, 0}}, m: machine},
		"over the upper bound": {set: []at{{server, setLimitMaxMemory.Key, 4 * gib}, {inProject, setLimitMemory.Key, 8 * gib}}, m: machine, memory: 4 * gib, memoryKey: setLimitMaxMemory.Key,
			notes: []string{"builder.limits.memory asks for 8 GiB, and this server gives a build 4 GiB at most (builder.limits.max_memory)"}},
		"no limit under a bound": {set: []at{{server, setLimitMaxCPU.Key, 3}, {inProject, setLimitCPU.Key, 0}}, m: machine, cpu: 3000, cpuKey: setLimitMaxCPU.Key},
		"more than the machine": {set: []at{{inProject, setLimitMemory.Key, 64 * gib}, {inProject, setLimitCPU.Key, 32}}, m: machine, cpu: 8000, memory: 16 * gib, cpuKey: setLimitCPU.Key, memoryKey: setLimitMemory.Key,
			notes: []string{"this machine has 8 vCPUs", "builder.limits.memory is 64 GiB, and this machine has 16 GiB"}},
		"a machine nobody knows": {set: []at{{inProject, setLimitMemory.Key, 64 * gib}}, memory: 64 * gib, memoryKey: setLimitMemory.Key},
		"too little to work": {set: []at{{inProject, setLimitMemory.Key, 1 << 20}, {inProject, setLimitCPU.Key, 0.01}}, m: machine, cpu: 250, memory: 512 << 20, cpuKey: setLimitCPU.Key, memoryKey: setLimitMemory.Key,
			notes: []string{"0.01 vCPUs", "does not work with less than 512 MiB"}},
		"a microVM without one":     {m: machine, vm: true, cpu: 2000, memory: 4 * gib, cpuKey: setCPU.Key, memoryKey: setMemory.Key},
		"a microVM with one":        {set: []at{{server, setLimitMemory.Key, 2 * gib}, {inProject, setMemory.Key, 8 * gib}}, m: machine, vm: true, cpu: 2000, memory: 2 * gib, cpuKey: setCPU.Key, memoryKey: setLimitMemory.Key},
		"a microVM over the bound":  {set: []at{{server, setLimitMaxMemory.Key, 2 * gib}, {inProject, setMemory.Key, 8 * gib}}, m: machine, vm: true, cpu: 2000, memory: 2 * gib, cpuKey: setCPU.Key, memoryKey: setLimitMaxMemory.Key, notes: []string{"builder.microvm.memory asks for 8 GiB"}},
		"a microVM's own CPU stays": {set: []at{{inProject, setCPU.Key, 12}}, m: machine, vm: true, cpu: 12000, memory: 4 * gib, cpuKey: setCPU.Key, memoryKey: setMemory.Key},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := LimitsFor(limitsConfig(t, c.set...), projChain, c.m, c.vm)
			if err != nil {
				t.Fatal(err)
			}
			if l.CPU.Value != c.cpu || l.Memory.Value != c.memory || l.CPU.Key != c.cpuKey || l.Memory.Key != c.memoryKey {
				t.Errorf("%+v, want %d (%s) and %d (%s)", l, c.cpu, c.cpuKey, c.memory, c.memoryKey)
			}
			if len(l.Notes) != len(c.notes) {
				t.Errorf("notes %q, want %q", l.Notes, c.notes)
			}
			for _, w := range c.notes {
				if !strings.Contains(strings.Join(l.Notes, "\n"), w) {
					t.Errorf("notes %q do not say %q", l.Notes, w)
				}
			}
			if l.Any() != (c.cpu+c.memory > 0) {
				t.Error("Any is wrong")
			}
		})
	}
}

// A server's bound that cannot be read is not the same as none.
func TestLimitsRefuseBadServerValues(t *testing.T) {
	t.Run("a unit in the environment", func(t *testing.T) {
		t.Setenv("KILD_BUILDER_LIMITS_MAX_MEMORY", "8GB")
		if _, err := LimitsFor(config.NewResolver(nil, nil), projChain, Machine{}, false); err == nil || !strings.Contains(err.Error(), `KILD_BUILDER_LIMITS_MAX_MEMORY is "8GB"`) {
			t.Error(err)
		}
	})
	_, err := LimitsFor(config.NewResolver(nil, map[string]any{setLimitMaxMemory.Key: "8 GB"}), projChain, Machine{}, false)
	if err == nil || !strings.Contains(err.Error(), "builder.limits.max_memory") || !strings.Contains(err.Error(), "nothing was built") {
		t.Fatal(err)
	}
}

func TestOutOfMemoryTexts(t *testing.T) {
	server := config.Ref{Scope: config.ScopeInstance}
	for name, c := range map[string]struct {
		set     []at
		machine uint64
		want    []string
	}{
		"the project's":   {[]at{{inProject, setLimitMemory.Key, 1 * gib}}, 16 * gib, []string{"It may have 1 GiB (builder.limits.memory, set for the project prj_a)", "to 2 GiB with kild config set builder.limits.memory 2147483648 --scope project --id prj_a"}},
		"up to the bound": {[]at{{inProject, setLimitMemory.Key, 3 * gib}, {server, setLimitMaxMemory.Key, 4 * gib}}, 16 * gib, []string{"to 4 GiB with"}},
		"at the bound":    {[]at{{inProject, setLimitMemory.Key, 4 * gib}, {server, setLimitMaxMemory.Key, 4 * gib}}, 16 * gib, []string{"the most this server gives a build (builder.limits.max_memory)", "administrator"}},
		"the bound's own": {[]at{{server, setLimitMaxMemory.Key, 4 * gib}}, 16 * gib, []string{"It may have 4 GiB (builder.limits.max_memory)", "kild config set builder.limits.max_memory 8589934592"}},
		"all there is":    {[]at{{inProject, setLimitMemory.Key, 2 * gib}}, 2 * gib, []string{"That is all this machine has"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := limitsConfig(t, c.set...)
			l, err := LimitsFor(cfg, projChain, Machine{MemoryBytes: c.machine}, false)
			if err != nil {
				t.Fatal(err)
			}
			got := l.OutOfMemory(cfg, c.machine)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("%q does not say %q", got, w)
				}
			}
		})
	}
}

// What instance.yaml or the environment sets, no command changes.
func TestLockedLimits(t *testing.T) {
	l, err := LimitsFor(config.NewResolver(config.NewMemStore(), map[string]any{setLimitMemory.Key: 1 * gib}), projChain, Machine{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := l.Refuse("x").Error(); !strings.Contains(got, "builder.limits.memory: 0 in instance.yaml and a restart of kild") || strings.Contains(got, "config set") {
		t.Error(got)
	}
	t.Setenv("KILD_BUILDER_LIMITS_CPU", "2")
	cfg := limitsConfig(t, at{inProject, setLimitMemory.Key, 1 * gib}, at{config.Ref{Scope: config.ScopeInstance}, setLimitMaxMemory.Key, 4 * gib})
	if l, err = LimitsFor(cfg, projChain, Machine{}, false); err != nil {
		t.Fatal(err)
	}
	// All of them: without the project's own limit the server's bound would count.
	for _, want := range []string{"the environment variable KILD_BUILDER_LIMITS_CPU=0", "builder.limits.memory 0 --scope project --id prj_a", "builder.limits.max_memory 0"} {
		if got := l.Refuse("x").Error(); !strings.Contains(got, want) {
			t.Errorf("%q does not say %q", got, want)
		}
	}
}

type fakeHolder struct {
	mu    sync.Mutex
	held  []cgroup.Build
	ended []string
	err   error
	hangs bool
}

func (h *fakeHolder) LimitBuild(ctx context.Context, b cgroup.Build) error {
	if h.hangs {
		<-ctx.Done()
		return ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = append(h.held, b)
	return h.err
}

func (h *fakeHolder) EndBuild(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = append(h.ended, id)
	return nil
}

func TestLimiter(t *testing.T) {
	cfg := limitsConfig(t, at{inProject, setLimitMemory.Key, 1 * gib}, at{inProject, setLimitCPU.Key, 2})
	limits, err := LimitsFor(cfg, projChain, Machine{}, false)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	sample := cgroup.Sample{Time: start, MemoryBytes: 300 << 20}
	var mu sync.Mutex
	begin := func(h *fakeHolder) (*Limiter, *Limited, *builderv1.BuildRequest) {
		l := &Limiter{Config: cfg, Holder: h, Memory: func() uint64 { return 16 * gib }, Log: slog.New(slog.DiscardHandler), Read: func(string) (cgroup.Sample, error) {
			mu.Lock()
			defer mu.Unlock()
			return sample, nil
		}}
		req := &builderv1.BuildRequest{BuildId: "dep_1"}
		return l, l.Start(req, "dep_1", limits), req
	}
	failed := connect.NewError(connect.CodeUnavailable, errors.New("exit code: 137"))

	h := &fakeHolder{}
	l, b, req := begin(h)
	other := l.Start(&builderv1.BuildRequest{}, "dep_2", limits)
	if r := req.Resources; !strings.HasPrefix(req.BuildId, "dep_1.") || r.CpuMillis != 2000 || r.MemoryBytes != 1*gib || r.Cgroup != "/kild-builds/kild."+req.BuildId {
		t.Fatalf("the builder is asked for %v", req)
	}
	for range 2 { // a second one is the same build again
		if err := l.Hold(t.Context(), req.BuildId, 42); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.held) != 1 || h.held[0].PID != 42 || h.held[0].CPUMillis != 2000 || h.held[0].MemoryBytes != 1*gib || h.held[0].Pids != 16384 || h.held[0].ID != "kild."+req.BuildId || len(h.held[0].Live) != 2 {
		t.Fatalf("asked for %+v", h.held)
	}
	mu.Lock()
	sample = cgroup.Sample{Time: start.Add(10 * time.Second), MemoryBytes: 700 << 20, CPUUsageUsec: 15_000_000}
	mu.Unlock()
	used, err := b.End(t.Context(), nil)
	if err != nil || used != "The build used at most 700 MiB of 1 GiB of memory, and 1.5 vCPUs of 2 on average" {
		t.Errorf("%q %v", used, err)
	}
	if len(h.ended) != 1 || h.ended[0] != "kild."+req.BuildId {
		t.Errorf("ended %v", h.ended)
	}
	if _, err := other.End(t.Context(), nil); err != nil || len(h.ended) != 1 {
		t.Errorf("one that was never held: %v %v", err, h.ended)
	}
	if err := l.Hold(t.Context(), req.BuildId, 42); err != nil || len(h.held) != 1 {
		t.Error("a build that ended was put under limits again")
	}

	// Killed for its memory: the error says so and is not tried again.
	h = &fakeHolder{}
	l, b, req = begin(h)
	_ = l.Hold(t.Context(), req.BuildId, 42)
	mu.Lock()
	sample.OOMKills, sample.OOMs = 1, 1
	mu.Unlock()
	if _, err = b.End(t.Context(), failed); connect.CodeOf(err) != connect.CodeAborted || !strings.Contains(err.Error(), "exit code: 137. The build ran out of memory") {
		t.Errorf("out of memory: %v", err)
	}

	// It lost a process and went on: the log warns, as something may be missing in the image.
	h = &fakeHolder{}
	l, b, req = begin(h)
	_ = l.Hold(t.Context(), req.BuildId, 42)
	if used, err = b.End(t.Context(), nil); err != nil || !strings.Contains(used, "Warning: the build went on") || !strings.Contains(used, "ran out of memory") {
		t.Errorf("%q %v", used, err)
	}

	// The whole machine was full: more for this build is no way out.
	mu.Lock()
	sample.OOMs = 0
	mu.Unlock()
	h = &fakeHolder{}
	l, b, req = begin(h)
	_ = l.Hold(t.Context(), req.BuildId, 42)
	if _, err = b.End(t.Context(), failed); connect.CodeOf(err) != connect.CodeAborted || !strings.Contains(err.Error(), "This machine ran out of memory") || strings.Contains(err.Error(), "Raise it") {
		t.Errorf("a full machine: %v", err)
	}

	// An agent that hangs keeps no build waiting for ever.
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, setLimitStop.Key, 1000, "test"); err != nil {
		t.Fatal(err)
	}
	l, _, req = begin(&fakeHolder{hangs: true})
	if err := l.Hold(t.Context(), req.BuildId, 42); connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "under its limits within 1s (builder.limits.stop_timeout)") {
		t.Errorf("an agent that hangs: %v", err)
	}

	// Nobody could put it under its limits: that is the reason, and not that the builder waited.
	for code, want := range map[connect.Code]string{connect.CodeFailedPrecondition: "nothing here can hold it to that", connect.CodeUnavailable: "agent"} {
		h = &fakeHolder{err: connect.NewError(code, errors.New("the agent said no"))}
		l, b, req = begin(h)
		if err := l.Hold(t.Context(), req.BuildId, 42); err == nil {
			t.Error("the build would go on without its limits")
		}
		if _, err = b.End(t.Context(), failed); connect.CodeOf(err) != code || !strings.Contains(err.Error(), want) || len(h.ended) != 1 {
			t.Errorf("%v: %v, ended %v", code, err, h.ended)
		}
	}
}
