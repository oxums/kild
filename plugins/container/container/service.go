package container

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/telemetry/cgroup"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/plugins/container/internal/listen"
)

func (b *backend) GetCapabilities(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	soft, why := softLimitSupport()
	caps := &containerv1.Capabilities{
		MemorySoftLimit: soft, MemorySoftLimitReason: why, LiveFileReload: true,
		Isolation: containerv1.Isolation_ISOLATION_PROCESS, ExecTty: true, Checkpoint: containerv1.Checkpoint_CHECKPOINT_NONE,
		LiveUpdate: b.fl.VM == nil, VolumeKinds: b.volumeKinds(), Network: containerv1.NetworkAttachment_NETWORK_ATTACHMENT_NETNS,
		NativeArchitectures: []containerv1.Architecture{hostArch()}, RestartSurvival: true, MaxMounts: uint32(max(1, b.cfg.Get().MaxMounts)), //nolint:gosec // bounded by the schema
		Files: true, PortForward: runtime.GOOS == "linux", VolumeInit: true, Reclaim: b.fl.VM == nil && cgroup.CanReclaim(), SwapLimit: swapSupport(),
		PauseReason: b.noPause(),
	}
	caps.Pause = caps.PauseReason == ""
	b.extendCaps(caps) // emulation, checkpoints, the flavor (emulation.go)
	return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: caps}), nil
}

func (b *backend) Fingerprint(ctx context.Context, _ *connect.Request[containerv1.FingerprintRequest]) (*connect.Response[containerv1.FingerprintResponse], error) {
	f := hostFacts()
	res := &containerv1.FingerprintResponse{Os: runtime.GOOS, Kernel: f.kernel, Architecture: hostArch(), CpuCores: uint32(runtime.NumCPU()), //nolint:gosec // core counts fit
		MemoryBytes: f.memory, Attributes: map[string]string{}}
	b.mu.Lock()
	rt, cl := b.runtime, b.client
	b.mu.Unlock()
	if rt != "" {
		res.Runtimes = append(res.Runtimes, rt)
	}
	for _, n := range b.cfg.Get().AllowedRuntimes {
		if p, err := resolveRuntime(n); err == nil && p != rt {
			res.Runtimes = append(res.Runtimes, p)
		}
	}
	if cl != nil {
		if v, err := cl.Version(ctx); err == nil {
			res.Attributes["containerd"] = v.Version
		}
	}
	res.Attributes["namespace"] = b.cfg.Get().Namespace
	if h, err := os.Hostname(); err == nil {
		res.Attributes["hostname"] = h
	}
	if b.fl.Fingerprint != nil {
		b.fl.Fingerprint(ctx, res.Attributes)
	}
	res.Gpus = b.gpus().List(ctx)
	return connect.NewResponse(res), nil
}

func (b *backend) Validate(_ context.Context, req *connect.Request[containerv1.ValidateRequest]) (*connect.Response[containerv1.ValidateResponse], error) {
	return connect.NewResponse(&containerv1.ValidateResponse{Diagnostics: b.validateSpec(req.Msg.Spec)}), nil
}

func (b *backend) Watch(ctx context.Context, req *connect.Request[containerv1.WatchRequest], stream *connect.ServerStream[containerv1.WatchResponse]) error {
	f := watchFilter{}
	for _, h := range req.Msg.Handles {
		f[h] = true
	}
	ch := make(chan *containerv1.WatchResponse, 256)
	b.mu.Lock()
	b.watchers[ch] = f // subscribe before reading the current state: nothing falls in between
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if _, ok := b.watchers[ch]; ok {
			delete(b.watchers, ch)
			close(ch)
		}
		b.mu.Unlock()
	}()
	if req.Msg.IncludeCurrent {
		now := time.Now().UnixMilli()
		list, err := b.listAll(ctx, nil)
		if err != nil {
			return err
		}
		for _, w := range list {
			if len(f) == 0 || f[w.Handle] {
				if err := stream.Send(&containerv1.WatchResponse{Type: containerv1.EventType_EVENT_TYPE_STATE, Workload: w, TimeMs: now}); err != nil {
					return err
				}
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.ctx.Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				return connect.NewError(connect.CodeResourceExhausted, errors.New("watcher too slow; reconnect with include_current"))
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
	}
}

// task returns a managed workload's task.
func (b *backend) task(ctx context.Context, handle string) (containerd.Container, containerd.Task, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, nil, err
	}
	ctr, err := b.load(ctx, cl, handle)
	if errdefs.IsNotFound(err) {
		return nil, nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no workload %q", handle))
	}
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInternal, err)
	}
	t, err := ctr.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		return ctr, nil, nil
	}
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInternal, err)
	}
	return ctr, t, nil
}

