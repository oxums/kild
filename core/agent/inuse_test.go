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

// A container backend with workloads is not deleted: its files would go, and
// nothing could stop what runs on it. Without any it is.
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
	_, err = h.Create(ctx, component.CreateRequest{ID: "agent-vms-2", Component: fake.ID, Name: "vms-2", Config: json.RawMessage(`{"namespace":"kild"}`)})
	ok(t, err)
	logs := filepath.Join(instanceDir(state, "agent-vms"), "logs", list.Msg.Workloads[0].Handle)
	ok(t, os.MkdirAll(logs, 0o700))
	if err := a.del(ctx, "vms"); !errors.Is(err, component.ErrInUse) {
		t.Fatalf("deleted with a workload of its own: %v", err)
	}
	ok(t, os.RemoveAll(logs))
	ok(t, a.del(ctx, "vms"))
	ok(t, a.del(ctx, "vms-2")) // the last one, with nothing on it
	if n := len(h.List()); n != 0 {
		t.Fatalf("%d instances left", n)
	}
}
