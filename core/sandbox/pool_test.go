package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// The warm pool (pool.go) on c/fake with warmPool on, which stands in for
// c/microvm: the same calls, reasons and rules without a VM. Real ones are
// plugins/container/microvm/kvm_snapshot_test.go.

const gib = int64(1) << 30

type warm struct {
	*world
	t           *testing.T
	backend     map[string]any
	free, total uint64
	digests     map[string]string         // what the registry has now
	saving      func()                    // runs while a machine is being saved
	saved       func(ctx context.Context) // runs once it is, before the server hears of it
	refuse      func() error              // what a save answers instead
	broken      string                    // why no start from files alone works
	keep        error                     // what deleting a checkpoint answers instead
	lost        bool                      // a start works, and its answer gets lost
	mu          sync.Mutex
	disk        map[string]bool
}

func newWarm(t *testing.T) *warm {
	t.Helper()
	w := &warm{world: newWorld(t), t: t, free: 48 << 30, total: 64 << 30, digests: map[string]string{}, disk: map[string]bool{},
		backend: map[string]any{"pullSeconds": 0.01, "startSeconds": 0.05, "stopSeconds": 0.02, "healthSeconds": 0.1, "logLinesPerMinute": 0, "tickMillis": 20, "warmPool": true}}
	w.restart()
	w.configure(nil)
	return w
}

// restart is another server on the same store and machine.
func (w *warm) restart() {
	w.t.Helper()
	w.m.Stop()
	w.m = sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: poolComps{w.c, w}, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now },
		Memory: func(string) (uint64, uint64, bool) { return w.free, w.total, w.total > 0 },
		Digest: func(_ context.Context, ref string) (string, error) { return w.digests[ref], nil }})
}

// configure changes the machine: its kernel, the guest on it.
func (w *warm) configure(change map[string]any) {
	w.t.Helper()
	maps.Copy(w.backend, change)
	raw, err := json.Marshal(w.backend)
	must(w.t, err)
	_, err = w.c.Host.Update(w.ctx, w.cont, component.UpdateRequest{Config: raw})
	must(w.t, err)
	want := fmt.Sprint(w.backend["kernel"])
	if w.backend["kernel"] == nil {
		want = "6.8.0-fake"
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if c, err := w.c.Container(w.cont); err == nil {
			res, err := c.GetCapabilities(w.ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			if err == nil && strings.HasSuffix(res.Msg.Capabilities.GetWarmPool().GetHostKey(), want) {
				return
			}
		}
		if time.Now().After(end) {
			w.t.Fatal("the backend never took its settings")
		}
	}
}

func (w *warm) set(key string, v any) {
	w.t.Helper()
	must(w.t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

// start makes a sandbox and says where it came from.
func (w *warm) start(want string, req sandbox.SandboxCreate) *sandbox.Sandbox {
	w.t.Helper()
	sb := w.make(w.t, req)
	if sb.StartedFrom != want || sb.StartMs <= 0 {
		w.t.Fatalf("it started from %q in %d ms (%s), want %q", sb.StartedFrom, sb.StartMs, sb.StartNote, want)
	}
	return sb
}

func (w *warm) tend() *sandbox.Pool {
	w.t.Helper()
	w.m.TendPool(w.ctx)
	return w.pool()
}

func (w *warm) pool() *sandbox.Pool {
	w.t.Helper()
	p, err := w.m.Pool(w.ctx)
	must(w.t, err)
	return p
}

func (w *warm) only() *sandbox.Template {
	w.t.Helper()
	p := w.pool()
	if len(p.Templates) != 1 {
		w.t.Fatalf("%d templates: %+v", len(p.Templates), p.Templates)
	}
	return p.Templates[0]
}

// held are the machines nobody has.
func (w *warm) held() []*containerv1.Workload {
	w.t.Helper()
	c, err := w.c.Container(w.cont)
	must(w.t, err)
	res, err := c.List(w.ctx, connect.NewRequest(&containerv1.ListRequest{}))
	must(w.t, err)
	return slices.DeleteFunc(res.Msg.Workloads, func(x *containerv1.Workload) bool { return x.Spec.Labels[sandbox.LabelTemplate] == "" })
}

// checkpoints are the templates and pauses that were saved and neither deleted nor left unnamed.
func (w *warm) checkpoints() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Sorted(maps.Keys(w.disk))
}

type poolComps struct {
	*comps
	w *warm
}

func (c poolComps) Container(id string) (containerv1connect.ContainerServiceClient, error) {
	cl, err := c.comps.Container(id)
	return savingBackend{cl, c.w}, err
}

type savingBackend struct {
	containerv1connect.ContainerServiceClient
	w *warm
}

func (b savingBackend) Apply(ctx context.Context, r *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	if b.w.broken != "" && r.Msg.Spec.GetSnapshot().GetFilesOnly() {
		res, err := b.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{sandbox.LabelSandbox: r.Msg.Spec.Labels[sandbox.LabelSandbox]}}))
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&containerv1.ApplyResponse{Workload: res.Msg.Workloads[0]}), nil
	}
	res, err := b.ContainerServiceClient.Apply(ctx, r)
	if err == nil && b.w.lost {
		return nil, connect.NewError(connect.CodeDeadlineExceeded, errors.New("no answer in time"))
	}
	return res, err
}

