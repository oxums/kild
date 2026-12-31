package sandbox_test

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"

	_ "github.com/lu2000luk/kild/plugins/container/fake"
	_ "github.com/lu2000luk/kild/plugins/network/fake"
)

// comps lists the test host's instances (HostComponents lists the store's).
type comps struct {
	*deploy.HostComponents
	inst      []*domain.ComponentInstance
	deleteErr error // what the container backend answers Delete with (nil: it deletes)
}

// Container is the host's client, whose Delete fails while deleteErr is set.
func (c *comps) Container(id string) (containerv1connect.ContainerServiceClient, error) {
	cl, err := c.HostComponents.Container(id)
	if err != nil || c.deleteErr == nil {
		return cl, err
	}
	return stuckBackend{cl, c.deleteErr}, nil
}

type stuckBackend struct {
	containerv1connect.ContainerServiceClient
	err error
}

func (b stuckBackend) Delete(context.Context, *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	return nil, b.err
}

func (c *comps) Instances(_ context.Context, kind string) ([]*domain.ComponentInstance, error) {
	var out []*domain.ComponentInstance
	for _, ci := range c.inst {
		if ci.Kind == kind {
			out = append(out, ci)
		}
	}
	return out, nil
}

type world struct {
	ctx  context.Context
	st   *sqlite.Store
	cfg  *config.Resolver
	c    *comps
	m    *sandbox.Manager
	env  sandbox.Env
	now  time.Time
	cont string
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx, cancel := context.WithCancel(store.WithActor(context.Background(), "usr_test"))
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	keys, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(t, err)
	cfg := config.NewResolver(st.ConfigStore(), nil)
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.start_poll_interval", 10, ""))
	h := component.New(component.Options{Store: component.NewMemStore(), Config: cfg, StateDir: filepath.Join(dir, "components"), Logger: slog.New(slog.DiscardHandler)})
	h.RegisterBuiltins()
	must(t, h.Start(ctx))
	w := &world{ctx: ctx, st: st, cfg: cfg, now: time.Now()}
	w.c = &comps{HostComponents: &deploy.HostComponents{Host: h, Store: st}}
	for _, f := range []struct{ kind, cfg string }{
		{"c", `{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20}`},
		{"net", ``},
	} {
		var raw []byte
		if f.cfg != "" {
			raw = []byte(f.cfg)
		}
		snap, err := h.Create(ctx, component.CreateRequest{Component: f.kind + "/fake", Name: f.kind, Config: raw})
		must(t, err)
		w.c.inst = append(w.c.inst, &domain.ComponentInstance{ID: snap.ID, Kind: f.kind, Component: f.kind + "/fake", Enabled: true, IsDefault: true})
		if f.kind == "c" {
			w.cont = snap.ID
		}
	}
	// The instances configure in the background: wait until they answer.
	for _, in := range w.c.inst {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if snap, err := h.Get(in.ID); err == nil && snap.State == component.StateServing {
				break
			} else if time.Now().After(deadline) {
				t.Fatalf("%s never ran: %+v %v", in.Component, snap, err)
			}
		}
	}
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "agents", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🤖"}}
	must(t, st.CreateProject(ctx, pr))
	e := &domain.Environment{ProjectID: pr.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, e, domain.NewDocument()))
	w.env = sandbox.Env{ID: e.ID, ProjectID: pr.ID, WorkspaceID: ws.ID}
	w.m = sandbox.New(sandbox.Options{Store: st, Config: cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }})
	t.Cleanup(func() {
		w.m.Stop()
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = h.Close(sctx)
		cancel()
		_ = st.Close()
	})
	return w
}

func (w *world) write(t *testing.T, id, path, body string) {
	t.Helper()
	wl, _, err := w.m.Workload(w.ctx, id)
	must(t, err)
	st := wl.Backend.WriteFile(w.ctx)
	must(t, st.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Start{Start: &filesv1.WriteStart{Target: wl.Replica.Handle, Path: path, Mode: 0o644, Truncate: true}}}))
	must(t, st.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Data{Data: []byte(body)}}))
	_, err = st.CloseAndReceive()
	must(t, err)
}

func (w *world) read(t *testing.T, id, path string) string {
	t.Helper()
	wl, _, err := w.m.Workload(w.ctx, id)
	must(t, err)
	st, err := wl.Backend.ReadFile(w.ctx, connect.NewRequest(&filesv1.ReadFileRequest{Target: wl.Replica.Handle, Path: path}))
	must(t, err)
	var b strings.Builder
	for st.Receive() {
		b.Write(st.Msg().GetData())
	}
	must(t, st.Err())
	return b.String()
}

