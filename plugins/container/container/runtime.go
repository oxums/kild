package container

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	apievents "github.com/containerd/containerd/api/events"
	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/oxums/kild/core/image"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/plugins/hostreq"
)

func (b *backend) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := b.cfg.Set(raw)
	if err != nil {
		return err
	}
	b.mu.Lock()
	started := b.started
	b.mu.Unlock()
	if started {
		return nil // settings apply on the next start (LiveReload is off)
	}
	if err := hostSupported(); err != nil {
		return err
	}
	if b.env.StateDir == "" {
		return errors.New("c/container needs a state directory for logs and file mounts; the host gave none")
	}
	rt, err := resolveRuntime(c.Runtime)
	if b.fl.Runtime != nil {
		rt, err = b.fl.Runtime(ctx, *c, raw, b.env.StateDir)
	}
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("containerd-shim-runc-v2"); err != nil {
		return fmt.Errorf("containerd-shim-runc-v2 is not on PATH, so containerd cannot start workloads. It ships with containerd. %s", hostreq.Containerd.Fix())
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cl, err := containerd.New(c.ContainerdAddress, containerd.WithDefaultNamespace(c.Namespace), containerd.WithTimeout(5*time.Second),
		containerd.WithExtraDialOpts([]grpc.DialOption{grpc.WithChainUnaryInterceptor(slowState)}))
	if err == nil {
		_, err = cl.Version(cctx)
	}
	if err != nil {
		if cl != nil {
			_ = cl.Close()
		}
		if err = explainConnect(c.ContainerdAddress, err); strings.Contains(err.Error(), "permission denied") {
			return err
		}
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("waiting for containerd: %w", err))
	}
	ids, err := loadIDs(filepath.Join(b.env.StateDir, "idmap.json"), c.IDBase, c.IDRanges)
	if err != nil {
		_ = cl.Close()
		return err
	}
	for _, d := range []string{"logs", "files", "applies"} {
		if err := os.MkdirAll(filepath.Join(b.env.StateDir, d), 0o700); err != nil {
			_ = cl.Close()
			return err
		}
	}
	regs, err := image.WithDockerConfig(c.Registries, c.RegistryAuth)
	if err != nil {
		_ = cl.Close()
		return err
	}
	speed := 64 << 10
	if c.SourceMinSpeed != nil {
		speed = *c.SourceMinSpeed
	}
	b.mu.Lock()
	b.client, b.runtime, b.ids, b.started, b.gpu = cl, rt, ids, true, b.newGPU(*c, raw)
	b.images = image.New(image.Options{Client: cl, Snapshotter: c.Snapshotter, Registries: regs, CertsDir: c.CertsDir,
		MaxConcurrentDownloads: c.PullConcurrency, MinFreeBytes: uint64(c.PullMinFreeGiB * (1 << 30)), NoUnpack: b.fl.VM != nil, SourceMinSpeed: speed,
		ProgressInterval: time.Duration(c.PullProgressMs) * time.Millisecond, StallLimit: time.Duration(cmp.Or(c.PullStallMs, 120_000)) * time.Millisecond})
	b.mu.Unlock()
	b.env.Logger.Info("connected to containerd", "address", c.ContainerdAddress, "namespace", c.Namespace, "runtime", rt)
	b.gpus().Support(b.ctx) // starts the first look at the GPUs, if they are on
	go b.watchEvents()
	b.adopt(b.ctx)
	return nil
}

// slowState is for a container whose shim is busy. containerd waits 2 s for its state.
// After that most releases call it unknown, but 2.3.0 to 2.3.7 and 2.4.0 to 2.4.2 answer
// with an error, and one of those counts as "no task", also in containerd's own client:
// a removal would delete the record of a container that still runs. Upstream went back
// for that reason (containerd commit 61ddbd7219c2).
func slowState(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, send grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := send(ctx, method, req, reply, cc, opts...)
	if get, ok := req.(*tasks.GetRequest); ok && status.Code(err) == codes.DeadlineExceeded && !timeOver(ctx) {
		reply.(*tasks.GetResponse).Process = &task.Process{ID: cmp.Or(get.ExecID, get.ContainerID)}
		return nil
	}
	return err
}

// timeOver reports whether a context's time is over, by the clock. Its own Err says
// so only once its timer has run. Containerd is told the same limit and can be there
// first, and its client passes that on as if what it waited for had ended.
func timeOver(ctx context.Context) bool {
	end, limited := ctx.Deadline()
	return ctx.Err() != nil || limited && !time.Now().Before(end)
}

func (b *backend) health(ctx context.Context) error {
	cl, err := b.conn()
	if err != nil {
		return nil // not configured yet: nothing to check
	}
	if _, err := cl.Version(ctx); err != nil {
		return explainConnect(b.cfg.Get().ContainerdAddress, err)
	}
	return nil
}

// resolveRuntime finds the OCI runtime binary: crun first, runc as fallback.
func resolveRuntime(want string) (string, error) {
	try := []string{want}
	if want == "auto" || want == "" {
		try = []string{"crun", "runc"}
	}
	for _, n := range try {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no OCI runtime found (looked for %s on PATH). %s", strings.Join(try, ", "), hostreq.OCIRuntime.Fix())
}

func explainConnect(addr string, err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no such file") || strings.Contains(msg, "connection refused"):
		return fmt.Errorf("containerd is not running at %s: %w. If it is installed, start it: sudo systemctl enable --now containerd; if not: %s (or set containerdAddress)", addr, err, hostreq.Containerd.Fix())
	case strings.Contains(msg, "permission denied"):
		return fmt.Errorf("no permission to use containerd at %s: %w. Its socket is root-only, so this component must run under the root `kild agent`, not the unprivileged server: delete this instance and add it again in Settings → Components, and Kild creates it under the agent (sudo systemctl status kild-agent checks the agent)", addr, err)
	case strings.Contains(msg, "deadline exceeded"):
		return fmt.Errorf("containerd at %s did not answer within 10s: %w. Check `systemctl status containerd` and `journalctl -u containerd`", addr, err)
	}
	return fmt.Errorf("cannot reach containerd at %s: %w", addr, err)
}

