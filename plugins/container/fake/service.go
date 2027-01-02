package fake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/oxums/kild/gen/kild/component/v1"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

func (b *backend) GetCapabilities(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	var emulated []containerv1.Architecture
	for _, a := range b.cfg.Get().Emulated {
		emulated = append(emulated, containerv1.Architecture(containerv1.Architecture_value["ARCHITECTURE_"+strings.ToUpper(a)]))
	}
	noPause := ""
	if !b.cfg.Get().Pause {
		noPause = "it is switched off in the settings of this fake backend"
	}
	return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: &containerv1.Capabilities{
		Pause: noPause == "", PauseReason: noPause,
		EmulatedArchitectures: emulated,
		Isolation:             containerv1.Isolation_ISOLATION_PROCESS, ExecTty: true, Checkpoint: containerv1.Checkpoint_CHECKPOINT_MEMORY, // P3: as c/gvisor (checkpoint.go)
		LiveUpdate: true, VolumeKinds: []string{"dir"}, Network: containerv1.NetworkAttachment_NETWORK_ATTACHMENT_NETNS,
		HostPorts: true, NativeArchitectures: []containerv1.Architecture{containerv1.Architecture_ARCHITECTURE_AMD64, containerv1.Architecture_ARCHITECTURE_ARM64},
		RestartSurvival: true, MaxMounts: uint32(max(1, b.cfg.Get().MaxMounts)), Files: true, PortForward: true,
		GpuSupport: b.gpuSupport(), WarmPool: b.cfg.Get().warmPool(), MemorySoftLimit: true, LiveFileReload: true, VolumeInit: true, Reclaim: true, SwapLimit: &containerv1.SwapLimit{Ready: true, Live: true}, Vm: &containerv1.VmSupport{Version: "fake"}, // P2b: recorded on the spec, as a real cgroup v2 backend would apply them
	}}), nil
}

func (b *backend) Fingerprint(context.Context, *connect.Request[containerv1.FingerprintRequest]) (*connect.Response[containerv1.FingerprintResponse], error) {
	c := b.cfg.Get()
	arch := containerv1.Architecture_ARCHITECTURE_AMD64
	if runtime.GOARCH == "arm64" {
		arch = containerv1.Architecture_ARCHITECTURE_ARM64
	}
	return connect.NewResponse(&containerv1.FingerprintResponse{
		Os: "linux", Kernel: c.Kernel, Architecture: arch, CpuCores: uint32(c.CPUCores),
		MemoryBytes: uint64(c.MemoryGiB * (1 << 30)), Runtimes: []string{"fake"},
		Attributes: map[string]string{"node": c.NodeName, "region": c.Region}, Gpus: b.listGPUs(time.Now()),
	}), nil
}

func validate(spec *containerv1.WorkloadSpec, maxMounts int) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	bad := func(path, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: msg})
	}
	if spec == nil {
		bad("", "required", "spec is required")
		return d
	}
	if spec.Vm != nil {
		return validateVM(spec)
	}
	if spec.WorkloadId == "" {
		bad("/workloadId", "required", "workload id is required")
	}
	if strings.TrimSpace(spec.GetImage().GetRef()) == "" {
		bad("/image/ref", "required", "an image is required")
	}
	switch spec.Architecture {
	case containerv1.Architecture_ARCHITECTURE_UNSPECIFIED, containerv1.Architecture_ARCHITECTURE_AMD64, containerv1.Architecture_ARCHITECTURE_ARM64:
	default:
		bad("/architecture", "unsupported", spec.Architecture.String()+" cannot run on fake nodes (amd64 and arm64 only)")
	}
	if spec.GetResources().GetMemoryBytes() == 0 {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/resources/memoryBytes", Code: "unbounded", Message: "no memory limit: the workload may use the whole node"})
	}
	names := map[string]bool{}
	for i, p := range spec.Ports {
		if p.Port == 0 || p.Port > 65535 {
			bad(fmt.Sprintf("/ports/%d/port", i), "range", "port must be 1–65535")
		}
		if p.Name != "" && names[p.Name] {
			bad(fmt.Sprintf("/ports/%d/name", i), "duplicate", "port name "+p.Name+" is used twice")
		}
		names[p.Name] = true
	}
	if r := spec.GetResources(); r.GetMemoryHighBytes() > 0 && r.GetMemoryBytes() != 0 && r.GetMemoryHighBytes() >= r.GetMemoryBytes() {
		bad("/resources/memoryHighBytes", "range", "the soft limit must be below the kill line memoryBytes") // as c/container (P2b)
	}
	validateMounts(spec, max(1, maxMounts), bad)
	if n := spec.GetNetwork(); n != nil && n.NetnsPath != "" && !strings.HasPrefix(n.NetnsPath, "/") {
		bad("/network/netnsPath", "pattern", "the network namespace path must be absolute")
	}
	keys := make([]string, 0, len(spec.RuntimeHints))
	for k := range spec.RuntimeHints {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !strings.HasPrefix(k, "fake/") {
			d.Ignored = append(d.Ignored, "/runtimeHints/"+k)
		}
	}
	return d
}

