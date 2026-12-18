package container

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types/runc/options"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
)

// shimRuncRoot is where containerd's runc v2 shim keeps its OCI runtime's
// state, one directory per containerd namespace (RuncRoot in
// cmd/containerd-shim-runc-v2/process); a container's runtime options can name
// another.
const shimRuncRoot = "/run/containerd/runc"

// taskEnd is the ways a workload's task goes away, in the order end tries
// them (D147). Each is a containerd or runtime call, so tests can fail any.
type taskEnd struct {
	// kill is containerd's client: SIGKILL, wait for the exit, delete.
	kill func(context.Context) error
	// shim asks the shim to delete the task as it is, with no kill. The shim
	// refuses a running or paused task.
	shim func(context.Context) error
	// status is what the shim says the task is.
	status func(context.Context) (containerd.Status, error)
	// runtime is the OCI runtime's own `delete --force` (runtimeDelete).
	runtime func(context.Context) error
}

// end kills and deletes the task. running: it is still running and could not
// be killed, so nothing was forced.
//
// A task whose runtime already died cannot be killed: runsc answers `runsc
// kill` with "sandbox is not running" (exit status 128) for a sandbox that
// exited (it never booted, its process ended, it was checkpointed), and the
// shim only reads runc's "container not running" as already finished, so
// containerd's client gives up before it deletes. The shim's own delete runs
// `<runtime> delete`, which works for a dead sandbox, and only for a task that
// is not running.
func (e taskEnd) end(ctx context.Context) (running bool, err error) {
	if err = e.kill(ctx); err == nil || errdefs.IsNotFound(err) {
		return false, nil
	}
	ferr := e.shim(ctx)
	if ferr == nil {
		return false, nil
	}
	st, serr := e.status(ctx)
	if errdefs.IsNotFound(serr) {
		return false, nil // gone after all
	}
	// What still runs is never forced: its kill failed for a reason of its own.
	if serr != nil {
		return false, fmt.Errorf("%w (its shim would not delete it either: %v; and its state cannot be read: %v)", err, ferr, serr)
	}
	if st.Status == containerd.Running || st.Status == containerd.Paused || st.Status == containerd.Pausing {
		return true, fmt.Errorf("%w (it is still %s, so nothing was forced)", err, st.Status)
	}
	// Not running, and the shim's `<runtime> delete` failed: clear the runtime's own state, then ask again.
	rerr := e.runtime(ctx)
	ferr2 := e.shim(ctx)
	if ferr2 == nil {
		return false, nil
	}
	if _, serr := e.status(ctx); errdefs.IsNotFound(serr) {
		return false, nil
	}
	if rerr != nil {
		return false, fmt.Errorf("%w (its shim would not delete it: %v; the runtime's forced delete failed too: %v)", err, ferr, rerr)
	}
	return false, fmt.Errorf("%w (its shim would not delete it: %v; and still not after the runtime's forced delete: %v)", err, ferr, ferr2)
}

// taskEnd wires end to containerd for one task of a managed container.
func (b *backend) taskEnd(cl *containerd.Client, task containerd.Task, info containers.Container) taskEnd {
	return taskEnd{
		kill: func(ctx context.Context) error {
			_, err := task.Delete(ctx, containerd.WithProcessKill)
			return err
		},
		shim: func(ctx context.Context) error {
			_, err := cl.TaskService().Delete(ctx, &tasks.DeleteTaskRequest{ContainerID: task.ID()})
			return err
		},
		status:  func(ctx context.Context) (containerd.Status, error) { return task.Status(ctx) },
		runtime: func(ctx context.Context) error { return b.runtimeDelete(ctx, info, task.ID()) },
	}
}

// dropTask deletes the task of a start that failed; what cannot be deleted now is left for Delete, and logged.
func (b *backend) dropTask(ctx context.Context, cl *containerd.Client, ctr containerd.Container, task containerd.Task) {
	ctx = context.WithoutCancel(ctx)
	info, _ := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
	if _, err := b.taskEnd(cl, task, info).end(ctx); err != nil {
		b.env.Logger.Warn("deleting the task of a failed start", "handle", task.ID(), "err", err)
	}
}

// ociRuntime is the OCI runtime binary a container's shim runs and the
// directory that runtime keeps its state in.
func (b *backend) ociRuntime(info containers.Container) (bin, root string) {
	b.mu.Lock()
	bin = b.runtime
	b.mu.Unlock()
	root = shimRuncRoot
	if info.Runtime.Options != nil {
		if v, err := typeurl.UnmarshalAny(info.Runtime.Options); err == nil {
			if o, ok := v.(*options.Options); ok {
				if o.BinaryName != "" {
					bin = o.BinaryName
				}
				if o.Root != "" {
					root = o.Root
				}
			}
		}
	}
	return bin, filepath.Join(root, b.cfg.Get().Namespace)
}

// runtimeState is the file the OCI runtime keeps for exactly this container
// ("": none): runc's <root>/<id>/state.json, runsc's <root>/<id>_sandbox:<id>.state.
func runtimeState(root, handle string) string {
	for _, p := range []string{filepath.Join(root, handle, "state.json"), filepath.Join(root, handle+"_sandbox:"+handle+".state")} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// runtimeDelete runs the OCI runtime's own forced delete of a container in the
// shim's state directory: what containerd runs for a task whose shim died
// (containerd-shim-runc-v2 `delete`). It removes the runtime's state and stops
// what is left of the container. Nothing runs when the runtime has no state
// for exactly this id: runsc takes an id as an abbreviation, so without that
// check `delete --force k-web` would delete k-web-2.
func (b *backend) runtimeDelete(ctx context.Context, info containers.Container, handle string) error {
	bin, root := b.ociRuntime(info)
	if bin == "" || runtimeState(root, handle) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(1000, b.cfg.Get().CleanupTimeoutMs))*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--root", root, "delete", "--force", handle).CombinedOutput() //nolint:gosec // the configured runtime, a managed container's id
	if err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("%s --root %s delete --force %s: %w: %s", bin, root, handle, err, line)
	}
	return nil
}

// runtimeGone: the runtime says there is nothing left to signal. runc's
// answers reach us as NotFound through the shim; runsc's does not.
func runtimeGone(err error) bool {
	return err != nil && strings.Contains(err.Error(), "sandbox is not running")
}
