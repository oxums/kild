package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
	"github.com/oxums/kild/gen/kild/ingress/v1/ingressv1connect"
	volumev1 "github.com/oxums/kild/gen/kild/volume/v1"
	"github.com/oxums/kild/gen/kild/volume/v1/volumev1connect"
)

// A cluster in one process (D356): every machine has its own component host,
// with its own state directory, behind a wire that can be cut. The clock is
// moved by moving what the server was last told: how long a machine is silent
// is the only time placement measures.

type machine struct {
	id, name, region, arch string
	host                   *component.Host
	dir                    string

	cut     bool // nobody reaches it; what runs there goes on
	removed bool
	since   time.Time
	out     string // why it takes nothing new
	mute    bool   // it answers, but not when it is asked what it runs
	free    int64

	memory hostmem.Answer // what it says about its memory; without a size it is too old to say
	swapBy string

	onSwapBy func() // before that is said (memory_move_test.go)
}

type cluster struct {
	*world
	one bool // no other machine ever joined

	routers *testRouters

	mmu    sync.Mutex
	ms     []*machine // the server first
	told   []string
	names  map[string][]string                // of workloads, as the others heard them from the server
	onCall func(node string, r *http.Request) // before each call to a machine, which it may hold (memory_move_test.go)
	asked  int                                // how often a machine was asked for its memory
	late   *held                              // starts of containers that take long (gpu_test.go)
	hung   *machine                           // the machine whose GPUs do not answer (gpu_test.go)
	looks  int                                // how often that one was asked for them
}

func newCluster(t *testing.T, nodes ...string) *cluster {
	t.Helper()
	w := newWorld(t)
	c := &cluster{world: w, names: map[string][]string{}}
	for k, v := range map[string]any{
		"deploy.instance.c": "agent:container", "deploy.instance.net": "agent:bridge", "deploy.instance.v": "agent:dir",
		"placement.recheck": 1000, "placement.ask_timeout": 1000, "placement.move.tries": 2, "placement.move.progress": 200, "placement.settle": 0,
	} {
		must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""))
	}
	for i, name := range append([]string{placement.Server}, nodes...) {
		m := &machine{id: name, name: name, arch: runtime.GOARCH, dir: t.TempDir(), since: time.Now(), free: 8 << 30}
		if i > 0 {
			m.id = "nd_" + name
		}
		m.host = component.New(component.Options{Store: component.NewMemStore(), Config: w.cfg, StateDir: m.dir, Logger: slog.New(slog.DiscardHandler)})
		m.host.RegisterBuiltins()
		must(t, m.host.Start(w.ctx))
		for _, f := range []struct{ name, component, cfg string }{
			{"container", "c/fake", `{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20}`},
			{"bridge", "net/fake", `{}`}, {"dir", "v/fake", `{}`}, {deploy.RouterInstance, "n/fake", `{"certSeconds":0,"accessLogsPerMinute":0}`},
		} {
			_, err := m.host.Create(w.ctx, component.CreateRequest{ID: f.name, Component: f.component, Name: f.name, Config: json.RawMessage(f.cfg)})
			must(t, err)
		}
		m.serves(t)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = m.host.Close(ctx)
		})
		c.ms = append(c.ms, m)
	}
	t.Cleanup(w.kill) // before the machines go
	w.doc.Resources[w.resID].Spec = json.RawMessage(`{"source":{"image":"web:1"},"config":{"healthcheckPath":"/health","replicas":2,"domains":[{"host":"` + host + `","port":8080}]}}`)
	return c
}

// serves waits until everything on the machine takes calls.
func (m *machine) serves(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); slices.ContainsFunc(m.host.List(), func(s component.Snapshot) bool { return s.State != component.StateServing }); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: %+v", m.name, m.host.List())
		}
	}
}

// service changes the config of the world's service. With a volume its id is returned.
func (c *cluster) service(cfg map[string]any, volume bool) (vol string) {
	c.t.Helper()
	all := map[string]any{"healthcheckPath": "/health", "replicas": 1, "domains": []map[string]any{{"host": host, "port": 8080}}}
	for k, v := range cfg {
		all[k] = v
	}
	raw, err := json.Marshal(map[string]any{"source": map[string]any{"image": "web:1"}, "config": all})
	must(c.t, err)
	r := c.doc.Resources[c.resID]
	r.Spec, r.Volumes = raw, nil
	if volume {
		vol = domain.NewID("res")
		c.doc.Resources[vol] = &domain.Resource{Kind: domain.KindVolume, Name: "data", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
		r.Volumes = []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}}
	}
	return vol
}

// clusterComps leaves the container client as the engine made it: it looks inside.
type clusterComps struct {
	*spy
	router string // the server's
}

func (c clusterComps) Container(id string) (containerv1connect.ContainerServiceClient, error) {
	return c.HostComponents.Container(id)
}

// Ingress watches the server's router alone: the spy keeps one table.
func (c clusterComps) Ingress(id string) (ingressv1connect.IngressServiceClient, error) {
	if id != c.router {
		return c.HostComponents.Ingress(id)
	}
	return c.spy.Ingress(id)
}

func (c clusterComps) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	list, err := c.HostComponents.Instances(ctx, kind)
	if kind == deploy.KindIngress {
		list = append(list, &domain.ComponentInstance{ID: c.router, Kind: kind, Component: "n/fake", Name: "n", IsDefault: true, Enabled: true})
	}
	return list, err
}

func (c *cluster) options(s *spy, hook func(ctx context.Context, step, depID string) error, runner *jobs.Runner) deploy.Options {
	f := &deploy.Fleet{Book: placement.NewBook(c.st), Machines: c, Config: c.cfg}
	s.HostComponents = &deploy.HostComponents{Host: c.spy.Host, Store: c.st, Agent: serverConns{c}, Nodes: c, Fleet: f}
	return deploy.Options{Store: c.st, Config: c.cfg, Jobs: runner, Components: clusterComps{s, c.inst["n"]}, Version: "test", Logger: slog.New(slog.DiscardHandler), Hook: hook, Fleet: f}
}

// boot starts a server, which knows nothing but what is in the database.
func (c *cluster) boot(hook func(ctx context.Context, step, depID string) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runner = jobs.New(c.st, c.cfg)
	c.eng = deploy.New(c.options(c.spy, hook, c.runner))
	if c.routers != nil {
		c.eng.SetNodeRouters(c.routers)
	}
	c.eng.SetPlaceNotify(func(_ context.Context, _ *domain.Deployment, _, title, body string, bad bool) {
		c.mmu.Lock()
		defer c.mmu.Unlock()
		c.told = append(c.told, fmt.Sprintf("%s: %s (%v)", title, body, bad))
	})
	c.runner.Start(c.ctx)
	c.eng.Start(c.ctx)
}

func (c *cluster) said(part string) bool {
	c.mmu.Lock()
	defer c.mmu.Unlock()
	return slices.ContainsFunc(c.told, func(s string) bool { return strings.Contains(s, part) })
}

// ---- the machines, as core/api tells the engine about them ----

func (c *cluster) of(id string) *machine {
	c.mmu.Lock()
	defer c.mmu.Unlock()
	for _, m := range c.ms {
		if m.id == id || m.name == id || id == "" && m.id == placement.Server {
			return m
		}
	}
	return nil
}

func (c *cluster) change(name string, f func(*machine)) {
	m := c.of(name)
	c.mmu.Lock()
	defer c.mmu.Unlock()
	f(m)
}

// lose cuts a machine off, as if it had been silent for ago already.
func (c *cluster) lose(name string, ago time.Duration) {
	c.change(name, func(m *machine) { m.cut, m.since = true, time.Now().Add(-ago) })
}

func (c *cluster) comeBack(name string) {
	c.change(name, func(m *machine) { m.cut, m.since = false, time.Now() })
}

func (c *cluster) Exists() bool { return !c.one }

func (c *cluster) List() []placement.Node {
	c.mmu.Lock()
	defer c.mmu.Unlock()
	var out []placement.Node
	for i, m := range c.ms {
		if m.removed || c.one && i > 0 {
			continue
		}
		n := placement.Node{ID: m.id, Name: m.name, Region: m.region, Arch: m.arch, Out: m.out, MemoryFree: m.free, MemoryTotal: 16 << 30}
		if m.cut {
			n.Out, n.Gone = "Unreachable", true
		}
		out = append(out, n)
	}
	return out
}

func (c *cluster) Health(ids []string) map[string]placement.Health {
	out := map[string]placement.Health{}
	for _, id := range ids {
		if m := c.of(id); m != nil && m.id != placement.Server && id != "" {
			c.mmu.Lock()
			out[id] = placement.Health{Name: m.name, Gone: m.cut || m.removed, Since: m.since, Removed: m.removed}
			c.mmu.Unlock()
		}
	}
	return out
}

