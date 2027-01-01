package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/containerd/containerd/api/types/runc/options"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/errdefs"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/lu2000luk/kild/core/gpu"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Checkpoints (D90): containerd's runc v2 shim implements the task
// Checkpoint call by running the OCI runtime's `checkpoint --image-path`, and
// restores a new task through the runtime's `restore` when it is created with
// a checkpoint path. c/gvisor runs runsc under that shim (as Docker does), so
// `runsc checkpoint` saves the sandbox's memory and its overlay root
// filesystem, and `runsc restore` brings it back, also into another container
// with the same spec (gVisor checkpoint/restore guide). Checkpoints live in the
// state directory, one directory per id, with a small meta file.

const (
	labelCheckpointed = "kild.checkpointed" // the checkpoint a paused workload resumes from
	labelResumed      = "kild.resumed"      // the checkpoint a running one was resumed from
	checkpointMeta    = "kild-checkpoint.json"
	checkpointTpl     = "template"       // in the folder of a template from the start of its save (TendTemplates)
	runscImage        = "checkpoint.img" // what runsc checkpoint writes into --image-path
)

type checkpointRecord struct {
	ID         string `json:"id"`
	Handle     string `json:"handle"`
	CreatedMs  int64  `json:"createdMs"`
	DurationMs int64  `json:"durationMs"`
	SizeBytes  uint64 `json:"sizeBytes"`
	// What a restore into a new container (restore_from) must repeat; empty
	// on checkpoints saved before Kild kept them (runsc then checks alone).
	ImageDigest string            `json:"imageDigest,omitempty"` // the image the workload ran, whatever its tag names later
	Runtime     string            `json:"runtime,omitempty"`     // runtimeID
	Spec        map[string]string `json:"spec,omitempty"`        // restoreKey
	// Nobody saw this save end, so the image may be cut short.
	Unsure bool `json:"unsure,omitempty"`
	// Of a VM (D359): saved before its workload started, and what its memory fits.
	Template bool   `json:"template,omitempty"`
	HostKey  string `json:"hostKey,omitempty"`
	BuildKey string `json:"buildKey,omitempty"`
}

// restoreFields are the spec fields runsc's restore validation compares
// (gVisor runsc/container restore spec validation), by its names, in the
// order Kild checks them; sources, env, hostname and namespaces are not compared.
var restoreFields = []string{"Args", "Mounts", "Cwd", "User", "Rlimits", "Capabilities", "ApparmorProfile", "UIDMappings"}

// restoreKey is restoreFields of s as comparable strings.
func restoreKey(s *specs.Spec) map[string]string {
	k := map[string]string{}
	if p := s.Process; p != nil {
		k["Args"], k["Cwd"], k["User"] = fmt.Sprintf("%q", p.Args), p.Cwd, fmt.Sprintf("%d:%d", p.User.UID, p.User.GID)
		k["Rlimits"], k["ApparmorProfile"] = fmt.Sprint(p.Rlimits), p.ApparmorProfile
		if p.Capabilities != nil {
			k["Capabilities"] = fmt.Sprint(p.Capabilities.Bounding)
		}
	}
	var ms []string
	for _, m := range s.Mounts {
		ms = append(ms, m.Destination+" ("+strings.Join(m.Options, ",")+")")
	}
	slices.Sort(ms)
	k["Mounts"] = "[" + strings.Join(ms, ", ") + "]"
	if s.Linux != nil {
		k["UIDMappings"] = fmt.Sprint(s.Linux.UIDMappings)
	}
	return k
}

// runtimeID names the OCI runtime as checkpoints depend on it: its version
// and, for a wrapper script (c/gvisor's runsc-kild), the flags it adds.
func runtimeID(ctx context.Context, rt string) string {
	if rt == "" {
		return ""
	}
	out, _ := exec.CommandContext(ctx, rt, "--version").Output()
	id, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if data, err := os.ReadFile(rt); err == nil && len(data) < 64<<10 && strings.HasPrefix(string(data), "#!") {
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		id += " | " + lines[len(lines)-1]
	}
	return id
}

// loadCheckpoint reads a checkpoint's meta file, or NotFound.
func (b *backend) loadCheckpoint(id string) (*checkpointRecord, error) {
	dir, err := b.readCheckpoint(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, checkpointMeta))
	if err != nil {
		return nil, err
	}
	var rec checkpointRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("checkpoint %s: its %s is damaged (%w); delete the snapshot and take a new one", id, checkpointMeta, err)
	}
	rec.ID = id
	return &rec, nil
}

