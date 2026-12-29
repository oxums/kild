package deploy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// cluster is a backend with a network of its own: it runs one replica, and
// answers its port with the handle it was reached by and what it was sent.
type cluster struct {
	containerv1connect.UnimplementedContainerServiceHandler
	caps *containerv1.Capabilities

	mu     sync.Mutex
	handle string
	lists  int
}

// oneBackend answers for every container backend.
type oneBackend struct {
	Components
	client containerv1connect.ContainerServiceClient
}

func (b oneBackend) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return b.client, nil
}

func (c *cluster) GetCapabilities(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: c.caps}), nil
}

func (c *cluster) List(_ context.Context, r *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lists++
	out := &containerv1.ListResponse{}
	if r.Msg.Labels[LabelDeployment] == "dep_1" && c.handle != "" {
		out.Workloads = []*containerv1.Workload{{Handle: c.handle, WorkloadId: workloadID("dep_1", 0), State: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING}}
	}
	return connect.NewResponse(out), nil
}

func (c *cluster) PortForward(_ context.Context, st *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	c.mu.Lock()
	h := c.handle
	c.mu.Unlock()
	if m.GetStart().GetHandle() != h {
		return connect.NewError(connect.CodeNotFound, errors.New("no such workload"))
	}
	port := m.GetStart().GetPort()
	if port != 8080 && port != 8081 {
		return connect.NewError(connect.CodeUnavailable, errors.New("connection refused"))
	}
	if err := st.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Connected{Connected: true}}); err != nil {
		return err
	}
	if port == 8081 { // as a real cluster says it
		return connect.NewError(connect.CodeUnavailable, errors.New("failed to connect to localhost:8081 inside namespace"))
	}
	var sent strings.Builder
	for {
		m, err := st.Receive()
		if err != nil {
			return err
		}
		sent.Write(m.GetData())
		if m.GetCloseWrite() { // the half close arrives: the answer still goes back
			return st.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Data{Data: []byte(h + " got " + sent.String() + "\n")}})
		}
	}
}

func foreignEngine(t *testing.T) (*Engine, *cluster) {
	t.Helper()
	c := &cluster{handle: "kild-env-1.job-a", caps: &containerv1.Capabilities{Network: containerv1.NetworkAttachment_NETWORK_ATTACHMENT_FOREIGN, PortForward: true, VolumeKinds: []string{"claim"}}}
	mux := http.NewServeMux()
	mux.Handle(containerv1connect.NewContainerServiceHandler(c))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL)
	e := &Engine{log: slog.New(slog.DiscardHandler), cfg: config.NewResolver(config.NewMemStore(), nil), comps: oneBackend{client: client}, logs: func(string, string, string, ...string) {}}
	t.Cleanup(func() { e.idleForwards(0) })
	return e, c
}

// TestDialIntoACluster: whoever has to know whether a request arrived does not
// get the listener, which takes every connection.
func TestDialIntoACluster(t *testing.T) {
	e, c := foreignEngine(t)
	snap := &Snapshot{Foreign: true, Bindings: map[string]string{KindContainer: "k8s"}}
	wid := workloadID("dep_1", 0)
	dial := func(port int) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		conn, err := e.Dial(ctx, e.address(snap, nil, wid, port))
		if err == nil {
			t.Cleanup(func() { _ = conn.Close() }) // the cluster's server waits for it when the test ends
		}
		return conn, err
	}
	conn, err := dial(8080)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "hello"); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if _, err := dial(9999); err == nil {
		t.Fatal("connected to a port nobody listens on")
	}
	if conn, err = dial(8081); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, ErrRefused) {
		t.Fatalf("a port nobody listens on, found out after connecting: %v", err)
	}
	_ = conn.Close()
	c.mu.Lock()
	c.handle = "" // the pod is gone
	c.mu.Unlock()
	if _, err := dial(8080); err == nil {
		t.Fatal("connected to a workload that is gone")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if conn, err = e.Dial(t.Context(), ln.Addr().String()); err != nil {
		t.Fatalf("an address on Kild's own machines: %v", err)
	}
	_ = conn.Close()
}

