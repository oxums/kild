package fake

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Checkpoints (P3, D90) as c/gvisor has them: CHECKPOINT_MEMORY. A
// checkpoint is a copy of the workload's file tree (files.go); the pretend
// process has no memory to save. Pause stops the workload, Restore starts it
// again with the saved files, and restore_from starts a new one with them.

type checkpoint struct {
	ID        string `json:"id"`
	Handle    string `json:"handle"`
	CreatedMs int64  `json:"createdMs"`
	SizeBytes uint64 `json:"sizeBytes"`
	// What runsc validates when restoring into a new container (restoreKey);
	// empty on checkpoints saved before c/fake kept them.
	Args   string `json:"args,omitempty"`
	Mounts string `json:"mounts,omitempty"`
	// A pretend digest of the image (c/fake pulls nothing): the spec's, else one derived from the ref.
	ImageDigest string `json:"imageDigest,omitempty"`
	Template    bool   `json:"template,omitempty"` // of a workload that had not started (pool.go)
	Owner       string `json:"owner,omitempty"`
	HostKey     string `json:"hostKey,omitempty"`
	BuildKey    string `json:"buildKey,omitempty"`
}

// restoreKey is the part of a spec runsc compares on restore_from, as c/container
// would build it: the process argv and the mount destinations (/etc/resolv.conf
// only with DNS servers). c/fake refuses a mismatch with runsc's own message.
func restoreKey(s *containerv1.WorkloadSpec) (args, mounts string) {
	argv := append(slices.Clone(s.GetProcess().GetEntrypoint()), s.GetProcess().GetCommand()...)
	if len(argv) == 0 {
		argv = []string{"(the image's command)"}
	}
	ms := []string{"/etc/hosts"}
	if len(s.GetNetwork().GetDnsServers()) > 0 {
		ms = append(ms, "/etc/resolv.conf")
	}
	for _, m := range s.Mounts {
		ms = append(ms, path.Clean(m.Path))
	}
	slices.Sort(ms)
	return fmt.Sprintf("%q", argv), fmt.Sprintf("%q", ms)
}

// restoreMismatch is runsc's restore spec validation error for spec, or nil.
func (c *checkpoint) restoreMismatch(spec *containerv1.WorkloadSpec) error {
	args, mounts := restoreKey(spec)
	switch {
	case c.Args != "" && c.Args != args:
		return fmt.Errorf(`restore spec validation failed: "Args" does not match: checkpoint %s, restore %s`, c.Args, args)
	case c.Mounts != "" && c.Mounts != mounts:
		return fmt.Errorf(`restore spec validation failed: "Mounts" does not match: checkpoint %s, restore %s`, c.Mounts, mounts)
	}
	return nil
}

var checkpointPattern = regexp.MustCompile(`^[A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*$`)

func (b *backend) base() string {
	if b.env.StateDir != "" {
		return b.env.StateDir
	}
	return filepath.Join(os.TempDir(), "kild-fake-container")
}

func (b *backend) checkpointFiles(id string) string {
	return filepath.Join(b.base(), "checkpoints", id)
}

func (b *backend) filesDir(handle string) string {
	return filepath.Join(b.base(), "files", url.PathEscape(handle))
}

// copyTree copies the regular files and directories under src to dst (replaced).
func copyTree(src, dst string) (uint64, error) {
	if err := os.RemoveAll(dst); err != nil {
		return 0, err
	}
	var n uint64
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(to, 0o755)
		case d.Type().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			n += uint64(len(data))
			return os.WriteFile(to, data, 0o644)
		}
		return nil
	})
	return n, err
}

