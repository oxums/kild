package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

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
		tasks: map[string]*task{}, listErr: map[string]bool{}, loads: map[string]*load{}}
	want := []string{"a1", "api-0", "api-1", "b"}
	c.discover(ctx)
	for deadline := time.Now().Add(5 * time.Second); len(l.followed()) < len(want) && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	c.discover(ctx) // and it stays that way
	c.mu.Lock()
	tasks, loads := len(c.tasks), len(c.loads)
	c.mu.Unlock()
	if got := l.followed(); !slices.Equal(got, want) || tasks != len(want)+1 || loads != len(want) { // +1: the stats stream
		t.Fatalf("followed %v (%d tasks, %d kept), want %v", got, tasks, loads, want)
	}
}

// machine is a backend whose workloads keep their handle when they are deleted
// and applied again, as c/container and c/docker do it.
type machine struct {
	containerv1connect.UnimplementedContainerServiceHandler

	mu     sync.Mutex
	has    map[string]*containerv1.Workload
	out    map[string][]*containerv1.LogEntry // stays when a workload is deleted: whoever reads it has it open
	away   bool                               // List fails
	hold   chan struct{}                      // List answers what it saw only once this is closed
	stuck  chan struct{}                      // streams send nothing before this is closed
	broken bool                               // and break then
}

func (m *machine) set(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f()
}

const running, exited = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, containerv1.WorkloadState_WORKLOAD_STATE_EXITED

// apply starts a replica, over again when it was there. What it printed before is gone.
func (m *machine) apply(handle string, ms int64, kv ...string) {
	lb := map[string]string{LabelResource: "svc_1", LabelDeployment: "dep_1", LabelReplica: "0"}
	for i := 0; i < len(kv); i += 2 {
		lb[kv[i]] = kv[i+1]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.has[handle] = &containerv1.Workload{Handle: handle, State: running, CreatedAtMs: ms, Spec: &containerv1.WorkloadSpec{Labels: lb}}
	m.out[handle] = nil
}

func (m *machine) print(handle string, ms int64, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.out[handle] = append(m.out[handle], &containerv1.LogEntry{TimeMs: ms, Stream: containerv1.LogStream_LOG_STREAM_STDERR, Text: text})
}

// exit ends a replica and returns what a list says of it then.
func (m *machine) exit(handle string, ms int64) *containerv1.Workload {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := proto.CloneOf(m.has[handle])
	w.State, w.FinishedAtMs = exited, ms
	m.has[handle] = w
	return w
}

func (m *machine) List(context.Context, *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	m.mu.Lock()
	away, hold, res := m.away, m.hold, &containerv1.ListResponse{Workloads: slices.Collect(maps.Values(m.has))}
	m.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if away {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("away"))
	}
	return connect.NewResponse(res), nil
}

func (m *machine) Logs(ctx context.Context, r *connect.Request[containerv1.LogsRequest], st *connect.ServerStream[containerv1.LogsResponse]) error {
	for sent := 0; ; time.Sleep(time.Millisecond) {
		m.mu.Lock()
		if stuck, broken := m.stuck, m.broken; stuck != nil {
			m.mu.Unlock()
			if <-stuck; broken {
				return connect.NewError(connect.CodeUnavailable, errors.New("the connection broke"))
			}
			m.mu.Lock()
		}
		alive, out := m.has[r.Msg.Handle].GetState() == running, slices.Clone(m.out[r.Msg.Handle][min(sent, len(m.out[r.Msg.Handle])):])
		m.mu.Unlock()
		sent += len(out)
		if out = slices.DeleteFunc(out, func(e *containerv1.LogEntry) bool { return e.TimeMs < r.Msg.SinceMs }); len(out) > 0 {
			if err := st.Send(&containerv1.LogsResponse{Entries: out}); err != nil {
				return err
			}
		}
		if !alive || ctx.Err() != nil {
			return nil
		}
	}
}

// lines is what a collector put into the log.
type lines struct {
	mu  sync.Mutex
	all []string
}

func (l *lines) add(lb map[string]string, x Line) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, lb[LabelReplica]+" "+x.Text)
}

