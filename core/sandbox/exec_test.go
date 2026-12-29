package sandbox_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/sandbox"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// deaf is a container whose command prints something and never reads its input.
type deaf struct {
	containerv1connect.UnimplementedContainerServiceHandler
	left chan struct{}
}

func (d *deaf) Exec(ctx context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	_ = st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: []byte("ready")}})
	<-ctx.Done()
	d.left <- struct{}{}
	return ctx.Err()
}

// deafComps has sandboxes with such commands.
type deafComps struct {
	*comps
	c containerv1connect.ContainerServiceClient
}

func (d deafComps) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return d.c, nil
}

// TestExecDeaf: a command that does not take its input is left when its time is up, or its caller has gone.
func TestExecDeaf(t *testing.T) {
	d := &deaf{left: make(chan struct{}, 1)}
	_, h := containerv1connect.NewContainerServiceHandler(d)
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	defer srv.CloseClientConnections()
	w := newWorld(t)
	s, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{}, true)
	must(t, err)
	m := sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Logger: slog.New(slog.DiscardHandler), Now: time.Now,
		Components: deafComps{w.c, containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL)}})
	defer m.Stop()
	for name, limit := range map[string]int{"its time is up": 300, "the caller has gone": 60_000} {
		ctx, cancel := context.WithCancel(w.ctx)
		defer cancel()
		req := sandbox.SandboxExec{Command: "sleep 100", Stdin: strings.Repeat("x", 8<<20), TimeoutMs: limit}
		if limit > 1000 {
			time.AfterFunc(300*time.Millisecond, cancel)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _, _ = m.Exec(ctx, s.ID, req, func(string, []byte) error { return nil })
		}()
		for _, c := range []<-chan struct{}{done, d.left} {
			select {
			case <-c:
			case <-time.After(5 * time.Second):
				t.Fatal(name + ": it still waits")
			}
		}
	}
}