func (c *cluster) Reach(node string) error {
	m := c.of(node)
	c.mmu.Lock()
	defer c.mmu.Unlock()
	if m.cut || m.removed {
		return connect.NewError(connect.CodeUnavailable, errors.New(m.name+" is unreachable"))
	}
	return nil
}

func (c *cluster) Path(node string) error { return c.Reach(node) }

func (c *cluster) Memory(_ context.Context, node string, _ hostmem.Ask) (hostmem.Answer, error) {
	m := c.of(node)
	c.mmu.Lock()
	a := m.memory
	c.asked++
	c.mmu.Unlock()
	if a.TotalBytes == 0 {
		return a, errors.New(m.name + " runs an older version of Kild")
	}
	return a, c.Reach(node)
}

func (c *cluster) SwapBy(node string) string {
	m := c.of(node)
	c.mmu.Lock()
	by, f := m.swapBy, m.onSwapBy
	c.mmu.Unlock()
	if f != nil {
		f()
	}
	return by
}

// Where names the machine and the copy, so a test sees which one an address is.
func (c *cluster) Where(node, workload string) string { return c.of(node).name + "+" + workload }

func (c *cluster) Names(_ context.Context, _, workload string, aliases []string) {
	c.mmu.Lock()
	defer c.mmu.Unlock()
	c.names[workload] = aliases
}
func (c *cluster) Image(_, ref string) (string, error) { return ref, nil }
func (c *cluster) Pull(context.Context, string, string, string, *containerv1.ImageAuth) error {
	return nil
}
func (c *cluster) Has(node string) bool                  { m := c.of(node); return m != nil && !m.removed }
func (c *cluster) Conn(node, name string) component.Conn { return c.wire(node, name) }
func (c *cluster) Instance(_ context.Context, node, _, _ string) error {
	m := c.of(node)
	c.mmu.Lock()
	mute := m.mute
	c.mmu.Unlock()
	if mute {
		return errors.New(m.name + " did not say what it runs")
	}
	return c.Reach(node)
}

type serverConns struct{ c *cluster }

func (s serverConns) Conn(name string) component.Conn { return s.c.wire(placement.Server, name) }

func (c *cluster) wire(node, name string) component.Conn {
	m := c.of(node)
	conn, err := m.host.Conn(name)
	if err != nil { // as an agent answers for a component that it does not run
		conn = component.Conn{HTTPClient: absent{}, BaseURL: "http://" + m.name}
	}
	conn.HTTPClient = wire{c, node, conn.HTTPClient}
	return conn
}

type wire struct {
	c    *cluster
	node string
	connect.HTTPClient
}

type absent struct{}

func (absent) Do(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

func (w wire) Do(r *http.Request) (*http.Response, error) {
	if err := w.c.Reach(w.node); err != nil {
		return nil, err
	}
	w.c.mmu.Lock()
	f := w.c.onCall
	w.c.mmu.Unlock()
	if f != nil {
		f(w.node, r)
	}
	w.c.pulls(r)
	res, err := w.HTTPClient.Do(w.c.plain(w.node, r))
	if err == nil && w.c.Reach(w.node) != nil { // cut while it was asked
		_ = res.Body.Close()
		return nil, errors.New("connection reset")
	}
	return w.c.hangs(w.node, r, res), err
}

// ---- looking at a machine directly, cut off or not ----

func (c *cluster) runs(name string) []string {
	c.t.Helper()
	conn, err := c.of(name).host.Conn("container")
	must(c.t, err)
	res, err := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL).List(c.ctx, connect.NewRequest(&containerv1.ListRequest{}))
	must(c.t, err)
	var out []string
	for _, w := range res.Msg.Workloads {
		if w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || w.State == containerv1.WorkloadState_WORKLOAD_STATE_STARTING {
			out = append(out, w.WorkloadId)
		}
	}
	slices.Sort(out)
	return out
}

func (c *cluster) driver(name string) volumev1connect.VolumeServiceClient {
	conn, err := c.of(name).host.Conn("dir")
	must(c.t, err)
	return volumev1connect.NewVolumeServiceClient(conn.HTTPClient, conn.BaseURL)
}

// data is the path of a file of a volume on a machine's disk.
func (c *cluster) data(name, key, file string) string {
	m, _ := filepath.Glob(filepath.Join(c.of(name).dir, "*", "volumes", key, "data"))
	if len(m) == 0 {
		return ""
	}
	return filepath.Join(m[0], file)
}

func (c *cluster) read(name, key, file string) string {
	p := c.data(name, key, file)
	if p == "" {
		return "no volume"
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "no file"
	}
	return string(b)
}

func (c *cluster) write(name, key, file, text string) {
	c.t.Helper()
	must(c.t, os.WriteFile(c.data(name, key, file), []byte(text), 0o644))
}

// on is where the book has a deployment's replicas, by name.
func (c *cluster) on(depID string) string {
	rows, err := c.st.Placements(c.ctx)
	must(c.t, err)
	rows = slices.DeleteFunc(rows, func(r store.Placement) bool { return r.DeploymentID != depID })
	slices.SortFunc(rows, func(a, b store.Placement) int { return a.Replica - b.Replica })
	var out []string
	for _, r := range rows {
		if r.Node == "" {
			out = append(out, "-")
		} else {
			out = append(out, c.of(r.Node).name)
		}
	}
	return strings.Join(out, " ")
}

func (c *cluster) until(what string, within time.Duration, ok func() bool) {
	c.t.Helper()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	for _, m := range c.ms {
		c.t.Logf("%s runs %v", m.name, c.runs(m.name))
	}
	for _, e := range c.spy.endpoints() {
		c.t.Logf("endpoint %s %s", e.Address, e.State)
	}
	if list, err := c.st.ListJobs(c.ctx, store.JobFilter{}, store.Page{Limit: 100}); err == nil {
		for _, j := range list.Items {
			if j.LastError != "" {
				c.t.Logf("job %s %s: %s", j.Kind, j.State, j.LastError)
			}
		}
	}
	c.t.Fatalf("never: %s (said: %v)", what, c.told)
}

// live are the machines the router sends new requests to, in order.
func (c *cluster) live() []string {
	var out []string
	for _, e := range c.spy.endpoints() {
		if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
			out = append(out, c.machineOf(e))
		}
	}
	slices.Sort(out)
	return out
}

// machineOf is where an endpoint's address points: the server's fake network gives plain addresses.
func (c *cluster) machineOf(e *ingressv1.Endpoint) string {
	h, _, _ := net.SplitHostPort(e.Address)
	if name, _, ok := strings.Cut(h, "+"); ok {
		return name
	}
	return placement.Server
}

// load sends requests through a model of the routers: an endpoint whose machine
// is gone costs a request a second try (failover), one whose copy was stopped,
// or is not the one the book means, fails it.
type load struct {
	sent, retried, failed atomic.Int64
	why                   sync.Map
	stop, done            chan struct{}
}

func (c *cluster) load() *load {
	l := &load{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(l.done)
		for i := 0; ; i++ {
			select {
			case <-l.stop:
				return
			case <-time.After(3 * time.Millisecond):
			}
			l.sent.Add(1)
			var open []*ingressv1.Endpoint
			for _, e := range c.spy.endpoints() {
				if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
					open = append(open, e)
				}
			}
			err := errors.New("no endpoint")
			for n := range open {
				e := open[(i+n)%len(open)]
				name := c.machineOf(e)
				m := c.of(name)
				c.mmu.Lock()
				cut := m.cut
				c.mmu.Unlock()
				if cut {
					l.retried.Add(1)
					err = fmt.Errorf("%s does not answer", name)
					continue
				}
				if err = nil; !slices.Contains(c.runs(name), e.DeploymentId+"-"+e.Replica) {
					err = fmt.Errorf("%s-%s does not run on %s", e.DeploymentId, e.Replica, name)
				}
				break
			}
			if err != nil {
				l.failed.Add(1)
				l.why.LoadOrStore(err.Error(), true)
			}
		}
	}()
	return l
}

func (l *load) end(t *testing.T) {
	t.Helper()
	close(l.stop)
	<-l.done
	if l.failed.Load() > 0 {
		l.why.Range(func(k, _ any) bool { t.Error(k); return true })
		t.Fatalf("%d of %d requests failed", l.failed.Load(), l.sent.Load())
	}
	t.Logf("%d requests, %d needed a second try", l.sent.Load(), l.retried.Load())
}