// restoreCheck fails a restore runsc would reject, before runsc, naming the
// cause: another runtime version or flags, or a spec field that differs.
func restoreCheck(ctx context.Context, ctr containerd.Container, saved *checkpointRecord, rt string) error {
	if saved.Runtime != "" {
		if now := runtimeID(ctx, rt); now != saved.Runtime {
			return fmt.Errorf("checkpoint %s was saved with runtime %q, and this node now runs %q. gVisor restores a checkpoint only with the same runsc version and flags (platform, overlay, network): "+
				"reinstall that runsc version or set the c/gvisor settings back, or delete the snapshot and take a new one", saved.ID, saved.Runtime, now)
		}
	}
	if len(saved.Spec) == 0 {
		return nil
	}
	sp, err := ctr.Spec(ctx)
	if err != nil {
		return err
	}
	now := restoreKey(sp)
	for _, f := range restoreFields {
		if saved.Spec[f] != now[f] { // runsc's own wording, which the core explains (core/sandbox restoreMismatch)
			return fmt.Errorf("restore spec validation failed (checked by Kild before runsc): %q does not match: checkpoint %s, restore %s", f, saved.Spec[f], now[f])
		}
	}
	return nil
}

func (b *backend) checkpointDir(id string) string {
	return filepath.Join(b.env.StateDir, "checkpoints", id)
}

func (b *backend) noCheckpoints() error {
	return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("%s does not checkpoint workloads (capabilities.checkpoint is NONE). Pausing and snapshots need c/gvisor or c/microvm", b.id()))
}

func checkpointID(id string) error {
	if !idGrammar.MatchString(id) || len(id) > 128 {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("checkpoint id %q: use 1-128 letters, digits, '.', '_' and '-'", id))
	}
	return nil
}

// dirSize is the bytes under dir (apparent sizes, links not followed).
func dirSize(dir string) uint64 {
	var n uint64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += uint64(info.Size()) //nolint:gosec // sizes are non-negative
			}
		}
		return nil
	})
	return n
}

// detached keeps a call's deadline and lets go of its caller: a save or a
// restore cut off half-way because a connection ended would cost the workload
// its memory.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	out := context.WithoutCancel(ctx)
	if d, ok := ctx.Deadline(); ok {
		return context.WithDeadline(out, d)
	}
	return out, func() {}
}

// begin marks a workload as being saved or restored. containerd cannot say what
// a task does meanwhile, so asking again must not be answered from its state.
func (b *backend) begin(handle, checkpoint string) (end func(), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, busy := b.saving[handle]; busy {
		return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("workload %s is still being saved or restored. Ask again in a moment", handle))
	}
	if b.saving == nil {
		b.saving = map[string]string{}
	}
	b.saving[handle] = checkpoint
	return func() { b.mu.Lock(); delete(b.saving, handle); b.mu.Unlock() }, nil
}

// atWork: a save or a restore still uses a checkpoint. A save that went on for
// longer than anybody waited for it would write a deleted one anew.
func (b *backend) atWork(checkpoint string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(slices.Collect(maps.Values(b.saving)), checkpoint)
}

// unreadable: containerd did not say what the task does, as while its shim is
// at work on a save that an earlier run of this process began.
func unreadable(handle string, err error) error {
	why := "containerd reports its state as unknown"
	if err != nil {
		why = err.Error()
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the state of workload %s cannot be read now, it may still be being saved or restored: %s", handle, why))
}

// unfreeze lets a task go on that a cut-off save left paused. containerd pauses
// a task around a save, and answers this only once the save has ended.
func (b *backend) unfreeze(c containerd.Container) {
	t, err := c.Task(b.ctx, nil)
	if err != nil {
		return
	}
	if st, err := t.Status(b.ctx); err == nil && st.Status != containerd.Paused && st.Status != containerd.Pausing && st.Status != containerd.Unknown {
		return
	}
	if err := t.Resume(b.ctx); err == nil {
		b.sysLog(c.ID(), "goes on after a save that was cut off")
	}
}

// cutOff reports whether dir holds the image of a save that ran to its end while
// nobody was left to note it down: the runtime writes the image and then ends the workload.
func cutOff(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, runscImage))
	return err == nil && info.Size() > 0
}

// noAnswer: containerd did not say how a call ended, so it may still be at work on it.
func noAnswer(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errdefs.IsUnavailable(err) || errdefs.IsCanceled(err) || errdefs.IsDeadlineExceeded(err)
}