// validateMounts applies the volume rules every backend shares (D46): at most
// maxMounts volumes, absolute mount paths that are unique and not "/", each
// volume once.
func validateMounts(spec *containerv1.WorkloadSpec, maxMounts int, bad func(path, code, msg string)) {
	if len(spec.Mounts) > maxMounts {
		bad("/mounts", "limit", fmt.Sprintf("%d volumes requested; a workload can mount %d (raise limits.service.volumes and the backend's maxMounts)", len(spec.Mounts), maxMounts))
	}
	paths, vols := map[string]bool{}, map[string]bool{}
	for i, m := range spec.Mounts {
		at := fmt.Sprintf("/mounts/%d", i)
		if m.VolumeId == "" {
			bad(at+"/volumeId", "required", "a mount needs a volume id")
		} else if vols[m.VolumeId] {
			bad(at+"/volumeId", "duplicate", "volume "+m.VolumeId+" is mounted twice")
		}
		vols[m.VolumeId] = true
		p := path.Clean(m.Path)
		switch {
		case !strings.HasPrefix(m.Path, "/"):
			bad(at+"/path", "pattern", "mount path "+strconv.Quote(m.Path)+" must be absolute (start with /)")
		case p == "/":
			bad(at+"/path", "pattern", "a volume can't be mounted at /")
		case paths[p]:
			bad(at+"/path", "duplicate", "mount path "+p+" is used twice")
		}
		paths[p] = true
		if e := mountOwnerErr(m); e != "" {
			bad(at+"/owner", "pattern", e)
		}
	}
}

func (b *backend) Validate(_ context.Context, req *connect.Request[containerv1.ValidateRequest]) (*connect.Response[containerv1.ValidateResponse], error) {
	return connect.NewResponse(&containerv1.ValidateResponse{Diagnostics: b.check(req.Msg.Spec)}), nil
}