// ---- edge cases of the specification ----

// TestPlacementOneNode (edge 16): without another machine there are no rows,
// nothing new in what is stored, and everything runs as before.
func TestPlacementOneNode(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.one = true
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("both replicas serve", 5*time.Second, func() bool { return len(c.live()) == 2 })
	if rows, err := c.st.Placements(c.ctx); err != nil || len(rows) != 0 {
		t.Fatalf("%v %v", rows, err)
	}
	if ls, err := c.st.VolumeLeases(c.ctx); err != nil || len(ls) != 0 {
		t.Fatalf("%v %v", ls, err)
	}
	for _, word := range []string{"placement", "region", "node"} {
		if strings.Contains(strings.ToLower(string(d.Snapshot)), `"`+word) {
			t.Errorf("the deployment's snapshot has a %q: %s", word, d.Snapshot)
		}
	}
	res, err := c.spy.HostComponents.Container("agent:container")
	must(t, err)
	list, err := res.List(c.ctx, connect.NewRequest(&containerv1.ListRequest{}))
	must(t, err)
	for _, w := range list.Msg.Workloads {
		if strings.HasPrefix(w.Handle, "@") {
			t.Fatalf("a handle nobody saw before: %s", w.Handle)
		}
		for k := range w.GetSpec().GetEnv() {
			if strings.Contains(k, "REPLICA_REGION") {
				t.Fatalf("a new variable: %s", k)
			}
		}
	}
	c.spy.mu.Lock()
	defer c.spy.mu.Unlock()
	for _, r := range c.spy.table.GetHttpRoutes() {
		if r.Failover != nil || r.GetTls().GetNoTlsAlpn() {
			t.Fatalf("the route changed: %v", r)
		}
	}
}

// TestFailedWhere: a deployment that failed says on which machine, because that
// is where to look for the reason (D399). A rollback to it starts without that.
func TestFailedWhere(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	c.service(map[string]any{"placement": map[string]any{"nodes": []string{"fra"}}}, false)
	c.boot(nil)
	good := c.waitState(c.deploy("good").ID, domain.DeployActive, 15*time.Second)
	if s := deploy.ReadSnapshot(good); s.Node != "" {
		t.Fatalf("it runs, so its places say where: %q", s.Node)
	}
	c.service(map[string]any{"simulateCrash": true, "placement": map[string]any{"nodes": []string{"fra"}}}, false)
	d := c.waitState(c.deploy("crashes").ID, domain.DeployCrashed, 15*time.Second)
	if s := deploy.ReadSnapshot(d); s.Node != "nd_fra" || s.NodeName != "fra" {
		t.Fatalf("it failed on fra, got %q (%q)", s.Node, s.NodeName)
	}
	if on := c.on(d.ID); on != "" {
		t.Fatalf("its places are gone, so only the snapshot knows: %s", on)
	}
	// It is not made anywhere: what is wrong with it is found by the server.
	c.service(map[string]any{"healthcheckPath": "/health", "replicas": 2}, true)
	d = c.waitState(c.deploy("refused").ID, domain.DeployFailed, 15*time.Second)
	if s := deploy.ReadSnapshot(d); s.Node != placement.Server || s.NodeName != "" {
		t.Fatalf("got %q (%q)", s.Node, s.NodeName)
	}

	// A service runs where its volume is. Its pre-deploy command mounts none, so it may run elsewhere, and there it failed.
	c.world.set("deploy.fake.task_runtime", 50)
	c.world.set("placement.image_locality_weight", 0)
	c.service(map[string]any{"placement": map[string]any{"nodes": []string{"fra"}}}, true)
	c.waitState(c.deploy("has its volume on fra").ID, domain.DeployActive, 15*time.Second)
	vols := c.doc.Resources[c.resID].Volumes
	c.service(map[string]any{"preDeployCommand": "bun run migrate; exit 3"}, false)
	c.doc.Resources[c.resID].Volumes = vols
	d = c.waitState(c.deploy("migrates").ID, domain.DeployFailed, 15*time.Second)
	if s := deploy.ReadSnapshot(d); s.Node != placement.Server || !strings.Contains(d.Message, "exited with code 3") {
		t.Fatalf("its command ran on the server, got %q: %s", s.Node, d.Message)
	}

	// The only machine is written down too: when another one joins, it is still known that it was this one.
	alone := newCluster(t)
	alone.one = true
	alone.service(map[string]any{"simulateCrash": true}, false)
	alone.boot(nil)
	d = alone.waitState(alone.deploy("crashes").ID, domain.DeployCrashed, 15*time.Second)
	if s := deploy.ReadSnapshot(d); s.Node != placement.Server || s.NodeName != "" {
		t.Fatalf("the only machine: %q (%q)", s.Node, s.NodeName)
	}
}

// TestFailedOnWhich: of two machines the one is named whose replica ended it,
// when it never got ready and when it went wrong later.
func TestFailedOnWhich(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	c.service(map[string]any{"replicas": 2, "healthcheckTimeout": 2, "restartPolicy": "never", "placement": map[string]any{"nodes": []string{"fra", "nyc"}}}, false)
	c.boot(nil)
	health := func(name, seconds string) {
		m := c.of(name)
		_, err := m.host.Update(c.ctx, "container", component.UpdateRequest{Config: json.RawMessage(`{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":` + seconds + `,"logLinesPerMinute":0,"tickMillis":20}`)})
		must(t, err)
		m.serves(t)
	}
	var d *domain.Deployment
	for _, sick := range []string{"fra", "nyc"} {
		is := func(how string) {
			t.Helper()
			if s := deploy.ReadSnapshot(d); s.Node != "nd_"+sick || s.NodeName != sick {
				t.Fatalf("%s: it was %s, got %q (%q)", how, sick, s.Node, s.NodeName)
			}
		}
		health(sick, "600")
		d = c.waitState(c.deploy("never ready on "+sick).ID, domain.DeployFailed, 20*time.Second)
		is("never ready")
		health(sick, "0.1")

		d = c.waitState(c.deploy("runs").ID, domain.DeployActive, 20*time.Second)
		if on := c.on(d.ID); on != "fra nyc" {
			t.Fatalf("the test wants one replica on each, got %s", on)
		}
		conn, err := c.of(sick).host.Conn("container")
		must(t, err)
		cl := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
		list, err := cl.List(c.ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: d.ID}}))
		must(t, err)
		_, err = cl.Stop(c.ctx, connect.NewRequest(&containerv1.StopRequest{Handle: list.Msg.Workloads[0].Handle}))
		must(t, err)
		d = c.waitState(d.ID, domain.DeployCrashed, 20*time.Second)
		is("went wrong later")
	}
	// Going back to it is a new deployment, which has not failed anywhere.
	var back *domain.Deployment
	must(t, c.st.Tx(c.ctx, func(tx store.Tx) (err error) {
		back, err = c.eng.Rollback(c.ctx, tx, d, "Rollback")
		return err
	}))
	if s := deploy.ReadSnapshot(back); s.Node != "" || s.NodeName != "" {
		t.Fatalf("it names the machine of the old one: %q (%q)", s.Node, s.NodeName)
	}
}

// TestNodeLossReplacement (edge 3): a machine is cut off under load, and its
// replica starts elsewhere after lost_after.
func TestNodeLossReplacement(t *testing.T) {
	t.Parallel()
	c, _, l := lostNode(t)
	l.end(t)
	if n := len(c.runs("server")) + len(c.runs("nyc")); n != 3 {
		t.Fatalf("%d replicas run", n)
	}
}

// lostNode has three replicas under load, one of them started again after fra was cut off, where its old copy goes on.
func lostNode(t *testing.T) (*cluster, *domain.Deployment, *load) {
	c := newCluster(t, "fra", "nyc")
	c.service(map[string]any{"replicas": 3}, false)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "server fra nyc" {
		t.Fatalf("replicas on %s", on)
	}
	c.until("all three serve", 5*time.Second, func() bool { return slices.Equal(c.live(), []string{"fra", "nyc", "server"}) })
	l := c.load()

	c.lose("fra", 0)
	c.until("the silent machine leaves the balancer", 5*time.Second, func() bool { return slices.Equal(c.live(), []string{"nyc", "server"}) })
	time.Sleep(1500 * time.Millisecond) // longer than placement.recheck
	if on := c.on(d.ID); on != "server fra nyc" {
		t.Fatalf("a short outage moved replicas: %s", on)
	}
	c.lose("fra", 6*time.Minute)
	c.until("its replica runs elsewhere", 10*time.Second, func() bool { return !strings.Contains(c.on(d.ID), "fra") && len(c.live()) == 3 })
	if !c.said("was moved off a lost node") {
		t.Fatalf("nobody was told: %v", c.told)
	}
	if got := c.runs("fra"); len(got) != 1 {
		t.Fatalf("the test wants an old copy that goes on: %v", got)
	}
	return c, d, l
}