// waitEnd waits until a saved task's process is gone. containerd answers a save
// before that: the paused task has to go on for a moment to end.
func waitEnd(ctx context.Context, t containerd.Task, st containerd.ProcessStatus) (containerd.Status, error) {
	if st != containerd.Running {
		_ = t.Resume(ctx) // a save that was cut off can leave it paused; one that goes on already refuses this
	}
	ch, err := t.Wait(ctx)
	if err != nil {
		return containerd.Status{}, err
	}
	if end := <-ch; end.Error() != nil {
		return containerd.Status{}, end.Error()
	}
	return t.Status(ctx)
}

func (b *backend) Checkpoint(ctx context.Context, req *connect.Request[containerv1.CheckpointRequest]) (*connect.Response[containerv1.CheckpointResponse], error) {
	if !b.fl.Checkpoints {
		return nil, b.noCheckpoints()
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	m := req.Msg
	if err := checkpointID(m.CheckpointId); err != nil {
		return nil, err
	}
	done, err := b.begin(m.Handle, m.CheckpointId)
	if err != nil {
		return nil, err
	}
	defer done()
	ctr, t, err := b.task(ctx, m.Handle)
	if err != nil {
		return nil, err
	}
	if info, err := ctr.Info(ctx, containerd.WithoutRefreshedMetadata); err == nil && info.Labels[gpu.Label] != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s has a GPU, and what is in its memory cannot be saved. Stop it instead of pausing it", m.Handle))
	}
	dir := b.checkpointDir(m.CheckpointId)
	status := containerd.Stopped // no task: the machine restarted
	if t != nil {
		st, err := t.Status(ctx)
		if err != nil || st.Status == containerd.Unknown {
			return nil, unreadable(m.Handle, err)
		}
		status = st.Status
	}
	if b.fl.VM != nil {
		return b.saveVM(ctx, ctr, m, status)
	}
	if status == containerd.Stopped && !m.LeaveRunning && cutOff(dir) {
		return b.saved(ctx, ctr, m, dir, time.Now(), true)
	}
	if status != containerd.Running && status != containerd.Paused {
		return nil, errNotRunning(m.Handle)
	}
	if _, err := os.Stat(dir); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("checkpoint %s already exists; delete it first or pick another id", m.CheckpointId))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	start := time.Now()
	b.sysLog(m.Handle, "saving checkpoint "+m.CheckpointId)
	// containerd pauses the task around the save, then resumes it (or it exits, with Exit).
	_, err = t.Checkpoint(ctx, func(r *containerd.CheckpointTaskInfo) error {
		r.Options = &options.CheckpointOptions{Exit: !m.LeaveRunning, ImagePath: dir}
		return nil
	})
	if err != nil {
		go b.unfreeze(ctr)
		// Without a clear answer the runtime may still be writing: what it wrote stays, for the next call to find.
		if st, serr := t.Status(context.WithoutCancel(ctx)); noAnswer(ctx, err) || serr != nil || st.Status == containerd.Unknown || st.Status == containerd.Stopped {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("checkpoint %s did not finish in time, or its answer was lost: %w. Ask for the same checkpoint again", m.Handle, err))
		}
		_ = os.RemoveAll(dir)
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("checkpoint %s: %w. The runtime could not save it (runsc logs: journalctl -u containerd); the workload keeps running", m.Handle, err))
	}
	return b.saved(ctx, ctr, m, dir, start, false)
}

// saved notes down a checkpoint the runtime has written.
func (b *backend) saved(ctx context.Context, ctr containerd.Container, m *containerv1.CheckpointRequest, dir string, start time.Time, unsure bool) (*connect.Response[containerv1.CheckpointResponse], error) {
	rec := checkpointRecord{ID: m.CheckpointId, Handle: m.Handle, CreatedMs: start.UnixMilli(), DurationMs: time.Since(start).Milliseconds(), Unsure: unsure}
	rec.SizeBytes = dirSize(dir)
	if sp, err := ctr.Spec(ctx); err == nil {
		rec.Spec = restoreKey(sp)
	}
	b.mu.Lock()
	rt := b.runtime
	b.mu.Unlock()
	rec.Runtime = runtimeID(ctx, rt)
	return b.noteSaved(ctx, ctr, m, dir, rec)
}