func (b savingBackend) List(ctx context.Context, r *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	res, err := b.ContainerServiceClient.List(ctx, r)
	if err == nil && b.w.broken != "" {
		for _, x := range res.Msg.Workloads {
			x.State, x.Message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, b.w.broken
		}
	}
	return res, err
}

func (b savingBackend) Checkpoint(ctx context.Context, r *connect.Request[containerv1.CheckpointRequest]) (*connect.Response[containerv1.CheckpointResponse], error) {
	if b.w.refuse != nil {
		return nil, b.w.refuse()
	}
	if f := b.w.saving; f != nil {
		b.w.saving = nil
		f()
	}
	res, err := b.ContainerServiceClient.Checkpoint(ctx, r)
	if err == nil {
		b.w.mu.Lock()
		b.w.disk[r.Msg.CheckpointId] = true
		b.w.mu.Unlock()
		if f := b.w.saved; f != nil {
			b.w.saved = nil
			f(ctx)
		}
	}
	return res, err
}

func (b savingBackend) DeleteCheckpoint(ctx context.Context, r *connect.Request[containerv1.DeleteCheckpointRequest]) (*connect.Response[containerv1.DeleteCheckpointResponse], error) {
	if b.w.keep != nil {
		return nil, b.w.keep
	}
	b.w.mu.Lock()
	delete(b.w.disk, r.Msg.CheckpointId)
	b.w.mu.Unlock()
	return b.ContainerServiceClient.DeleteCheckpoint(ctx, r)
}

func (b savingBackend) TendTemplates(ctx context.Context, r *connect.Request[containerv1.TendTemplatesRequest]) (*connect.Response[containerv1.TendTemplatesResponse], error) {
	b.w.mu.Lock()
	maps.DeleteFunc(b.w.disk, func(id string, _ bool) bool {
		return strings.HasPrefix(id, "sbtpl_") && !slices.ContainsFunc(r.Msg.Templates, func(t *containerv1.TemplateWish) bool { return t.CheckpointId == id })
	})
	b.w.mu.Unlock()
	return b.ContainerServiceClient.TendTemplates(ctx, r)
}