// TestReturningNodeFenced (edge 4): a machine is back after its replicas were
// replaced; its old copy is stopped before anything is sent to it.
func TestReturningNodeFenced(t *testing.T) {
	t.Parallel()
	c, _, l := lostNode(t)
	c.comeBack("fra")
	for end := time.Now().Add(10 * time.Second); len(c.runs("fra")) > 0; time.Sleep(5 * time.Millisecond) {
		if slices.Contains(c.live(), "fra") {
			t.Fatal("a returning machine got traffic before its old copy was stopped")
		}
		if time.Now().After(end) {
			t.Fatal("the old copy was never stopped")
		}
	}
	l.end(t)
	if n := len(c.runs("server")) + len(c.runs("nyc")); n != 3 {
		t.Fatalf("%d replicas run", n)
	}
	// And it takes work again.
	d2 := c.waitState(c.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d2.ID); !strings.Contains(on, "fra") {
		t.Fatalf("replicas on %s", on)
	}
}

// Two servers' supervisors look at the same lost machine at once: one replacement.
func TestTwoReconcilers(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "server fra" {
		t.Fatalf("replicas on %s", on)
	}
	r2 := jobs.New(c.st, c.cfg)
	second := deploy.New(c.options(&spy{HostComponents: c.spy.HostComponents, dead: map[string]bool{}, handles: map[string]string{}}, nil, r2)) // its own book, read before anything happened
	r2.Start(c.ctx)
	second.Start(c.ctx)
	defer func() {
		now, cancel := context.WithCancel(context.Background())
		cancel()
		_ = r2.Stop(now)
		second.Stop()
	}()
	time.Sleep(300 * time.Millisecond)
	c.lose("fra", time.Hour)
	c.until("one of them replaces it", 10*time.Second, func() bool { return !strings.Contains(c.on(d.ID), "fra") })
	all := func() []string { return append(c.runs("server"), c.runs("nyc")...) }
	c.until("two copies run", 30*time.Second, func() bool { return len(all()) >= 2 })
	time.Sleep(1500 * time.Millisecond) // the other one has its chance to start one too
	if on := all(); len(on) != 2 || on[0] == on[1] {
		t.Fatalf("want one copy each of two replicas, they run %v", on)
	}
}

// TestLostVolumeWaitsForPerson (edge 7): data on a lost machine is never replaced by nothing.
func TestLostVolumeWaitsForPerson(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	vol := c.service(map[string]any{"placement": map[string]any{"nodes": []string{"fra"}}}, true)
	key := deploy.VolumeKey(c.env.ID, vol)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "fra" {
		t.Fatalf("on %s", on)
	}
	c.write("fra", key, "rows", "precious")
	c.lose("fra", 24*time.Hour)
	c.until("the page says that it waits", 10*time.Second, func() bool { return c.said("waits for fra") })
	time.Sleep(1500 * time.Millisecond)
	if on := c.on(d.ID); on != "fra" || len(c.runs("server"))+len(c.runs("nyc")) != 0 {
		t.Fatalf("it was started without its data: %s", on)
	}
	// A new deployment, now allowed anywhere, waits just the same, and so does one after a restart of the server.
	c.service(nil, false)
	r := c.doc.Resources[c.resID]
	r.Volumes = []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}}
	d2 := c.deploy("v2")
	time.Sleep(700 * time.Millisecond)
	c.kill()
	c.boot(nil)
	c.until("the deployment says what it waits for", 15*time.Second, func() bool {
		cur, err := c.st.GetDeployment(c.ctx, d2.ID)
		must(t, err)
		return strings.Contains(cur.Message, "fra")
	})
	time.Sleep(700 * time.Millisecond)
	if n := len(c.runs("server")) + len(c.runs("nyc")); n != 0 {
		t.Fatalf("%d copies started without the data", n)
	}
	c.comeBack("fra")
	c.waitState(d2.ID, domain.DeployActive, 20*time.Second)
	if on := c.on(d2.ID); on != "fra" || c.read("fra", key, "rows") != "precious" {
		t.Fatalf("on %s with %q", on, c.read("fra", key, "rows"))
	}
}

func (c *cluster) move(vol, to, data string) *deploy.Move {
	c.t.Helper()
	m, err := c.engine().MoveVolume(c.ctx, deploy.MoveRequest{EnvironmentID: c.env.ID, VolumeID: vol, To: to, Data: data})
	must(c.t, err)
	return m
}

func (c *cluster) moved(id string) *deploy.Move {
	c.t.Helper()
	var last *deploy.Move
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		ms, err := c.engine().Moves(c.ctx, c.env.ID, false, 100)
		must(c.t, err)
		for _, m := range ms {
			if m.ID == id {
				if last = m; !m.Live() {
					return m
				}
			}
		}
	}
	c.t.Fatalf("the move never ended: %+v", last)
	return nil
}

func (c *cluster) lease(key string) (store.VolumeLease, placement.LeaseDetail) {
	c.t.Helper()
	ls, err := c.st.VolumeLeases(c.ctx)
	must(c.t, err)
	for _, l := range ls {
		if l.Volume == key {
			return l, placement.ReadLease(l)
		}
	}
	c.t.Fatalf("no lease for %s", key)
	return store.VolumeLease{}, placement.LeaseDetail{}
}

// writers are the machines whose copy of a volume takes writes. More than one is a split brain.
func (c *cluster) writers(key string) []string {
	var out []string
	for _, m := range c.ms {
		res, err := c.driver(m.name).Get(c.ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: key}))
		if err == nil && !res.Msg.GetVolume().GetClosed() {
			out = append(out, m.name)
		}
	}
	return out
}

// TestMoveVolume: what is written before and during the copy arrives, the old
// copy is closed and kept, and moving back uses it.
func TestMoveVolume(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol := c.service(nil, true) // on the server: it is empty like the other one, and older
	key := deploy.VolumeKey(c.env.ID, vol)
	var once sync.Once
	c.boot(func(_ context.Context, step, _ string) error {
		if step == "move.stopping" { // after the first copy, while it runs
			once.Do(func() {
				c.write("server", key, "late", "written during the copy")
				_ = os.Remove(c.data("server", key, "gone"))
			})
		}
		return nil
	})
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("server", key, "rows", "precious")
	c.write("server", key, "gone", "deleted during the copy")
	plan, err := c.engine().PlanMove(c.ctx, c.env.ID, vol)
	must(t, err)
	if plan.From != placement.Server || !plan.Running || len(plan.Targets) == 0 {
		t.Fatalf("%+v", plan)
	}
	m := c.moved(c.move(vol, "fra", "").ID)
	if m.State != deploy.MoveDone || m.StoppedAt == nil || m.ServingAt == nil {
		t.Fatalf("%+v", m)
	}
	for file, want := range map[string]string{"rows": "precious", "late": "written during the copy", "gone": "no file"} {
		if got := c.read("fra", key, file); got != want {
			t.Errorf("%s on fra: %q", file, got)
		}
	}
	if w := c.writers(key); !slices.Equal(w, []string{"fra"}) {
		t.Fatalf("copies that take writes: %v", w)
	}
	if on := c.on(d.ID); on != "fra" || len(c.runs("server")) != 0 || len(c.runs("fra")) != 1 {
		t.Fatalf("on %s: %v %v", on, c.runs("server"), c.runs("fra"))
	}
	c.until("it serves there", 5*time.Second, func() bool { return slices.Equal(c.live(), []string{"fra"}) })
	l, detail := c.lease(key)
	if l.State != placement.LeaseReady || len(detail.Kept) != 1 || detail.Kept[0].Node != placement.Server || detail.Kept[0].Open || detail.Kept[0].Until.IsZero() {
		t.Fatalf("%+v %+v", l, detail)
	}
	// Someone who still has the old number is refused where the data is, not only by the server.
	if _, err := c.driver("server").Attach(c.ctx, connect.NewRequest(&volumev1.AttachRequest{VolumeId: key, WorkloadId: d.ID + "-0", Fence: l.Generation - 2})); err == nil {
		t.Fatal("the closed copy was opened by an old lease")
	}
	// A day later the machine is lost, and the person goes back to the copy the move left.
	c.lose("fra", 24*time.Hour)
	m = c.moved(c.move(vol, placement.Server, deploy.DataThere).ID)
	if m.State != deploy.MoveDone || c.read("server", key, "late") != "written during the copy" {
		t.Fatalf("%+v", m)
	}
	c.until("it runs on the server", 10*time.Second, func() bool { return len(c.runs("server")) == 1 })
	// The lost one comes back: its copy is closed and kept, because it may be newer, and what ran there is stopped.
	c.write("fra", key, "rows", "newer than the server's")
	c.comeBack("fra")
	c.until("the old machine's copy is closed", 10*time.Second, func() bool {
		return len(c.runs("fra")) == 0 && slices.Equal(c.writers(key), []string{placement.Server})
	})
	if _, detail = c.lease(key); len(detail.Kept) != 1 || !detail.Kept[0].Until.IsZero() || c.read("fra", key, "rows") != "newer than the server's" {
		t.Fatalf("%+v", detail)
	}
}