func (b *backend) Apply(_ context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	spec := req.Msg.Spec
	if spec.GetVm() != nil {
		w, err := b.applyVM(spec)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil
	}
	if d := b.check(spec); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	c := b.cfg.Get()
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	var w *workload
	for _, x := range b.workloads {
		if x.WorkloadID == spec.WorkloadId {
			w = x
		}
	}
	if w != nil && proto.Equal(compared(w.spec), compared(spec)) {
		if w.Frozen > 0 {
			w.Frozen = 0 // it is to run
			return connect.NewResponse(&containerv1.ApplyResponse{Workload: w.proto(now)}), b.save()
		}
		return connect.NewResponse(&containerv1.ApplyResponse{Workload: w.proto(now)}), nil // idempotent
	}
	if w != nil && b.claim(w, spec, now) {
		return connect.NewResponse(&containerv1.ApplyResponse{Workload: w.proto(now)}), b.save()
	}
	var from *checkpoint
	if r := spec.RestoreFrom; r != "" {
		if from = b.checkpoints[r]; from == nil && !c.WarmPool {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("no checkpoint %s to start from on this node (it was deleted, or taken on another node). Checkpoints live on the node that took them: delete this snapshot and take a new one", r))
		}
		if err := from.restoreMismatch(spec); err != nil && !c.WarmPool {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
	}
	ms := func(s float64) int64 { return int64(s * 1000) }
	next := &workload{PullMs: ms(c.PullSeconds), StartMs: ms(c.StartSeconds)}
	from, err := b.begin(next, spec, from, c)
	if err != nil {
		return nil, err
	}
	if w == nil {
		w = &workload{Handle: "fk-" + randHex(6), WorkloadID: spec.WorkloadId}
		b.workloads[w.Handle] = w
	}
	if from != nil { // create from a snapshot: the new workload starts with the checkpoint's files
		if _, err := copyTree(b.checkpointFiles(from.ID), b.filesDir(w.Handle)); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	w.spec, w.CreatedMs, w.StopAt, w.ExitCode = cloneSpec(spec), now.UnixMilli(), 0, 0
	w.PullMs, w.StartMs, w.StopMs, w.HealthMs = next.PullMs, next.StartMs, ms(c.StopSeconds), ms(c.HealthSeconds)
	w.Source, w.Note, w.Broken, w.Paused, w.Frozen = next.Source, next.Note, next.Broken, "", 0
	w.LogEveryMs = 0
	if c.LogLinesPerMinute > 0 {
		w.LogEveryMs = max(1, int64(60000/c.LogLinesPerMinute))
	}
	b.takeGPU(w, spec, now)
	b.initVolumes(w)
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.env.Logger.Info("applied workload", "handle", w.Handle, "image", spec.GetImage().GetRef())
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: w.proto(now)}), nil
}

func (b *backend) Watch(ctx context.Context, req *connect.Request[containerv1.WatchRequest], stream *connect.ServerStream[containerv1.WatchResponse]) error {
	f := watchFilter{}
	for _, h := range req.Msg.Handles {
		f[h] = true
	}
	ch := make(chan *containerv1.WatchResponse, 256)
	now := time.Now()
	b.mu.Lock()
	var current []*containerv1.WatchResponse
	if req.Msg.IncludeCurrent {
		for _, w := range b.sorted() {
			if len(f) == 0 || f[w.Handle] {
				current = append(current, &containerv1.WatchResponse{Type: containerv1.EventType_EVENT_TYPE_STATE, Workload: w.proto(now), TimeMs: now.UnixMilli()})
			}
		}
	}
	b.watchers[ch] = f
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if _, ok := b.watchers[ch]; ok {
			delete(b.watchers, ch)
			close(ch)
		}
		b.mu.Unlock()
	}()
	for _, ev := range current {
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.stop:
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

// look is a workload with its state, both read under the lock: Stop changes what the state is worked out from.
func (b *backend) look(handle string) (*workload, containerv1.WorkloadState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(handle)
	if err != nil {
		return nil, 0, err
	}
	st, _ := w.state(time.Now())
	return w, st, nil
}

func (b *backend) stopWorkload(handle string, code int32) (*containerv1.Workload, error) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(handle)
	if err != nil {
		return nil, err
	}
	if st, _ := w.state(now); st != containerv1.WorkloadState_WORKLOAD_STATE_EXITED && st != containerv1.WorkloadState_WORKLOAD_STATE_FAILED && w.StopAt == 0 {
		w.StopAt, w.ExitCode, w.Frozen = now.UnixMilli(), code, 0
		if err := b.save(); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return w.proto(now), nil
}

func (b *backend) Stop(_ context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	b.mu.Lock()
	vm := b.workloads[req.Msg.Handle] != nil && b.workloads[req.Msg.Handle].VM != nil
	b.mu.Unlock()
	stop := func() (*containerv1.Workload, error) { return b.stopWorkload(req.Msg.Handle, 0) }
	if vm {
		stop = func() (*containerv1.Workload, error) { return b.stopVM(req.Msg) }
	}
	w, err := stop()
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.StopResponse{Workload: w}), nil
}