// 10: ten at once for a pool of three. Copies and machines run out; no start fails.
func TestPoolBurst(t *testing.T) {
	w := newWarm(t)
	first := w.start(sandbox.FromCold, sandbox.SandboxCreate{Name: "first"})
	if first.StartNote != "" {
		t.Errorf("there was no template to miss, yet: %q", first.StartNote)
	}
	if p := w.tend(); len(p.Templates) != 1 || p.Templates[0].State != sandbox.TemplateReady || p.Templates[0].Copies != 3 || p.Missed != 1 || p.Served != 0 || p.Nodes[0].SizeBytes <= 0 || !p.Enabled {
		t.Fatalf("the pool: %+v %+v", p, p.Templates)
	}
	w.set("sandbox.pool.running", 2)
	if p := w.tend(); p.Templates[0].Waiting != 2 || p.Nodes[0].MemoryBytes != 2*first.MemoryBytes {
		t.Fatalf("machines: %+v %+v", p.Templates[0], p.Nodes)
	}
	waiting := map[string]bool{}
	for _, x := range w.held() {
		waiting[x.WorkloadId] = true
	}
	var mu sync.Mutex
	from := map[string]int{}
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			sb, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Name: fmt.Sprintf("s%d", i)}, true)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || sb.State != sandbox.StateRunning {
				t.Errorf("one did not start: %v %+v", err, sb)
				return
			}
			if from[sb.StartedFrom]++; (sb.StartedFrom == sandbox.FromPool) != waiting[sb.ID] {
				t.Errorf("%s came from %s", sb.ID, sb.StartedFrom)
			}
		})
	}
	wg.Wait()
	if from[sandbox.FromPool] != 2 || from[sandbox.FromSnapshot] != 8 {
		t.Fatalf("they came from %v", from)
	}
	if p := w.tend(); p.Served != 10 || p.Missed != 1 || p.Templates[0].InUse != 10 || p.Templates[0].Waiting != 2 {
		t.Errorf("afterwards: %+v %+v", p, p.Templates[0])
	}
	if n := w.running(t, w.cont); n != 13 { // 11 sandboxes and two that wait again
		t.Errorf("%d machines run", n)
	}
}

// 4: the image has a new version. The old template serves until the new one is there.
func TestTemplateRefresh(t *testing.T) {
	w := newWarm(t)
	const image, next = "ghcr.io/acme/tools:latest", "sha256:22222222222222222222222222222222222222222222222222222222222222aa"
	w.set("sandbox.pool.running", 1)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{Image: image})
	w.tend()
	old := w.checkpoints()
	w.digests[image] = next
	if w.tend(); !slices.Equal(old, w.checkpoints()) {
		t.Fatal("the registry was asked again right away (sandbox.snapshot.image_check)")
	}
	w.now = w.now.Add(61 * time.Minute)
	served := ""
	w.saving = func() {
		if tpl := w.only(); tpl.State != sandbox.TemplateReady || !tpl.Making || !strings.Contains(tpl.Stale, "new version") {
			t.Errorf("while it is made: %+v", tpl)
		}
		w.start(sandbox.FromPool, sandbox.SandboxCreate{Image: image})
		served = w.start(sandbox.FromSnapshot, sandbox.SandboxCreate{Image: image}).ID
	}
	w.tend()
	if served == "" {
		t.Fatal("no new template was made")
	}
	now := w.checkpoints()
	if len(now) != 1 || slices.Equal(old, now) {
		t.Fatalf("before %v, after %v", old, now)
	}
	if sb, err := w.m.Get(w.ctx, served); err != nil || sb.State != sandbox.StateRunning {
		t.Errorf("a sandbox on the old template: %+v %v", sb, err)
	}
	if h := w.held(); len(h) != 1 || h[0].Spec.RestoreFrom != now[0] {
		t.Errorf("a machine of the old image still waits: %v", h)
	}
	w.now = w.now.Add(61 * time.Minute)
	if w.tend(); !slices.Equal(now, w.checkpoints()) {
		t.Error("it is made again and again although it has the image")
	}
}

