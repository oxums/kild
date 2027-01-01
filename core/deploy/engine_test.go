package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"

	_ "github.com/lu2000luk/kild/plugins/buildcache/fake"
	_ "github.com/lu2000luk/kild/plugins/builder/fake"
	_ "github.com/lu2000luk/kild/plugins/container/fake"
	_ "github.com/lu2000luk/kild/plugins/ingress/fake"
	_ "github.com/lu2000luk/kild/plugins/network/fake"
	_ "github.com/lu2000luk/kild/plugins/source/fake"
	_ "github.com/lu2000luk/kild/plugins/volume/fake"
)

const host = "web.test"

// world is one server's durable state (store, components) across engine
// restarts: the components are separate processes and outlive the server.
type world struct {
	t     *testing.T
	ctx   context.Context
	st    *sqlite.Store
	cfg   *config.Resolver
	spy   *spy
	inst  map[string]string // kind → instance id
	proj  *domain.Project
	env   *domain.Environment
	doc   *domain.Document
	resID string
	from  time.Time // of memory_test.go's readings
	// lookup answers for DNS; nil: the system's.
	lookup func(ctx context.Context, host string) ([]string, error)
	logs   logSink // what the engine writes into the services' logs
	// imageLayers answers for Kild's own registry; nil: there is none.
	imageLayers func(ctx context.Context, ref string) ([]string, error)

	mu     sync.Mutex
	runner *jobs.Runner
	eng    *deploy.Engine
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx, cancel := context.WithCancel(store.WithActor(context.Background(), "usr_test"))
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	keys, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(t, err)
	cfg := config.NewResolver(st.ConfigStore(), nil)
	for k, v := range map[string]any{
		"jobs.poll.interval": 20, "jobs.retry.base": 10, "jobs.retry.max": 100, "jobs.retry.jitter": 0, "jobs.shutdown.timeout": 0,
		"jobs.lease.duration": 2000, "jobs.lease.heartbeat": 200,
		"deploy.health.poll_interval": 50, "deploy.cutover.settle": 0, "deploy.stop.grace": 100,
		"deploy.supervise.interval": 100, "deploy.supervise.silent_interval": 100, "deploy.restart.backoff.base": 0, "deploy.orphans.grace": 600_000,
		"component.supervisor.backoff.base": 20, "component.supervisor.backoff.max": 200,
	} {
		must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""))
	}
	h := component.New(component.Options{Store: component.NewMemStore(), Config: cfg, StateDir: filepath.Join(dir, "components"), Logger: slog.New(slog.DiscardHandler)})
	h.RegisterBuiltins()
	must(t, h.Start(ctx))
	w := &world{from: time.Now().Add(-15 * time.Minute), t: t, ctx: ctx, st: st, cfg: cfg, inst: map[string]string{}}
	for _, f := range []struct{ kind, cfg string }{
		{"c", `{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20}`},
		{"b", `{"stepSeconds":0.01,"linesPerStep":1}`},
		{"bc", ``}, {"net", ``}, {"n", `{"certSeconds":0,"accessLogsPerMinute":0}`}, {"g", ``}, {"v", ``},
	} {
		var raw json.RawMessage
		if f.cfg != "" {
			raw = json.RawMessage(f.cfg)
		}
		snap, err := h.Create(ctx, component.CreateRequest{Component: f.kind + "/fake", Name: f.kind, Config: raw})
		must(t, err)
		w.inst[f.kind] = snap.ID
		must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.instance."+f.kind, snap.ID, ""))
	}
	allServe(t, h)
	w.spy = &spy{HostComponents: &deploy.HostComponents{Host: h, Store: st}, dead: map[string]bool{}, handles: map[string]string{}}

	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	w.proj = &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(t, st.CreateProject(ctx, w.proj))
	w.resID = domain.NewID("res")
	w.doc = domain.NewDocument()
	w.doc.Resources[w.resID] = &domain.Resource{Kind: domain.KindService, Name: "web", Hostname: "web",
		Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"},
		Spec: json.RawMessage(`{"source":{"repo":"github.com/acme/web","branch":"main"},
			"config":{"healthcheckPath":"/health","replicas":2,"domains":[{"host":"` + host + `","port":8080}]}}`)}
	w.env = &domain.Environment{ProjectID: w.proj.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, w.env, w.doc))

	t.Cleanup(func() {
		w.kill()
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = h.Close(sctx)
		cancel()
		_ = st.Close()
	})
	return w
}

