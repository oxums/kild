package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// SandboxCreate makes a sandbox.
type SandboxCreate struct {
	Name           string            `json:"name,omitempty" maxLength:"63" doc:"Display name. Default: the id's last characters."`
	Image          string            `json:"image,omitempty" maxLength:"500" doc:"Image to start from. Default: sandbox.image. Ignored with snapshot."`
	Snapshot       string            `json:"snapshot,omitempty" doc:"Start from this snapshot instead: its memory and files, exactly as they were."`
	FilesOnly      bool              `json:"filesOnly,omitempty" doc:"With snapshot: take its files and not its memory, so its processes start anew. For memory that cannot go on, such as after the machine got another kernel. Only on c/microvm."`
	CPU            float64           `json:"cpu,omitempty" minimum:"0" doc:"vCPUs. Default: sandbox.cpu.default (with snapshot: the snapshot's); at most sandbox.cpu.max."`
	MemoryBytes    int64             `json:"memoryBytes,omitempty" minimum:"0" doc:"Default: sandbox.memory.default (with snapshot: the snapshot's, and never less); at most sandbox.memory.max."`
	Network        string            `json:"network,omitempty" enum:"isolated,private,none," doc:"Default: sandbox.network (with snapshot: the snapshot's; a snapshot saved with none cannot start networked, nor the other way round)."`
	Node           string            `json:"node,omitempty" maxLength:"64" doc:"The machine it runs on: auto (the ready one with the most free memory), server (the server's own), or a node's name or id. Default: sandbox.backend when set, else sandbox.node. A sandbox started from a snapshot runs where the snapshot is."`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty" minimum:"0" doc:"Lifetime before sandbox.timeout_action. Default: sandbox.timeout; at most sandbox.timeout_max."`
	Env            map[string]string `json:"env,omitempty" doc:"Environment variables of its main process and every command. With snapshot: every command gets them, but the restored main process keeps the environment it was saved with."`
	Metadata       map[string]string `json:"metadata,omitempty" doc:"Your own key/values, returned as given."`
	// What its timeout does, for this sandbox only (sandbox.timeout_action is the default).
	DeleteOnTimeout      bool `json:"deleteOnTimeout,omitempty" doc:"Delete it when its timeout runs out, instead of what sandbox.timeout_action says (pause, by default)."`
	SnapshotBeforeDelete bool `json:"snapshotBeforeDelete,omitempty" doc:"When its timeout deletes it, save a snapshot first (a checkpoint you can start a new sandbox from). Needs a backend that checkpoints (c/gvisor, c/microvm); elsewhere it is deleted without one."`
	RunForever           bool `json:"runForever,omitempty" doc:"No timeout pauses or deletes it until somebody deletes it. Needs sandbox.run_forever."`
	// For Kild's own callers (dev boxes, core/coding), never the API:
	ID             string  `json:"-"` // its id, chosen up front (a volume is leased to it before it starts); "" makes one
	Mounts         []Mount `json:"-"` // volumes it mounts, leased to ID by the caller
	PauseOnTimeout bool    `json:"-"` // its timeout pauses it whatever sandbox.timeout_action says (deleted only when it cannot pause)
	OnlyCopy       bool    `json:"-"` // somebody's files are in it and nowhere else: no timeout and no retention deletes it
	// GPU is one that it gets for itself. The caller found out that it may (gpu.allowed).
	GPU gpu.Request `json:"-"`
	// EgressAllow limits what it reaches to these names and ranges, inside the
	// project's own egress policy (coding tasks, D354); nil: only the project's.
	EgressAllow []string `json:"-"`
}

// Mount is a volume a sandbox mounts. The caller creates the volume and takes
// its lease for the sandbox's id first (core/coding's dev boxes).
type Mount struct {
	VolumeID string `json:"volumeId"`
	Path     string `json:"path"`
	Lease    uint64 `json:"lease,omitempty"`
}