// 5: a warm-up that fails or hangs: a plain template, and the page says so.
func TestWarmupFailure(t *testing.T) {
	for command, want := range map[string]string{"npm ci && fail": "exit code 1", "hang": "longer than its limit"} {
		w := newWarm(t)
		w.set("sandbox.image.presets", []map[string]any{{"name": "node", "image": "node:22", "warmup": command}})
		w.start(sandbox.FromCold, sandbox.SandboxCreate{Image: "node:22"})
		w.tend()
		if tpl := w.only(); tpl.State != sandbox.TemplateReady || tpl.Error != "" || !strings.Contains(tpl.WarmupError, want) || tpl.Warmup != command {
			t.Fatalf("%s: %+v", command, tpl)
		}
		w.start(sandbox.FromSnapshot, sandbox.SandboxCreate{Image: "node:22"})
		if h := w.held(); len(h) != 0 {
			t.Errorf("%s left %d machines", command, len(h))
		}
		// A better command makes a new one.
		before := w.checkpoints()
		w.set("sandbox.image.presets", []map[string]any{{"name": "node", "image": "node:22", "warmup": "npm ci"}})
		w.tend()
		if tpl := w.only(); tpl.WarmupError != "" || tpl.Warmup != "npm ci" || slices.Equal(before, w.checkpoints()) {
			t.Fatalf("after it was mended: %+v", tpl)
		}
	}
}

// 1: the machine got another kernel. Starts are cold, none fails, and a new template follows.
func TestSnapshotHostKeyChange(t *testing.T) {
	w := newWarm(t)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	w.tend()
	paused := w.start(sandbox.FromSnapshot, sandbox.SandboxCreate{})
	w.write(t, paused.ID, "/notes.txt", "kept")
	_, err := w.m.Pause(w.ctx, paused.ID)
	must(t, err)
	before := w.checkpoints()
	w.configure(map[string]any{"kernel": "6.9.1-fake"})
	if sb := w.start(sandbox.FromCold, sandbox.SandboxCreate{}); !strings.Contains(sb.StartNote, "6.8.0-fake") {
		t.Errorf("why it was cold: %q", sb.StartNote)
	}
	if tpl := w.only(); tpl.Missed != 2 || !strings.Contains(tpl.LastMiss, "6.8.0-fake") {
		t.Errorf("%+v", tpl)
	}
	w.tend()
	if now := w.checkpoints(); len(now) != 2 || slices.Equal(before, now) { // and the paused one's
		t.Fatalf("before %v, after %v", before, now)
	}
	w.start(sandbox.FromSnapshot, sandbox.SandboxCreate{})

	// What was paused under the old kernel cannot go on, but its files can.
	if _, err := w.m.Resume(w.ctx, paused.ID, 0); err == nil || !strings.Contains(err.Error(), "6.8.0-fake") {
		t.Fatalf("it went on: %v", err)
	}
	if sb := w.state(t, paused.ID); sb.State != sandbox.StatePaused {
		t.Fatalf("after a refused resume it is %s: %s", sb.State, sb.Message)
	}
	sb, err := w.m.ResumeFiles(w.ctx, paused.ID, 0)
	must(t, err)
	if sb.State != sandbox.StateRunning || sb.StartedFrom != sandbox.FromCold || w.read(t, paused.ID, "/notes.txt") != "kept" {
		t.Errorf("from its files: %+v", sb)
	}

	// Another guest: the old template serves and is replaced.
	before = w.checkpoints()
	w.configure(map[string]any{"guest": "2"})
	w.start(sandbox.FromSnapshot, sandbox.SandboxCreate{})
	if w.tend(); slices.Equal(before, w.checkpoints()) {
		t.Error("no template with the new guest")
	}
}

