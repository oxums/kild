package deploy_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

type noCgroups struct {
	mu   sync.Mutex
	held []cgroup.Build
	errs []error // of the first ones
}

func (h *noCgroups) LimitBuild(_ context.Context, b cgroup.Build) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = append(h.held, b)
	if len(h.errs) > 0 {
		err := h.errs[0]
		h.errs = h.errs[1:]
		return err
	}
	return nil
}
func (h *noCgroups) EndBuild(context.Context, string) error { return nil }

// TestBuildLimits: what a project may use reaches the builder, and where that
// cannot be held nothing is built and the message says the way out.
func TestBuildLimits(t *testing.T) {
	w := newWorld(t)
	holder := &noCgroups{}
	var mu sync.Mutex
	var log []string
	w.runner = jobs.New(w.st, w.cfg)
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: w.spy, Version: "test", Logger: slog.New(slog.DiscardHandler),
		Logs: func(_, _, _ string, lines ...string) {
			mu.Lock()
			defer mu.Unlock()
			log = append(log, lines...)
		},
		Limiter: &build.Limiter{Config: w.cfg, Holder: holder, Log: slog.New(slog.DiscardHandler), Memory: func() uint64 { return 16 << 30 },
			Read: func(string) (cgroup.Sample, error) { return cgroup.Sample{Time: time.Now(), MemoryBytes: 1 << 30}, nil }}})
	w.runner.Start(w.ctx)
	w.eng.Start(w.ctx)
	must(t, w.st.CreateComponentInstance(w.ctx, &domain.ComponentInstance{ID: w.inst["b"], Kind: "b", Component: "b/fake", Name: "b", Enabled: true}))
	says := func(want string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(strings.Join(log, "\n"), want) {
			t.Errorf("the build's log does not say %q:\n%s", want, strings.Join(log, "\n"))
		}
	}
	can := func(c *builderv1.Capabilities) {
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		w.spy.limits = c
	}

	// Nobody set a limit: the request is what it was before there were any.
	d := w.waitState(w.deploy("as before").ID, domain.DeployActive, 10*time.Second)
	if r := w.spy.lastBuild(t); r.BuildId != d.ID || r.Resources.GetMemoryBytes() != 0 || r.Resources.GetCpuMillis() != 0 || r.Resources.GetCgroup() != "" {
		t.Fatalf("a build without a limit asks for %v (id %s)", r.Resources, r.BuildId)
	}

	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: w.proj.ID}, "builder.limits.memory", 2<<30, "test"))
	w.set("builder.limits.cpu", 1.5)
	fails := func(name string, want ...string) {
		t.Helper()
		w.spy.mu.Lock()
		before := len(w.spy.builds)
		w.spy.mu.Unlock()
		d := w.waitState(w.deploy(name).ID, domain.DeployFailed, 10*time.Second)
		for _, s := range append(want, "so nothing was built", "kild config set builder.limits.memory 0 --scope project --id "+w.proj.ID) {
			if !strings.Contains(d.Message, s) {
				t.Errorf("%s: %q does not say %q", name, d.Message, s)
			}
		}
		if w.spy.mu.Lock(); len(w.spy.builds) != before {
			t.Errorf("%s: it was built without its limits", name)
		}
		w.spy.mu.Unlock()
	}
	fails("a builder that knows none", "b/fake knows no limits")
	can(&builderv1.Capabilities{LimitsProblem: "this builder uses the BuildKit at tcp://x (buildkitAddress)"})
	fails("a BuildKit of somebody else", "2 GiB of memory", "buildkitAddress")

	can(&builderv1.Capabilities{Limits: true})
	w.spy.onBuild = func(r *builderv1.BuildRequest) {
		if err := w.eng.Hold(w.ctx, r, &builderv1.Hold{Pid: 4242}); err != nil {
			t.Error(err)
		}
	}
	d = w.waitState(w.deploy("limited").ID, domain.DeployActive, 10*time.Second)
	r := w.spy.lastBuild(t)
	if r.Resources.MemoryBytes != 2<<30 || r.Resources.CpuMillis != 1500 || !strings.HasPrefix(r.BuildId, d.ID+".") || r.Resources.Cgroup != cgroup.BuildDir("kild."+r.BuildId) {
		t.Errorf("the builder is asked for %v (id %s)", r.Resources, r.BuildId)
	}
	if len(holder.held) != 1 || holder.held[0].PID != 4242 || holder.held[0].MemoryBytes != 2<<30 || holder.held[0].CPUMillis != 1500 {
		t.Errorf("held %+v", holder.held)
	}
	says("This build may use at most 1.5 vCPUs (builder.limits.cpu) and 2 GiB of memory (builder.limits.memory, set for the project " + w.proj.ID + ")")
	says("The build used at most 1 GiB of 2 GiB of memory")

	// The agent restarts, and somebody raises the limit meanwhile: the next try has the new one.
	holder.errs = []error{connect.NewError(connect.CodeUnavailable, errors.New("the kild agent restarts"))}
	first := ""
	w.spy.onBuild = func(r *builderv1.BuildRequest) {
		err := w.eng.Hold(w.ctx, r, &builderv1.Hold{Pid: 4243})
		if first == "" {
			first = r.BuildId
			if err == nil {
				t.Error("the first try was held")
			}
			w.set("builder.limits.cpu", 3)
		}
	}
	w.waitState(w.deploy("tried again").ID, domain.DeployActive, 10*time.Second)
	if r := w.spy.lastBuild(t); r.BuildId == first || r.Resources.CpuMillis != 3000 || r.Resources.MemoryBytes != 2<<30 {
		t.Errorf("the next try asks for %v (id %s, first %s)", r.Resources, r.BuildId, first)
	}
	w.set("builder.limits.cpu", 1.5)

	// Kild's own toolchains take the server's limits, not a project's.
	w.spy.onBuild = nil
	if _, err := w.eng.BuildFiles(w.ctx, deploy.FilesBuild{ID: "wtc_1", Dockerfile: "FROM scratch", Repo: "kild/x", Tag: "y"}, func(*builderv1.BuildResponse) {}); err != nil {
		t.Fatal(err)
	}
	if r := w.spy.lastBuild(t); r.Resources.CpuMillis != 1500 || r.Resources.MemoryBytes != 0 {
		t.Errorf("a toolchain is asked for %v", r.Resources)
	}
}