func (b *backend) Stop(ctx context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	if w := b.opWorkload(req.Msg.Handle); w != nil { // still pulling or failed: cancel the apply
		b.cancelOp(req.Msg.Handle)
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_EXITED
		return connect.NewResponse(&containerv1.StopResponse{Workload: w}), nil
	}
	ctr, t, err := b.task(ctx, req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	if t != nil {
		info, _ := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
		if st, err := t.Status(ctx); err == nil && st.Status != containerd.Stopped && !hangs(info.Labels, t) {
			w, _ := b.describe(ctx, ctr)
			spec := w.GetSpec()
			sig, ok := parseSignal(spec.GetStop().GetSignal())
			if !ok { // the image's own
				if sig, err = containerd.GetStopSignal(ctx, ctr, syscall.SIGTERM); err != nil {
					sig = syscall.SIGTERM
				}
			}
			grace := time.Duration(req.Msg.GracePeriodMs) * time.Millisecond
			if grace == 0 {
				grace = time.Duration(spec.GetStop().GetGracePeriodMs()) * time.Millisecond
			}
			if grace == 0 {
				grace = time.Duration(b.cfg.Get().StopGraceMs) * time.Millisecond
			}
			b.mu.Lock()
			already := b.stopping[ctr.ID()]
			b.stopping[ctr.ID()] = true
			b.mu.Unlock()
			if err := b.goOn(ctx, ctr, t, false); err != nil { // one that stands still never sees the signal
				b.env.Logger.Warn("stopping a paused workload", "handle", ctr.ID(), "err", err)
			}
			if info.Labels[labelPaused] != "" {
				go b.readAhead(ctr, math.MaxUint64) // what it does before it ends needs its memory, and it has only so long
			}
			b.sysLog(ctr.ID(), fmt.Sprintf("stopping: sent %s, killing after %s", sigName(sig), grace))
			if err := b.send(ctx, ctr, t, sig); err != nil && !errdefs.IsNotFound(err) && !runtimeGone(err) { // already dead: nothing to stop
				b.mu.Lock()
				if !already {
					delete(b.stopping, ctr.ID()) // it runs on, so its health counts again
				}
				b.mu.Unlock()
				b.sysLog(ctr.ID(), "not stopped: "+err.Error())
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			go b.killAfter(t, grace, info.Labels[gpu.Label] != "")
			b.publish(ctx, ctr.ID(), containerv1.EventType_EVENT_TYPE_STATE)
		}
	}
	w, err := b.describe(ctx, ctr)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&containerv1.StopResponse{Workload: w}), nil
}

// killAfter sends SIGKILL when the task outlives its grace period.
func (b *backend) killAfter(t containerd.Task, grace time.Duration, withGPU bool) {
	ch, err := t.Wait(b.ctx)
	if err != nil {
		return
	}
	select {
	case <-ch:
	case <-b.ctx.Done():
	case <-time.After(grace):
		b.sysLog(t.ID(), "grace period over: killing")
		ctx := context.WithoutCancel(b.ctx)
		if cl, err := b.conn(); err == nil && withGPU {
			_ = b.endWithGPU(ctx, cl, t.ID())
			return
		}
		_ = t.Kill(ctx, syscall.SIGKILL, containerd.WithKillAll)
	}
}

func sigName(s syscall.Signal) string {
	for n, v := range linuxSignals {
		if syscall.Signal(v) == s {
			return "SIG" + n
		}
	}
	return fmt.Sprint(int(s))
}

func (b *backend) Signal(ctx context.Context, req *connect.Request[containerv1.SignalRequest]) (*connect.Response[containerv1.SignalResponse], error) {
	sig, ok := parseSignal(req.Msg.Signal)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unknown signal %q", req.Msg.Signal))
	}
	ctr, t, err := b.task(ctx, req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the workload is not running"))
	}
	if err := b.goOn(ctx, ctr, t, true); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if err := b.send(ctx, ctr, t, sig); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&containerv1.SignalResponse{}), nil
}

func (b *backend) opWorkload(handle string) *containerv1.Workload {
	b.mu.Lock()
	defer b.mu.Unlock()
	if o := b.ops[handle]; o != nil {
		return o.workload()
	}
	return nil
}

func (b *backend) cancelOp(handle string) {
	b.mu.Lock()
	o := b.ops[handle]
	delete(b.ops, handle)
	b.mu.Unlock()
	if o != nil {
		o.cancel()
		<-o.done
		_ = os.Remove(b.opPath(handle))
	}
}

