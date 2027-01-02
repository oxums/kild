package docker

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/distribution/reference"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/image"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/plugins/container/internal/listen"
)

var errNotManaged = errors.New("not a c/docker workload of this instance")

type inspectDoc struct {
	ID      string `json:"Id"`
	Name    string `json:"Name"`
	Created string `json:"Created"`
	State   struct {
		Status     string `json:"Status"`
		Pid        int    `json:"Pid"`
		OOMKilled  bool   `json:"OOMKilled"`
		ExitCode   int    `json:"ExitCode"`
		Error      string `json:"Error"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		NanoCPUs    int64  `json:"NanoCpus"`
		Memory      int64  `json:"Memory"`
		PidsLimit   *int64 `json:"PidsLimit"`
		BlkioWeight uint16 `json:"BlkioWeight"`
	} `json:"HostConfig"`
}

func tsMs(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Year() < 2000 {
		return 0
	}
	return t.UnixMilli()
}

func (b *backend) owns(labels map[string]string) bool {
	return labels[labelManaged] == ID && labels[labelInstance] == b.env.InstanceID
}

// describe builds the contract's view of a managed container.
func (b *backend) describe(ctx context.Context, handle string) (*containerv1.Workload, error) {
	d, err := b.inspect(ctx, handle)
	if err != nil {
		return nil, err
	}
	if !b.owns(d.Config.Labels) {
		return nil, errNotManaged // someone else's container: never touch it
	}
	return b.fromInspect(d), nil
}

func (b *backend) inspect(ctx context.Context, handle string) (inspectDoc, error) {
	var d inspectDoc
	cl, err := b.conn()
	if err == nil {
		err = cl.do(ctx, "GET", "/containers/"+url.PathEscape(handle)+"/json", nil, nil, &d)
	}
	return d, err
}

func (b *backend) fromInspect(d inspectDoc) *containerv1.Workload {
	l := d.Config.Labels
	spec := decodeSpec(l)
	handle := strings.TrimPrefix(d.Name, "/")
	created, _ := strconv.ParseInt(l[labelCreated], 10, 64)
	if created == 0 {
		created = tsMs(d.Created)
	}
	w := &containerv1.Workload{Handle: handle, WorkloadId: spec.WorkloadId, Spec: spec, CreatedAtMs: created,
		StartedAtMs: tsMs(d.State.StartedAt), OomKilled: d.State.OOMKilled, ExitCode: int32(d.State.ExitCode), //nolint:gosec // exit codes fit
		ImageCommand: decodeImageCmd(l[labelImageCmd])}
	// The daemon's limits are the truth (Update changes them; labels are immutable).
	r := proto.Clone(spec.GetResources()).(*containerv1.Resources)
	if r == nil {
		r = &containerv1.Resources{}
	}
	r.CpuMillis, r.MemoryBytes, r.IoWeight = uint32(d.HostConfig.NanoCPUs/1_000_000), uint64(max(d.HostConfig.Memory, 0)), uint32(d.HostConfig.BlkioWeight) //nolint:gosec // daemon values fit
	if p := d.HostConfig.PidsLimit; p != nil && *p > 0 {
		r.Pids = uint32(*p) //nolint:gosec // fits
	}
	spec.Resources = r
	switch d.State.Status {
	case "created":
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STARTING
	case "running", "paused":
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
	case "restarting":
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STARTING
	case "removing", "stopping":
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
	case "exited", "stopped", "configured":
		w.State, w.FinishedAtMs = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, tsMs(d.State.FinishedAt)
		if w.StartedAtMs == 0 {
			w.State = containerv1.WorkloadState_WORKLOAD_STATE_STARTING
		}
		if w.OomKilled {
			w.Message = "killed: out of memory (raise the memory limit)"
		}
	default:
		w.State, w.Message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, "the daemon reports the container as "+d.State.Status
	}
	if d.State.Error != "" {
		w.Message = d.State.Error
		if w.State == containerv1.WorkloadState_WORKLOAD_STATE_STARTING && w.StartedAtMs == 0 {
			w.State = containerv1.WorkloadState_WORKLOAD_STATE_FAILED // the daemon does not try again by itself, and this process may not know of the start
		}
	}
	if h := d.State.Health; h != nil && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		switch h.Status {
		case "starting":
			w.Health = containerv1.Health_HEALTH_STARTING
		case "healthy":
			w.Health = containerv1.Health_HEALTH_HEALTHY
		case "unhealthy":
			w.Health = containerv1.Health_HEALTH_UNHEALTHY
		}
	}
	b.mu.Lock()
	if b.stopping[handle] && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
	}
	b.mu.Unlock()
	return w
}

// managedFilter selects this instance's objects.
func (b *backend) managedFilter(extra map[string][]string) url.Values {
	f := map[string][]string{"label": {labelManaged + "=" + ID, labelInstance + "=" + b.env.InstanceID}}
	for k, v := range extra {
		f[k] = append(f[k], v...)
	}
	data, _ := json.Marshal(f)
	return url.Values{"filters": {string(data)}}
}

// listAll returns managed workloads and applies not yet backed by a
// container, filtered by spec labels, oldest first. With an error the daemon
// did not list its containers, so some or all are missing.
func (b *backend) listAll(ctx context.Context, labels map[string]string) ([]*containerv1.Workload, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	q := b.managedFilter(nil)
	q.Set("all", "1")
	var list []struct {
		Names []string `json:"Names"`
	}
	err = cl.do(ctx, "GET", "/containers/json", q, nil, &list)
	if err != nil {
		b.env.Logger.Warn("listing containers", "err", err)
		err = connect.NewError(connect.CodeUnavailable, err)
	}
	byHandle := map[string]*containerv1.Workload{}
	for _, c := range list {
		if len(c.Names) == 0 {
			continue
		}
		// shortcut: one inspect per container (the list lacks start times and exit codes); fine for a node's worth of workloads.
		if w, err := b.describe(ctx, strings.TrimPrefix(c.Names[0], "/")); err == nil {
			byHandle[w.Handle] = w
		}
	}
	b.mu.Lock()
	for h, o := range b.ops { // an apply in flight is the truth for its handle
		byHandle[h] = o.workload()
	}
	b.mu.Unlock()
	b.attachPulls(byHandle)
	var out []*containerv1.Workload
	for _, w := range byHandle {
		match := true
		for k, v := range labels {
			if w.GetSpec().GetLabels()[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, w)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAtMs < out[j].CreatedAtMs || out[i].CreatedAtMs == out[j].CreatedAtMs && out[i].Handle < out[j].Handle
	})
	return out, err
}

func (b *backend) GetCapabilities(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	e := b.info()
	native := archEnum(e.Arch)
	if native == containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
		native = archEnum(runtime.GOARCH)
	}
	return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: &containerv1.Capabilities{
		Isolation: containerv1.Isolation_ISOLATION_PROCESS, ExecTty: true, Checkpoint: containerv1.Checkpoint_CHECKPOINT_NONE,
		LiveUpdate:  e.Engine == "docker", // Podman's compat /update is partial; limits change on redeploy
		VolumeKinds: []string{"named"}, Network: containerv1.NetworkAttachment_NETWORK_ATTACHMENT_FOREIGN,
		NativeArchitectures: []containerv1.Architecture{native}, EmulatedArchitectures: e.Emulated,
		RestartSurvival: true, MaxMounts: uint32(max(1, b.cfg.Get().MaxMounts)), //nolint:gosec // bounded by the schema
		Files: true, PortForward: true,
		MemorySoftLimit: false, MemorySoftLimitReason: softLimitReason, SwapLimit: swapLimit(e), // P2b (memory.go)
		PauseReason: noPause,
	}}), nil
}

func (b *backend) Fingerprint(context.Context, *connect.Request[containerv1.FingerprintRequest]) (*connect.Response[containerv1.FingerprintResponse], error) {
	if _, err := b.conn(); err != nil {
		return nil, err
	}
	e := b.info()
	attrs := map[string]string{"engine": e.Engine, "engineVersion": e.Version, "apiVersion": b.cfg.Get().APIVersion, "daemonApiVersion": e.APIVersion,
		"endpoint": e.Endpoint, "rootless": strconv.FormatBool(e.Rootless), "cgroupVersion": e.CgroupVersion, "cgroupDriver": e.CgroupDriver,
		"operatingSystem": e.OS, "socketIsRootEquivalent": "true", "networkLimits": "unsupported", "volumeQuotas": "unsupported"}
	if len(e.NoLimits) > 0 {
		attrs["unenforcedLimits"] = strings.Join(e.NoLimits, ",")
	}
	if len(e.Warnings) > 0 {
		attrs["setupWarnings"] = strings.Join(e.Warnings, " ")
	}
	if e.UnprivPort != "" {
		attrs["ipUnprivilegedPortStart"] = e.UnprivPort
	}
	if h, err := os.Hostname(); err == nil {
		attrs["hostname"] = h
	}
	runtimes := slices.Clone(e.Runtimes)
	sort.Strings(runtimes)
	return connect.NewResponse(&containerv1.FingerprintResponse{Os: "linux", Kernel: e.Kernel, Architecture: archEnum(e.Arch), CpuCores: e.NCPU,
		MemoryBytes: e.MemTotal, Runtimes: runtimes, Attributes: attrs}), nil
}

func (b *backend) Validate(_ context.Context, req *connect.Request[containerv1.ValidateRequest]) (*connect.Response[containerv1.ValidateResponse], error) {
	return connect.NewResponse(&containerv1.ValidateResponse{Diagnostics: validate(req.Msg.Spec, *b.cfg.Get(), b.info())}), nil
}

// ---- Apply ----

// op is an apply in flight (pull, create, start) or one that failed. It lives
// in memory: an apply interrupted by a restart is re-sent by the core.
type op struct {
	handle    string
	spec      *containerv1.WorkloadSpec
	hash      string
	state     containerv1.WorkloadState
	message   string
	createdMs int64
	auth      *containerv1.ImageAuth // for the pull, in memory only
	cancel    context.CancelFunc
	done      chan struct{}
	// localImage: start the image that is here, also with pullPolicy "always"
	localImage bool
}

func (o *op) workload() *containerv1.Workload {
	return &containerv1.Workload{Handle: o.handle, WorkloadId: o.spec.WorkloadId, State: o.state, Message: o.message,
		CreatedAtMs: o.createdMs, Spec: proto.Clone(o.spec).(*containerv1.WorkloadSpec)}
}

func (b *backend) Apply(ctx context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	spec := req.Msg.Spec
	c := b.cfg.Get()
	if d := validate(spec, *c, b.info()); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	if _, err := b.conn(); err != nil {
		return nil, err
	}
	handle, hash := handleFor(c.NamePrefix, spec.WorkloadId), specHash(spec)
	b.mu.Lock()
	prev := b.ops[handle]
	if prev != nil && prev.hash == hash && prev.state != containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
		w := prev.workload()
		b.mu.Unlock()
		return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil // idempotent
	}
	b.mu.Unlock()
	if prev != nil { // a different spec supersedes the running apply
		prev.cancel()
		<-prev.done
	}
	if d, err := b.inspect(ctx, handle); err == nil && b.owns(d.Config.Labels) && d.Config.Labels[labelHash] == hash {
		return connect.NewResponse(&containerv1.ApplyResponse{Workload: b.fromInspect(d)}), nil // idempotent
	}
	ctxOp, cancel := context.WithCancel(b.ctx)
	o := &op{handle: handle, spec: proto.Clone(spec).(*containerv1.WorkloadSpec), hash: hash, state: containerv1.WorkloadState_WORKLOAD_STATE_PENDING,
		createdMs: time.Now().UnixMilli(), auth: req.Msg.ImageAuth, cancel: cancel, done: make(chan struct{}), localImage: req.Msg.PreferLocalImage}
	b.mu.Lock()
	b.ops[handle] = o
	w := o.workload()
	b.mu.Unlock()
	go b.run(ctxOp, o)
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil
}

func (b *backend) setOp(o *op, st containerv1.WorkloadState, msg string) {
	b.mu.Lock()
	o.state, o.message = st, msg
	w := o.workload()
	b.mu.Unlock()
	b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
}

func (b *backend) run(ctx context.Context, o *op) {
	defer close(o.done)
	defer o.cancel()
	err := b.create(ctx, o)
	switch {
	case err == nil:
		b.mu.Lock()
		if b.ops[o.handle] == o {
			delete(b.ops, o.handle)
		}
		b.mu.Unlock()
		b.publish(b.ctx, o.handle, containerv1.EventType_EVENT_TYPE_STATE)
	case ctx.Err() != nil:
		// superseded, deleted or shutting down
	default:
		b.env.Logger.Warn("apply failed", "handle", o.handle, "err", err)
		b.sysLog(o.handle, "failed: "+err.Error())
		b.setOp(o, containerv1.WorkloadState_WORKLOAD_STATE_FAILED, err.Error())
		b.cleanupNetwork(o.spec)
	}
}

func (b *backend) create(ctx context.Context, o *op) error {
	c := b.cfg.Get()
	cl, err := b.conn()
	if err != nil {
		return err
	}
	ref, err := image.WithDigest(o.spec.GetImage().GetRef(), o.spec.GetImage().GetDigest())
	if err != nil {
		return err
	}
	arch := archName(o.spec.Architecture)
	b.setOp(o, containerv1.WorkloadState_WORKLOAD_STATE_CREATING, "pulling "+ref)
	if err := b.ensureImage(ctx, cl, ref, arch, o.handle, o.localImage, o.auth); err != nil {
		return err
	}
	p := plan{Instance: b.env.InstanceID, Handle: o.handle, Image: ref, Volumes: map[string]string{}, NoLimits: b.info().NoLimits}
	if len(p.NoLimits) > 0 {
		b.sysLog(o.handle, "running without "+strings.Join(p.NoLimits, ", ")+" limits: "+strings.Join(b.info().Warnings, " "))
	}
	p.Hostname = hostnameOf(o.spec, o.handle)
	p.Aliases = []string{p.Hostname}
	if c.AliasDomain != "" {
		p.Aliases = append(p.Aliases, p.Hostname+"."+c.AliasDomain)
	}
	if c.NetworkPerEnvironment {
		if p.Network, err = b.ensureNetwork(ctx, cl, o.spec.Labels[labelEnvironment]); err != nil {
			return err
		}
	}
	// Stop-before-start: a workload being replaced is removed first, so a
	// volume never has two writers.
	if err := b.removeContainer(ctx, cl, o.handle, o.spec, true); err != nil {
		return fmt.Errorf("remove the previous version of this workload: %w", err)
	}
	for _, m := range o.spec.Mounts {
		name, err := b.ensureVolume(ctx, cl, m.VolumeId, o.handle)
		if err != nil {
			return err
		}
		p.Volumes[m.VolumeId] = name
	}
	b.setOp(o, containerv1.WorkloadState_WORKLOAD_STATE_STARTING, "")
	body := buildCreate(o.spec, p, *c, o.hash, time.UnixMilli(o.createdMs))
	var img struct {
		Config struct{ Entrypoint, Cmd, Env []string } `json:"Config"`
	}
	if cl.do(ctx, "GET", "/images/"+ref+"/json", nil, nil, &img) == nil {
		if v := encodeImageCmd(append(img.Config.Entrypoint, img.Config.Cmd...)); v != "" {
			body.Labels[labelImageCmd] = v
		}
		for _, k := range sortedKeys(o.spec.EnvDefaults) { // advice, where nobody says it
			has := func(kv string) bool { return strings.HasPrefix(kv, k+"=") }
			if !slices.ContainsFunc(img.Config.Env, has) && !slices.ContainsFunc(body.Env, has) {
				body.Env = append(body.Env, k+"="+o.spec.EnvDefaults[k])
			}
		}
	} else {
		img.Config.Env = []string{gpu.Visible} // nobody knows what it asks for
	}
	for _, kv := range gpu.Void(img.Config.Env) { // the daemon adds the image's own variables to these
		if !slices.Contains(body.Env, kv) {
			body.Env = append(body.Env, kv)
		}
	}
	q := url.Values{"name": {o.handle}}
	if arch != "" {
		q.Set("platform", "linux/"+arch)
	}
	if err := cl.do(ctx, "POST", b.createPath(&body), q, body, nil); err != nil {
		if isStatus(err, http.StatusConflict) {
			return fmt.Errorf("a container named %s already exists and is not one of this Kild instance's workloads (%v). Rename or remove it (`docker rm %s` after checking it is unused), or change namePrefix", o.handle, err, o.handle)
		}
		return explainCreate(err)
	}
	if len(o.spec.Files) > 0 {
		data, err := filesTar(o.spec.Files)
		if err == nil {
			err = cl.do(ctx, "PUT", "/containers/"+url.PathEscape(o.handle)+"/archive", url.Values{"path": {"/"}}, strings.NewReader(string(data)), nil)
		}
		if err != nil {
			b.discard(o.handle)
			return fmt.Errorf("write file mounts into the container: %w", err)
		}
	}
	for _, n := range c.AttachNetworks {
		err := cl.do(ctx, "POST", "/networks/"+url.PathEscape(n)+"/connect", nil, map[string]any{"Container": o.handle, "EndpointConfig": map[string]any{"Aliases": p.Aliases}}, nil)
		if err != nil {
			b.discard(o.handle)
			return fmt.Errorf("join network %s (attachNetworks): %w. Create it (`docker network create %s`) or remove it from attachNetworks", n, err, n)
		}
	}
	if err := cl.do(ctx, "POST", "/containers/"+url.PathEscape(o.handle)+"/start", nil, nil, nil); err != nil {
		b.discard(o.handle)
		return explainCreate(err)
	}
	b.sysLog(o.handle, "started on "+b.info().Engine)
	if body.Healthcheck != nil && b.info().Engine == "podman" {
		go b.checkSoon(o.handle, *body.Healthcheck)
	}
	return nil
}

// checkSoon has Podman run the health check every StartInterval until it passes:
// its own timer has only the one interval, 30 s for a liveness check. Podman counts
// no failure within the start period. A check that timed out answers 500; any other
// error ends this (the container is gone, or this Podman cannot): the timer goes on.
func (b *backend) checkSoon(handle string, hc healthConfig) {
	for end := time.Now().Add(time.Duration(hc.StartPeriod)); time.Now().Before(end); {
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(time.Duration(hc.StartInterval)):
		}
		cl, err := b.conn()
		if err != nil {
			return
		}
		var got struct {
			Status string `json:"Status"`
		}
		if err := cl.do(b.ctx, "GET", "!/v4.0.0/libpod/containers/"+url.PathEscape(handle)+"/healthcheck", nil, nil, &got); err != nil && !isStatus(err, http.StatusInternalServerError) || got.Status == "healthy" {
			return
		}
	}
}

// startIntervalAPI is the first Engine API with a health check's StartInterval;
// a daemon drops the field from older requests.
const startIntervalAPI = 44

// createPath asks for that version when the daemon has it and the container has
// a health check: every other call stays on the configured one.
func (b *backend) createPath(body *createBody) string {
	if e := b.info(); body.Healthcheck != nil && e.Engine == "docker" && apiMinor(e.APIVersion) >= startIntervalAPI {
		body.Healthcheck.Interval = body.Healthcheck.steady // StartInterval sees the start
		if apiMinor(b.cfg.Get().APIVersion) < startIntervalAPI {
			return fmt.Sprintf("!/v1.%d/containers/create", startIntervalAPI)
		}
	}
	return "/containers/create"
}

func (b *backend) discard(handle string) {
	if cl, err := b.conn(); err == nil {
		_ = cl.do(context.WithoutCancel(b.ctx), "DELETE", "/containers/"+url.PathEscape(handle), url.Values{"force": {"1"}}, nil, nil)
	}
}

func explainCreate(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no space left"):
		return fmt.Errorf("the daemon's disk is full: %w. Free space (docker system df shows what uses it) and redeploy", err)
	case strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file or directory") && strings.Contains(msg, "exec"):
		return fmt.Errorf("the start command was not found in the image: %w. Check the custom start command or the image's entrypoint", err)
	case strings.Contains(msg, "permission denied") && strings.Contains(msg, "exec"):
		return fmt.Errorf("the start command is not executable for the workload's user: %w", err)
	case strings.Contains(msg, "systemd not supported"):
		return fmt.Errorf("%w. The OCI runtime (crun) was built without systemd support, but the daemon uses the systemd cgroup manager, so no container can start (`podman run --rm alpine true` fails the same way). "+
			"Fix: set cgroup_manager = \"cgroupfs\" under [engine] in /etc/containers/containers.conf (rootless: ~/.config/containers/containers.conf) and restart the socket "+
			"(`sudo systemctl restart podman.socket`), or install a crun built with systemd (apt-get install -y crun from your distribution)", err)
	case strings.Contains(msg, "unknown or invalid runtime"):
		return fmt.Errorf("%w. The runtime setting names a runtime the daemon does not have: register it in /etc/docker/daemon.json (\"runtimes\") or clear the setting", err)
	case strings.Contains(msg, "cgroup") && (strings.Contains(msg, "rootless") || strings.Contains(msg, "controller")):
		return fmt.Errorf("%w. Rootless containers need cgroup v2 controllers delegated to the user: see the setup warning in Fingerprint (setupWarnings) or the Test connection result", err)
	}
	return err
}

// ensureImage pulls ref into the daemon's image store unless it is already
// there for arch (pullPolicy "missing"; digest-pinned refs never re-pull, nor
// does a service that wakes: local).
func (b *backend) ensureImage(ctx context.Context, cl *client, ref, arch, handle string, local bool, login *containerv1.ImageAuth) error {
	c := b.cfg.Get()
	start := time.Now()
	fold := newPullFold(ref, start)
	if local || c.PullPolicy != "always" || strings.Contains(ref, "@sha256:") {
		var img struct {
			Architecture string `json:"Architecture"`
		}
		err := cl.do(ctx, "GET", "/images/"+ref+"/json", nil, nil, &img)
		if err == nil && (arch == "" || ociArchName(img.Architecture) == arch) {
			fold.p.Cached = true
			fold.finish(nil)
			b.setPull(handle, fold.p)
			return nil
		}
	}
	b.setPull(handle, fold.p)
	err := b.pullImage(ctx, cl, ref, arch, handle, login, fold)
	fold.finish(err)
	b.setPull(handle, fold.p)
	if err == nil {
		b.sysLog(handle, fmt.Sprintf("pulled %s in %s", ref, time.Since(start).Round(time.Millisecond)))
	}
	return err
}

// pullImage pulls ref, folding the daemon's progress into fold and publishing
// it at most every pullProgressMs.
func (b *backend) pullImage(ctx context.Context, cl *client, ref, arch, handle string, login *containerv1.ImageAuth, fold *pullFold) error {
	c := b.cfg.Get()
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return err
	}
	q := url.Values{"fromImage": {named.Name()}}
	if d, ok := named.(reference.Digested); ok {
		q.Set("tag", d.Digest().String())
	} else if t, ok := named.(reference.Tagged); ok {
		q.Set("tag", t.Tag())
	}
	if arch != "" {
		q.Set("platform", "linux/"+arch)
	}
	hdr := http.Header{}
	if auth, err := registryAuth(c.RegistryAuth, reference.Domain(named), login); err != nil {
		return err
	} else if auth != "" {
		hdr.Set("X-Registry-Auth", auth)
	}
	stall := time.Duration(cmp.Or(c.PullStallMs, 120_000)) * time.Millisecond
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stalled := time.AfterFunc(max(stall, 1), func() {
		if stall > 0 {
			cancel(&image.Stalled{For: stall})
		}
	})
	defer stalled.Stop()
	ended := func(err error) error {
		if st := (*image.Stalled)(nil); errors.As(context.Cause(ctx), &st) {
			for _, l := range fold.p.Layers {
				st.Done, st.Total = st.Done+l.Current, st.Total+l.Total
			}
			return fmt.Errorf("pull %s: %w", ref, st)
		}
		return err
	}
	res, err := cl.send(ctx, cl.stream, "POST", "/images/create", q, nil, hdr)
	if err != nil {
		return ended(explainPull(ref, err))
	}
	defer func() { _ = res.Body.Close() }()
	dec := json.NewDecoder(res.Body)
	every, last := time.Duration(c.PullProgressMs)*time.Millisecond, time.Now()
	for { // the daemon reports pull errors inside a 200 progress stream
		var m pullMsg
		if err := dec.Decode(&m); err != nil {
			break
		}
		if m.Error != "" {
			return ended(explainPull(ref, errors.New(m.Error)))
		}
		fold.add(m)
		if stall > 0 { // unpacking says little of how far it is, so only the timeout of the start ends that
			if fold.p.Phase == "extracting" {
				stalled.Stop()
			} else {
				stalled.Reset(stall)
			}
		}
		if time.Since(last) >= every {
			last = time.Now()
			b.setPull(handle, fold.p)
		}
	}
	return ended(ctx.Err())
}

func explainPull(ref string, err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "HTTP response to HTTPS client"):
		return fmt.Errorf("pull %s: %w. The registry speaks plain HTTP: add its host to \"insecure-registries\" in /etc/docker/daemon.json and restart Docker, "+
			"or for Podman add [[registry]] location=\"<host>\" insecure=true to /etc/containers/registries.conf", ref, err)
	case strings.Contains(msg, "unauthorized") || strings.Contains(msg, "denied") || strings.Contains(msg, "authentication required") ||
		strings.Contains(msg, "no basic auth credentials"): // AWS, and a registry with a password file
		return fmt.Errorf("pull %s: %w. Add a login for %s in Settings → Registries", ref, err, hostOf(ref))
	case strings.Contains(msg, "no matching manifest"): // before "not found", which Docker's containerd image store says here too
		return fmt.Errorf("pull %s: %w. The image has no build for this architecture: pick an image that does, or set the service's architecture", ref, err)
	case strings.Contains(msg, "not found") || strings.Contains(msg, "manifest unknown"):
		return fmt.Errorf("pull %s: %w. Check the image name and tag", ref, err)
	case strings.Contains(msg, "no space left"):
		return fmt.Errorf("pull %s: %w. The daemon's disk is full: `docker system df` shows what uses it and `docker image prune` removes the untagged ones (with -a also those of sleeping services, which then pull them again when they wake); then redeploy", ref, err)
	case strings.Contains(msg, "toomanyrequests"):
		return fmt.Errorf("pull %s: %w. The registry rate-limited pulls (Docker Hub limits anonymous pulls): add a login for %s in Settings → Registries, or wait and redeploy", ref, err, hostOf(ref))
	case strings.Contains(msg, "no such host") || strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "network is unreachable") || strings.Contains(msg, "TLS handshake timeout") || strings.Contains(msg, "connection reset"):
		return fmt.Errorf("pull %s: %w. The daemon cannot reach the registry: check this server's internet connection and DNS (`resolvectl status`), "+
			"and a proxy the daemon needs (`systemctl show docker --property Environment`); then redeploy", ref, err)
	case strings.Contains(msg, "x509") || strings.Contains(msg, "certificate"):
		return fmt.Errorf("pull %s: %w. The registry's TLS certificate is not trusted: put its CA in /etc/docker/certs.d/<host>/ca.crt and redeploy", ref, err)
	}
	return fmt.Errorf("pull %s: %w", ref, err)
}

// hostOf is the registry of a normalised reference.
func hostOf(ref string) string {
	host, _, _ := strings.Cut(ref, "/")
	return host
}

// registryAuth is the X-Registry-Auth header for host: the login the core
// looked up for this image, else one of a Docker config.json. The daemon
// sends it to that host only.
func registryAuth(raw, host string, login *containerv1.ImageAuth) (string, error) {
	regs, err := image.WithDockerConfig(nil, raw)
	if login.GetPassword() != "" && image.LoginHost(login.Server) == image.LoginHost(host) {
		regs, err = []image.Registry{{Host: host, Username: login.Username, Password: login.Password}}, nil
	}
	if err != nil || len(regs) == 0 {
		return "", err
	}
	for _, r := range regs {
		if !strings.EqualFold(r.Host, host) {
			continue
		}
		a := map[string]string{"serveraddress": host, "username": r.Username, "password": r.Password}
		if r.Username == "" { // an identity token (see image.WithDockerConfig)
			a = map[string]string{"serveraddress": host, "identitytoken": r.Password}
		}
		data, _ := json.Marshal(a)
		return base64.URLEncoding.EncodeToString(data), nil
	}
	return "", nil
}

type objectDoc struct {
	Labels     map[string]string          `json:"Labels"`
	Containers map[string]json.RawMessage `json:"Containers"`
}

// ensureNetwork makes the environment's bridge network.
func (b *backend) ensureNetwork(ctx context.Context, cl *client, env string) (string, error) {
	c := b.cfg.Get()
	if env == "" {
		env = "default"
	}
	name := objName(c.NamePrefix, "env", env)
	var n objectDoc
	err := cl.do(ctx, "GET", "/networks/"+url.PathEscape(name), nil, nil, &n)
	if err == nil {
		if !b.owns(n.Labels) {
			return "", fmt.Errorf("a network named %s exists but was not created by this Kild instance: rename or remove it, or change namePrefix", name)
		}
		return name, nil
	}
	if !isStatus(err, http.StatusNotFound) {
		return "", err
	}
	body := map[string]any{"Name": name, "Driver": c.NetworkDriver, "CheckDuplicate": true,
		"Labels": map[string]string{labelManaged: ID, labelInstance: b.env.InstanceID, labelEnvironment: env}}
	if err := cl.do(ctx, "POST", "/networks/create", nil, body, nil); err != nil && !isStatus(err, http.StatusConflict) {
		return "", fmt.Errorf("create network %s: %w", name, err)
	}
	return name, nil
}

// removeNetworkIfEmpty removes an environment network once nothing uses it.
func (b *backend) removeNetworkIfEmpty(ctx context.Context, cl *client, env string) {
	if env == "" {
		env = "default"
	}
	name := objName(b.cfg.Get().NamePrefix, "env", env)
	var n objectDoc
	if cl.do(ctx, "GET", "/networks/"+url.PathEscape(name), nil, nil, &n) != nil || !b.owns(n.Labels) || len(n.Containers) > 0 {
		return
	}
	_ = cl.do(ctx, "DELETE", "/networks/"+url.PathEscape(name), nil, nil, nil) // in use again meanwhile: the daemon refuses, which is right
}

// ensureVolume makes the named volume for a Kild volume and enforces one writer.
// Volumes are never removed by c/docker: their data outlives workloads.
func (b *backend) ensureVolume(ctx context.Context, cl *client, volumeID, handle string) (string, error) {
	c := b.cfg.Get()
	name := objName(c.NamePrefix, "vol", volumeID)
	var v objectDoc
	err := cl.do(ctx, "GET", "/volumes/"+url.PathEscape(name), nil, nil, &v)
	switch {
	case err == nil && !b.owns(v.Labels):
		return "", fmt.Errorf("a volume named %s exists but was not created by this Kild instance: refusing to mount someone else's data. Rename it or change namePrefix", name)
	case isStatus(err, http.StatusNotFound):
		body := map[string]any{"Name": name, "Driver": c.VolumeDriver,
			"Labels": map[string]string{labelManaged: ID, labelInstance: b.env.InstanceID, labelVolume: volumeID}}
		if err := cl.do(ctx, "POST", "/volumes/create", nil, body, nil); err != nil {
			return "", fmt.Errorf("create volume %s: %w", name, err)
		}
	case err != nil:
		return "", err
	}
	if c.SingleWriter {
		data, _ := json.Marshal(map[string][]string{"volume": {name}})
		var users []struct {
			Names []string `json:"Names"`
		}
		if err := cl.do(ctx, "GET", "/containers/json", url.Values{"filters": {string(data)}}, nil, &users); err == nil {
			for _, u := range users {
				if len(u.Names) > 0 && strings.TrimPrefix(u.Names[0], "/") != handle {
					return "", fmt.Errorf("volume %s is mounted by running container %s: a volume has one writer. Stop that workload first", volumeID, strings.TrimPrefix(u.Names[0], "/"))
				}
			}
		}
	}
	return name, nil
}

// removeContainer stops (with the spec's grace) and removes a managed
// container. Missing is fine; someone else's container is refused.
func (b *backend) removeContainer(ctx context.Context, cl *client, handle string, spec *containerv1.WorkloadSpec, graceful bool) error {
	ctx = context.WithoutCancel(ctx)
	if _, err := b.describe(ctx, handle); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	}
	if graceful {
		secs := int((stopGrace(spec, *b.cfg.Get(), 0) + time.Second - 1) / time.Second)
		_ = b.stopCall(ctx, cl, handle, secs)
	}
	err := cl.do(ctx, "DELETE", "/containers/"+url.PathEscape(handle), url.Values{"force": {"1"}}, nil, nil)
	if err != nil && !isStatus(err, http.StatusNotFound) {
		return err
	}
	b.mu.Lock()
	delete(b.stopping, handle)
	b.mu.Unlock()
	return nil
}

// noPause: the daemon could pause a container, but Kild does not see what
// arrives for it on the daemon's own networks, so nothing would wake it and
// whoever calls it would wait for good.
const noPause = "Kild does not see the traffic on Docker's and Podman's own networks, so nothing would wake a paused service. A sleeping one is stopped"

// stopCall asks the daemon to stop with a grace of secs; it blocks until then.
func (b *backend) stopCall(ctx context.Context, cl *client, handle string, secs int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(secs)*time.Second+time.Duration(b.cfg.Get().RequestTimeoutMs)*time.Millisecond)
	defer cancel()
	if d, err := b.inspect(ctx, handle); err == nil && d.State.Status == "paused" { // by hand: it never sees the signal, and Podman refuses to stop it
		_ = cl.do(ctx, "POST", "/containers/"+url.PathEscape(handle)+"/unpause", nil, nil, nil)
	}
	res, err := cl.send(ctx, cl.stream, "POST", "/containers/"+url.PathEscape(handle)+"/stop", url.Values{"t": {strconv.Itoa(secs)}}, nil, nil)
	if err != nil {
		if isStatus(err, http.StatusNotModified) {
			return nil
		}
		return err
	}
	return res.Body.Close()
}

// ---- the rest of the contract ----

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
		ws, _ := b.listAll(ctx, nil)
		for _, w := range ws {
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

// ListPorts reads what listens in a container's network namespace (D507). The
// daemon names the process, and its /proc is here only when the daemon is: Kild
// may be in a container itself, and the daemon on another machine or in a VM
// (Docker Desktop), where that number is somebody else's process or nobody's.
func (b *backend) ListPorts(ctx context.Context, req *connect.Request[containerv1.ListPortsRequest]) (*connect.Response[containerv1.ListPortsResponse], error) {
	d, err := b.inspect(ctx, req.Msg.Handle)
	if err == nil && !b.owns(d.Config.Labels) {
		err = errNotManaged
	}
	if err != nil {
		return nil, notFound(req.Msg.Handle, err)
	}
	if pid := d.State.Pid; pid > 0 {
		cg, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
		if err != nil || d.ID == "" || !strings.Contains(string(cg), d.ID) { // both engines name a container's cgroup after its id
			return nil, connect.NewError(connect.CodeUnimplemented, errors.New("the daemon's processes are not on this machine, so what listens in them cannot be read"))
		}
	}
	return listen.Ports(req.Msg.Handle, d.State.Pid)
}

func notFound(handle string, err error) error {
	if isStatus(err, http.StatusNotFound) || errors.Is(err, errNotManaged) {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("no workload %q", handle))
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	return connect.NewError(connect.CodeInternal, err)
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
		b.cleanupNetwork(o.spec)
	}
}

// cleanupNetwork removes the spec's environment network when nothing uses it
// any more (an apply that failed or was cancelled before its container ran).
func (b *backend) cleanupNetwork(spec *containerv1.WorkloadSpec) {
	if cl, err := b.conn(); err == nil && b.cfg.Get().NetworkPerEnvironment {
		b.removeNetworkIfEmpty(context.WithoutCancel(b.ctx), cl, spec.GetLabels()[labelEnvironment])
	}
}

func (b *backend) Stop(ctx context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	h := req.Msg.Handle
	if w := b.opWorkload(h); w != nil { // still pulling or failed: cancel the apply
		b.cancelOp(h)
		if _, err := b.describe(ctx, h); err != nil { // nothing created yet
			w.State = containerv1.WorkloadState_WORKLOAD_STATE_EXITED
			return connect.NewResponse(&containerv1.StopResponse{Workload: w}), nil
		}
	}
	w, err := b.describe(ctx, h)
	if err != nil {
		return nil, notFound(h, err)
	}
	if w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || w.State == containerv1.WorkloadState_WORKLOAD_STATE_STARTING {
		cl, _ := b.conn()
		grace := stopGrace(w.Spec, *b.cfg.Get(), req.Msg.GracePeriodMs)
		secs := int((grace + time.Second - 1) / time.Second)
		b.mu.Lock()
		b.stopping[h] = true
		b.mu.Unlock()
		b.sysLog(h, fmt.Sprintf("stopping: sent %s, killing after %s", cmpOr(w.Spec.GetStop().GetSignal(), "the stop signal"), grace))
		go func() { // the daemon sends the stop signal, then SIGKILL after the grace period
			if err := b.stopCall(b.ctx, cl, h, secs); err != nil && b.ctx.Err() == nil {
				b.env.Logger.Warn("stop", "handle", h, "err", err)
			}
			b.mu.Lock()
			delete(b.stopping, h)
			b.mu.Unlock()
			b.publish(b.ctx, h, containerv1.EventType_EVENT_TYPE_STATE)
		}()
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
		b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
	}
	return connect.NewResponse(&containerv1.StopResponse{Workload: w}), nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (b *backend) Signal(ctx context.Context, req *connect.Request[containerv1.SignalRequest]) (*connect.Response[containerv1.SignalResponse], error) {
	if !signalPattern.MatchString(req.Msg.Signal) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unknown signal %q", req.Msg.Signal))
	}
	if _, err := b.describe(ctx, req.Msg.Handle); err != nil {
		return nil, notFound(req.Msg.Handle, err)
	}
	cl, _ := b.conn()
	err := cl.do(ctx, "POST", "/containers/"+url.PathEscape(req.Msg.Handle)+"/kill", url.Values{"signal": {req.Msg.Signal}}, nil, nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("signal %s: %w", req.Msg.Signal, err))
	}
	return connect.NewResponse(&containerv1.SignalResponse{}), nil
}

func (b *backend) Delete(ctx context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	h := req.Msg.Handle
	last := b.opWorkload(h)
	b.cancelOp(h)
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	if w, err := b.describe(ctx, h); err == nil {
		last = w
	} else if !isStatus(err, http.StatusNotFound) && !errors.Is(err, errNotManaged) {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if last == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no workload %q", h))
	}
	b.removeHelper(ctx, cl, h)
	if err := b.removeContainer(ctx, cl, h, last.Spec, false); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.cleanupNetwork(last.GetSpec())
	b.mu.Lock()
	delete(b.sysLogs, h)
	delete(b.pulls, h)
	b.mu.Unlock()
	b.broadcast(containerv1.EventType_EVENT_TYPE_DELETED, last)
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

func (b *backend) Update(ctx context.Context, req *connect.Request[containerv1.UpdateRequest]) (*connect.Response[containerv1.UpdateResponse], error) {
	r := req.Msg.Resources
	if r.GetGpus() > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(noGPU))
	}
	if m := r.GetMemoryBytes(); m != 0 && m < 6<<20 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the smallest memory limit is 6 MiB"))
	}
	if _, err := b.describe(ctx, req.Msg.Handle); err != nil {
		return nil, notFound(req.Msg.Handle, err)
	}
	pids := int64(b.cfg.Get().DefaultPids)
	if r.GetPids() > 0 {
		pids = int64(r.GetPids())
	}
	body := map[string]any{"NanoCpus": int64(r.GetCpuMillis()) * 1_000_000, "PidsLimit": pids, "BlkioWeight": r.GetIoWeight()}
	if m := r.GetMemoryBytes(); m > 0 {
		body["Memory"], body["MemorySwap"] = m, swapNow(r)
	}
	cl, _ := b.conn()
	if err := cl.do(ctx, "POST", "/containers/"+url.PathEscape(req.Msg.Handle)+"/update", nil, body, nil); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("live limit change refused: %w. Redeploy to apply it", err))
	}
	w, err := b.describe(ctx, req.Msg.Handle)
	if err != nil {
		return nil, notFound(req.Msg.Handle, err)
	}
	return connect.NewResponse(&containerv1.UpdateResponse{Workload: w}), nil
}

func (b *backend) List(ctx context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	ws, err := b.listAll(ctx, req.Msg.Labels)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.ListResponse{Workloads: ws}), nil
}

func (b *backend) Recover(ctx context.Context, _ *connect.Request[containerv1.RecoverRequest]) (*connect.Response[containerv1.RecoverResponse], error) {
	ws, err := b.listAll(ctx, nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&containerv1.RecoverResponse{Workloads: ws}), nil
}

// encodeImageCmd is the label value for an image's own command: "" when it
// has none or it is too long for a label (terminals then fall back).
func encodeImageCmd(cmd []string) string {
	if len(cmd) == 0 {
		return ""
	}
	b, err := json.Marshal(cmd)
	if err != nil || len(b) > 2048 {
		return ""
	}
	return string(b)
}

func decodeImageCmd(v string) []string {
	var cmd []string
	if v != "" {
		_ = json.Unmarshal([]byte(v), &cmd)
	}
	return cmd
}
