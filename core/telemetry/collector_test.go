package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// listing is a container backend that lists what it is told and holds log streams open.
type listing struct {
	containerv1connect.UnimplementedContainerServiceHandler

	mu   sync.Mutex
	list []*containerv1.Workload
	logs []string // handles followed
}

func (l *listing) List(context.Context, *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return connect.NewResponse(&containerv1.ListResponse{Workloads: l.list}), nil
}

func (l *listing) Logs(ctx context.Context, r *connect.Request[containerv1.LogsRequest], _ *connect.ServerStream[containerv1.LogsResponse]) error {
	l.mu.Lock()
	l.logs = append(l.logs, r.Msg.Handle)
	l.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (l *listing) followed() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Sorted(slices.Values(l.logs))
}

type oneHost struct{ conn component.Conn }

func (h oneHost) Conn(string) (component.Conn, error) { return h.conn, nil }
func (h oneHost) List() []component.Snapshot {
	return []component.Snapshot{{ID: "agent@nd_1:gvisor", Kind: "container", Component: "c/gvisor", State: component.StateServing}}
}

// A node can list any number of workloads under one valid sandbox id. Only one
// gets a stream, the running one; everything else is followed as before.
func TestCollectorOneWorkloadPerSandbox(t *testing.T) {
	const exited, running = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
	w := func(handle string, st containerv1.WorkloadState, kv ...string) *containerv1.Workload {
		lb := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			lb[kv[i]] = kv[i+1]
		}
		return &containerv1.Workload{Handle: handle, State: st, Spec: &containerv1.WorkloadSpec{Labels: lb}}
	}
	l := &listing{}
	for i := range 10 {
		st := running
		if i == 0 {
			st = exited
		}
		l.list = append(l.list, w(fmt.Sprintf("a%d", i), st, labelSandbox, "sandbox_a"))
	}
	l.list = append(l.list, w("b", running, labelSandbox, "sandbox_b"),
		w("api-0", running, LabelResource, "svc_api"), w("api-1", running, LabelResource, "svc_api"),
		w(strings.Repeat("x", maxHandle+1), running, labelSandbox, "sandbox_c"), w("stray", running))

	_, h := containerv1connect.NewContainerServiceHandler(l)
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Collector{Host: oneHost{component.Conn{HTTPClient: srv.Client(), BaseURL: srv.URL}}, Config: config.NewResolver(nil, nil), Log: slog.New(slog.DiscardHandler),
		OnLog: func(map[string]string, Line) {}, OnStats: func(map[string]string, Stats) {},
		tasks: map[string]context.CancelFunc{}, listErr: map[string]bool{}, labels: map[string]map[string]string{}, cpuLim: map[string]float64{}, marks: map[string]map[string]*mark{}}
	want := []string{"a1", "api-0", "api-1", "b"}
	c.discover(ctx)
	for deadline := time.Now().Add(5 * time.Second); len(l.followed()) < len(want) && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	c.discover(ctx) // and it stays that way
	c.mu.Lock()
	tasks, labels := len(c.tasks), len(c.labels)
	c.mu.Unlock()
	if got := l.followed(); !slices.Equal(got, want) || tasks != len(want)+1 || labels != len(want) { // +1: the stats stream
		t.Fatalf("followed %v (%d tasks, %d kept), want %v", got, tasks, labels, want)
	}
}