// 9: too much on the disk. The ones used longest ago go, and never one a sandbox runs on.
func TestSnapshotEviction(t *testing.T) {
	w := newWarm(t)
	w.configure(map[string]any{"templateMiB": 400})
	w.set("sandbox.snapshot.max_bytes", 1<<30)
	images := func() []string {
		var out []string
		for _, tpl := range w.pool().Templates {
			out = append(out, tpl.Image)
		}
		slices.Sort(out)
		return out
	}
	for i, image := range []string{"a", "b", "c"} {
		sb := w.start(sandbox.FromCold, sandbox.SandboxCreate{Image: image})
		if w.tend(); i == 0 {
			w.start(sandbox.FromSnapshot, sandbox.SandboxCreate{Image: image}) // and goes on
		}
		must(t, w.m.Delete(w.ctx, sb.ID))
		w.now = w.now.Add(time.Minute)
	}
	if got := images(); !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("left: %v, want a (in use) and c (used last)", got)
	}
	if n := len(w.checkpoints()); n != 2 {
		t.Errorf("%d templates on the disk", n)
	}
	// One that is too large by itself is not made over and over.
	w.configure(map[string]any{"templateMiB": 1500})
	w.start(sandbox.FromCold, sandbox.SandboxCreate{Image: "d"})
	w.tend()
	i := slices.IndexFunc(w.pool().Templates, func(x *sandbox.Template) bool { return x.Image == "d" })
	if tpl := w.pool().Templates[i]; tpl.State != sandbox.TemplateFailed || !strings.Contains(tpl.Error, "sandbox.snapshot.max_bytes") {
		t.Errorf("%+v", tpl)
	}
	before := w.checkpoints()
	w.saving = func() { t.Error("it was tried again at once") }
	if w.tend(); !slices.Equal(before, w.checkpoints()) {
		t.Error("the disk changed")
	}
}

// 11: what a template was for is gone, and so are its files and its machines.
func TestPoolTemplateGone(t *testing.T) {
	for name, drop := range map[string]func(w *warm){
		"deleted": func(w *warm) {
			_, err := w.m.DeleteTemplate(w.ctx, w.only().ID)
			must(t, err)
		},
		"its environment": func(w *warm) {
			list, err := w.m.List(w.ctx, w.env.ID)
			must(t, err)
			for _, sb := range list {
				must(t, w.m.Delete(w.ctx, sb.ID))
			}
			must(t, w.st.DeleteEnvironment(w.ctx, w.env.ID))
		},
		"nobody uses it":    func(w *warm) { w.now = w.now.Add(8 * 24 * time.Hour) },
		"no pool":           func(w *warm) { w.set("sandbox.pool.snapshots", 0) },
		"the switch is off": func(w *warm) { w.set("flags.snapshots", false) },
		"no sandboxes":      func(w *warm) { w.set("sandbox.enabled", false) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWarm(t)
			w.set("sandbox.pool.running", 1)
			w.start(sandbox.FromCold, sandbox.SandboxCreate{})
			if w.tend(); len(w.held()) != 1 || len(w.checkpoints()) != 1 {
				t.Fatalf("%d wait on %v", len(w.held()), w.checkpoints())
			}
			drop(w)
			w.tend()
			if p := w.pool(); len(p.Templates) != 0 || len(w.held()) != 0 || len(w.checkpoints()) != 0 {
				t.Errorf("left: %+v, %d machines, %v", p.Templates, len(w.held()), w.checkpoints())
			}
		})
	}
	// It was deleted while it was made.
	w := newWarm(t)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	w.saving = func() {
		_, err := w.m.DeleteTemplate(w.ctx, w.only().ID)
		must(t, err)
	}
	if w.tend(); len(w.checkpoints()) != 0 || len(w.held()) != 0 {
		t.Errorf("left after a delete meanwhile: %v", w.checkpoints())
	}
}