func (b *backend) Checkpoint(_ context.Context, req *connect.Request[containerv1.CheckpointRequest]) (*connect.Response[containerv1.CheckpointResponse], error) {
	m := req.Msg
	if !checkpointPattern.MatchString(m.CheckpointId) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("checkpoint id %q: use letters, digits, '.', '_' and '-'", m.CheckpointId))
	}
	if res, ok, err := b.checkpointVM(m); ok {
		return connect.NewResponse(res), err
	}
	if _, err := b.treeDir(m.Handle); err != nil { // seeds a workload that never had its files opened
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(m.Handle)
	if err != nil {
		return nil, err
	}
	if st, _ := w.state(now); st != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is %s, not running", m.Handle, st))
	}
	if _, ok := b.checkpoints[m.CheckpointId]; ok {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("checkpoint %s already exists", m.CheckpointId))
	}
	size, err := copyTree(b.filesDir(m.Handle), b.checkpointFiles(m.CheckpointId))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	cp := &checkpoint{ID: m.CheckpointId, Handle: m.Handle, CreatedMs: now.UnixMilli(), SizeBytes: size}
	cp.Args, cp.Mounts = restoreKey(w.spec)
	if c := b.cfg.Get(); c.WarmPool {
		cp.Template, cp.Owner, cp.HostKey, cp.BuildKey = w.spec.GetSnapshot().GetHold(), owner(w.spec), c.hostKey(), c.Guest
		if cp.Template {
			cp.SizeBytes = uint64(c.TemplateMiB * (1 << 20))
		}
	}
	if cp.ImageDigest = w.spec.GetImage().GetDigest(); cp.ImageDigest == "" {
		cp.ImageDigest = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(w.spec.GetImage().GetRef())))
	}
	b.checkpoints[cp.ID] = cp
	if !m.LeaveRunning {
		w.StopAt, w.StopMs, w.ExitCode, w.Paused = now.UnixMilli(), 0, 0, cp.ID
	}
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if !m.LeaveRunning {
		w.lastState, w.lastHealth = w.state(now)
		b.broadcast(containerv1.EventType_EVENT_TYPE_EXITED, w, now)
	}
	return connect.NewResponse(&containerv1.CheckpointResponse{Checkpoint: cp.proto(), Workload: w.proto(now)}), nil
}

func (c *checkpoint) proto() *containerv1.CheckpointInfo {
	return &containerv1.CheckpointInfo{HostKey: c.HostKey, BuildKey: c.BuildKey, Template: c.Template, Id: c.ID, Handle: c.Handle, Kind: containerv1.Checkpoint_CHECKPOINT_MEMORY, SizeBytes: c.SizeBytes, CreatedAtMs: c.CreatedMs, ImageDigest: c.ImageDigest}
}

func (b *backend) Restore(_ context.Context, req *connect.Request[containerv1.RestoreRequest]) (*connect.Response[containerv1.RestoreResponse], error) {
	m := req.Msg
	if res, ok, err := b.restoreVM(m); ok {
		return connect.NewResponse(res), err
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.get(m.Handle)
	if err != nil {
		return nil, err
	}
	cp := b.checkpoints[m.CheckpointId]
	if cp == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no checkpoint %s", m.CheckpointId))
	}
	if st, _ := w.state(now); st != containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is %s; only a stopped (paused) workload can be restored", m.Handle, st))
	}
	if c := b.cfg.Get(); c.WarmPool {
		if err := cp.unfit(c, w.spec); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("resume %s from %s: %w", m.Handle, m.CheckpointId, err))
		}
		w.Source, w.Note = int32(warmStart), ""
	}
	if _, err := copyTree(b.checkpointFiles(cp.ID), b.filesDir(m.Handle)); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.restart(w, now)
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w, now)
	return connect.NewResponse(&containerv1.RestoreResponse{Workload: w.proto(now)}), nil
}

// restart makes a stopped workload start again without a pull (a restore).
func (b *backend) restart(w *workload, now time.Time) {
	w.CreatedMs, w.PullMs, w.StopAt, w.ExitCode, w.Paused = now.UnixMilli(), 0, 0, 0, ""
	w.lastState, w.lastHealth = w.state(now)
}

func (b *backend) DeleteCheckpoint(_ context.Context, req *connect.Request[containerv1.DeleteCheckpointRequest]) (*connect.Response[containerv1.DeleteCheckpointResponse], error) {
	if ok, err := b.deleteVMSnapshot(req.Msg.CheckpointId); ok {
		return connect.NewResponse(&containerv1.DeleteCheckpointResponse{}), err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.checkpoints, req.Msg.CheckpointId)
	if checkpointPattern.MatchString(req.Msg.CheckpointId) {
		_ = os.RemoveAll(b.checkpointFiles(req.Msg.CheckpointId))
	}
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&containerv1.DeleteCheckpointResponse{}), nil
}