// allServe waits until every component takes calls, which is a moment after it was made.
func allServe(t *testing.T, h *component.Host) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		i := slices.IndexFunc(h.List(), func(s component.Snapshot) bool { return s.State != component.StateServing })
		if i < 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("not every component serves: %+v", h.List())
		}
	}
}

// boot starts a server: a job runner and an engine, as cmd/kild does.
func (w *world) boot(hook func(ctx context.Context, step, depID string) error) {
	w.bootWith(w.spy, hook)
}

func (w *world) bootWith(comps deploy.Components, hook func(ctx context.Context, step, depID string) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runner = jobs.New(w.st, w.cfg)
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: comps, Version: "test",
		Logger: slog.New(slog.DiscardHandler), Logs: w.logs.add, Hook: hook, LookupHost: w.lookup, ImageLayers: w.imageLayers})
	w.runner.Start(w.ctx)
	w.eng.Start(w.ctx)
}

// kill stops the server at once: running handlers are cancelled mid-step
// and whatever they had not committed is lost, as in a crash.
func (w *world) kill() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runner == nil {
		return
	}
	now, cancel := context.WithCancel(context.Background())
	cancel()
	_ = w.runner.Stop(now)
	w.eng.Stop()
	w.runner, w.eng = nil, nil
}

func (w *world) engine() *deploy.Engine {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.eng
}

func (w *world) deploy(title string) *domain.Deployment {
	w.t.Helper()
	var d *domain.Deployment
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		d, err = w.engine().Create(w.ctx, tx, deploy.Request{Project: w.proj, Env: w.env, Doc: w.doc, Revision: 1, Resource: w.resID, Title: title})
		return err
	}))
	return d
}

func (w *world) waitState(id string, want domain.DeploymentState, within time.Duration) *domain.Deployment {
	w.t.Helper()
	var d *domain.Deployment
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		var err error
		if d, err = w.st.GetDeployment(w.ctx, id); err == nil && d.State == want {
			return d
		}
	}
	if list, err := w.st.ListJobs(w.ctx, store.JobFilter{}, store.Page{Limit: 100}); err == nil {
		for _, j := range list.Items {
			w.t.Logf("job %s %s %s attempt %d run %s: %s", j.Kind, string(j.Args), j.State, j.Attempt, j.RunAt.Format("15:04:05.000"), j.LastError)
		}
	}
	w.t.Fatalf("deployment %s: state %s (%s), want %s", id, d.State, d.Message, want)
	return nil
}

func (w *world) workloads(depID string) []*containerv1.Workload {
	w.t.Helper()
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(w.t, err)
	res, err := c.List(w.ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: depID}}))
	must(w.t, err)
	return res.Msg.Workloads
}

// converged checks the end state: cur serves with one running workload per
// replica, every other deployment is gone from the runtime and the routes.
func (w *world) converged(cur *domain.Deployment, gone ...*domain.Deployment) {
	w.t.Helper()
	ws := w.workloads(cur.ID)
	if len(ws) != 2 {
		w.t.Fatalf("%d workloads for %s, want 2", len(ws), cur.ID)
	}
	for _, x := range ws {
		if x.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
			w.t.Fatalf("workload %s is %s", x.Handle, x.State)
		}
	}
	for _, g := range gone {
		w.waitState(g.ID, domain.DeployRemoved, 10*time.Second)
		if n := len(w.workloads(g.ID)); n != 0 {
			w.t.Fatalf("%d workloads left for removed %s", n, g.ID)
		}
	}
	// The route loop may still be on its way: wait for a table holding only cur.
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		eps := w.spy.endpoints()
		ok := len(eps) == 2
		for _, e := range eps {
			ok = ok && e.DeploymentId == cur.ID && e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE
		}
		if ok {
			break
		}
		if time.Now().After(end) {
			w.t.Fatalf("routes %v, want only %s", eps, cur.ID)
		}
	}
	if v := w.spy.violations(); len(v) > 0 {
		w.t.Fatalf("zero-drop ordering broken: %v", v)
	}
}

var errKilled = errors.New("killed by the test")