var nameGrammar = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,62}$`)

// Create stores the sandbox and starts it in the background; wait blocks until it runs or fails.
func (m *Manager) Create(ctx context.Context, env Env, actor string, req SandboxCreate, wait bool) (*Sandbox, error) {
	chain := env.chain()
	if !SetEnabled.Get(m.cfg, chain) {
		return nil, problem(403, "sandboxes_disabled", "Sandboxes are off here", "sandbox.enabled is off for this environment. An admin can turn it on in Settings → Config.")
	}
	if req.Name != "" && !nameGrammar.MatchString(req.Name) {
		return nil, problem(422, "invalid", "Name not valid", "Use 1-63 letters, digits, spaces, '.', '_' and '-', starting with a letter or digit.")
	}
	if req.RunForever {
		if err := m.mayRunForever(chain); err != nil {
			return nil, err
		}
	}
	now := m.o.Now().UTC()
	id := req.ID
	if id == "" {
		id = domain.NewID("sandbox")
	}
	rec := &record{WorkspaceID: env.WorkspaceID, Mounts: req.Mounts, PauseOnTimeout: req.PauseOnTimeout, OnlyCopy: req.OnlyCopy, GPU: req.GPU, EgressAllow: req.EgressAllow, Sandbox: Sandbox{ID: id, EnvironmentID: env.ID, ProjectID: env.ProjectID, Name: req.Name,
		Image: strings.TrimSpace(req.Image), CPU: req.CPU, MemoryBytes: req.MemoryBytes, Network: req.Network, Metadata: req.Metadata, State: StateCreating,
		DeleteOnTimeout: req.DeleteOnTimeout, SnapshotBeforeDelete: req.SnapshotBeforeDelete, RunForever: req.RunForever,
		Message: "Starting", CreatedBy: actor, CreatedAt: now}}
	if req.Snapshot != "" {
		snap, err := m.loadSnapshot(ctx, req.Snapshot)
		if err != nil {
			return nil, err
		}
		if snap.EnvironmentID != env.ID {
			return nil, problem(404, "not_found", "No such snapshot here", req.Snapshot+" belongs to another environment.")
		}
		if err := m.restorable(ctx, snap, req); err != nil {
			return nil, err
		}
		if err := m.onSnapshotNode(snap, req.Node); err != nil {
			return nil, err
		}
		rec.Image, rec.Backend, rec.FromSnapshot, rec.Command = snap.Image, snap.Backend, snap.ID, snap.Command
		rec.CPU, rec.MemoryBytes = firstNonZero(rec.CPU, snap.CPU), firstNonZero(rec.MemoryBytes, snap.MemoryBytes)
		rec.Network = firstNonZero(rec.Network, snap.Network)
		rec.Message, rec.FromFiles = "Starting from snapshot "+snap.Name, req.FilesOnly
	} else if req.FilesOnly {
		return nil, problem(422, "invalid", "No snapshot to take files from", "filesOnly is about a snapshot's files. Name the snapshot too, or leave filesOnly out.")
	}
	if rec.Image == "" {
		rec.Image = setImage.Get(m.cfg, chain)
	}
	if rec.Name == "" {
		rec.Name = rec.ID[len(rec.ID)-6:]
	}
	if rec.Network == "" {
		rec.Network = setNetwork.Get(m.cfg, chain)
	}
	if rec.Backend == "" {
		b, err := m.place(ctx, rec, req.Node)
		if err != nil {
			return nil, err
		}
		rec.Backend = b
	}
	rec.CPU = firstNonZero(rec.CPU, setCPU.Get(m.cfg, chain))
	rec.MemoryBytes = firstNonZero(rec.MemoryBytes, int64(setMemory.Get(m.cfg, chain)))
	if mx := setCPUMax.Get(m.cfg, chain); rec.CPU > mx {
		return nil, problem(422, "too_large", "Too many vCPUs", fmt.Sprintf("Asked for %g vCPUs; sandbox.cpu.max allows %g here. Ask for less, or raise the setting.", rec.CPU, mx))
	}
	if mx := int64(setMemoryMax.Get(m.cfg, chain)); rec.MemoryBytes > mx {
		return nil, problem(422, "too_large", "Too much memory", fmt.Sprintf("Asked for %d bytes; sandbox.memory.max allows %d here. Ask for less, or raise the setting.", rec.MemoryBytes, mx))
	}
	ttl, err := m.ttl(chain, req.TimeoutSeconds)
	if err != nil {
		return nil, err
	}
	rec.Clock = clock{BaseMs: ttl.Milliseconds(), BaseLeftMs: ttl.Milliseconds(), At: now}
	err = m.st.Tx(ctx, func(tx store.Tx) error {
		have, err := all[record](ctx, tx, KindSandbox, []string{env.ID})
		if err != nil {
			return err
		}
		if mx := setMaxPerEnv.Get(m.cfg, chain); len(have) >= mx {
			return problem(409, "limit", "Too many sandboxes", fmt.Sprintf("This environment has %d sandboxes, the most sandbox.max_per_environment allows. Delete some, or raise the setting.", len(have)))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	rec.CanCheckpoint = m.checkpoints(ctx, rec.Backend) && rec.GPU.Count == 0
	if req.ID == "" {
		if m.claim(ctx, rec); req.Name == "" {
			rec.Name = rec.ID[len(rec.ID)-6:]
		}
	}
	if m.o.Runs != nil && req.Snapshot == "" && rec.ID == id { // another id: a waiting machine, which runs already
		if err := m.o.Runs(ctx, chain, rec.Backend, rec.Image); err != nil {
			return nil, err
		}
	}
	if err := m.save(ctx, rec); err != nil {
		m.pool.settled(rec)
		return nil, err
	}
	if err := m.usable(rec.Backend); err != nil { // its node was closed or removed while this was decided
		m.pool.settled(rec)
		return nil, errors.Join(err, m.remove(ctx, rec))
	}
	// Copied before boot: from here its goroutine owns rec (ports and timer change in place).
	out := rec.Sandbox
	out.Ports = slices.Clone(rec.Ports)
	if rec.Timer != nil {
		t := *rec.Timer
		out.Timer = &t
	}
	done := m.boot(rec, req.Env, setCreateTimeout.Get(m.cfg, chain))
	if wait {
		select {
		case <-done:
			return m.Get(ctx, rec.ID)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &out, nil
}

func firstNonZero[T comparable](a, b T) T {
	var zero T
	if a != zero {
		return a
	}
	return b
}

// ttl is the requested lifetime, or the default, within sandbox.timeout_max.
func (m *Manager) ttl(chain config.Chain, seconds int) (time.Duration, error) {
	if seconds <= 0 {
		return setTimeout.Get(m.cfg, chain), nil
	}
	d, mx := time.Duration(seconds)*time.Second, setTimeoutMax.Get(m.cfg, chain)
	if d > mx {
		return 0, problem(422, "too_long", "Timeout too long", fmt.Sprintf("Asked for %s; sandbox.timeout_max allows %s here.", d, mx))
	}
	return d, nil
}

// boot applies the workload in the background (an image pull can take minutes).
func (m *Manager) boot(rec *record, env map[string]string, timeout time.Duration) <-chan struct{} {
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(m.ctx, timeout)
	m.mu.Lock()
	m.booting[rec.ID] = cancel
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(done)
		defer func() {
			m.mu.Lock()
			delete(m.booting, rec.ID)
			m.mu.Unlock()
			cancel()
		}()
		unlock := m.lock(rec.ID)
		defer unlock()
		pw := m.watchPull(rec)
		defer m.endPull(rec.ID)
		defer m.pool.settled(rec)
		began := m.o.Now()
		err := m.start(ctx, rec, env)
		if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
			return // deleted while starting: Delete cleans up
		}
		if err != nil {
			rec.State, rec.Message = StateFailed, failMessage(err, timeout)
		} else {
			rec.State, rec.Message = StateRunning, ""
			st, pulled := pw.t.State()
			rec.BootMs, rec.PullMs = bootTimes(m.o.Now().Sub(began), st, pulled)
			rec.StartMs = rec.BootMs
		}
		if err := m.save(context.WithoutCancel(ctx), rec); err != nil {
			m.log.Warn("sandbox: saving state", "sandbox", rec.ID, "err", err)
		}
		if err == nil {
			m.started(context.WithoutCancel(ctx), rec)
		}
	}()
	return done
}

func failMessage(err error, timeout time.Duration) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("It did not start within %s (sandbox.create_timeout): the image pull or the start took too long. Try a smaller image, or raise the setting.", timeout)
	}
	if msg, ok := restoreMismatch(err.Error()); ok {
		return msg
	}
	var p *Problem
	if errors.As(err, &p) {
		return p.Title + ". " + p.Detail
	}
	return cmsg(err)
}

// runsc's restore spec validation: `"Args" does not match: checkpoint [...], restore [...]`.
var reMismatch = regexp.MustCompile(`"([A-Za-z.]+)" does not match: checkpoint (.*?), restore (.*)$`)

// restoreMismatch turns runsc's restore validation error into what, why and the fix.
func restoreMismatch(msg string) (string, bool) {
	m := reMismatch.FindStringSubmatch(msg)
	if m == nil {
		return "", false
	}
	fix := "Change it back, or start a new sandbox from the image instead."
	switch m[1] {
	case "Args":
		fix = "Set sandbox.command back to what it was when the snapshot was taken, or start from the image instead."
	case "Mounts":
		fix = "Start it with the snapshot's network (none and isolated/private mount different files), and keep shmSizeMiB and the network component as they were; or start from the image instead."
	case "Cwd", "User":
		fix = "The image changed under its tag since the snapshot: start from the image instead."
	case "Rlimits":
		fix = "Set noFile in the backend's settings back to what it was, or start from the image instead."
	case "Capabilities", "ApparmorProfile", "NoNewPrivileges":
		fix = "Set capabilities and apparmorProfile in the backend's settings back to what they were, or start from the image instead."
	case "UIDMappings", "GIDMappings":
		fix = "Turn off userNamespaces in the backend's settings (each sandbox gets its own ID range, so none ever matches), or start from the image instead."
	}
	return fmt.Sprintf("This snapshot was saved with different sandbox settings (%s: saved %s, now %s), and gVisor only restores into an identical sandbox. %s",
		m[1], strings.TrimSpace(m[2]), strings.TrimSpace(m[3]), fix), true
}

// start attaches the network and applies the workload.
func (m *Manager) start(ctx context.Context, rec *record, env map[string]string) error {
	c, err := m.comps.Container(rec.Backend)
	if err != nil {
		return backendErr("start a sandbox", rec.Backend, err)
	}
	image, err := m.imageFor(rec)
	if err != nil {
		return err
	}
	m.makeRoom(ctx, rec)
	join, err := m.attach(ctx, rec)
	if err != nil {
		return err
	}
	spec := m.spec(rec, image, join)
	spec.Env, spec.RestoreFrom = env, rec.FromSnapshot
	m.warm(ctx, rec, spec)
	if spec.RestoreFrom == "" && spec.Snapshot == nil { // a template looks for itself (newDigest)
		spec.Image.Digest = m.latest(ctx, rec)
	}
	for _, mt := range rec.Mounts {
		spec.Mounts = append(spec.Mounts, &containerv1.Mount{VolumeId: mt.VolumeID, Path: mt.Path, LeaseGeneration: mt.Lease})
	}
	res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	if err != nil {
		return backendErr("start the sandbox", rec.Backend, err)
	}
	rec.Handle = res.Msg.GetWorkload().GetHandle()
	w, err := m.waitRunning(ctx, c, rec, map[string]string{LabelSandbox: rec.ID}, res.Msg.GetWorkload())
	rec.StartedFrom, rec.StartNote = startedFrom(w)
	return err
}

// latest is the digest that the tag of a sandbox's image has now, or had when
// its registry answered last. "": nobody knows, so the node takes what it has.
func (m *Manager) latest(ctx context.Context, rec *record) string {
	limit := setImageTimeout.Get(m.cfg, rec.env().chain())
	if m.o.Digest == nil || limit == 0 || strings.Contains(rec.Image, "@") {
		return ""
	}
	var last string
	if r, err := m.st.GetRecord(ctx, KindImage, rec.Image); err == nil {
		_ = json.Unmarshal(r.Data, &last)
	}
	ask, cancel := context.WithTimeout(registry.InProject(ctx, rec.ProjectID), limit)
	defer cancel()
	now, err := m.o.Digest(ask, rec.Image)
	if err != nil || now == "" {
		m.log.Debug("sandbox: asking for an image's newest version", "image", rec.Image, "err", err)
		return last
	}
	if now != last {
		if err := m.st.PutRecord(ctx, &store.Record{Kind: KindImage, ID: rec.Image, Scope: "instance", Data: mustJSON(now)}); err != nil {
			m.log.Warn("sandbox: saving an image's version", "image", rec.Image, "err", err)
		}
	}
	return now
}

// imageFor is a sandbox's image as its node has to ask for it.
func (m *Manager) imageFor(rec *record) (string, error) {
	if node := nodeOf(rec.Backend); node != "" && m.o.Image != nil {
		return m.o.Image(node, rec.Image)
	}
	return rec.Image, nil
}

// spec is a sandbox's workload, without anything that is its owner's own.
func (m *Manager) spec(rec *record, image string, join *containerv1.NetworkJoin) *containerv1.WorkloadSpec {
	spec := &containerv1.WorkloadSpec{
		WorkloadId: rec.ID,
		Image:      &containerv1.Image{Ref: image},
		Labels:     map[string]string{LabelSandbox: rec.ID, LabelEnv: rec.EnvironmentID},
		Resources:  &containerv1.Resources{CpuMillis: uint32(rec.CPU * 1000), MemoryBytes: uint64(max(rec.MemoryBytes, 0))}, //nolint:gosec // bounded by config
		Stop:       &containerv1.StopPolicy{Signal: "SIGTERM", GracePeriodMs: 5000},
		Network:    join,
	}
	// A restore must repeat the saved argv (runsc rejects any other), so it comes
	// from the snapshot; older snapshots without one fall back to sandbox.command.
	if rec.Command == nil {
		rec.Command = []string{}
		if cmd := setCommand.Get(m.cfg, rec.env().chain()); cmd != "" {
			rec.Command = []string{"/bin/sh", "-c", cmd}
		}
	}
	if q := rec.GPU; q.Count > 0 {
		spec.Resources.Gpus, spec.Resources.GpuRequest = uint32(q.Count), &containerv1.GpuRequest{Vendor: q.Vendor, Model: q.Model} //nolint:gosec // one
	}
	if len(rec.Command) > 0 {
		spec.Process = &containerv1.Process{Command: rec.Command}
	}
	return spec
}

// waitRunning polls the backend until the workload with these labels runs (an
// image pull or a restore can take a while), or says why it stopped. It looks
// often at first, as a warm start is over in a moment.
func (m *Manager) waitRunning(ctx context.Context, c containerv1connect.ContainerServiceClient, rec *record, labels map[string]string, w *containerv1.Workload) (*containerv1.Workload, error) {
	most := setStartPoll.Get(m.cfg, rec.env().chain())
	for every := most / 20; ; every = min(most, every*3/2) {
		m.observePull(rec, w)
		switch w.GetState() {
		case containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
			return w, nil
		case containerv1.WorkloadState_WORKLOAD_STATE_FAILED: // never ran, so it has no exit code
			return w, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("it could not start: %s", say(w)))
		case containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
			return w, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("it stopped while starting (exit code %d): %s", w.GetExitCode(), say(w)))
		}
		select {
		case <-ctx.Done():
			return w, ctx.Err()
		case <-time.After(every):
		}
		lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: labels}))
		if err != nil {
			return w, backendErr("start the sandbox", rec.Backend, err)
		}
		i := slices.IndexFunc(lr.Msg.Workloads, func(x *containerv1.Workload) bool { return x.Handle == rec.Handle || rec.Handle == "" })
		if i < 0 {
			return w, errors.New("its workload disappeared from " + rec.Backend + " while starting")
		}
		w = lr.Msg.Workloads[i]
	}
}

// Pause checkpoints a running sandbox and stops it: nothing runs, memory and files are kept.
func (m *Manager) Pause(ctx context.Context, id string) (*Sandbox, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	if err := m.pause(ctx, rec); err != nil {
		return nil, err
	}
	return &rec.Sandbox, nil
}

func (m *Manager) pause(ctx context.Context, rec *record) error {
	again := rec.State == StatePausing // the caller has the lock, so that one's answer was lost
	switch {
	case rec.State == StatePaused:
		return nil
	case rec.State != StateRunning && !again:
		return problem(409, "conflict", "Only a running sandbox can pause", "It is "+rec.State+".")
	case rec.GPU.Count > 0:
		return problem(409, "unsupported", "A sandbox with a GPU cannot pause", "What is in the GPU's memory cannot be saved. Delete the sandbox instead: what is on its volumes stays.")
	}
	if caps, known := m.capabilities(ctx, rec.Backend); !again && !canCheckpoint(caps) {
		if !known { // no answer is not a no: callers delete what cannot be saved
			return problem(503, "backend_unavailable", "The sandbox backend is not running",
				rec.Backend+" does not answer, so whether the sandbox can be saved is not known. Nothing was changed. Check it in Settings → Components, then pause again.")
		}
		return problem(409, "unsupported", "This backend cannot pause sandboxes",
			rec.Backend+" does not checkpoint workloads. Use c/gvisor or c/microvm (set sandbox.backend), or delete the sandbox instead.")
	}
	c, err := m.comps.Container(rec.Backend)
	if err != nil {
		return backendErr("pause", rec.Backend, err)
	}
	if !again || rec.Checkpoint == "" {
		now := m.o.Now()
		rec.Clock = m.clockAt(rec, now) // its time stops running down from here
		rec.State, rec.Message, rec.Since = StatePausing, "Saving its memory and files", now
		rec.Checkpoint = rec.ID + "-pause-" + strconv.FormatInt(now.UnixMilli(), 10)
		if err := m.save(ctx, rec); err != nil {
			return err
		}
	}
	sctx, cancel := m.saving(ctx, rec)
	_, err = c.Checkpoint(sctx, connect.NewRequest(&containerv1.CheckpointRequest{Handle: rec.Handle, CheckpointId: rec.Checkpoint}))
	cancel()
	return m.paused(context.WithoutCancel(ctx), rec, err, again)
}

// Resume restores a paused sandbox where it left off, with its base time
// refilled (timeoutSeconds > 0 sets a new base length first); extra time stays.
func (m *Manager) Resume(ctx context.Context, id string, timeoutSeconds int) (*Sandbox, error) {
	return m.goOn(ctx, id, timeoutSeconds, false)
}

// ResumeFiles starts a paused sandbox anew on its saved files, for memory that cannot go on.
func (m *Manager) ResumeFiles(ctx context.Context, id string, timeoutSeconds int) (*Sandbox, error) {
	return m.goOn(ctx, id, timeoutSeconds, true)
}

func (m *Manager) goOn(ctx context.Context, id string, timeoutSeconds int, filesOnly bool) (*Sandbox, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	if filesOnly && rec.State == StatePaused {
		if caps, _ := m.capabilities(ctx, rec.Backend); caps.GetWarmPool() == nil {
			return nil, problem(409, "unsupported", "This backend cannot start from saved files alone", rec.Backend+" restores a sandbox's memory and files together. Leave filesOnly out, or create a new sandbox.")
		}
		rec.FromFiles = true
	}
	if err := m.resume(ctx, rec, timeoutSeconds); err != nil {
		return nil, err
	}
	return &rec.Sandbox, nil
}

func (m *Manager) resume(ctx context.Context, rec *record, timeoutSeconds int) error {
	ttl, err := m.ttl(rec.env().chain(), timeoutSeconds)
	if err != nil {
		return err
	}
	again := rec.State == StateResuming // the caller has the lock, so that one's answer was lost
	if rec.State != StateRunning && rec.State != StatePaused && !again {
		return problem(409, "conflict", "Only a paused sandbox can resume", "It is "+rec.State+".")
	}
	if rec.State == StatePaused {
		if err := m.wakeable(rec.Backend); err != nil {
			return err
		}
	}
	rec.Clock = m.clockAt(rec, m.o.Now())
	if timeoutSeconds > 0 {
		rec.Clock.BaseMs = ttl.Milliseconds()
	}
	rec.Clock.BaseLeftMs = rec.Clock.BaseMs
	if rec.State == StateRunning {
		return m.save(ctx, rec)
	}
	c, err := m.comps.Container(rec.Backend)
	if err != nil {
		return backendErr("resume", rec.Backend, err)
	}
	if !again {
		rec.State, rec.Message, rec.Since = StateResuming, "Restoring its memory and files", m.o.Now()
		if err := m.save(ctx, rec); err != nil {
			return err
		}
	}
	sctx, cancel := m.saving(ctx, rec)
	defer cancel()
	began := m.o.Now()
	m.makeRoom(sctx, rec)
	var w *containerv1.Workload
	if rec.FromFiles {
		w, err = m.fromFiles(sctx, c, rec)
	} else {
		var rr *connect.Response[containerv1.RestoreResponse]
		if rr, err = c.Restore(sctx, connect.NewRequest(&containerv1.RestoreRequest{Handle: rec.Handle, CheckpointId: rec.Checkpoint})); err == nil {
			w = rr.Msg.GetWorkload()
		}
	}
	if err == nil {
		_, err = m.waitRunning(sctx, c, rec, map[string]string{LabelSandbox: rec.ID}, w)
	}
	if err == nil {
		rec.StartedFrom, rec.StartNote, rec.StartMs = FromResume, "", max(1, m.o.Now().Sub(began).Milliseconds())
		if rec.FromFiles {
			rec.StartedFrom = FromCold
		}
	}
	return m.resumed(context.WithoutCancel(ctx), rec, err, again)
}

// fromFiles starts a paused sandbox's workload again, as it was, on the files of its pause.
func (m *Manager) fromFiles(ctx context.Context, c containerv1connect.ContainerServiceClient, rec *record) (*containerv1.Workload, error) {
	lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelSandbox: rec.ID}}))
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(lr.Msg.Workloads, func(w *containerv1.Workload) bool { return w.Handle == rec.Handle })
	if i < 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("its workload is gone from "+rec.Backend))
	}
	spec := lr.Msg.Workloads[i].GetSpec()
	spec.RestoreFrom, spec.Snapshot = rec.Checkpoint, m.use(rec)
	spec.Snapshot.FilesOnly = true
	res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	if err != nil {
		return nil, err
	}
	rec.Handle = res.Msg.GetWorkload().GetHandle()
	return res.Msg.GetWorkload(), nil
}

// SetTimeout makes seconds its base length and refills the base (E2B setTimeout); extra time stays.
func (m *Manager) SetTimeout(ctx context.Context, id string, seconds int) (*Sandbox, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	ttl, err := m.ttl(rec.env().chain(), seconds)
	if err != nil {
		return nil, err
	}
	rec.Clock = m.clockAt(rec, m.o.Now())
	rec.Clock.BaseMs, rec.Clock.BaseLeftMs = ttl.Milliseconds(), ttl.Milliseconds()
	return &rec.Sandbox, m.save(ctx, rec)
}

// Delete stops and removes a sandbox and its pause checkpoint (snapshots stay).
func (m *Manager) Delete(ctx context.Context, id string) error {
	_, err := m.delete(ctx, id, false)
	return err
}

// Forget deletes a sandbox like Delete, and removes Kild's record even when its
// backend cannot delete it (D147). left is what the backend answered then: what
// is still on the host, with the commands that remove it.
func (m *Manager) Forget(ctx context.Context, id string) (left string, err error) {
	return m.delete(ctx, id, true)
}

func (m *Manager) delete(ctx context.Context, id string, force bool) (string, error) {
	m.mu.Lock()
	if cancel := m.booting[id]; cancel != nil {
		cancel() // stop a start in progress; it lets go of the lock
	}
	m.mu.Unlock()
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return "", err
	}
	return m.drop(ctx, rec, force)
}

// drop destroys a sandbox whose lock the caller holds, and then the lock.
func (m *Manager) drop(ctx context.Context, rec *record, force bool) (string, error) {
	left, err := m.destroy(ctx, rec, force)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	delete(m.locks, rec.ID)
	delete(m.unkept, rec.ID)
	m.mu.Unlock()
	return left, nil
}

// destroy deletes the sandbox on its backend, then its network attachment and
// its record. A backend that cannot delete it stops there, unless force.
func (m *Manager) destroy(ctx context.Context, rec *record, force bool) (left string, err error) {
	c, err := m.comps.Container(rec.Backend)
	if errors.Is(err, component.ErrNotFound) {
		// The instance is gone, so nothing can run on it: forget the record.
		m.log.Warn("sandbox: its backend no longer exists; deleting only the record", "sandbox", rec.ID, "backend", rec.Backend)
		m.detach(ctx, rec)
		return "", m.remove(ctx, rec)
	}
	if err == nil {
		err = m.deleteWorkload(ctx, c, rec)
	}
	if err != nil {
		err = backendErr("delete the sandbox", rec.Backend, err)
		if !force {
			return "", removable(err)
		}
		left = err.Error()
		m.log.Warn("sandbox: removed from Kild although its backend could not delete it; what the error names is still on the host",
			"sandbox", rec.ID, "backend", rec.Backend, "handle", rec.Handle, "err", err)
	}
	m.detach(ctx, rec)
	return left, m.remove(ctx, rec)
}

// removable marks a failed delete as one Forget gets past, and says so.
func removable(err error) error {
	var p *Problem
	if !errors.As(err, &p) {
		return err
	}
	return problem(p.Status, "delete_failed", p.Title, p.Detail+" If that cannot be fixed, remove it from Kild anyway (Remove anyway; in the API, DELETE with ?force=true): "+
		"Kild forgets the sandbox, and what the backend could not delete stays on the host until it is removed there.")
}

// deleteWorkload deletes the sandbox's workload and pause checkpoint on its backend.
func (m *Manager) deleteWorkload(ctx context.Context, c containerv1connect.ContainerServiceClient, rec *record) error {
	handle := rec.Handle
	if handle == "" { // never answered Apply: find it by label
		res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelSandbox: rec.ID}}))
		if err != nil {
			return err // it may well run
		}
		for _, w := range res.Msg.Workloads {
			if w.GetSpec().GetLabels()[LabelSandbox] == rec.ID {
				handle = w.GetHandle()
			}
		}
	}
	if handle != "" {
		if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return err
		}
	}
	if rec.Checkpoint != "" {
		m.dropCheckpoint(ctx, rec)
	}
	return nil
}

// ---- snapshots ----

// TakeSnapshot saves a running sandbox's memory and files; it keeps running.
func (m *Manager) TakeSnapshot(ctx context.Context, id, name, actor string) (*SandboxSnapshot, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	if rec.State != StateRunning {
		return nil, problem(409, "conflict", "Only a running sandbox can be snapshotted", "It is "+rec.State+". Resume it first.")
	}
	if !m.checkpoints(ctx, rec.Backend) {
		return nil, problem(409, "unsupported", "This backend cannot snapshot sandboxes", rec.Backend+" does not checkpoint workloads. Use c/gvisor or c/microvm (set sandbox.backend).")
	}
	if name != "" && !nameGrammar.MatchString(name) {
		return nil, problem(422, "invalid", "Name not valid", "Use 1-63 letters, digits, spaces, '.', '_' and '-', starting with a letter or digit.")
	}
	chain := rec.env().chain()
	have, err := all[SandboxSnapshot](ctx, m.st, KindSnapshot, []string{rec.EnvironmentID})
	if err != nil {
		return nil, err
	}
	if mx := setMaxSnapshots.Get(m.cfg, chain); len(have) >= mx {
		return nil, problem(409, "limit", "Too many snapshots", fmt.Sprintf("This environment keeps %d snapshots, the most sandbox.snapshots.max_per_environment allows. Delete some, or raise the setting.", len(have)))
	}
	c, err := m.comps.Container(rec.Backend)
	if err != nil {
		return nil, backendErr("snapshot", rec.Backend, err)
	}
	snap := &snapRecord{SandboxSnapshot: SandboxSnapshot{ID: domain.NewID("sbsnap"), SandboxID: rec.ID, EnvironmentID: rec.EnvironmentID, ProjectID: rec.ProjectID, Name: name, Image: rec.Image,
		Backend: rec.Backend, CPU: rec.CPU, MemoryBytes: rec.MemoryBytes, Network: rec.Network, CreatedBy: actor, CreatedAt: m.o.Now().UTC()}, Command: rec.Command}
	if snap.Name == "" {
		snap.Name = rec.Name + " " + snap.CreatedAt.Format("2006-01-02 15:04")
	}
	sctx, cancel := m.saving(ctx, rec)
	defer cancel()
	ctx = sctx
	left := leftover{Checkpoint: snap.ID, Backend: rec.Backend, SandboxID: rec.ID}
	if err := m.leave(ctx, left); err != nil { // until the snapshot has its record, only this names what is on the disk
		return nil, err
	}
	drop := func() {
		if err := m.dropLeftover(ctx, left); err != nil {
			m.log.Info("sandbox: a snapshot that did not work out is deleted later", "sandbox", rec.ID, "checkpoint", snap.ID, "err", err)
		}
	}
	res, err := c.Checkpoint(ctx, connect.NewRequest(&containerv1.CheckpointRequest{Handle: rec.Handle, CheckpointId: snap.ID, LeaveRunning: true}))
	if err != nil {
		drop() // nobody asks for this one again, and the sandbox goes on
		return nil, backendErr("snapshot", rec.Backend, err)
	}
	snap.SizeBytes = int64(res.Msg.GetCheckpoint().GetSizeBytes()) //nolint:gosec // sizes fit
	snap.ImageDigest = res.Msg.GetCheckpoint().GetImageDigest()
	err = m.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.PutRecord(ctx, &store.Record{Kind: KindSnapshot, ID: snap.ID, Scope: "environment", ScopeID: snap.EnvironmentID, Data: mustJSON(snap)}); err != nil {
			return err
		}
		if err := tx.DeleteRecord(ctx, KindLeftover, snap.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(snap.EnvironmentID), "sandbox.snapshot.updated", snap.ID, snap.SandboxSnapshot))
	})
	if err != nil {
		drop()
		return nil, err
	}
	m.showSnapshot(&snap.SandboxSnapshot)
	return &snap.SandboxSnapshot, nil
}

// restorable refuses, up front, a start from snap that cannot work: its
// backend is gone, or the request asks for less memory or another mount set
// than gVisor saved (it only restores into an identical sandbox).
func (m *Manager) restorable(ctx context.Context, snap *snapRecord, req SandboxCreate) error {
	if _, err := m.comps.Container(snap.Backend); errors.Is(err, component.ErrNotFound) {
		return problem(409, "snapshot_unreachable", "This snapshot's backend is gone",
			fmt.Sprintf("Snapshot %s was saved on %s, which no longer exists, so its saved memory and files cannot be reached. Delete the snapshot, and take a new one from a sandbox on a current backend.", snap.Name, snap.Backend))
	}
	caps, known := m.capabilities(ctx, snap.Backend)
	vm := caps.GetWarmPool() != nil
	if req.FilesOnly {
		if known && !vm {
			return problem(409, "unsupported", "This snapshot cannot start from its files alone", snap.Backend+" restores a snapshot's memory and files together. Leave filesOnly out, or start from the image.")
		}
		return nil // nothing of its memory matters
	}
	if vm && (req.MemoryBytes > 0 && req.MemoryBytes != snap.MemoryBytes || req.CPU > 0 && req.CPU != snap.CPU) {
		return problem(422, "size_fixed", "This snapshot has a fixed size",
			fmt.Sprintf("Snapshot %s is the memory of a machine with %g vCPUs and %d MiB, and it goes on with those. Leave cpu and memory empty, or set filesOnly to start its files at another size.", snap.Name, snap.CPU, snap.MemoryBytes>>20))
	}
	if req.MemoryBytes > 0 && req.MemoryBytes < snap.MemoryBytes {
		return problem(422, "too_small", "Less memory than the snapshot",
			fmt.Sprintf("Snapshot %s was saved with %d MiB of memory, and its saved memory needs at least that. Ask for %d bytes or more, or leave memory empty to use the snapshot's.", snap.Name, snap.MemoryBytes>>20, snap.MemoryBytes))
	}
	if req.Network != "" && (req.Network == NetNone) != (snap.Network == NetNone) {
		return problem(422, "network_mismatch", "This snapshot cannot change its network",
			fmt.Sprintf("Snapshot %s was saved with network %s. What it saved expects to have a network, or to have none: that cannot change while it goes on. Leave network empty to use the snapshot's, or start from the image instead.", snap.Name, snap.Network))
	}
	return nil
}

func (m *Manager) loadSnapshot(ctx context.Context, id string) (*snapRecord, error) {
	r, err := m.st.GetRecord(ctx, KindSnapshot, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, problem(404, "not_found", "No such snapshot", id+" does not exist (it was deleted).")
		}
		return nil, err
	}
	var s snapRecord
	if err := json.Unmarshal(r.Data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// GetSnapshot loads a snapshot (callers check access on its environment).
func (m *Manager) GetSnapshot(ctx context.Context, id string) (*SandboxSnapshot, error) {
	s, err := m.loadSnapshot(ctx, id)
	if err != nil {
		return nil, err
	}
	m.showSnapshot(&s.SandboxSnapshot)
	return &s.SandboxSnapshot, nil
}

// Snapshots lists an environment's snapshots, newest first.
func (m *Manager) Snapshots(ctx context.Context, envID string) ([]*SandboxSnapshot, error) {
	list, err := all[SandboxSnapshot](ctx, m.st, KindSnapshot, []string{envID})
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	for _, sn := range list {
		m.showSnapshot(sn)
	}
	return list, nil
}

// DeleteSnapshot deletes a snapshot and its checkpoint; sandboxes started from it keep running.
func (m *Manager) DeleteSnapshot(ctx context.Context, id string) error {
	snap, err := m.loadSnapshot(ctx, id)
	if err != nil {
		return err
	}
	if c, err := m.comps.Container(snap.Backend); err == nil {
		if _, err := c.DeleteCheckpoint(ctx, connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: snap.ID})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return backendErr("delete the snapshot", snap.Backend, err)
		}
	}
	return m.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindSnapshot, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(snap.EnvironmentID), "sandbox.snapshot.deleted", id, map[string]string{"id": id}))
	})
}