func (b *backend) noteSaved(ctx context.Context, ctr containerd.Container, m *containerv1.CheckpointRequest, dir string, rec checkpointRecord) (*connect.Response[containerv1.CheckpointResponse], error) {
	if img, err := ctr.Image(ctx); err == nil {
		rec.ImageDigest = img.Target().Digest.String()
	}
	took := (time.Duration(rec.DurationMs) * time.Millisecond).String()
	data, _ := json.Marshal(rec)
	if err := WriteDurable(filepath.Join(dir, checkpointMeta), data); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if !m.LeaveRunning {
		b.stopProbe(m.Handle)
		_, _ = ctr.SetLabels(context.WithoutCancel(ctx), map[string]string{labelCheckpointed: m.CheckpointId})
		b.sysLog(m.Handle, fmt.Sprintf("paused: saved as checkpoint %s (%s) in %s", m.CheckpointId, humanBytes(rec.SizeBytes), took))
	} else {
		b.sysLog(m.Handle, fmt.Sprintf("snapshot %s saved (%s) in %s; still running", m.CheckpointId, humanBytes(rec.SizeBytes), took))
	}
	w, err := b.describe(ctx, ctr)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&containerv1.CheckpointResponse{Checkpoint: rec.proto(), Workload: w}), nil
}

func (r checkpointRecord) proto() *containerv1.CheckpointInfo {
	return &containerv1.CheckpointInfo{Id: r.ID, Handle: r.Handle, Kind: containerv1.Checkpoint_CHECKPOINT_MEMORY, SizeBytes: r.SizeBytes,
		CreatedAtMs: r.CreatedMs, DurationMs: r.DurationMs, ImageDigest: r.ImageDigest, HostKey: r.HostKey, BuildKey: r.BuildKey, Template: r.Template}
}

// readCheckpoint returns a checkpoint's directory, or NotFound.
func (b *backend) readCheckpoint(id string) (string, error) {
	if err := checkpointID(id); err != nil {
		return "", err
	}
	dir := b.checkpointDir(id)
	if _, err := os.Stat(filepath.Join(dir, checkpointMeta)); err != nil {
		return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("no checkpoint %s on this node (it was deleted, or taken on another node). Checkpoints live on the node that took them (%s): delete this snapshot and take a new one", id, b.id()))
	}
	return dir, nil
}

func (b *backend) Restore(ctx context.Context, req *connect.Request[containerv1.RestoreRequest]) (*connect.Response[containerv1.RestoreResponse], error) {
	if !b.fl.Checkpoints {
		return nil, b.noCheckpoints()
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	m := req.Msg
	done, err := b.begin(m.Handle, m.CheckpointId)
	if err != nil {
		return nil, err
	}
	defer done()
	ctr, t, err := b.task(ctx, m.Handle)
	if connect.CodeOf(err) == connect.CodeNotFound && b.fl.VM != nil && b.opWorkload(m.Handle) != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s was to start from its files already, and that did not work, so what its memory belongs to is gone. Start it from its files instead", m.Handle))
	}
	if err != nil {
		return nil, err
	}
	labels, err := ctr.Labels(ctx)
	if err != nil {
		return nil, unreadable(m.Handle, err)
	}
	var st containerd.Status
	if t != nil {
		if st, err = t.Status(ctx); err == nil && labels[labelResumed] == m.CheckpointId && st.Status == containerd.Running && labels[labelCheckpointed] == "" {
			return b.restored(ctx, ctr) // done already: only the answer got lost
		}
	}
	dir, err := b.readCheckpoint(m.CheckpointId)
	if err != nil {
		return nil, err
	}
	if t != nil {
		if going := st.Status == containerd.Running || st.Status == containerd.Paused || st.Status == containerd.Pausing; going && labels[labelCheckpointed] == m.CheckpointId {
			st, err = waitEnd(ctx, t, st.Status) // all it had is in this checkpoint
		}
		switch {
		case err != nil || st.Status == containerd.Unknown:
			return nil, unreadable(m.Handle, err)
		case st.Status == containerd.Created: // a restore that was cut off before it began: nothing is in it
			cl, err := b.conn()
			if err != nil {
				return nil, err
			}
			b.dropTask(ctx, cl, ctr, t)
		case st.Status != containerd.Stopped:
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is %s; only a stopped (paused) workload can be restored", m.Handle, st.Status))
		default:
			if _, err := t.Delete(ctx); err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("remove the stopped task of %s: %w", m.Handle, err))
			}
		}
	}
	undo, from := func() {}, dir
	if b.fl.VM != nil {
		if undo, err = b.fl.VM.Resume(ctx, m.Handle, dir); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("resume %s from %s: %w", m.Handle, m.CheckpointId, err))
		}
		from = "" // the VM's own files say where its memory is
	}
	// Before the start, so that a running workload always says which it is: saved and ending, or resumed.
	if _, err := ctr.SetLabels(ctx, map[string]string{labelCheckpointed: "", labelResumed: m.CheckpointId, labelStarted: strconv.FormatInt(time.Now().UnixMilli(), 10),
		labelStart: startLabel(&containerv1.StartInfo{Source: containerv1.StartSource_START_SOURCE_SNAPSHOT})}); err != nil {
		undo()
		return nil, unreadable(m.Handle, err)
	}
	if err := b.startTask(ctx, ctr, from); err != nil {
		if b.fl.VM == nil && noAnswer(ctx, err) {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("restoring %s from %s did not finish in time, or its answer was lost: %w. Ask for the same again", m.Handle, m.CheckpointId, err))
		}
		undo()
		_, _ = ctr.SetLabels(context.WithoutCancel(ctx), map[string]string{labelCheckpointed: m.CheckpointId, labelResumed: ""})
		if saved, lerr := b.loadCheckpoint(m.CheckpointId); lerr == nil && saved.Unsure {
			err = fmt.Errorf("%w. The save it comes from was cut off (the machine or containerd stopped), so it may be incomplete. If this happens again, what was in its memory is lost", err)
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("restore %s from %s: %w", m.Handle, m.CheckpointId, err))
	}
	b.sysLog(m.Handle, "resumed from checkpoint "+m.CheckpointId)
	return b.restored(ctx, ctr)
}