// Nothing of a sandbox's own is in a template or a machine that waits, and nobody
// else's sandbox starts from it.
func TestPoolHasNoSecrets(t *testing.T) {
	w := newWarm(t)
	w.set("sandbox.pool.running", 1)
	req := sandbox.SandboxCreate{Env: map[string]string{"TOKEN": "s3cret-of-shop"}, Metadata: map[string]string{"task": "s3cret-task"}}
	w.start(sandbox.FromCold, req)
	seen := 0
	look := func() {
		for _, x := range w.held() {
			seen++
			if s := x.String(); strings.Contains(s, "s3cret") || len(x.Spec.Env) > 0 || len(x.Spec.Files) > 0 {
				t.Errorf("a machine nobody has knows %s", s)
			}
		}
	}
	w.saving = look
	w.tend()
	if look(); seen != 2 {
		t.Fatalf("looked at %d machines, want the template's and the one that waits", seen)
	}
	w.start(sandbox.FromPool, req)

	pr := &domain.Project{WorkspaceID: w.env.WorkspaceID, Name: "other"}
	must(t, w.st.CreateProject(w.ctx, pr))
	e := &domain.Environment{ProjectID: pr.ID, Name: "production"}
	must(t, w.st.CreateEnvironment(w.ctx, e, domain.NewDocument()))
	w.tend()
	sb, err := w.m.Create(w.ctx, sandbox.Env{ID: e.ID, ProjectID: pr.ID, WorkspaceID: w.env.WorkspaceID}, "usr_test", sandbox.SandboxCreate{}, true)
	must(t, err)
	if sb.StartedFrom != sandbox.FromCold {
		t.Errorf("another project's sandbox started from %s", sb.StartedFrom)
	}
}

// The pool gives its memory back first: when little is free, and to a sandbox that needs it.
func TestPoolMemory(t *testing.T) {
	w := newWarm(t)
	w.set("sandbox.pool.running", 4)
	mem := w.start(sandbox.FromCold, sandbox.SandboxCreate{MemoryBytes: 2 * gib}).MemoryBytes
	w.total, w.free = 64<<30, 48<<30
	if p := w.tend(); p.Templates[0].Waiting != 3 || !p.Nodes[0].Short { // 10% of 64 GiB
		t.Fatalf("%+v %+v", p.Templates[0], p.Nodes)
	}
	w.free = uint64(64*gib*15/100 - mem - 1) // less than sandbox.pool.keep_free by a little more than one of them
	if p := w.tend(); p.Templates[0].Waiting != 1 {
		t.Fatalf("with little memory %d wait", p.Templates[0].Waiting)
	}
	w.free = uint64(64*gib*15/100 + gib)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{Image: "other", MemoryBytes: 2 * gib})
	if h := w.held(); len(h) != 0 {
		t.Fatalf("%d still wait beside a sandbox that needs their memory", len(h))
	}
	w.free, w.total = 0, 0 // nobody knows
	if w.tend(); len(w.held()) != 0 {
		t.Error("machines wait although nobody knows how much memory there is")
	}
}

// A sandbox that needs their memory may be on another backend of the same machine.
func TestPoolMemoryOfAnotherBackend(t *testing.T) {
	w := newWarm(t)
	w.set("sandbox.pool.running", 2)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{MemoryBytes: 2 * gib})
	if w.tend(); len(w.held()) != 2 {
		t.Fatalf("%d wait", len(w.held()))
	}
	snap, err := w.c.Host.Create(w.ctx, component.CreateRequest{Component: "c/fake", Name: "other", Config: []byte(`{"pullSeconds":0.01,"startSeconds":0.05,"tickMillis":20}`)})
	must(t, err)
	w.c.inst = append(w.c.inst, &domain.ComponentInstance{ID: snap.ID, Kind: "c", Component: "c/fake", Enabled: true})
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if s, err := w.c.Host.Get(snap.ID); err == nil && s.State == component.StateServing {
			break
		} else if time.Now().After(end) {
			t.Fatal("the other backend never ran")
		}
	}
	w.set("sandbox.backend", snap.ID)
	w.free = uint64(64 * gib * 15 / 100)
	if sb := w.make(t, sandbox.SandboxCreate{MemoryBytes: 2 * gib}); sb.Backend != snap.ID {
		t.Fatalf("it is on %s", sb.Backend)
	}
	if h := w.held(); len(h) != 1 {
		t.Errorf("%d machines still run and wait, want 1: the other one's memory is needed", len(h))
	}
}