func (l *lines) want(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		l.mu.Lock()
		got = slices.Clone(l.all)
		l.mu.Unlock()
		if len(got) >= len(want) || time.Now().After(deadline) {
			break
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the log has %q, want %q", got, want)
	}
}

func collecting(t *testing.T) (*Collector, *machine, *lines) {
	m, out := &machine{has: map[string]*containerv1.Workload{}, out: map[string][]*containerv1.LogEntry{}}, &lines{}
	_, h := containerv1connect.NewContainerServiceHandler(m)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Cleanup(srv.CloseClientConnections)
	return &Collector{Host: oneHost{component.Conn{HTTPClient: srv.Client(), BaseURL: srv.URL}}, Config: config.NewResolver(nil, nil), Log: slog.New(slog.DiscardHandler),
		OnLog: out.add, OnStats: func(map[string]string, Stats) {}, tasks: map[string]*task{}, listErr: map[string]bool{}, loads: map[string]*load{}}, m, out
}

const inst = "agent@nd_1:gvisor"

// idle waits until nothing but the stats stream is open.
func (c *Collector) idle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		n := len(c.tasks)
		c.mu.Unlock()
		if n <= 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d streams are still open", n)
		}
	}
}

// TestCollectorReadsEveryLife: a replica in a crash loop has the same handle
// each time, and most of its lives end between two passes. Each is read once,
// by a pass that still finds it or by the deploy engine before it deletes it.
func TestCollectorReadsEveryLife(t *testing.T) {
	c, m, out := collecting(t)
	ctx := t.Context()
	var want []string
	for life := range int64(6) {
		m.apply("k-1", life*100+1)
		m.print("k-1", life*100+2, fmt.Sprintf("Error: life %d", life))
		m.print("k-1", life*100+2, "    at start")
		w := m.exit("k-1", life*100+3)
		want = append(want, fmt.Sprintf("0 Error: life %d", life), "0     at start")
		if life%2 == 0 {
			c.ReadToEnd(ctx, inst, "k-1", w)
			c.ReadToEnd(ctx, inst, "k-1", w)
			out.mu.Lock()
			n := len(out.all)
			out.mu.Unlock()
			if n != len(want) {
				t.Fatalf("life %d: %d lines were read when it could be deleted, want %d", life, n, len(want))
			}
		}
		c.discover(ctx)
		c.discover(ctx)
		c.idle(t)
		out.want(t, want...)
	}
}

// TestCollectorWaitsForTheRest: a replica that is followed prints its trace and
// exits, also while the connection breaks.
func TestCollectorWaitsForTheRest(t *testing.T) {
	c, m, out := collecting(t)
	m.apply("k-1", 1)
	c.discover(t.Context())
	m.print("k-1", 2, "listening")
	out.want(t, "0 listening")
	stuck, read := make(chan struct{}), make(chan struct{})
	m.set(func() { m.stuck, m.broken = stuck, true })
	time.Sleep(20 * time.Millisecond) // the stream is stuck
	m.print("k-1", 3, "Error: gone")
	w := m.exit("k-1", 4)
	go func() { defer close(read); c.ReadToEnd(t.Context(), inst, "k-1", w) }()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-read:
		t.Fatal("it did not wait for the stream that is open")
	default:
	}
	m.set(func() { m.stuck = nil })
	close(stuck)
	<-read
	out.mu.Lock()
	n := len(out.all)
	out.mu.Unlock()
	if n != 2 {
		t.Fatalf("%d lines were read when it could be deleted, want 2", n)
	}
	out.want(t, "0 listening", "0 Error: gone")
}

// TestCollectorLetsALogEnd: what a replica prints while it is stopped still comes
// when a pass no longer finds it. A stream that does not end is given up.
func TestCollectorLetsALogEnd(t *testing.T) {
	c, m, out := collecting(t)
	m.apply("k-1", 1)
	c.discover(t.Context())
	m.print("k-1", 2, "listening")
	out.want(t, "0 listening")
	stuck := make(chan struct{})
	m.set(func() { m.stuck = stuck })
	time.Sleep(20 * time.Millisecond)
	m.print("k-1", 3, "Error: not saved")
	m.set(func() { clear(m.has) })
	c.discover(t.Context())
	close(stuck)
	out.want(t, "0 listening", "0 Error: not saved")

	stuck = make(chan struct{})
	defer close(stuck)
	m.set(func() { m.stuck = stuck })
	m.apply("k-2", 4)
	c.discover(t.Context())
	m.set(func() { clear(m.has) })
	c.discover(t.Context())
	c.discover(t.Context())
	c.idle(t)
}

