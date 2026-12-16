package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/containerd/containerd/api/types/runc/options"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"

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
		CreatedAtMs: r.CreatedMs, DurationMs: r.DurationMs}
}

// readCheckpoint returns a checkpoint's directory, or NotFound.
func (b *backend) readCheckpoint(id string) (string, error) {
	if err := checkpointID(id); err != nil {
		return "", err
	}
	dir := b.checkpointDir(id)
	if _, err := os.Stat(filepath.Join(dir, checkpointMeta)); err != nil {
		return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("no checkpoint %s on this node (it was deleted, or taken on another node)", id))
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
	labels, err := ctr.Labels(ctx)
	if err != nil {
		return err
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
	task, err := ctr.NewTask(ctx, cio.BinaryIO(exe, map[string]string{LogDriverArg: labels[labelLogDir]}), opts...)
	if err != nil {
		return explainCreate(err)
	}
	if err := task.Start(ctx); err != nil {
		_, _ = task.Delete(context.WithoutCancel(ctx), containerd.WithProcessKill)
		return explainCreate(err)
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