// Making a template can take minutes. The machine is looked after meanwhile, and
// nothing of what is being made is taken for something nobody wants.
func TestPoolWhileATemplateIsMade(t *testing.T) {
	w := newWarm(t)
	w.set("sandbox.pool.running", 1)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{Image: "a"})
	w.tend()
	w.start(sandbox.FromCold, sandbox.SandboxCreate{Image: "b"})
	during := 0
	w.saving = func() {
		during++
		w.start(sandbox.FromPool, sandbox.SandboxCreate{Image: "a"})
		w.m.TendPool(w.ctx)
		w.start(sandbox.FromPool, sandbox.SandboxCreate{Image: "a"}) // another one waits already
	}
	w.saved = func(context.Context) { during++; w.m.TendPool(w.ctx) } // no record names it yet
	p := w.tend()
	if during != 2 || len(p.Templates) != 2 || len(w.checkpoints()) != 2 {
		t.Fatalf("%d passes during it, %+v, %v", during, p.Templates, w.checkpoints())
	}
	for _, tpl := range p.Templates {
		if tpl.State != sandbox.TemplateReady || tpl.Making || tpl.Waiting != 1 || tpl.Error != "" {
			t.Errorf("%s: %+v", tpl.Image, tpl)
		}
	}
	w.start(sandbox.FromPool, sandbox.SandboxCreate{Image: "b"})
}

// One that fails each time boots a machine each time, so it is tried less and less often.
func TestTemplateRetry(t *testing.T) {
	w := newWarm(t)
	w.configure(map[string]any{"templateMiB": 1500})
	w.set("sandbox.snapshot.max_bytes", 1<<30)
	w.set("sandbox.pool.retry_max", (15 * time.Minute).Milliseconds())
	w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	w.tend()
	for i, c := range []struct {
		wait  time.Duration
		tried bool
	}{{4 * time.Minute, false}, {61 * time.Second, true}, {9 * time.Minute, false}, {61 * time.Second, true}, {14 * time.Minute, false}, {61 * time.Second, true}, {15*time.Minute + time.Second, true}} {
		tried := false
		w.now = w.now.Add(c.wait)
		w.saving = func() { tried = true }
		if w.tend(); tried != c.tried {
			t.Fatalf("step %d, after %s: tried %v", i, c.wait, tried)
		}
	}
	w.configure(map[string]any{"templateMiB": 200})
	w.now = w.now.Add(16 * time.Minute)
	if w.tend(); w.only().State != sandbox.TemplateReady {
		t.Errorf("%+v", w.only())
	}
}

// 6: its backend is still saving it when nobody waits for that any more. It ends
// when that is done, so it does not count as running, and what is saved is not
// deleted, until the backend says what became of it.
func TestPauseStillBeingSaved(t *testing.T) {
	w := newWarm(t)
	sb := w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	w.write(t, sb.ID, "/notes.txt", "kept")
	for _, code := range []connect.Code{connect.CodeDeadlineExceeded, connect.CodeAborted, connect.CodeAborted} {
		w.refuse = func() error {
			w.now = w.now.Add(time.Hour) // longer than sandbox.save_timeout
			return connect.NewError(code, errors.New("it is still being written"))
		}
		if _, err := w.m.Pause(w.ctx, sb.ID); !sandbox.Unclear(err) {
			t.Fatalf("%s: %v", code, err)
		}
		if got := w.state(t, sb.ID); got.State != sandbox.StatePausing {
			t.Fatalf("%s: %s %q", code, got.State, got.Message)
		}
	}
	w.refuse = nil
	_, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	_, err = w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
		t.Fatalf("%q", got)
	}
}