// TestCollectorKeepsItsPlace: neither a node that was away for a pass nor a
// pass that looked before a run began make lines come twice or not at all.
func TestCollectorKeepsItsPlace(t *testing.T) {
	c, m, out := collecting(t)
	ctx := t.Context()
	m.apply("k-1", 1)
	m.print("k-1", 2, "one")
	m.exit("k-1", 3)
	c.discover(ctx)
	out.want(t, "0 one")
	c.idle(t)
	m.set(func() { m.away = true })
	c.discover(ctx)
	host := c.Host
	c.Host = nobody{host} // not connected
	c.discover(ctx)
	c.Host = host
	m.set(func() { m.away = false })
	c.discover(ctx)
	c.idle(t)
	out.want(t, "0 one")

	// A pass is at work, and what it knows is from before the run.
	looked, stuck, passed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m.set(func() { m.hold, m.stuck = looked, stuck })
	go func() { defer close(passed); c.discover(ctx) }()
	time.Sleep(20 * time.Millisecond) // it looks
	m.apply("run-1", 11, labelCron, "1")
	m.print("run-1", 12, "Error: a run")
	w, read := m.exit("run-1", 13), make(chan struct{})
	go func() { defer close(read); c.ReadToEnd(ctx, inst, "run-1", w) }()
	time.Sleep(20 * time.Millisecond) // it reads
	close(looked)
	<-passed
	close(stuck)
	<-read
	out.want(t, "0 one", "0 Error: a run")
	c.discover(ctx)
	c.idle(t)
	out.want(t, "0 one", "0 Error: a run")

	m.set(func() { clear(m.has) })
	c.discover(ctx)
	if len(c.loads) != 0 {
		t.Fatalf("%d deleted workloads are still known", len(c.loads))
	}
}

type nobody struct{ Host }

func (nobody) List() []component.Snapshot { return nil }

// TestCollectorAsksWhereItStopped: after a restart the log says how far each
// replica was read. What was made since then has nothing in it, give or take a
// minute between two clocks, and what it has of a run may be another run's.
func TestCollectorAsksWhereItStopped(t *testing.T) {
	c, m, out := collecting(t)
	c.started = time.UnixMilli(1000)
	var mu sync.Mutex
	asked := map[string]int64{}
	c.Since = func(_ context.Context, lb map[string]string, stream string, created time.Time) time.Time {
		mu.Lock()
		defer mu.Unlock()
		asked[lb[LabelReplica]+lb[labelCron]] = created.UnixMilli()
		if stream != "stderr" || lb[LabelReplica] == "1" {
			return time.Time{}
		}
		return time.UnixMilli(max(500, created.UnixMilli()+400))
	}
	for i, r := range []struct {
		replica, cron string
		created       int64
	}{{"0", "", 100}, {"1", "", 200}, {"0", "1", 300}, {"0", "1", 2000}, {"2", "", 2000}, {"3", "", 62_000}} {
		h := fmt.Sprintf("w-%d", i)
		m.apply(h, r.created, LabelReplica, r.replica, labelCron, r.cron)
		m.print(h, r.created+1, h+" first")
		m.print(h, r.created+901, h+" second")
		c.ReadToEnd(t.Context(), inst, h, m.exit(h, r.created+902))
	}
	out.want(t, "0 w-0 second", "1 w-1 first", "1 w-1 second", "0 w-2 second", "0 w-3 first", "0 w-3 second", "2 w-4 second", "3 w-5 first", "3 w-5 second")
	if want := map[string]int64{"0": 100, "1": 200, "01": 300, "2": 2000}; !maps.Equal(asked, want) {
		t.Fatalf("asked about %v, want %v", asked, want)
	}
}