// TestLifecycle is the P3 exit flow on a backend that checkpoints (c/fake
// standing in for c/gvisor, which needs no KVM): create, run a command, pause,
// resume, snapshot, create from the snapshot, time out, delete.
func TestLifecycle(t *testing.T) {
	w := newWorld(t)
	ctx := w.ctx

	sb, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{Name: "agent-1", Metadata: map[string]string{"task": "t1"}}, true)
	must(t, err)
	if sb.State != sandbox.StateRunning || sb.Backend != w.cont || !sb.CanCheckpoint || sb.Network != sandbox.NetIsolated || sb.Image != "cr.hf.co/lu2000luk/boxes:base-alpine" {
		t.Fatalf("created: %+v", sb)
	}
	if sb.TimeoutAt.Sub(w.now) != 20*time.Minute {
		t.Fatalf("timeout %s, want the default 20 minutes", sb.TimeoutAt.Sub(w.now))
	}

	res, err := w.m.Run(ctx, sb.ID, sandbox.SandboxExec{Command: "echo hello"})
	must(t, err)
	if res.ExitCode != 0 || res.Stdout != "hello\n" {
		t.Fatalf("exec: %+v", res)
	}
	res, err = w.m.Run(ctx, sb.ID, sandbox.SandboxExec{Command: "nope"})
	must(t, err)
	if res.ExitCode != 127 {
		t.Fatalf("unknown command: exit %d, want 127", res.ExitCode)
	}
	w.write(t, sb.ID, "/notes.txt", "state before pause")

	p, err := w.m.Pause(ctx, sb.ID)
	must(t, err)
	if p.State != sandbox.StatePaused || p.PausedAt == nil {
		t.Fatalf("paused: %+v", p)
	}
	var pe *sandbox.Problem
	if _, err := w.m.Run(ctx, sb.ID, sandbox.SandboxExec{Command: "echo x"}); !errors.As(err, &pe) || pe.Code != "paused" {
		t.Fatalf("exec while paused: %v", err)
	}
	if _, err := w.m.TakeSnapshot(ctx, sb.ID, "", "usr_test"); !errors.As(err, &pe) || pe.Status != 409 {
		t.Fatalf("snapshot while paused: %v", err)
	}

	w.now = w.now.Add(10 * time.Minute)
	r, err := w.m.Resume(ctx, sb.ID, 120)
	must(t, err)
	if r.State != sandbox.StateRunning || r.PausedAt != nil || r.TimeoutAt.Sub(w.now) != 2*time.Minute {
		t.Fatalf("resumed: %+v", r)
	}
	if got := w.read(t, sb.ID, "/notes.txt"); got != "state before pause" {
		t.Fatalf("file after resume: %q", got)
	}

	snap, err := w.m.TakeSnapshot(ctx, sb.ID, "warm", "usr_test")
	must(t, err)
	if snap.Name != "warm" || snap.Image != sb.Image || snap.Backend != w.cont || !strings.HasPrefix(snap.ImageDigest, "sha256:") {
		t.Fatalf("snapshot: %+v", snap)
	}
	if got, _ := w.m.Get(ctx, sb.ID); got.State != sandbox.StateRunning {
		t.Fatalf("a snapshot leaves it running: %s", got.State)
	}

	// A start from a snapshot repeats the argv it was saved with, even after
	// sandbox.command changed: c/fake, like runsc, rejects any other.
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.command", "sleep infinity", ""))
	if _, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{Snapshot: snap.ID, Network: sandbox.NetNone}, true); !errors.As(err, &pe) || pe.Code != "network_mismatch" {
		t.Fatalf("snapshot started without its network: %v", err)
	}
	if _, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{Snapshot: snap.ID, MemoryBytes: 64 << 20}, true); !errors.As(err, &pe) || pe.Code != "too_small" {
		t.Fatalf("snapshot started with less memory: %v", err)
	}
	fork, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{Snapshot: snap.ID}, true)
	must(t, err)
	if fork.State != sandbox.StateRunning || fork.FromSnapshot != snap.ID {
		t.Fatalf("from snapshot: %+v", fork)
	}
	if got := w.read(t, fork.ID, "/notes.txt"); got != "state before pause" {
		t.Fatalf("file in the sandbox started from the snapshot: %q", got)
	}

	list, err := w.m.List(ctx, w.env.ID)
	must(t, err)
	if len(list) != 2 || list[0].ID != fork.ID {
		t.Fatalf("list (newest first): %d items", len(list))
	}

	// Timeout: sandbox.timeout_action pause (default) pauses the first one.
	w.now = w.now.Add(3 * time.Minute)
	w.m.Reap(ctx)
	if got, _ := w.m.Get(ctx, sb.ID); got.State != sandbox.StatePaused {
		t.Fatalf("after its timeout: %s, want paused", got.State)
	}
	// Paused past sandbox.paused_retention: deleted.
	w.now = w.now.Add(8 * 24 * time.Hour)
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.timeout_action", "delete", ""))
	w.m.Reap(ctx)
	if _, err := w.m.Get(ctx, sb.ID); !errors.As(err, &pe) || pe.Status != 404 {
		t.Fatalf("paused past retention: %v", err)
	}
	if _, err := w.m.Get(ctx, fork.ID); !errors.As(err, &pe) || pe.Status != 404 {
		t.Fatalf("timeout_action delete: %v", err)
	}

	must(t, w.m.DeleteSnapshot(ctx, snap.ID))
	snaps, err := w.m.Snapshots(ctx, w.env.ID)
	must(t, err)
	if len(snaps) != 0 {
		t.Fatalf("snapshots after delete: %d", len(snaps))
	}
}