// A route, the database explorer and a function reach a workload in a cluster
// through a listener on this machine, also after it was started again there.
func TestForwardIntoACluster(t *testing.T) {
	e, c := foreignEngine(t)
	snap := &Snapshot{Foreign: true, Bindings: map[string]string{KindContainer: "k8s"}}
	wid := workloadID("dep_1", 0)
	ask := func(addr string) string {
		t.Helper()
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(conn, "hello"); err != nil {
			t.Fatal(err)
		}
		_ = conn.(*net.TCPConn).CloseWrite()
		line, _ := bufio.NewReader(conn).ReadString('\n')
		return strings.TrimSpace(line)
	}
	addr := e.address(snap, nil, wid, 8080)
	if host, _, err := net.SplitHostPort(addr); err != nil || host != "127.0.0.1" {
		t.Fatalf("a listener on the loopback only, got %q", addr)
	}
	if got := ask(addr); got != "kild-env-1.job-a got hello" {
		t.Fatalf("answer %q", got)
	}
	if again := e.address(snap, nil, wid, 8080); again != addr {
		t.Fatalf("the address changed from %s to %s: every route would be written again", addr, again)
	}
	if ask(addr); c.lists != 1 {
		t.Fatalf("asked for the handle %d times, want once", c.lists)
	}

	c.mu.Lock()
	c.handle = "kild-env-1.job-b"
	c.mu.Unlock()
	if got := ask(addr); got != "kild-env-1.job-b got hello" {
		t.Fatalf("after it was started again: %q", got)
	}

	if got := ask(e.address(snap, nil, wid, 9999)); got != "" {
		t.Fatalf("a port nobody listens on closes the connection, so the router tries another replica; got %q", got)
	}

	if e.idleForwards(time.Hour); len(e.forwards.lis) != 2 {
		t.Fatalf("closed listeners in use: %d left", len(e.forwards.lis))
	}
	left := func() int {
		e.idleForwards(0)
		e.forwards.mu.Lock()
		defer e.forwards.mu.Unlock()
		return len(e.forwards.lis) + len(e.forwards.handles)
	}
	for end := time.Now().Add(10 * time.Second); left() != 0; time.Sleep(10 * time.Millisecond) { // the last connection may still be closing
		if time.Now().After(end) {
			t.Fatal("idle listeners stay open")
		}
	}
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("the address still answers")
	}

	// On Kild's own machines nothing changes.
	if got := e.address(&Snapshot{}, map[string]string{wid: "10.1.0.2"}, wid, 80); got != "10.1.0.2:80" {
		t.Fatalf("own network: %q", got)
	}
	if got := e.address(&Snapshot{}, nil, wid, 80); got != "" {
		t.Fatalf("not attached: %q", got)
	}
}

func TestKubectlCommand(t *testing.T) {
	e, _ := foreignEngine(t)
	d := &domain.Deployment{ID: "dep_1"}
	snap := &Snapshot{Foreign: true, Bindings: map[string]string{KindContainer: "k8s"}}
	if got := e.Kubectl(t.Context(), d, snap); got != "kubectl -n kild-env-1 exec -it job/job-a -- sh" {
		t.Fatalf("%q", got)
	}
	if got := e.Kubectl(t.Context(), &domain.Deployment{ID: "dep_2"}, snap); got != "" {
		t.Fatalf("nothing runs: %q", got)
	}
	if got := e.Kubectl(t.Context(), d, &Snapshot{}); got != "" {
		t.Fatalf("not in a cluster: %q", got)
	}
}

// Egress rules nobody enforces in a cluster refuse the deployment instead of being dropped quietly.
func TestEgressRulesRefuseACluster(t *testing.T) {
	e, c := foreignEngine(t)
	old := EgressPolicy
	t.Cleanup(func() { EgressPolicy = old })
	var policy *networkv1.EgressPolicy
	EgressPolicy = func(context.Context, string, string, *domain.Resource) (*networkv1.EgressPolicy, error) {
		return policy, nil
	}
	d := &domain.Deployment{ID: "dep_1", ResourceID: "res_1", EnvironmentID: "env_1"}
	snap := func() *Snapshot {
		return &Snapshot{Foreign: true, Resource: &domain.Resource{Name: "web"}, Bindings: map[string]string{KindContainer: "k8s"}}
	}
	if refused, err := e.settleForeign(t.Context(), d, snap()); refused != "" || err != nil {
		t.Fatalf("no rules: %q %v", refused, err)
	}
	policy = &networkv1.EgressPolicy{}
	if refused, err := e.settleForeign(t.Context(), d, snap()); err != nil || !strings.Contains(refused, "egress rules") {
		t.Fatalf("rules that would not hold: %q %v", refused, err)
	}
	c.caps.Network = containerv1.NetworkAttachment_NETWORK_ATTACHMENT_NETNS // one of Kild's own backends enforces them
	if refused, err := e.settleForeign(t.Context(), d, snap()); refused != "" || err != nil {
		t.Fatalf("own machines: %q %v", refused, err)
	}
}