func (b *backend) restored(ctx context.Context, ctr containerd.Container) (*connect.Response[containerv1.RestoreResponse], error) {
	w, err := b.describe(ctx, ctr)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
	return connect.NewResponse(&containerv1.RestoreResponse{Workload: w}), nil
}

// startTask creates and starts the container's task with the logging driver,
// from a checkpoint directory when one is given.
func (b *backend) startTask(ctx context.Context, ctr containerd.Container, checkpoint string) error {
	info, err := ctr.Info(ctx)
	if err != nil {
		return err
	}
	for _, m := range specOf(info).GetMounts() { // the volumes may have moved to another machine since the checkpoint
		if _, err := openVolume(volumeRootFor(*b.cfg.Get(), m.VolumeId), m.VolumeId); err != nil {
			return err
		}
	}
	labels := info.Labels
	if labels[gpu.Label] != "" { // somebody else may have its GPUs by now: only create hands them out
		return errors.New("a workload with a GPU cannot continue from a checkpoint. Deploy it again")
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return fmt.Errorf("find this binary for the logging driver: %w", err)
	}
	var opts []containerd.NewTaskOpts
	if checkpoint != "" {
		opts = append(opts, containerd.WithRestoreImagePath(checkpoint))
	}
	begun := b.starting(ctr.ID(), specOf(info).GetNetwork().GetNetnsPath())
	task, err := ctr.NewTask(ctx, cio.BinaryIO(exe, map[string]string{LogDriverArg: labels[labelLogDir]}), opts...)
	if err != nil {
		return b.startFailed(ctr.ID(), begun, err)
	}
	if err := task.Start(ctx); err != nil {
		if cl, cerr := b.conn(); cerr == nil {
			b.dropTask(ctx, cl, ctr, task)
		}
		return b.startFailed(ctr.ID(), begun, err)
	}
	b.giveSwap(ctx, ctr, specOf(info).GetResources())
	return nil
}

func (b *backend) DeleteCheckpoint(_ context.Context, req *connect.Request[containerv1.DeleteCheckpointRequest]) (*connect.Response[containerv1.DeleteCheckpointResponse], error) {
	if !b.fl.Checkpoints {
		return nil, b.noCheckpoints()
	}
	if err := checkpointID(req.Msg.CheckpointId); err != nil {
		return nil, err
	}
	if b.atWork(req.Msg.CheckpointId) {
		return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("checkpoint %s is still being written or read. Ask again in a moment", req.Msg.CheckpointId))
	}
	if err := os.RemoveAll(b.checkpointDir(req.Msg.CheckpointId)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&containerv1.DeleteCheckpointResponse{}), nil
}

func (b *backend) stopProbe(handle string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.probes[handle]; p != nil {
		p.stop()
		delete(b.probes, handle)
	}
}

func humanBytes(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KiB", n>>10)
}