// TestMoveVolumeRollback (edge 11): the copy breaks every time; it runs where it was, with its data.
func TestMoveVolumeRollback(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"failImports", "wrongSums"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, "fra")
			vol := c.service(nil, true)
			key := deploy.VolumeKey(c.env.ID, vol)
			c.boot(nil)
			d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			c.write("server", key, "rows", "precious")
			_, err := c.of("fra").host.Update(c.ctx, "dir", component.UpdateRequest{Config: json.RawMessage(`{"` + fault + `":-1}`)})
			must(t, err)
			m := c.moved(c.move(vol, "fra", "").ID)
			if m.State != deploy.MoveFailed || m.Error == "" || !strings.Contains(m.Message, "It is on server as before") {
				t.Fatalf("%+v", m)
			}
			c.until("it runs where it was", 10*time.Second, func() bool { return len(c.runs("server")) == 1 && len(c.runs("fra")) == 0 && len(c.live()) == 1 })
			if on := c.on(d.ID); on != "server" || c.read("server", key, "rows") != "precious" || !slices.Equal(c.writers(key), []string{"server"}) {
				t.Fatalf("on %s, %q, writers %v", on, c.read("server", key, "rows"), c.writers(key))
			}
			c.until("the half copy is deleted", 10*time.Second, func() bool { return c.data("fra", key, "") == "" })
		})
	}
}

// TestMoveCrashAtEveryStep: the server dies before and after each step of a
// move and starts again. The data arrives, and two copies never take writes
// while something runs with each.
func TestMoveCrashAtEveryStep(t *testing.T) {
	for _, state := range []string{deploy.MoveCopying, deploy.MoveStopping, deploy.MoveFinishing, deploy.MoveSwitching, deploy.MoveStarting, deploy.MoveOpening} {
		for _, step := range []string{"move." + state, "move." + state + ".done"} {
			t.Run(step, func(t *testing.T) {
				t.Parallel()
				c := newCluster(t, "fra")
				vol := c.service(nil, true)
				key := deploy.VolumeKey(c.env.ID, vol)
				var dead atomic.Bool
				killed := make(chan struct{})
				c.boot(func(_ context.Context, s, _ string) error {
					if dead.Load() {
						return errKilled
					}
					if s == step {
						dead.Store(true)
						close(killed)
						return errKilled
					}
					return nil
				})
				d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
				c.write("server", key, "rows", "precious")
				id := c.move(vol, "fra", "").ID
				select {
				case <-killed:
				case <-time.After(20 * time.Second):
					t.Fatalf("%s never ran", step)
				}
				c.kill()
				if a, b := len(c.runs("server")), len(c.runs("fra")); a > 0 && b > 0 {
					t.Fatalf("it runs on both: %d and %d", a, b)
				}
				c.boot(nil)
				m := c.moved(id)
				if m.State != deploy.MoveDone {
					t.Fatalf("%+v", m)
				}
				c.until("it runs on fra only", 10*time.Second, func() bool { return len(c.runs("server")) == 0 && len(c.runs("fra")) == 1 })
				if on := c.on(d.ID); on != "fra" || c.read("fra", key, "rows") != "precious" || !slices.Equal(c.writers(key), []string{"fra"}) {
					t.Fatalf("on %s, %q, writers %v", on, c.read("fra", key, "rows"), c.writers(key))
				}
			})
		}
	}
}

// step makes a hook that runs f at the first of these steps.
func step(name string, f func()) func(context.Context, string, string) error {
	var once sync.Once
	return func(_ context.Context, s, _ string) error {
		if s == name {
			once.Do(f)
		}
		return nil
	}
}

func (c *cluster) onServer(cfg map[string]any) (vol, key string) {
	vol = c.service(cfg, true)
	return vol, deploy.VolumeKey(c.env.ID, vol)
}

func (c *cluster) only(node string) map[string]any {
	return map[string]any{"placement": map[string]any{"nodes": []string{node}}}
}