// kept is a store with one deployment in it.
type kept struct {
	store.Store
	d *domain.Deployment
}

type keptTx struct {
	store.Tx
	d *domain.Deployment
}

func (k kept) Tx(_ context.Context, f func(store.Tx) error) error { return f(keptTx{d: k.d}) }

func (k keptTx) GetDeployment(context.Context, string) (*domain.Deployment, error) { return k.d, nil }

func (k keptTx) SetDeploymentSnapshot(_ context.Context, _ string, raw json.RawMessage) error {
	k.d.Snapshot = raw
	return nil
}

// What fails in a cluster failed on none of Kild's machines, so none is named: a check there would look at the wrong one.
func TestFailedInACluster(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		raw, err := json.Marshal(&Snapshot{Foreign: foreign})
		if err != nil {
			t.Fatal(err)
		}
		d := &domain.Deployment{ID: "dep_1", Snapshot: raw}
		e := &Engine{st: kept{d: d}}
		if err := e.saveNode(t.Context(), d.ID, placement.Server); err != nil {
			t.Fatal(err)
		}
		if got := ReadSnapshot(d).Node; (got == "") != foreign {
			t.Errorf("in a cluster %v: %q", foreign, got)
		}
	}
}

// A build that failed on another machine failed there: "How to fix" looks at that one.
func TestFailedOnTheBuildMachine(t *testing.T) {
	for state, want := range map[domain.DeploymentState]string{domain.DeployBuilding: "node_1", domain.DeployDeploying: placement.Server} {
		raw, err := json.Marshal(&Snapshot{BuiltOn: &BuiltOn{Node: "node_1", Name: "x64"}})
		if err != nil {
			t.Fatal(err)
		}
		d := &domain.Deployment{ID: "dep_1", State: state, Snapshot: raw}
		if err := (&Engine{st: kept{d: d}}).saveNode(t.Context(), d.ID, placement.Server); err != nil {
			t.Fatal(err)
		}
		if got := ReadSnapshot(d); got.Node != want || (got.NodeName == "x64") != (want == "node_1") {
			t.Errorf("%s: it failed on %q (%s)", state, got.Node, got.NodeName)
		}
	}
}

func TestReach(t *testing.T) {
	own := &Endpoint{}
	if got, err := own.Reach("postgres://u:p@10.0.0.2:5432/db"); err != nil || got != "postgres://u:p@10.0.0.2:5432/db" {
		t.Fatalf("own network: %q %v", got, err)
	}
	ep := &Endpoint{reach: func(int) (string, error) { return "127.0.0.1:40001", nil }}
	if got, err := ep.Reach("postgres://u:p@" + noAddress + ":5432/db?sslmode=disable"); err != nil || got != "postgres://u:p@127.0.0.1:40001/db?sslmode=disable" {
		t.Fatalf("in a cluster: %q %v", got, err)
	}
	if _, err := ep.Reach("postgres://u:secret@%zz"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("the error tells the password: %v", err)
	}
}

// described are components that say what they are, with no instance that would answer.
type described struct {
	Components
	provides map[string][]string
}

func (d described) Provides(_ context.Context, id string) ([]string, bool) {
	p, ok := d.provides[id]
	return p, ok
}

// A cron job deploys while its backend is down. What the component says of itself is enough to know that it
// is no cluster: asking the instance would hold the deployment for the whole retry budget, and then fail it.
func TestBackendThatIsDownIsNotAsked(t *testing.T) {
	e, _ := foreignEngine(t)
	e.comps = described{provides: map[string][]string{"dock": {"volume.named", "network.foreign"}, "k8s": {"volume.claim", "network.foreign"}}}
	old := EgressPolicy
	t.Cleanup(func() { EgressPolicy = old })
	EgressPolicy = func(context.Context, string, string, *domain.Resource) (*networkv1.EgressPolicy, error) {
		return &networkv1.EgressPolicy{}, nil // a cluster is told by its refusal
	}
	d := &domain.Deployment{ID: "dep_1", ResourceID: "res_1", EnvironmentID: "env_1"}
	for id, cluster := range map[string]bool{"dock": false, "k8s": true} {
		refused, err := e.settleForeign(t.Context(), d, &Snapshot{Resource: &domain.Resource{Name: "web"}, Bindings: map[string]string{KindContainer: id}})
		if err != nil || (refused != "") != cluster {
			t.Errorf("%s: %q %v", id, refused, err)
		}
	}
}