// TestCrashAtEveryStep kills the server at each deploy step of a redeploy
// (and of the old deployment's drain), boots a new one on the same store and
// checks it converges: the new deployment serves, the old one is removed,
// one workload per replica, routes hold only the new endpoints.
func TestCrashAtEveryStep(t *testing.T) {
	for _, step := range []string{"queued", "building", "deploying", "deploying.applied", "deploying.healthy", "draining", "draining.unrouted"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			var armed, hit atomic.Bool
			killed := make(chan struct{})
			w.boot(func(_ context.Context, s, _ string) error {
				if !armed.Load() {
					return nil
				}
				if hit.Load() {
					return errKilled // this server is dead: it does nothing more
				}
				if s == step && hit.CompareAndSwap(false, true) {
					close(killed)
					return errKilled
				}
				return nil
			})
			v1 := w.deploy("v1")
			w.waitState(v1.ID, domain.DeployActive, 15*time.Second)
			armed.Store(true)
			v2 := w.deploy("v2")
			select {
			case <-killed:
			case <-time.After(15 * time.Second):
				t.Fatalf("step %s never ran", step)
			}
			w.kill()
			w.boot(nil)
			cur := w.waitState(v2.ID, domain.DeployActive, 15*time.Second)
			w.converged(cur, v1)
		})
	}
}

// TestRollbackSkipsBuild rolls back to the previous image: no build step.
func TestRollbackSkipsBuild(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var mu sync.Mutex
	steps := map[string][]string{}
	w.boot(func(_ context.Context, s, id string) error {
		mu.Lock()
		steps[id] = append(steps[id], s)
		mu.Unlock()
		return nil
	})
	v1 := w.deploy("v1")
	v1 = w.waitState(v1.ID, domain.DeployActive, 15*time.Second)
	v2 := w.deploy("v2")
	w.waitState(v2.ID, domain.DeployActive, 15*time.Second)
	var rb *domain.Deployment
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		rb, err = w.engine().Rollback(w.ctx, tx, v1, "Rollback to v1")
		return err
	}))
	rb = w.waitState(rb.ID, domain.DeployActive, 15*time.Second)
	mu.Lock()
	rbSteps, v1Steps := slices.Clone(steps[rb.ID]), slices.Clone(steps[v1.ID])
	mu.Unlock()
	if slices.Contains(rbSteps, "building") {
		t.Fatalf("rollback built again: %v", rbSteps)
	}
	if !slices.Contains(v1Steps, "building") {
		t.Fatalf("v1 never built: %v", v1Steps)
	}
	if img := deploy.ReadSnapshot(rb).Image; img != v1.ImageDigest || rb.RollbackOf != v1.ID {
		t.Fatalf("rollback image %q of %q, want %q of %s", img, rb.RollbackOf, v1.ImageDigest, v1.ID)
	}
	// A secret rotation starts what runs again: it names it, so that nobody takes it for a new version.
	_ = w.st.Tx(w.ctx, func(tx store.Tx) error {
		rot, err := w.engine().Create(w.ctx, tx, deploy.Request{Project: w.proj, Env: w.env, Doc: w.doc, Revision: 1, Resource: w.resID, Trigger: deploy.TriggerRotation, Reuse: v1})
		if err != nil || deploy.ReadSnapshot(rot).SameAs != v1.ID {
			t.Errorf("a rotation's deployment: %+v %v", rot, err)
		}
		return errors.New("undone, it need not run")
	})
	w.converged(rb, v1, v2)
}

// TestRedeployUnderLoadDropsNothing sends requests in a loop through a model
// of the router (the latest route table it was given) while the service is
// redeployed three times. A request fails when the router has no ACTIVE
// endpoint or picks one whose workload was already stopped. The spy also
// fails any SIGTERM sent to a workload the router still routes to.
// The same check against real sockets runs with KILD_LOADTEST_URL (loadtest_test.go).
func TestRedeployUnderLoadDropsNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	cur := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.converged(cur)

	var sent, failed atomic.Int64
	var why sync.Map
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			sent.Add(1)
			if err := w.spy.request(i); err != nil {
				failed.Add(1)
				why.Store(err.Error(), true)
			}
			time.Sleep(200 * time.Microsecond)
		}
	}()
	var old []*domain.Deployment
	for i := range 3 {
		old = append(old, cur)
		cur = w.waitState(w.deploy(fmt.Sprintf("v%d", i+2)).ID, domain.DeployActive, 15*time.Second)
	}
	w.converged(cur, old...)
	close(stop)
	<-done
	if failed.Load() > 0 {
		var reasons []string
		why.Range(func(k, _ any) bool { reasons = append(reasons, k.(string)); return true })
		t.Fatalf("%d of %d requests failed: %v", failed.Load(), sent.Load(), reasons)
	}
	if sent.Load() < 200 { // Windows sleeps at least ~1ms per request
		t.Fatalf("only %d requests sent", sent.Load())
	}
	t.Logf("%d requests, 0 failed, across 3 redeploys", sent.Load())
}

// ---- the spy: the outside world as seen by routers and clients ----