// TestMoveSparesOtherCopies: a copy that may hold what nothing else has is
// never written over and never deleted by a move that is undone.
func TestMoveSparesOtherCopies(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("server", key, "rows", "one")
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	c.write("fra", key, "rows", "newest") // and then fra is lost, and the old copy on the server goes on
	c.lose("fra", time.Hour)
	if m := c.moved(c.move(vol, placement.Server, deploy.DataThere).ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	c.comeBack("fra")
	c.until("fra's copy is closed", 10*time.Second, func() bool { return slices.Equal(c.writers(key), []string{"server"}) })
	for _, to := range []string{"fra", ""} { // "": the best one, as when a node is cleared by force
		_, err := c.engine().MoveVolume(c.ctx, deploy.MoveRequest{EnvironmentID: c.env.ID, VolumeID: vol, To: to})
		if err == nil || !strings.Contains(err.Error(), "copy of") {
			t.Fatalf("to %q: %v", to, err)
		}
	}
	if got := c.read("fra", key, "rows"); got != "newest" {
		t.Fatalf("fra has %q", got)
	}
	must(t, c.engine().DropCopy(c.ctx, c.env.ID, vol, "fra")) // a person says so
	c.until("it is deleted", 10*time.Second, func() bool { return c.data("fra", key, "") == "" })
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone || c.read("fra", key, "rows") != "one" {
		t.Fatalf("%+v", m)
	}
}

// TestUndoBeforeTheCopy: cancelled before the target wrote a byte, a move leaves the copy that is there, for as long as it was kept.
func TestUndoBeforeTheCopy(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("server", key, "rows", "one")
	for _, to := range []string{"fra", placement.Server} { // there and back, so fra has an old copy
		if m := c.moved(c.move(vol, to, "").ID); m.State != deploy.MoveDone {
			t.Fatalf("%+v", m)
		}
	}
	_, before := c.lease(key)
	c.kill()
	c.boot(step("move."+deploy.MoveCopying, func() {
		_, err := c.engine().CancelMove(c.ctx, c.env.ID, vol)
		must(t, err)
	}))
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveFailed {
		t.Fatalf("%+v", m)
	}
	time.Sleep(1500 * time.Millisecond) // longer than placement.recheck
	_, after := c.lease(key)
	if len(after.Kept) != 1 || !after.Kept[0].Until.Equal(before.Kept[0].Until) || c.read("fra", key, "rows") != "one" {
		t.Fatalf("fra has %q, noted as %+v, before as %+v", c.read("fra", key, "rows"), after.Kept, before.Kept)
	}
}

// TestSourceLostDuringMove: the source goes away before it was closed. It may
// still write, so nothing starts elsewhere with what was copied until then.
func TestSourceLostDuringMove(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	vol, key := c.onServer(map[string]any{"placement": map[string]any{"nodes": []string{"fra", "nyc"}}})
	var from string
	c.boot(step("move."+deploy.MoveStopping, func() { c.lose(from, time.Minute) }))
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	from = c.on(d.ID)
	to := map[string]string{"fra": "nyc", "nyc": "fra"}[from]
	c.write(from, key, "rows", "one")
	m := c.moved(c.move(vol, to, "").ID)
	c.write(from, key, "rows", "two") // its copy went on all the time
	if m.State != deploy.MoveFailed || len(c.runs(to)) != 0 || !slices.Equal(c.runs(from), []string{d.ID + "-0"}) {
		t.Fatalf("%+v; %s runs %v", m, to, c.runs(to))
	}
	c.comeBack(from)
	c.until("the half copy is gone, and it serves where it was", 15*time.Second, func() bool {
		return c.data(to, key, "") == "" && slices.Equal(c.live(), []string{from}) && slices.Equal(c.writers(key), []string{from})
	})
	if got := c.read(from, key, "rows"); got != "two" || c.on(d.ID) != from {
		t.Fatalf("on %s with %q", c.on(d.ID), got)
	}
}

// TestCancelWhileItStarts: a service that never gets ready on the other machine
// is stopped all the while, so a cancellation does not wait for its health timeout.
func TestCancelWhileItStarts(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	starting := make(chan struct{})
	c.boot(step("move."+deploy.MoveStarting, func() { close(starting) }))
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("server", key, "rows", "one")
	_, err := c.of("fra").host.Update(c.ctx, "container", component.UpdateRequest{Config: json.RawMessage(`{"pullSeconds":0.01,"startSeconds":600,"stopSeconds":0.02,"tickMillis":20}`)})
	must(t, err)
	c.of("fra").serves(t)
	id := c.move(vol, "fra", "").ID
	select {
	case <-starting:
	case <-time.After(20 * time.Second):
		t.Fatal("it never got to starting")
	}
	c.until("a copy starts on fra", 10*time.Second, func() bool { return len(c.runs("fra")) == 1 })
	from := time.Now()
	if m, err := c.engine().CancelMove(c.ctx, c.env.ID, vol); err != nil || !m.Cancelled {
		t.Fatalf("%+v %v", m, err)
	}
	m := c.moved(id)
	if took := time.Since(from); m.State != deploy.MoveFailed || !m.Cancelled || took > 15*time.Second {
		t.Fatalf("after %s: %+v", took, m)
	}
	c.until("it runs where it was", 10*time.Second, func() bool {
		return slices.Equal(c.runs("server"), []string{d.ID + "-0"}) && len(c.runs("fra")) == 0 && slices.Equal(c.writers(key), []string{"server"})
	})
	if got := c.read("server", key, "rows"); got != "one" || c.on(d.ID) != "server" {
		t.Fatalf("on %s with %q", c.on(d.ID), got)
	}
}

// TestMoveToTheBest: without a target core/placement picks it, as for every other service, and not the first that fits.
func TestMoveToTheBest(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	vol, _ := c.onServer(nil)
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.change("nyc", func(m *machine) { m.free = 4 << 30 }) // the fuller one that has room
	if m := c.move(vol, "", ""); m.To != "nd_nyc" {
		t.Fatalf("it goes to %s", m.ToName)
	}
}

// TestTwoMovesAtOnce: whatever let two moves of one volume through, one of them does it.
func TestTwoMovesAtOnce(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	vol, key := c.onServer(nil)
	two := make(chan struct{})
	c.boot(func(_ context.Context, s, _ string) error {
		if s == "move."+deploy.MoveCopying {
			<-two
		}
		return nil
	})
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("server", key, "rows", "one")
	a := c.move(vol, "fra", "")
	if _, err := c.engine().MoveVolume(c.ctx, deploy.MoveRequest{EnvironmentID: c.env.ID, VolumeID: vol, To: "nyc"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second move was taken: %v", err)
	}
	b := *a // as if another server had asked at the same moment
	b.ID, b.To, b.ToName = domain.NewID("mov"), "nd_nyc", "nyc"
	raw, err := json.Marshal(b)
	must(t, err)
	must(t, c.st.PutRecord(c.ctx, &store.Record{Kind: deploy.KindMove, ID: b.ID, Scope: "volume.move.live", ScopeID: c.env.ID, Data: raw}))
	_, err = jobs.Enqueue(c.ctx, c.st, c.cfg, deploy.JobMove, map[string]string{"id": b.ID})
	must(t, err)
	time.Sleep(300 * time.Millisecond)
	close(two)
	ma, mb := c.moved(a.ID), c.moved(b.ID)
	if (ma.State == deploy.MoveDone) == (mb.State == deploy.MoveDone) {
		t.Fatalf("%+v\n%+v", ma, mb)
	}
	won := ma
	if mb.State == deploy.MoveDone {
		won = mb
	}
	c.until("it runs once, with its data", 10*time.Second, func() bool {
		return slices.Equal(c.writers(key), []string{won.ToName}) && c.read(won.ToName, key, "rows") == "one" &&
			len(c.runs("server")) == 0 && len(c.runs("fra"))+len(c.runs("nyc")) == 1
	})
}

// TestMoveAndDeployment: a deployment that got its machine just before the move
// took hold of the volume needs it to end, and the move waits for that end.
func TestMoveAndDeployment(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	vol, key := c.onServer(map[string]any{"placement": map[string]any{"nodes": []string{"fra", "nyc"}}})
	var d2 *domain.Deployment
	c.boot(step("move.holding", func() {
		d2 = c.deploy("v2")
		c.until("it has a machine", 10*time.Second, func() bool { return c.on(d2.ID) != "" })
	}))
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	from := c.on(d.ID)
	c.write(from, key, "rows", "one")
	to := map[string]string{"fra": "nyc", "nyc": "fra"}[from]
	m := c.moved(c.move(vol, to, "").ID)
	if m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	c.waitState(d2.ID, domain.DeployActive, 20*time.Second)
	c.until("the new one runs on the target", 15*time.Second, func() bool {
		return c.on(d2.ID) == to && len(c.runs(to)) == 1 && len(c.runs(from)) == 0 && slices.Equal(c.writers(key), []string{to})
	})
	if got := c.read(to, key, "rows"); got != "one" {
		t.Fatalf("%q", got)
	}
}

// TestMoveCronVolume: moving the volume of a cron job does not run the job.
func TestMoveCronVolume(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(map[string]any{"cronSchedule": "0 0 1 1 *", "healthcheckPath": "", "domains": []any{}})
	c.boot(nil)
	c.waitState(c.deploy("cron").ID, domain.DeployActive, 15*time.Second)
	run := func(want string) {
		t.Helper()
		var r *deploy.CronRun
		must(t, c.st.Tx(c.ctx, func(tx store.Tx) (err error) {
			r, err = c.engine().RunCronNow(c.ctx, tx, c.env.ID, c.resID)
			return err
		}))
		c.until("the run succeeds", 15*time.Second, func() bool {
			h, err := c.engine().CronHistory(c.ctx, c.proj.ID, c.env.ID, c.resID)
			must(t, err)
			return slices.ContainsFunc(h, func(x deploy.CronRun) bool { return x.ID == r.ID && x.Status == "succeeded" })
		})
		if w := c.writers(key); !slices.Equal(w, []string{want}) {
			t.Fatalf("the volume is open on %v", w)
		}
	}
	run("server")
	m := c.moved(c.move(vol, "fra", "").ID)
	h, err := c.engine().CronHistory(c.ctx, c.proj.ID, c.env.ID, c.resID)
	must(t, err)
	if m.State != deploy.MoveDone || m.ServingAt != nil || len(h) != 1 || len(c.runs("fra")) != 0 {
		t.Fatalf("%+v; %d runs; fra runs %v", m, len(h), c.runs("fra"))
	}
	run("fra")
}

// TestNoAnswerIsNoNo: the server's database forgot where a volume is, and its
// machine answers but does not say what it runs. Nothing starts without the data.
func TestNoAnswerIsNoNo(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	vol, key := c.onServer(c.only("fra"))
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("fra", key, "rows", "precious")
	c.kill()
	l, _ := c.lease(key)
	must(t, c.st.DeleteVolumeLease(c.ctx, key, l.Generation))
	c.change("fra", func(m *machine) { m.mute = true })
	c.service(nil, false) // anywhere
	c.doc.Resources[c.resID].Volumes = []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}}
	c.boot(nil)
	d := c.deploy("v2")
	c.until("it says what it waits for", 10*time.Second, func() bool {
		cur, err := c.st.GetDeployment(c.ctx, d.ID)
		return err == nil && strings.Contains(cur.Message, "fra")
	})
	if n := len(c.runs("server")) + len(c.runs("nyc")); n != 0 {
		t.Fatalf("%d copies started without the data", n)
	}
	c.change("fra", func(m *machine) { m.mute = false })
	c.waitState(d.ID, domain.DeployActive, 20*time.Second)
	if on := c.on(d.ID); on != "fra" || c.read("fra", key, "rows") != "precious" {
		t.Fatalf("on %s with %q", on, c.read("fra", key, "rows"))
	}
}

// TestNodeClaimsVolume: a node says that it has a volume nobody ever used. Its word alone moves nothing there.
func TestNodeClaimsVolume(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	_, err := c.driver("fra").Create(c.ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: key}}))
	must(t, err)
	c.write("fra", key, "rows", "made up")
	c.boot(nil)
	d := c.deploy("v1")
	c.until("it asks a person", 10*time.Second, func() bool {
		cur, err := c.st.GetDeployment(c.ctx, d.ID)
		return err == nil && strings.Contains(cur.Message, "its word alone is not enough")
	})
	if n := len(c.runs("server")) + len(c.runs("fra")); n != 0 {
		t.Fatalf("%d started", n)
	}
	c.move(vol, placement.Server, deploy.DataEmpty)
	c.waitState(d.ID, domain.DeployActive, 20*time.Second)
	if on := c.on(d.ID); on != "server" || c.read("server", key, "rows") != "no file" {
		t.Fatalf("on %s with %q", on, c.read("server", key, "rows"))
	}
	c.until("the made up one is closed", 10*time.Second, func() bool { return slices.Equal(c.writers(key), []string{"server"}) })
}

