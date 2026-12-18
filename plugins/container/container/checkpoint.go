package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	specs "github.com/opencontainers/runtime-spec/specs-go"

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
	checkpointMeta    = "kild-checkpoint.json"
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
	return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("%s does not checkpoint workloads (capabilities.checkpoint is NONE); sandboxes need c/gvisor", b.id()))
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

func (b *backend) Checkpoint(ctx context.Context, req *connect.Request[containerv1.CheckpointRequest]) (*connect.Response[containerv1.CheckpointResponse], error) {
	if !b.fl.Checkpoints {
		return nil, b.noCheckpoints()
	}
	m := req.Msg
	if err := checkpointID(m.CheckpointId); err != nil {
		return nil, err
	}
	ctr, t, err := b.task(ctx, m.Handle)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, errNotRunning(m.Handle)
	}
	if st, err := t.Status(ctx); err != nil || (st.Status != containerd.Running && st.Status != containerd.Paused) {
		return nil, errNotRunning(m.Handle)
	}
	dir := b.checkpointDir(m.CheckpointId)
	if _, err := os.Stat(dir); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("checkpoint %s already exists; delete it first or pick another id", m.CheckpointId))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	start := time.Now()
	exit := !m.LeaveRunning
	b.sysLog(m.Handle, "saving checkpoint "+m.CheckpointId)
	// containerd pauses the task around the save, then resumes it (or it exits, with Exit).
	_, err = t.Checkpoint(ctx, func(r *containerd.CheckpointTaskInfo) error {
		r.Options = &options.CheckpointOptions{Exit: exit, ImagePath: dir}
		return nil
	})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("checkpoint %s: %w. The runtime could not save it (runsc logs: journalctl -u containerd); the workload keeps running", m.Handle, err))
	}
	rec := checkpointRecord{ID: m.CheckpointId, Handle: m.Handle, CreatedMs: start.UnixMilli(), DurationMs: time.Since(start).Milliseconds()}
	rec.SizeBytes = dirSize(dir)
	if sp, err := ctr.Spec(ctx); err == nil {
		rec.Spec = restoreKey(sp)
	}
	if img, err := ctr.Image(ctx); err == nil {
		rec.ImageDigest = img.Target().Digest.String()
	}
	b.mu.Lock()
	rt := b.runtime
	b.mu.Unlock()
	rec.Runtime = runtimeID(ctx, rt)
	data, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(dir, checkpointMeta), data, 0o600); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if exit {
		b.stopProbe(m.Handle)
		_, _ = ctr.SetLabels(context.WithoutCancel(ctx), map[string]string{labelCheckpointed: m.CheckpointId})
		b.sysLog(m.Handle, fmt.Sprintf("paused: saved as checkpoint %s (%s) in %s", m.CheckpointId, humanBytes(rec.SizeBytes), time.Since(start).Round(time.Millisecond)))
	} else {
		b.sysLog(m.Handle, fmt.Sprintf("snapshot %s saved (%s) in %s; still running", m.CheckpointId, humanBytes(rec.SizeBytes), time.Since(start).Round(time.Millisecond)))
	}
	w, err := b.describe(ctx, ctr)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&containerv1.CheckpointResponse{Checkpoint: rec.proto(), Workload: w}), nil
}

func (r checkpointRecord) proto() *containerv1.CheckpointInfo {
	return &containerv1.CheckpointInfo{Id: r.ID, Handle: r.Handle, Kind: containerv1.Checkpoint_CHECKPOINT_MEMORY, SizeBytes: r.SizeBytes,
		CreatedAtMs: r.CreatedMs, DurationMs: r.DurationMs, ImageDigest: r.ImageDigest}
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
	m := req.Msg
	dir, err := b.readCheckpoint(m.CheckpointId)
	if err != nil {
		return nil, err
	}
	ctr, t, err := b.task(ctx, m.Handle)
	if err != nil {
		return nil, err
	}
	if t != nil {
		st, err := t.Status(ctx)
		if err == nil && st.Status != containerd.Stopped {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is %s; only a stopped (paused) workload can be restored", m.Handle, st.Status))
		}
		if _, err := t.Delete(ctx); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("remove the stopped task of %s: %w", m.Handle, err))
		}
	}
	if err := b.startTask(ctx, ctr, dir); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("restore %s from %s: %w", m.Handle, m.CheckpointId, err))
	}
	_, _ = ctr.SetLabels(context.WithoutCancel(ctx), map[string]string{labelCheckpointed: "", labelStarted: strconv.FormatInt(time.Now().UnixMilli(), 10)})
	b.sysLog(m.Handle, "resumed from checkpoint "+m.CheckpointId)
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
	labels := info.Labels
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
	return nil
}

func (b *backend) DeleteCheckpoint(_ context.Context, req *connect.Request[containerv1.DeleteCheckpointRequest]) (*connect.Response[containerv1.DeleteCheckpointResponse], error) {
	if !b.fl.Checkpoints {
		return nil, b.noCheckpoints()
	}
	if err := checkpointID(req.Msg.CheckpointId); err != nil {
		return nil, err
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