type spy struct {
	*deploy.HostComponents

	mu      sync.Mutex
	table   *ingressv1.RouteSnapshot // the newest table the router accepted
	dead    map[string]bool          // workload id → stopped or deleted
	handles map[string]string        // backend handle → workload id
	broken  []string
	builds  []*builderv1.BuildRequest          // every Build call (build_test.go)
	scopes  []*buildcachev1.Scope              // every cache Resolve call
	onBuild func(*builderv1.BuildRequest)      // called before each Build reaches the builder
	onSpec  func(*containerv1.WorkloadSpec)    // called with each Apply's spec
	onStats func(context.Context) error        // a refusal of the backend, before each Stats reaches it (memory_test.go)
	onApply func() error                       // a refusal of the backend, before each Apply reaches it
	limits  *builderv1.Capabilities            // what the builder says it can, instead of its own answer
	vmLists atomic.Int64                       // how often the engine looked at the virtual machines
	onList  func([]*containerv1.Workload)      // may change what the backend reports (wake_test.go)
	onStop  func(workload string)              // before a stop or a delete reaches the backend (workflow_seam_test.go)
	noStop  func(workload string) error        // a refusal of the backend, before each stop reaches it (pause_test.go)
	noClean error                              // what the backend says to every delete (memory_test.go)
	noLimit error                              // what it says to every change of a running workload's limits (memory_swap_test.go)
	limited int                                // how many of those it did
	can     func(*containerv1.Capabilities)    // changes what the backend says it can
	noList  error                              // and to every list (wake_test.go)
	onPause func(handle string, on bool) error // a refusal of the backend, before each Pause (on) or Unpause reaches it (frozen_test.go)
	applied []*containerv1.ApplyRequest

	onReclaim func(context.Context, *containerv1.ReclaimRequest) error // before each Reclaim reaches the backend: it may hold it in the middle (memory_move_test.go)
	stops     []*containerv1.StopRequest
	unpaused  []*containerv1.UnpauseRequest
}

func (s *spy) Container(id string) (containerv1connect.ContainerServiceClient, error) {
	c, err := s.HostComponents.Container(id)
	return &spyContainer{c, s}, err
}

func (s *spy) Ingress(id string) (ingressv1connect.IngressServiceClient, error) {
	c, err := s.HostComponents.Ingress(id)
	return &spyIngress{c, s}, err
}

func (s *spy) endpoints() []*ingressv1.Endpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.table.GetHttpRoutes() {
		if slices.Contains(r.Hosts, host) {
			return r.Endpoints
		}
	}
	return nil
}

func (s *spy) violations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.broken)
}

// request is one client request through the router model.
func (s *spy) request(i int) error {
	var active []*ingressv1.Endpoint
	for _, e := range s.endpoints() {
		if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
			active = append(active, e)
		}
	}
	if len(active) == 0 {
		return errors.New("502: no active endpoint")
	}
	e := active[i%len(active)]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead[e.DeploymentId+"-"+e.Replica] {
		return fmt.Errorf("connection refused: %s replica %s was stopped", e.DeploymentId, e.Replica)
	}
	return nil
}

// stopping records a stop and fails it when the router still sends there.
func (s *spy) stopping(handle, what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wid := s.handles[handle]
	if wid == "" || s.dead[wid] {
		return
	}
	for _, r := range s.table.GetHttpRoutes() {
		for _, e := range r.Endpoints {
			if e.DeploymentId+"-"+e.Replica == wid && e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
				s.broken = append(s.broken, what+" "+wid+" while the router still sends it new requests")
			}
		}
	}
	s.dead[wid] = true
	if s.onStop != nil {
		s.onStop(wid)
	}
}

type spyContainer struct {
	containerv1connect.ContainerServiceClient
	s *spy
}

func (c *spyContainer) Apply(ctx context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	if c.s.onSpec != nil {
		c.s.onSpec(req.Msg.Spec)
	}
	c.s.mu.Lock()
	refuse := c.s.onApply
	c.s.mu.Unlock()
	if refuse != nil {
		if err := refuse(); err != nil {
			return nil, err
		}
	}
	res, err := c.ContainerServiceClient.Apply(ctx, req)
	if err == nil {
		c.s.mu.Lock()
		c.s.applied = append(c.s.applied, req.Msg)
		c.s.handles[res.Msg.Workload.GetHandle()] = req.Msg.Spec.WorkloadId
		delete(c.s.dead, req.Msg.Spec.WorkloadId)
		c.s.mu.Unlock()
	}
	return res, err
}