// TestDeleteVolumeDuringMove: whatever a deleted volume has left on other machines goes too, also when one of them was away.
func TestDeleteVolumeDuringMove(t *testing.T) {
	t.Parallel()
	for _, away := range []bool{false, true} {
		t.Run(fmt.Sprintf("away=%v", away), func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, "fra")
			vol, key := c.onServer(nil)
			c.boot(step("move."+deploy.MoveFinishing, func() {
				if away {
					c.lose("fra", time.Second)
				}
				v, err := c.spy.Volume("agent:dir")
				must(t, err)
				_, err = v.Delete(c.ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: key}))
				must(t, err)
			}))
			c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			c.write("server", key, "rows", "one")
			if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveFailed {
				t.Fatalf("%+v", m)
			}
			if away {
				if l, _ := c.lease(key); l.State != placement.LeaseGone || c.data("fra", key, "") == "" {
					t.Fatalf("the test wants a copy left on fra: %+v", l)
				}
				c.comeBack("fra")
			}
			// The service still wants it, so an empty one may be there again.
			c.until("no copy and no note of one is left", 10*time.Second, func() bool {
				ls, err := c.st.VolumeLeases(c.ctx)
				must(t, err)
				return (len(ls) == 0 || ls[0].Node == placement.Server && len(placement.ReadLease(ls[0]).Kept) == 0) && c.data("fra", key, "") == "" && c.read("server", key, "rows") != "one"
			})
		})
	}
}

// TestCordonDuringDeploy (edge 10): a machine closed for new work after it was
// picked keeps what was placed; the next deployment leaves it out.
func TestCordonDuringDeploy(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	var once sync.Once
	c.boot(func(_ context.Context, step, _ string) error {
		if step == "deploying.applied" {
			once.Do(func() { c.change("fra", func(m *machine) { m.out = "It takes no new work" }) })
		}
		return nil
	})
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "server fra" {
		t.Fatalf("on %s", on)
	}
	d2 := c.waitState(c.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d2.ID); on != "server server" {
		t.Fatalf("on %s", on)
	}
	c.waitState(d.ID, domain.DeployRemoved, 10*time.Second)
	if got := c.runs("fra"); len(got) != 0 {
		t.Fatalf("left on fra: %v", got)
	}
}

// TestNoNodeFitsWaits (edge 1): the deployment waits with the reasons and starts by itself.
func TestNoNodeFitsWaits(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	c.service(map[string]any{"placement": map[string]any{"nodes": []string{"fra"}}}, false)
	c.change("fra", func(m *machine) { m.free = 100 << 20 })
	c.boot(nil)
	d := c.deploy("v1")
	c.until("it says why it waits", 10*time.Second, func() bool {
		cur, err := c.st.GetDeployment(c.ctx, d.ID)
		return err == nil && strings.Contains(cur.Message, "fra: not enough memory") && strings.Contains(cur.Message, "server: the service is limited to fra")
	})
	c.change("fra", func(m *machine) { m.free = 4 << 30 })
	c.waitState(d.ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "fra" {
		t.Fatalf("on %s", on)
	}
}

// TestRollingAcrossNodes (edge 9): redeployments over two machines lose no request.
func TestRollingAcrossNodes(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("both serve", 5*time.Second, func() bool { return slices.Equal(c.live(), []string{"fra", "server"}) })
	l := c.load()
	for range 2 {
		n := c.waitState(c.deploy("next").ID, domain.DeployActive, 15*time.Second)
		c.waitState(d.ID, domain.DeployRemoved, 15*time.Second)
		if on := c.on(n.ID); on != "server fra" {
			t.Errorf("on %s", on)
		}
		d = n
	}
	l.end(t)
	if a, b := c.runs("server"), c.runs("fra"); len(a) != 1 || len(b) != 1 {
		t.Fatalf("%v %v", a, b)
	}
}

// TestReplicaRegionVariable (edge 17), with regions asked for by name.
func TestReplicaRegionVariable(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	c.change("fra", func(m *machine) { m.region = "eu" })
	c.change("nyc", func(m *machine) { m.region = "us" })
	c.service(map[string]any{"placement": map[string]any{"regions": map[string]int{"us": 1, "eu": 1}}}, false)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "fra nyc" {
		t.Fatalf("on %s", on)
	}
	cl, err := c.spy.HostComponents.Container("agent:container")
	must(t, err)
	res, err := cl.List(c.ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: d.ID}}))
	must(t, err)
	want := map[string]string{d.ID + "-0": "eu", d.ID + "-1": "us"}
	for _, w := range res.Msg.Workloads {
		got := w.GetSpec().GetEnv()
		if got["KILD_REPLICA_REGION"] != want[w.WorkloadId] || got["RAILWAY_REPLICA_REGION"] != want[w.WorkloadId] {
			t.Errorf("%s: KILD %q, RAILWAY %q", w.WorkloadId, got["KILD_REPLICA_REGION"], got["RAILWAY_REPLICA_REGION"])
		}
	}
	if len(res.Msg.Workloads) != 2 {
		t.Fatalf("%d workloads", len(res.Msg.Workloads))
	}
}

// TestVolumeSingleWriter (edge 6): a volume and two replicas are refused as ever, machines or not.
func TestVolumeSingleWriter(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	c.boot(nil)
	vol := c.service(nil, true)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.service(map[string]any{"replicas": 2}, false)
	c.doc.Resources[c.resID].Volumes = []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}}
	d := c.waitState(c.deploy("v2").ID, domain.DeployFailed, 15*time.Second)
	if !strings.Contains(d.Message, "2 replicas and the volume data") || len(c.runs("server"))+len(c.runs("fra")) != 1 {
		t.Fatalf("%q, %v %v", d.Message, c.runs("server"), c.runs("fra"))
	}
}

// TestWakeElsewhere (edge 18): a service fell asleep on a machine that takes nothing new, or is gone; it wakes on another one.
func TestWakeElsewhere(t *testing.T) {
	t.Parallel()
	for name, f := range map[string]func(*cluster){
		"cordoned": func(c *cluster) { c.change("fra", func(m *machine) { m.out = "It takes no new work" }) },
		"lost":     func(c *cluster) { c.lose("fra", time.Minute) }, // for less than placement.lost_after: whoever wakes it does not wait for that
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testWakeElsewhere(t, f)
		})
	}
}

func testWakeElsewhere(t *testing.T, leave func(*cluster)) {
	c := newCluster(t, "fra", "nyc")
	c.service(map[string]any{"placement": map[string]any{"nodes": []string{"fra", "nyc"}}}, false)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "fra" {
		t.Fatalf("on %s", on)
	}
	_, err := c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.waitState(d.ID, domain.DeploySleeping, 10*time.Second)
	c.until("nothing runs", 10*time.Second, func() bool { return len(c.runs("fra")) == 0 })
	leave(c)
	_, err = c.engine().WakeResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.waitState(d.ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "nyc" || len(c.runs("nyc")) != 1 {
		t.Fatalf("on %s, nyc runs %v", on, c.runs("nyc"))
	}
}

// testRouters is what core/api tells the engine about routers on nodes: every node has one.
type testRouters struct {
	c         *cluster
	mu        sync.Mutex
	portsOnly bool              // the nodes accept no public traffic: they get a router only for ports they carry
	had       map[string]bool   // these carried one before, and get a table without it
	no        bool              // an admin let them carry none any more
	gone      bool              // they were removed
	shut      bool              // they get nothing from the server (registry.mesh is off)
	unreached map[string]string // "tcp 25565" → why nobody gets there
	routed    map[string][]string
	errs      map[string]error
}

func (r *testRouters) List(_ context.Context, carry []string) []deploy.RouterNode {
	r.c.mmu.Lock()
	defer r.c.mmu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []deploy.RouterNode
	for _, m := range r.c.ms[1:] {
		if slices.Contains(carry, m.id) {
			if r.had == nil {
				r.had = map[string]bool{}
			}
			r.had[m.id] = true
		}
		if !r.portsOnly || r.had[m.id] {
			out = append(out, deploy.RouterNode{ID: m.id, Ready: !m.cut, Public: !r.portsOnly, Carries: slices.Contains(carry, m.id) && !r.no})
		}
	}
	return out
}

func (r *testRouters) Carrier(node string) deploy.Carrier {
	m := r.c.of(node)
	r.c.mmu.Lock()
	defer r.c.mmu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return deploy.Carrier{Name: "a server that was removed", Why: "It is gone."}
	}
	c := deploy.Carrier{Name: m.name, Address: m.name + ".example.com"}
	switch {
	case m.cut:
		c.Why = m.name + " does not answer."
	case r.no:
		c.Why = m.name + " carries no ports."
	}
	return c
}