func (b *backend) Delete(ctx context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	h := req.Msg.Handle
	last := b.opWorkload(h)
	b.cancelOp(h)
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	ctr, err := b.load(ctx, cl, h)
	if err != nil && !errdefs.IsNotFound(err) {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("containerd did not say whether workload %s exists, so nothing was deleted: %w. Try again once it answers (systemctl status containerd)", h, err))
	}
	if err == nil {
		// A container whose task cannot be read (its runtime died) is still there to remove.
		if w, err := b.describe(ctx, ctr); err == nil {
			last = w
		} else if last == nil {
			last = &containerv1.Workload{Handle: h, State: containerv1.WorkloadState_WORKLOAD_STATE_FAILED, Message: err.Error()}
		}
	}
	if last == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no workload %q", h))
	}
	if err := b.remove(ctx, h, true); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.mu.Lock()
	delete(b.pulls, h)
	b.mu.Unlock()
	b.broadcast(containerv1.EventType_EVENT_TYPE_DELETED, last)
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

// Reclaim asks the kernel for memory that a workload has not used for longest (D418).
func (b *backend) Reclaim(ctx context.Context, req *connect.Request[containerv1.ReclaimRequest]) (*connect.Response[containerv1.ReclaimResponse], error) {
	if b.fl.VM != nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("a microVM's memory belongs to its guest, so the host cannot take a part of it back"))
	}
	ctr, t, err := b.task(ctx, req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return connect.NewResponse(&containerv1.ReclaimResponse{}), nil // it stopped, so it holds nothing
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if spec.Linux == nil || strings.Trim(spec.Linux.CgroupsPath, "/") == "" { // never the machine's own
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s names no cgroup", req.Msg.Handle))
	}
	n, err := cgroup.Reclaim(ctx, spec.Linux.CgroupsPath, req.Msg.Bytes, req.Msg.BytesPerSecond)
	switch {
	case errors.Is(err, cgroup.ErrNoReclaim):
		return nil, connect.NewError(connect.CodeUnimplemented, err)
	case errors.Is(err, os.ErrNotExist): // it stopped in between
	case err != nil:
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("take memory back from %s: %w", req.Msg.Handle, err))
	}
	return connect.NewResponse(&containerv1.ReclaimResponse{Bytes: n}), nil
}

// ListPorts reads what listens in a workload's network namespace (D507).
func (b *backend) ListPorts(ctx context.Context, req *connect.Request[containerv1.ListPortsRequest]) (*connect.Response[containerv1.ListPortsResponse], error) {
	if b.fl.VM != nil || b.fl.ExecFiles { // the guest's kernel has the sockets, or gVisor's
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("the sockets of a sandboxed workload are not the host's to read"))
	}
	_, t, err := b.task(ctx, req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	pid := 0 // it stopped
	if t != nil {
		st, err := t.Status(ctx)
		if err != nil && !errdefs.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if err == nil && st.Status != containerd.Stopped { // the number of one that ended may be another process by now
			pid = int(t.Pid())
		}
	}
	return listen.Ports(req.Msg.Handle, pid)
}

func (b *backend) Update(ctx context.Context, req *connect.Request[containerv1.UpdateRequest]) (*connect.Response[containerv1.UpdateResponse], error) {
	r := req.Msg.Resources
	if r != nil && len(req.Msg.Files) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("send new resources and rewritten files in separate Update calls"))
	}
	if r == nil && len(req.Msg.Files) > 0 { // files only (live reload): resources stay
		ctr, _, err := b.task(ctx, req.Msg.Handle)
		if err != nil {
			return nil, err
		}
		if err := b.rewriteFiles(ctx, ctr, req.Msg.Handle, req.Msg.Files); err != nil {
			return nil, err
		}
		w, err := b.describe(ctx, ctr)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		return connect.NewResponse(&containerv1.UpdateResponse{Workload: w}), nil
	}
	if m := r.GetMemoryBytes(); m != 0 && m < 6<<20 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the smallest memory limit is 6 MiB"))
	}
	ctr, t, err := b.task(ctx, req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	info, err := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	now := specOf(info).GetResources()
	if gpu.RequestOf(r) != gpu.RequestOf(now) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a running workload keeps the GPUs it started with. Redeploy to change them"))
	}
	same := sameButSwap(r, now)
	if b.fl.VM != nil && !same {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a microVM's processors and memory are fixed while it runs. Redeploy to apply the new limits"))
	}
	if t != nil && !same {
		s := &specs.Spec{Linux: &specs.Linux{}}
		if err := withResources(r, b.cfg.Get().DefaultPids)(ctx, nil, nil, s); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if err := t.Update(ctx, containerd.WithResources(s.Linux.Resources)); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("live limit change refused: %w. Redeploy to apply it", err))
		}
	}
	if t != nil && (ownSwap(r) || ownSwap(now)) { // else what the runtime wrote is right
		if err := limitSwap(ctx, ctr, r); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the swap limit of %s could not be changed: %w. Redeploy to apply it", req.Msg.Handle, err))
		}
	}
	// Keep the stored spec in step (the spec hash stays: it names what was applied).
	unlock := b.pauseLock(req.Msg.Handle) // all labels are written back as they were read: a pause in between would lose its mark
	err = ctr.Update(ctx, func(_ context.Context, _ *containerd.Client, c *containers.Container) error {
		spec := specOf(*c)
		spec.Resources = proto.Clone(r).(*containerv1.Resources)
		return setSpecExtension(c, spec)
	})
	unlock()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	w, err := b.describe(ctx, ctr)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&containerv1.UpdateResponse{Workload: w}), nil
}