func (c *spyContainer) List(ctx context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	res, err := c.ContainerServiceClient.List(ctx, req)
	c.s.mu.Lock()
	f, no := c.s.onList, c.s.noList
	c.s.mu.Unlock()
	if no != nil {
		return nil, no
	}
	if err == nil && f != nil {
		f(res.Msg.Workloads)
	}
	if req.Msg.Labels[deploy.LabelVM] != "" {
		c.s.vmLists.Add(1)
	}
	return res, err
}

func (c *spyContainer) Stats(ctx context.Context, req *connect.Request[containerv1.StatsRequest]) (*connect.ServerStreamForClient[containerv1.StatsResponse], error) {
	c.s.mu.Lock()
	f := c.s.onStats
	c.s.mu.Unlock()
	if f != nil {
		if err := f(ctx); err != nil {
			return nil, err
		}
	}
	return c.ContainerServiceClient.Stats(ctx, req)
}

func (c *spyContainer) Stop(ctx context.Context, req *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	c.s.mu.Lock()
	refuse, wid := c.s.noStop, c.s.handles[req.Msg.Handle]
	c.s.mu.Unlock()
	if refuse != nil {
		if err := refuse(wid); err != nil {
			return nil, err
		}
	}
	c.s.stopping(req.Msg.Handle, "SIGTERM to")
	c.s.mu.Lock()
	c.s.stops = append(c.s.stops, req.Msg)
	c.s.mu.Unlock()
	return c.ContainerServiceClient.Stop(ctx, req)
}

func (c *spyContainer) Update(ctx context.Context, req *connect.Request[containerv1.UpdateRequest]) (*connect.Response[containerv1.UpdateResponse], error) {
	c.s.mu.Lock()
	err := c.s.noLimit
	if req.Msg.Resources != nil && err == nil {
		c.s.limited++
	}
	c.s.mu.Unlock()
	if err != nil && req.Msg.Resources != nil {
		return nil, err
	}
	return c.ContainerServiceClient.Update(ctx, req)
}

func (c *spyContainer) GetCapabilities(ctx context.Context, req *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	res, err := c.ContainerServiceClient.GetCapabilities(ctx, req)
	if err == nil && c.s.can != nil {
		c.s.can(res.Msg.Capabilities)
	}
	return res, err
}

func (c *spyContainer) Delete(ctx context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	c.s.stopping(req.Msg.Handle, "deleted")
	c.s.mu.Lock()
	err := c.s.noClean
	c.s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return c.ContainerServiceClient.Delete(ctx, req)
}

func (c *spyContainer) pausing(handle string, on bool) error {
	c.s.mu.Lock()
	f := c.s.onPause
	c.s.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(handle, on)
}

func (c *spyContainer) Pause(ctx context.Context, req *connect.Request[containerv1.PauseRequest]) (*connect.Response[containerv1.PauseResponse], error) {
	if err := c.pausing(req.Msg.Handle, true); err != nil {
		return nil, err
	}
	return c.ContainerServiceClient.Pause(ctx, req)
}

func (c *spyContainer) Unpause(ctx context.Context, req *connect.Request[containerv1.UnpauseRequest]) (*connect.Response[containerv1.UnpauseResponse], error) {
	if err := c.pausing(req.Msg.Handle, false); err != nil {
		return nil, err
	}
	c.s.mu.Lock()
	c.s.unpaused = append(c.s.unpaused, req.Msg)
	c.s.mu.Unlock()
	return c.ContainerServiceClient.Unpause(ctx, req)
}

func (c *spyContainer) Reclaim(ctx context.Context, req *connect.Request[containerv1.ReclaimRequest]) (*connect.Response[containerv1.ReclaimResponse], error) {
	c.s.mu.Lock()
	f := c.s.onReclaim
	c.s.mu.Unlock()
	if f != nil {
		if err := f(ctx, req.Msg); err != nil {
			return nil, err
		}
	}
	return c.ContainerServiceClient.Reclaim(ctx, req)
}

type spyIngress struct {
	ingressv1connect.IngressServiceClient
	s *spy
}

func (c *spyIngress) ApplyRoutes(ctx context.Context, req *connect.Request[ingressv1.ApplyRoutesRequest]) (*connect.Response[ingressv1.ApplyRoutesResponse], error) {
	res, err := c.IngressServiceClient.ApplyRoutes(ctx, req)
	if err == nil && res.Msg.AppliedGeneration == req.Msg.Snapshot.Generation {
		c.s.mu.Lock()
		if req.Msg.Snapshot.Generation >= c.s.table.GetGeneration() {
			c.s.table = req.Msg.Snapshot
		}
		c.s.mu.Unlock()
	}
	return res, err
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