func (r *testRouters) Unreached(p deploy.RoutePort) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unreached[p.Kind+" "+strconv.Itoa(p.Port)], true
}

func (r *testRouters) Route(_ context.Context, routed map[string][]string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routed = routed
	return nil
}
func (r *testRouters) Doors() (front, challenge string) {
	if r.shut {
		return "", ""
	}
	return "10.89.255.1:5100", "10.89.255.1:5100"
}
func (r *testRouters) Told(node string, _ []*ingressv1.RouteStatus, _, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs[node] = err
}

// table is what a node's router has on its disk.
func (c *cluster) table(name string) *ingressv1.RouteSnapshot {
	m, _ := filepath.Glob(filepath.Join(c.of(name).dir, "*", "routes.json"))
	t := &ingressv1.RouteSnapshot{}
	if len(m) == 1 {
		var p struct{ Snapshot json.RawMessage }
		if raw, err := os.ReadFile(m[0]); err == nil && json.Unmarshal(raw, &p) == nil {
			_ = protojson.Unmarshal(p.Snapshot, t)
		}
	}
	return t
}

func (c *cluster) certificate(name, host string) string {
	for _, x := range c.table(name).Certificates {
		if slices.Contains(x.Hosts, host) {
			return x.CertificatePem
		}
	}
	return ""
}

// TestCertificatePushLater (edge 12): a certificate is renewed while a node is
// away; the others have it at once, and that one gets it when it is back.
func TestCertificatePushLater(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	c.routers = &testRouters{c: c, errs: map[string]error{}}
	_, err := c.spy.Host.Update(c.ctx, c.inst["n"], component.UpdateRequest{Config: json.RawMessage(`{"certSeconds":0,"accessLogsPerMinute":0,"certHours":0.001}`)}) // renewed after 2.4 s
	must(t, err)
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("both nodes have the certificate", 10*time.Second, func() bool { return c.certificate("fra", host) != "" && c.certificate("nyc", host) != "" })
	c.until("fra has both endpoints", 10*time.Second, func() bool {
		tb := c.table("fra")
		return tb.ChallengeUpstream != "" && len(tb.HttpRoutes) == 1 && len(tb.HttpRoutes[0].Endpoints) == 2 && tb.HttpRoutes[0].Failover != nil
	})
	old := c.certificate("nyc", host)
	c.routers.mu.Lock()
	if got := c.routers.routed["nd_fra"]; !slices.Equal(got, []string{c.env.ID}) {
		t.Errorf("fra's router may reach %v", got)
	}
	c.routers.mu.Unlock()

	c.lose("nyc", time.Second)
	time.Sleep(2500 * time.Millisecond)
	c.service(map[string]any{"replicas": 2, "domains": []map[string]any{{"host": host, "port": 8080}, {"host": "second.test", "port": 8080}}}, false)
	c.waitState(c.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	c.until("fra has both, one renewed", 10*time.Second, func() bool {
		return c.certificate("fra", "second.test") != "" && c.certificate("fra", host) != old
	})
	if c.certificate("nyc", host) != old || c.certificate("nyc", "second.test") != "" {
		t.Fatal("the test wants nyc to have missed it")
	}
	c.comeBack("nyc")
	c.engine().ResyncRoutes() // core/api does when a node is back
	c.until("nyc has what fra has", 10*time.Second, func() bool {
		return c.certificate("nyc", host) == c.certificate("fra", host) && c.certificate("nyc", "second.test") != ""
	})
}

// TestEmulatedOnANode (D391): a node that emulates takes a service of another processor when
// nothing else can, and the deployment says so. A native machine still goes first.
func TestEmulatedOnANode(t *testing.T) {
	t.Parallel()
	other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[runtime.GOARCH]
	c := newCluster(t, "fra", "ber")
	c.ms[2].arch = other
	c.change("server", func(m *machine) { m.out = "It takes no new work" })
	c.change("ber", func(m *machine) { m.out = "It takes no new work" })
	emulates := func(m *machine, archs ...string) {
		_, err := m.host.Update(c.ctx, "container", component.UpdateRequest{Config: json.RawMessage(`{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20,"emulatedArchitectures":["` + strings.Join(archs, `","`) + `"]}`)})
		must(t, err)
		m.serves(t)
	}
	arch := func(name string) string {
		conn, err := c.of(name).host.Conn("container")
		must(t, err)
		res, err := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL).List(c.ctx, connect.NewRequest(&containerv1.ListRequest{}))
		must(t, err)
		if len(res.Msg.Workloads) != 1 {
			t.Fatalf("on %s: %v", name, res.Msg.Workloads)
		}
		return strings.ToLower(strings.TrimPrefix(res.Msg.Workloads[0].Spec.Architecture.String(), "ARCHITECTURE_"))
	}
	c.service(map[string]any{"architecture": other}, false)
	c.boot(nil)

	// The server takes work and runs nothing of that processor, so it waits for a machine that does.
	c.change("server", func(m *machine) { m.out = "" })
	d := c.deploy("nobody runs it")
	c.until("it waits", 10*time.Second, func() bool { return c.on(d.ID) == "-" })
	emulates(c.ms[1], other)
	d = c.waitState(d.ID, domain.DeployActive, 15*time.Second)
	if snap := deploy.ReadSnapshot(d); c.on(d.ID) != "fra" || !snap.Emulated || arch("fra") != other {
		t.Fatalf("on %s, emulated %v, asked for %s", c.on(d.ID), snap.Emulated, arch("fra"))
	}
	work, err := c.eng.EmulatedOn(c.ctx)
	must(t, err)
	if w := work["nd_fra"]; len(work) != 1 || len(w) != 1 || w[0].Architecture != other || w[0].ResourceID != c.resID {
		t.Fatalf("what runs emulated: %+v", work)
	}

	c.change("server", func(m *machine) { m.out = "It takes no new work" })
	c.change("ber", func(m *machine) { m.out = "" })
	old := d
	d = c.waitState(c.deploy("native").ID, domain.DeployActive, 15*time.Second)
	c.waitState(old.ID, domain.DeployRemoved, 15*time.Second)
	if snap := deploy.ReadSnapshot(d); c.on(d.ID) != "ber" || snap.Emulated {
		t.Fatalf("on %s, emulated %v", c.on(d.ID), snap.Emulated)
	}

	// The server's own processor, on a machine of another one.
	c.service(map[string]any{"architecture": "default"}, false)
	c.change("fra", func(m *machine) { m.out = "It takes no new work" })
	emulates(c.ms[2], runtime.GOARCH)
	old = d
	d = c.waitState(c.deploy("the other way round").ID, domain.DeployActive, 15*time.Second)
	c.waitState(old.ID, domain.DeployRemoved, 15*time.Second)
	c.until("only the new one runs", 5*time.Second, func() bool { return len(c.runs("ber")) == 1 })
	if snap := deploy.ReadSnapshot(d); c.on(d.ID) != "ber" || !snap.Emulated || arch("ber") != runtime.GOARCH {
		t.Fatalf("on %s, emulated %v, asked for %s", c.on(d.ID), snap.Emulated, arch("ber"))
	}

	// A restore's helper beside a volume there is no service: it runs as that machine does, emulated or not.
	_, err = c.spy.Fleet.Book.Take(c.ctx, store.VolumeLease{}, store.VolumeLease{Volume: "backed-up", Node: "nd_ber"}, placement.LeaseDetail{})
	must(t, err)
	cl, err := c.spy.HostComponents.Container("agent:container")
	must(t, err)
	helper := &containerv1.WorkloadSpec{WorkloadId: "restore-1", Image: &containerv1.Image{Ref: "restic:1"}, Labels: map[string]string{deploy.LabelBeside: "backed-up"}}
	res, err := cl.Apply(c.ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: helper}))
	must(t, err)
	if w := res.Msg.Workload; !strings.HasPrefix(w.Handle, "@nd_ber/") || w.Spec.Architecture != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
		t.Fatalf("the helper: %v", w)
	}
}