// read is describe for a list: nil when it was deleted this moment.
func (b *backend) read(ctx context.Context, c containerd.Container) *containerv1.Workload {
	w, err := b.describe(ctx, c)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil { // one that cannot be read is still there, and calling it failed would get a healthy service deleted
		info, _ := c.Info(ctx, containerd.WithoutRefreshedMetadata)
		spec := specOf(info)
		w = &containerv1.Workload{Handle: c.ID(), WorkloadId: spec.WorkloadId, Spec: spec, CreatedAtMs: labelMs(info.Labels, labelCreated),
			State: containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED, Message: "its state cannot be read: " + err.Error()}
	}
	return w
}

// matching keeps the workloads whose spec has all these labels.
func matching(list []*containerv1.Workload, labels map[string]string) []*containerv1.Workload {
	return slices.DeleteFunc(list, func(w *containerv1.Workload) bool {
		for k, v := range labels {
			if w.GetSpec().GetLabels()[k] != v {
				return true
			}
		}
		return false
	})
}

// listAll returns managed workloads and applies not yet backed by a
// container, filtered by spec labels, oldest first. An error means that nobody
// knows: a missing workload would be started again, or forgotten while it runs.
func (b *backend) listAll(ctx context.Context, labels map[string]string) ([]*containerv1.Workload, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	applying := slices.Collect(maps.Keys(b.ops))
	b.mu.Unlock()
	byHandle := map[string]*containerv1.Workload{}
	cs, err := cl.Containers(ctx, b.managedFilter())
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("containerd did not list the workloads: %w", err))
	}
	read := func(c containerd.Container) {
		if w := b.read(ctx, c); w != nil {
			byHandle[w.Handle] = w
		}
	}
	for _, c := range cs {
		read(c)
	}
	b.mu.Lock()
	for h, o := range b.ops { // an apply in flight is the truth for its handle
		byHandle[h] = o.workload()
	}
	applying = slices.DeleteFunc(applying, func(h string) bool { return b.ops[h] != nil })
	b.mu.Unlock()
	for _, h := range applying { // it ended meanwhile, and what was read above may be from before that
		delete(byHandle, h)
		c, err := b.load(ctx, cl, h)
		switch {
		case err == nil:
			read(c)
		case !errdefs.IsNotFound(err):
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("containerd did not say what became of %s: %w", h, err))
		}
	}
	b.attachPulls(byHandle)
	out := matching(slices.Collect(maps.Values(byHandle)), labels)
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAtMs < out[j].CreatedAtMs || out[i].CreatedAtMs == out[j].CreatedAtMs && out[i].Handle < out[j].Handle
	})
	return out, nil
}

func (b *backend) List(ctx context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	list, err := []*containerv1.Workload(nil), error(nil)
	if req.Msg.Paused {
		list, err = b.listPaused(ctx, req.Msg.Labels)
	} else {
		list, err = b.listAll(ctx, req.Msg.Labels)
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.ListResponse{Workloads: list}), nil
}

func (b *backend) Recover(ctx context.Context, _ *connect.Request[containerv1.RecoverRequest]) (*connect.Response[containerv1.RecoverResponse], error) {
	list, err := b.listAll(ctx, nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.RecoverResponse{Workloads: list}), nil
}

// errNotRunning explains why a stream needs a running workload.
func errNotRunning(handle string) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is not running", strings.TrimSpace(handle)))
}