// TestOnlyCopy: a sandbox that has the only copy of somebody's files outlives
// sandbox.paused_retention; others do not.
func TestOnlyCopy(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	var ids []string
	for _, only := range []bool{true, false} {
		sb, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{PauseOnTimeout: true, OnlyCopy: only, TimeoutSeconds: 60}, true)
		must(t, err)
		ids = append(ids, sb.ID)
	}
	w.now = w.now.Add(2 * time.Minute)
	w.m.Reap(ctx)
	w.now = w.now.Add(8 * 24 * time.Hour)
	w.m.Reap(ctx)
	if sb, err := w.m.Get(ctx, ids[0]); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("the only copy: %+v %v", sb, err)
	}
	if _, err := w.m.Get(ctx, ids[1]); err == nil {
		t.Fatal("paused past retention and kept")
	}
}

func TestLimitsAndErrors(t *testing.T) {
	w := newWorld(t)
	ctx := w.ctx
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.max_per_environment", 1, ""))
	var pe *sandbox.Problem
	if _, err := w.m.Create(ctx, w.env, "", sandbox.SandboxCreate{CPU: 64}, true); !errors.As(err, &pe) || pe.Code != "too_large" || !strings.Contains(pe.Detail, "sandbox.cpu.max") {
		t.Fatalf("too many vCPUs: %v", err)
	}
	if _, err := w.m.Create(ctx, w.env, "", sandbox.SandboxCreate{TimeoutSeconds: 365 * 24 * 3600}, true); !errors.As(err, &pe) || pe.Code != "too_long" {
		t.Fatalf("timeout too long: %v", err)
	}
	sb, err := w.m.Create(ctx, w.env, "", sandbox.SandboxCreate{Network: sandbox.NetNone}, false)
	must(t, err)
	if sb.State != sandbox.StateCreating {
		t.Fatalf("wait=false answers at once: %s", sb.State)
	}
	if _, err := w.m.Create(ctx, w.env, "", sandbox.SandboxCreate{}, true); !errors.As(err, &pe) || pe.Code != "limit" {
		t.Fatalf("over sandbox.max_per_environment: %v", err)
	}
	must(t, w.m.Delete(ctx, sb.ID)) // also while it may still be starting
	if _, err := w.m.Create(ctx, w.env, "", sandbox.SandboxCreate{Snapshot: "sbsnap_missing"}, true); !errors.As(err, &pe) || pe.Status != 404 {
		t.Fatalf("missing snapshot: %v", err)
	}
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.enabled", false, ""))
	if _, err := w.m.Create(ctx, w.env, "", sandbox.SandboxCreate{}, true); !errors.As(err, &pe) || pe.Code != "sandboxes_disabled" {
		t.Fatalf("sandbox.enabled off: %v", err)
	}
}

// TestNoBackend explains how to get one.
func TestNoBackend(t *testing.T) {
	w := newWorld(t)
	w.c.inst = nil
	var pe *sandbox.Problem
	if _, err := w.m.Create(w.ctx, w.env, "", sandbox.SandboxCreate{}, true); !errors.As(err, &pe) || pe.Code != "no_backend" || !strings.Contains(pe.Detail, "c/gvisor") {
		t.Fatalf("no backend: %v", err)
	}
}

// A sandbox whose backend instance is gone still deletes: nothing can run on it.
func TestDeleteWithMissingBackend(t *testing.T) {
	w := newWorld(t)
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.backend", "c/missing", ""))
	sb, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{}, true)
	if sb == nil {
		t.Fatalf("create on a missing backend returned no sandbox: %v", err)
	}
	must(t, w.m.Delete(w.ctx, sb.ID))
	if _, err := w.m.Get(w.ctx, sb.ID); err == nil {
		t.Fatal("the sandbox is still there after delete")
	}
}