// adopt rebuilds the backend's view after a (re)start: health probes for
// running workloads, and applies that were in flight when we stopped.
func (b *backend) adopt(ctx context.Context) {
	cl, err := b.conn()
	if err != nil {
		return
	}
	cs, err := cl.Containers(ctx, b.managedFilter())
	if err != nil {
		b.env.Logger.Warn("listing workloads to re-adopt", "err", err)
	}
	for _, c := range cs {
		w, err := b.describe(ctx, c)
		if err == nil && w.PausedAtMs != 0 {
			continue // its service sleeps (pause.go)
		}
		if err == nil && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
			b.startProbe(c.ID(), w.Spec)
		}
		if b.fl.Checkpoints {
			go b.unfreeze(c) // this process may have ended in the middle of a save
		}
	}
	b.env.Logger.Info("re-adopted workloads", "count", len(cs))
	if b.fl.VM != nil {
		b.fl.VM.Sweep(func(handle string) bool {
			if _, err := os.Stat(filepath.Join(b.env.StateDir, "applies", handle+".json")); err == nil {
				return true // it is started next
			}
			_, err := b.load(ctx, cl, handle)
			return !errdefs.IsNotFound(err)
		})
	}
	b.resumeApplies(ctx)
}

// watchEvents turns containerd task events into Watch events. It reconnects
// after errors and resends every workload's state after a reconnect, so
// watchers never miss a transition that happened while the stream was down.
func (b *backend) watchEvents() {
	first := true
	for b.ctx.Err() == nil {
		cl, err := b.conn()
		if err != nil {
			return
		}
		ns := b.cfg.Get().Namespace
		ch, errs := cl.Subscribe(b.ctx, `namespace=="`+ns+`",topic~="^/tasks/"`)
		if !first {
			b.resync(b.ctx)
		}
		first = false
	loop:
		for {
			select {
			case <-b.ctx.Done():
				return
			case err := <-errs:
				if err != nil && b.ctx.Err() == nil {
					b.env.Logger.Warn("containerd event stream broke; reconnecting", "err", err)
				}
				break loop
			case env := <-ch:
				if env == nil || env.Event == nil {
					continue
				}
				v, err := typeurl.UnmarshalAny(env.Event)
				if err != nil {
					continue
				}
				b.onEvent(v)
			}
		}
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(time.Duration(max(50, b.cfg.Get().EventRetryMs)) * time.Millisecond):
		}
	}
}

func (b *backend) onEvent(v any) {
	var id string
	typ := containerv1.EventType_EVENT_TYPE_STATE
	switch e := v.(type) {
	case *apievents.TaskStart:
		id = e.ContainerID
	case *apievents.TaskExit:
		if e.ID != e.ContainerID {
			return // an exec process, not the workload
		}
		id, typ = e.ContainerID, containerv1.EventType_EVENT_TYPE_EXITED
		b.mu.Lock()
		delete(b.stopping, id)
		if p := b.probes[id]; p != nil {
			p.stop()
			delete(b.probes, id)
		}
		b.mu.Unlock()
		if b.fl.VM != nil {
			b.vmExited(id)
		}
	case *apievents.TaskOOM:
		if b.fl.VM != nil {
			return // the VM's own cgroup on the host: what the workload ran out of is in VMEnd
		}
		id, typ = e.ContainerID, containerv1.EventType_EVENT_TYPE_OOM
		b.markOOM(id)
	default:
		return
	}
	b.publish(b.ctx, id, typ)
}

func (b *backend) markOOM(id string) {
	cl, err := b.conn()
	if err != nil {
		return
	}
	if c, err := b.load(b.ctx, cl, id); err == nil {
		_, _ = c.SetLabels(b.ctx, map[string]string{labelOOM: "1"})
	}
}

// publish describes a workload and sends the event to matching watchers.
func (b *backend) publish(ctx context.Context, handle string, typ containerv1.EventType) {
	cl, err := b.conn()
	if err != nil {
		return
	}
	c, err := b.load(ctx, cl, handle)
	if errdefs.IsNotFound(err) {
		return
	}
	if err != nil {
		return
	}
	w, err := b.describe(ctx, c)
	if err != nil {
		return
	}
	b.broadcast(typ, w)
}

func (b *backend) resync(ctx context.Context) {
	list, err := b.listAll(ctx, nil)
	if err != nil {
		b.env.Logger.Warn("listing workloads after a reconnect", "err", err)
	}
	for _, w := range list {
		b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
	}
}

// broadcast sends to every matching watcher. A watcher that cannot keep up is
// dropped (its stream ends with ResourceExhausted), never allowed to block.
func (b *backend) broadcast(typ containerv1.EventType, w *containerv1.Workload) {
	ev := &containerv1.WatchResponse{Type: typ, Workload: w, TimeMs: time.Now().UnixMilli()}
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch, f := range b.watchers {
		if len(f) > 0 && !f[w.Handle] {
			continue
		}
		select {
		case ch <- ev:
		default:
			delete(b.watchers, ch)
			close(ch)
		}
	}
}