func (b *backend) Signal(_ context.Context, req *connect.Request[containerv1.SignalRequest]) (*connect.Response[containerv1.SignalResponse], error) {
	code := map[string]int32{"SIGKILL": 137, "KILL": 137, "SIGTERM": 143, "TERM": 143, "SIGINT": 130, "INT": 130}[strings.ToUpper(req.Msg.Signal)]
	if code == 0 { // other signals (HUP, USR1) are delivered and ignored by the pretend process
		b.mu.Lock()
		_, err := b.get(req.Msg.Handle)
		b.mu.Unlock()
		return connect.NewResponse(&containerv1.SignalResponse{}), err
	}
	_, err := b.stopWorkload(req.Msg.Handle, code)
	return connect.NewResponse(&containerv1.SignalResponse{}), err
}

func (b *backend) Pause(_ context.Context, req *connect.Request[containerv1.PauseRequest]) (*connect.Response[containerv1.PauseResponse], error) {
	w, err := b.freeze(req.Msg.Handle, true)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.PauseResponse{Workload: w}), nil
}

func (b *backend) Unpause(_ context.Context, req *connect.Request[containerv1.UnpauseRequest]) (*connect.Response[containerv1.UnpauseResponse], error) {
	w, err := b.freeze(req.Msg.Handle, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.UnpauseResponse{Workload: w}), nil
}

func (b *backend) freeze(handle string, on bool) (*containerv1.Workload, error) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(handle)
	if err != nil {
		return nil, err
	}
	st, _ := w.state(now)
	switch {
	case on && !b.cfg.Get().Pause:
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this fake backend does not pause workloads"))
	case st != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is not running", handle))
	case on && w.hint("busy") == "true":
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is not at rest: a request on port 80 has no answer yet", handle))
	case on && len(w.GPUs) > 0:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s has a GPU, and what is in its memory cannot be held", handle))
	case on == (w.Frozen > 0):
		return w.proto(now), nil
	}
	w.Frozen = 0
	if on {
		w.Frozen = now.UnixMilli()
	}
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return w.proto(now), nil
}

func (b *backend) Delete(_ context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	delete(b.workloads, w.Handle)
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.broadcast(containerv1.EventType_EVENT_TYPE_DELETED, w, now)
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

// Reclaim takes at most a quarter of what a workload has at a time.
func (b *backend) Reclaim(_ context.Context, req *connect.Request[containerv1.ReclaimRequest]) (*connect.Response[containerv1.ReclaimResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	n := min(req.Msg.Bytes, w.stats(time.Now()).GetMemoryAnonBytes()/4)
	w.swapped += n
	return connect.NewResponse(&containerv1.ReclaimResponse{Bytes: n}), nil
}

// ListPorts says that a workload listens where its spec says it does.
func (b *backend) ListPorts(_ context.Context, req *connect.Request[containerv1.ListPortsRequest]) (*connect.Response[containerv1.ListPortsResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	out := &containerv1.ListPortsResponse{}
	for _, p := range w.spec.GetPorts() {
		out.Ports = append(out.Ports, &containerv1.ListeningPort{Port: p.Port, Protocol: p.Protocol})
	}
	return connect.NewResponse(out), nil
}

func (b *backend) Update(_ context.Context, req *connect.Request[containerv1.UpdateRequest]) (*connect.Response[containerv1.UpdateResponse], error) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	if r := req.Msg.Resources; r != nil && r.GetGpus() != w.spec.GetResources().GetGpus() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("GPUs cannot be changed while a workload runs: apply it again"))
	}
	if req.Msg.Resources != nil && len(req.Msg.Files) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("send new resources and rewritten files in separate Update calls"))
	}
	if len(req.Msg.Files) > 0 { // live reload: rewrite in place, matched by path
		if err := b.rewriteFiles(req.Msg.Handle, w.spec, req.Msg.Files); err != nil {
			return nil, err
		}
		if err := b.save(); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		return connect.NewResponse(&containerv1.UpdateResponse{Workload: w.proto(now)}), nil
	}
	w.spec.Resources = proto.Clone(req.Msg.Resources).(*containerv1.Resources)
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&containerv1.UpdateResponse{Workload: w.proto(now)}), nil
}

