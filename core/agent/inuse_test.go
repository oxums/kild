package agent

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/container/fake"
)

// A container backend with workloads, or with snapshots people took, is not
// deleted: its files would go, and nothing could stop what runs on it. Without
// any it is. Machines that wait for a sandbox and templates are Kild's own.
func TestDeleteBackendInUse(t *testing.T) {
	ctx, state := t.Context(), t.TempDir()
	st, err := newFileStore(filepath.Join(state, "components.json"))
	ok(t, err)
	cfg := config.NewResolver(nil, map[string]any{"agent.state.dir": state})
	h := component.New(component.Options{Store: st, Config: cfg, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), StateDir: filepath.Join(state, "components")})
	h.Register(component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New})
	ok(t, h.Start(ctx))
	t.Cleanup(func() { _ = h.Close(ctx) })
	a := &Agent{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), host: h}
	_, err = h.Create(ctx, component.CreateRequest{ID: "agent-vms", Component: fake.ID, Name: "vms", Config: json.RawMessage(`{"namespace":"kild"}`)})
	ok(t, err)
	conn, err := h.Conn("agent-vms")
	ok(t, err)
	c := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	eventually(t, "the backend takes a workload", func() bool {
		_, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{WorkloadId: "w1", Image: &containerv1.Image{Ref: "nginx"}}}))
		return err == nil
	})
	if err := a.del(ctx, "vms"); !errors.Is(err, component.ErrInUse) || !strings.Contains(err.Error(), "one service") {
		t.Fatalf("deleted with a workload on it: %v", err)
	}
	list, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
	ok(t, err)
	// Two instances in one namespace list each other's workloads. Only its own keep one from being deleted.
	_, err = h.Create(ctx, component.CreateRequest{ID: "agent-vms-2", Component: fake.ID, Name: "vms-2", Config: json.RawMessage(`{"namespace":"kild","warmPool":true}`)})
	ok(t, err)
	logs := filepath.Join(instanceDir(state, "agent-vms"), "logs", list.Msg.Workloads[0].Handle)
	ok(t, os.MkdirAll(logs, 0o700))
	if err := a.del(ctx, "vms"); !errors.Is(err, component.ErrInUse) {
		t.Fatalf("deleted with a workload of its own: %v", err)
	}
	ok(t, os.RemoveAll(logs))
	ok(t, a.del(ctx, "vms"))

	conn, err = h.Conn("agent-vms-2")
	ok(t, err)
	c = containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	var waiting string
	eventually(t, "a machine waits for a sandbox", func() bool {
		res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{
			WorkloadId: "w2", Image: &containerv1.Image{Ref: "nginx"}, Snapshot: &containerv1.SnapshotUse{Hold: true},
		}}))
		if err == nil {
			waiting = res.Msg.Workload.Handle
		}
		return err == nil
	})
	if err := a.del(ctx, "vms-2"); !errors.Is(err, component.ErrInUse) || !strings.Contains(err.Error(), "sandbox.pool.running 0") {
		t.Fatalf("deleted with a waiting machine on it: %v", err)
	}
	_, err = c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: waiting}))
	ok(t, err)
	snap := filepath.Join(instanceDir(state, "agent-vms-2"), "checkpoints", "snap_1")
	ok(t, os.MkdirAll(snap, 0o700))
	ok(t, os.WriteFile(filepath.Join(snap, "kild-checkpoint.json"), []byte("{}"), 0o600))
	if err := a.del(ctx, "vms-2"); !errors.Is(err, component.ErrInUse) || !strings.Contains(err.Error(), "a snapshot of a sandbox") {
		t.Fatalf("deleted with a snapshot on it: %v", err)
	}
	ok(t, os.WriteFile(filepath.Join(snap, "template"), nil, 0o600))
	ok(t, a.del(ctx, "vms-2")) // the last one, with nothing but a template on it
	if n := len(h.List()); n != 0 {
		t.Fatalf("%d instances left", n)
	}
}