// A backend that cannot delete a sandbox (its runtime died, D147) keeps Kild's
// record and says how to get past it; Forget removes the record and hands back
// what the backend said is left on the host.
func TestForgetWhenTheBackendCannotDelete(t *testing.T) {
	w := newWorld(t)
	sb, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{}, true)
	must(t, err)
	const cmd = "`sudo ctr -n kild-gvisor tasks delete k-x`"
	w.c.deleteErr = connect.NewError(connect.CodeInternal, errors.New("containerd could not delete the task of k-x, which is not running: boom. Delete it on the host with "+cmd))
	var pe *sandbox.Problem
	if err := w.m.Delete(w.ctx, sb.ID); !errors.As(err, &pe) || pe.Code != "delete_failed" || !strings.Contains(pe.Detail, cmd) || !strings.Contains(pe.Detail, "force=true") {
		t.Fatalf("a failed delete names the backend's fix and the way past it: %v", err)
	}
	if _, err := w.m.Get(w.ctx, sb.ID); err != nil {
		t.Fatalf("a failed delete keeps the record: %v", err)
	}
	left, err := w.m.Forget(w.ctx, sb.ID)
	must(t, err)
	if !strings.Contains(left, cmd) {
		t.Fatalf("Forget hands back what is left on the host: %q", left)
	}
	if _, err := w.m.Get(w.ctx, sb.ID); err == nil {
		t.Fatal("the sandbox is still there after Forget")
	}
	// With a backend that deletes, Forget is a plain delete with nothing left.
	w.c.deleteErr = nil
	sb, err = w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{}, true)
	must(t, err)
	if left, err := w.m.Forget(w.ctx, sb.ID); err != nil || left != "" {
		t.Fatalf("Forget on a healthy backend: left %q, err %v", left, err)
	}
}

func TestDeleteOnTimeout(t *testing.T) {
	w := newWorld(t)
	ctx := w.ctx
	// sandbox.timeout_action stays pause: the flags win for these sandboxes only.
	plain, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{DeleteOnTimeout: true}, true)
	must(t, err)
	saved, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{Name: "keep", DeleteOnTimeout: true, SnapshotBeforeDelete: true}, true)
	must(t, err)
	if !saved.DeleteOnTimeout || !saved.SnapshotBeforeDelete {
		t.Fatalf("flags not returned: %+v", saved)
	}
	w.now = w.now.Add(21 * time.Minute)
	w.m.Reap(ctx)
	var pe *sandbox.Problem
	for _, id := range []string{plain.ID, saved.ID} {
		if _, err := w.m.Get(ctx, id); !errors.As(err, &pe) || pe.Status != 404 {
			t.Fatalf("%s after its timeout: %v, want deleted", id, err)
		}
	}
	snaps, err := w.m.Snapshots(ctx, w.env.ID)
	must(t, err)
	if len(snaps) != 1 || snaps[0].SandboxID != saved.ID {
		t.Fatalf("snapshots: %+v, want one of %s", snaps, saved.ID)
	}
}

// A tag that moved is noticed at the next start, and a registry that is away stops nobody.
func TestStartsFromTheNewestImage(t *testing.T) {
	w := newWorld(t)
	const image = "ghcr.io/acme/tools:latest"
	a, b := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	var has string
	var err error
	asked := 0
	restart := func() {
		w.m.Stop()
		w.m = sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now },
			Digest: func(context.Context, string) (string, error) { asked++; return has, err }})
	}
	restart()
	starts := func(image, want string) {
		t.Helper()
		sb := w.make(t, sandbox.SandboxCreate{Image: image})
		wl, _, werr := w.m.Workload(w.ctx, sb.ID)
		must(t, werr)
		c, cerr := w.c.Container(w.cont)
		must(t, cerr)
		res, lerr := c.List(w.ctx, connect.NewRequest(&containerv1.ListRequest{}))
		must(t, lerr)
		for _, x := range res.Msg.Workloads {
			if x.Handle == wl.Replica.Handle {
				if got := x.Spec.GetImage().GetDigest(); got != want {
					t.Fatalf("it runs %q, want %q", got, want)
				}
				return
			}
		}
		t.Fatal("the backend does not have it")
	}
	err = errors.New("no answer")
	starts(image, "") // never known: what the machine has
	has, err = a, nil
	starts(image, a)
	has = b
	starts(image, b)
	has, err = "", errors.New("no answer")
	restart()
	starts(image, b)
	asked = 0
	starts("ghcr.io/acme/tools@"+a, "")
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.image_check_timeout", 0, ""))
	starts(image, "")
	if asked != 0 {
		t.Errorf("the registry was asked %d times", asked)
	}
}