func (b *backend) list(labels map[string]string) []*containerv1.Workload {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*containerv1.Workload
	for _, w := range b.sorted() {
		match := true
		for k, v := range labels {
			if w.spec.Labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, w.proto(now))
		}
	}
	return out
}

func (b *backend) List(_ context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	list := b.list(req.Msg.Labels)
	if req.Msg.Paused {
		list = slices.DeleteFunc(list, func(w *containerv1.Workload) bool { return w.PausedAtMs == 0 })
	}
	return connect.NewResponse(&containerv1.ListResponse{Workloads: list}), nil
}

func (b *backend) Recover(context.Context, *connect.Request[containerv1.RecoverRequest]) (*connect.Response[containerv1.RecoverResponse], error) {
	return connect.NewResponse(&containerv1.RecoverResponse{Workloads: b.list(nil)}), nil
}

func (b *backend) Logs(ctx context.Context, req *connect.Request[containerv1.LogsRequest], stream *connect.ServerStream[containerv1.LogsResponse]) error {
	b.mu.Lock()
	w, err := b.get(req.Msg.Handle)
	if err != nil {
		b.mu.Unlock()
		return err
	}
	seen := *w // a copy: Stop changes the workload while its logs are read
	b.mu.Unlock()
	limit := int(req.Msg.TailLines)
	if hist := b.cfg.Get().LogHistory; limit == 0 || limit > hist {
		limit = hist
	}
	if limit == 0 {
		limit = -1 // logHistory 0: nothing kept, only new lines when following
	}
	now := time.Now().UnixMilli()
	from := req.Msg.SinceMs
	var first []*containerv1.LogEntry
	if limit > 0 {
		first = seen.logs(from, now+1, limit)
	}
	if len(first) > 0 {
		if err := stream.Send(&containerv1.LogsResponse{Entries: first}); err != nil {
			return err
		}
	}
	if !req.Msg.Follow {
		return nil
	}
	last := now + 1
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.stop:
			return nil
		case <-time.After(time.Duration(max(20, b.cfg.Get().TickMillis)) * time.Millisecond):
		}
		b.mu.Lock()
		_, alive := b.workloads[w.Handle]
		seen = *w
		b.mu.Unlock()
		t := time.Now().UnixMilli()
		if entries := seen.logs(last, t+1, 0); len(entries) > 0 {
			if err := stream.Send(&containerv1.LogsResponse{Entries: entries}); err != nil {
				return err
			}
		}
		last = t + 1
		if st, _ := seen.state(time.UnixMilli(t)); !alive || st == containerv1.WorkloadState_WORKLOAD_STATE_EXITED || st == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
			return nil // like docker logs -f: the stream ends with the workload
		}
	}
}

func (b *backend) Stats(ctx context.Context, req *connect.Request[containerv1.StatsRequest], stream *connect.ServerStream[containerv1.StatsResponse]) error {
	sample := func() *containerv1.StatsResponse {
		now := time.Now()
		want := map[string]bool{}
		for _, h := range req.Msg.Handles {
			want[h] = true
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		out := &containerv1.StatsResponse{TimeMs: now.UnixMilli()}
		for _, w := range b.sorted() {
			if st, _ := w.state(now); (len(want) == 0 || want[w.Handle]) && st == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
				x := w.stats(now)
				x.Gpus = b.gpuStats(w, now)
				out.Stats = append(out.Stats, x)
			}
		}
		return out
	}
	if err := stream.Send(sample()); err != nil || req.Msg.IntervalMs == 0 {
		return err
	}
	interval := time.Duration(max(req.Msg.IntervalMs, uint32(max(20, b.cfg.Get().TickMillis)))) * time.Millisecond
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.stop:
			return nil
		case <-t.C:
			if err := stream.Send(sample()); err != nil {
				return err
			}
		}
	}
}

func randHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