type onForge struct{ *spy }

func (s onForge) List() []component.Snapshot {
	all := s.spy.List()
	for i := range all {
		if all[i].Component == "b/fake" {
			all[i].Component = "b/gh"
		}
	}
	return all
}

// TestBuildLimitsElsewhere: a builder on a forge's machines is not limited, and says so.
func TestBuildLimitsElsewhere(t *testing.T) {
	w := newWorld(t)
	w.set("builder.limits.memory", 1<<30)
	must(t, w.st.CreateComponentInstance(w.ctx, &domain.ComponentInstance{ID: w.inst["b"], Kind: "b", Component: "b/fake", Name: "b", Enabled: true}))
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: jobs.New(w.st, w.cfg), Components: onForge{w.spy}, Version: "test", Logger: slog.New(slog.DiscardHandler)})
	var log []string
	_, err := w.eng.BuildFiles(w.ctx, deploy.FilesBuild{ID: "wtc_1", Dockerfile: "FROM scratch", Repo: "kild/x", Tag: "y"}, func(r *builderv1.BuildResponse) { log = append(log, r.GetLog().GetText()) })
	if err != nil {
		t.Fatal(err)
	}
	if r := w.spy.lastBuild(t); r.Resources.MemoryBytes != 0 || r.Resources.Cgroup != "" {
		t.Errorf("asked for %v", r.Resources)
	}
	if !strings.Contains(strings.Join(log, "\n"), "builder.limits.* does not count for this build. It builds on the machines of GitHub Actions") {
		t.Errorf("log %q", log)
	}
}