// What was saved and has no record, or could not be deleted, does not stay on the
// disk for ever: Kild stopped at a bad moment, or its backend was still writing.
func TestLeftoverCheckpoints(t *testing.T) {
	w := newWarm(t)
	sb := w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	has := func(n int, when string) {
		t.Helper()
		if got := w.checkpoints(); len(got) != n {
			t.Fatalf("%s: %v on the disk, want %d", when, got, n)
		}
	}
	w.saving = func() { w.m.Reap(w.ctx) }
	w.saved = func(context.Context) { w.m.Reap(w.ctx) }
	_, err := w.m.TakeSnapshot(w.ctx, sb.ID, "good", "")
	must(t, err)
	w.m.Reap(w.ctx)
	has(1, "a snapshot that worked, with the reaper beside it")

	w.keep = connect.NewError(connect.CodeAborted, errors.New("still being written"))
	w.saved = func(ctx context.Context) { w.m.Halt(); <-ctx.Done() } // the save hears of it a moment later
	if _, err := w.m.TakeSnapshot(w.ctx, sb.ID, "cut off", ""); err == nil {
		t.Fatal("it has no record, and nobody was told")
	}
	w.restart()
	w.m.Reap(w.ctx)
	has(2, "its backend is still at it")
	w.keep = nil
	w.m.Reap(w.ctx)
	has(1, "its backend is done")

	_, err = w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	w.keep = connect.NewError(connect.CodeUnavailable, errors.New("it restarts"))
	_, err = w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	has(2, "the pause it went on from could not be deleted")
	must(t, w.m.Delete(w.ctx, sb.ID))
	must(t, w.st.DeleteEnvironment(w.ctx, w.env.ID))
	w.keep = nil
	w.m.Reap(w.ctx)
	has(1, "its environment is gone as well") // the good one, whose environment did not go through Kild
}

// A machine for the pool whose start got no answer runs for nobody, so it ends.
func TestPoolStartWithoutAnAnswer(t *testing.T) {
	w := newWarm(t)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	w.lost = true
	if w.tend(); len(w.held()) != 1 {
		t.Fatalf("%d machines", len(w.held()))
	}
	w.lost = false
	w.tend()
	for _, x := range w.held() {
		t.Errorf("%s is there for nobody: %s", x.WorkloadId, x.State)
	}
}

// A start from the saved files that fails says why, and can be tried again: they are still there.
func TestResumeFilesFails(t *testing.T) {
	w := newWarm(t)
	sb := w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	w.write(t, sb.ID, "/notes.txt", "kept")
	_, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	w.broken = "the disk is full"
	if _, err := w.m.ResumeFiles(w.ctx, sb.ID, 0); err == nil || !strings.Contains(err.Error(), "the disk is full") {
		t.Fatalf("%v", err)
	}
	if got := w.state(t, sb.ID); got.State != sandbox.StatePaused || !strings.Contains(got.Message, "the disk is full") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	w.broken = ""
	_, err = w.m.ResumeFiles(w.ctx, sb.ID, 0)
	must(t, err)
	if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
		t.Fatalf("%q", got)
	}
}

// A server that stopped: its waiting machines belong to nobody, its templates serve on.
func TestPoolAfterRestart(t *testing.T) {
	w := newWarm(t)
	w.set("sandbox.pool.running", 2)
	w.start(sandbox.FromCold, sandbox.SandboxCreate{})
	w.tend()
	old := w.held()
	w.restart()
	w.start(sandbox.FromSnapshot, sandbox.SandboxCreate{})
	w.tend()
	now := w.held()
	if len(old) != 2 || len(now) != 2 || now[0].Handle == old[0].Handle || now[0].Handle == old[1].Handle {
		t.Fatalf("before %v, after %v", old, now)
	}
	if len(w.checkpoints()) != 1 {
		t.Errorf("templates: %v", w.checkpoints())
	}
	w.start(sandbox.FromPool, sandbox.SandboxCreate{})
}

// 12: a snapshot stays on its machine.
func TestSnapshotOtherNode(t *testing.T) {
	w, _ := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	snap, err := w.m.TakeSnapshot(w.ctx, sb.ID, "warm", "usr_test")
	must(t, err)
	_, err = w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Snapshot: snap.ID, Node: "server"}, true)
	if code(err) != "snapshot_elsewhere" || !strings.Contains(err.Error(), "start it on node berlin-1") {
		t.Fatalf("on the wrong machine: %v", err)
	}
	if again := w.make(t, sandbox.SandboxCreate{Snapshot: snap.ID}); again.NodeName != "berlin-1" {
		t.Errorf("it started on %q", again.NodeName)
	}
}
