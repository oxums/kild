package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// witness stands between the engine and its container backend, with a supervisor
// at work. It notes what was killed: a replica deleted while it still ran never
// got to end its work. after is called when the backend has done something.
type witness struct {
	supervised
	after  func(what, workload string)
	refuse func(what, workload string) error // the backend's answer to a stop, a delete or a start that it does not do
	dead   atomic.Bool                       // the server was stopped: nothing it still asks for happens

	mu     sync.Mutex
	killed []string
}

func (w *world) witness(after func(what, workload string)) *witness {
	return &witness{supervised: supervised{w.spy, w.inst["c"]}, after: after}
}

func (x *witness) kills() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Clone(x.killed)
}

func (x *witness) Container(id string) (containerv1connect.ContainerServiceClient, error) {
	c, err := x.supervised.Container(id)
	return &witnessed{c, x}, err
}

type witnessed struct {
	containerv1connect.ContainerServiceClient
	x *witness
}

var errStopped = connect.NewError(connect.CodeUnavailable, errors.New("the server was stopped (test)"))

func (c *witnessed) refused(what, handle string) error {
	if c.x.refuse == nil {
		return nil
	}
	c.x.spy.mu.Lock()
	wid := c.x.spy.handles[handle]
	c.x.spy.mu.Unlock()
	return c.x.refuse(what, wid)
}

func (c *witnessed) done(what, workload string, err error) {
	if err == nil && c.x.after != nil {
		c.x.after(what, workload)
	}
}

func (c *witnessed) Apply(ctx context.Context, r *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	if c.x.dead.Load() {
		return nil, errStopped
	}
	if c.x.refuse != nil {
		if err := c.x.refuse("applied", r.Msg.Spec.WorkloadId); err != nil {
			return nil, err
		}
	}
	res, err := c.ContainerServiceClient.Apply(ctx, r)
	c.done("applied", r.Msg.Spec.WorkloadId, err)
	return res, err
}

func (c *witnessed) Stop(ctx context.Context, r *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	if c.x.dead.Load() {
		return nil, errStopped
	}
	if err := c.refused("stopped", r.Msg.Handle); err != nil {
		return nil, err
	}
	res, err := c.ContainerServiceClient.Stop(ctx, r)
	if err == nil {
		c.done("stopped", res.Msg.GetWorkload().GetWorkloadId(), nil)
	}
	return res, err
}

func (c *witnessed) Delete(ctx context.Context, r *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	if c.x.dead.Load() {
		return nil, errStopped
	}
	if err := c.refused("deleted", r.Msg.Handle); err != nil {
		return nil, err
	}
	var wid string
	if l, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{})); err == nil {
		for _, w := range l.Msg.Workloads {
			if w.Handle != r.Msg.Handle {
				continue
			}
			if wid = w.WorkloadId; w.State != containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
				c.x.mu.Lock()
				c.x.killed = append(c.x.killed, wid+" while "+w.State.String())
				c.x.mu.Unlock()
			}
		}
	}
	res, err := c.ContainerServiceClient.Delete(ctx, r)
	c.done("deleted", wid, err)
	return res, err
}

// old are a deployment's replicas as they were made, to see which ones are new.
func (w *world) old(depID string) map[string]string {
	out := map[string]string{}
	for _, x := range w.workloads(depID) {
		out[x.WorkloadId] = x.Handle
	}
	return out
}

// renewed waits until n replicas of a deployment run, all of them with new
// processes, and nothing says any more that the service restarts.
func (w *world) renewed(d *domain.Deployment, n int, old map[string]string) {
	w.t.Helper()
	w.eventually("every replica has a new process", func() bool {
		ws := w.workloads(d.ID)
		return len(ws) == n && !w.engine().Restarting(d.ResourceID) && !slices.ContainsFunc(ws, func(x *containerv1.Workload) bool {
			return x.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || old[x.WorkloadId] == x.Handle
		})
	})
	if d, err := w.st.GetDeployment(w.ctx, d.ID); err != nil || d.State != domain.DeployActive {
		w.t.Errorf("after the restart the deployment is %s: %s (%v)", d.State, d.Message, err)
	}
}

func replicas(n int) string {
	return fmt.Sprintf(`{"source":{"image":"web:1"},"config":{"healthcheckPath":"/health","replicas":%d,"domains":[{"host":"%s","port":8080}]}}`, n, host)
}

// TestRestartUnderLoad: a service with several replicas answers all the time
// while it restarts, and no replica is killed before it had its grace period.
func TestRestartUnderLoad(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.stop.grace", 60_000) // it ends long before, on any machine
	x := w.witness(nil)
	w.bootWith(x, nil)
	w.setSpec(replicas(3))
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.eventually("all three are in the routes", func() bool { return len(w.spy.endpoints()) == 3 })
	old, end := w.old(d.ID), w.traffic()
	must(t, w.engine().Restart(w.ctx, w.st, d))
	w.renewed(d, 3, old)
	w.eventually("all three are back in the routes", func() bool { return len(w.spy.endpoints()) == 3 })
	end()
	if k := x.kills(); len(k) > 0 {
		t.Errorf("killed without their grace period: %v", k)
	}
}

// TestRestartOfABrokenService: the first replica does not come up again. The
// others keep the processes they have, and answer.
func TestRestartOfABrokenService(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil) // no supervisor, which would start it again
	w.setSpec(replicas(3))
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	old := w.old(d.ID)
	var broken atomic.Bool
	w.reports(func(ws []*containerv1.Workload) { // whatever starts from now on ends at once
		for _, x := range ws {
			if broken.Load() && old[x.WorkloadId] != x.Handle {
				x.State, x.ExitCode, x.Health = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, 1, 0
			}
		}
	})
	broken.Store(true)
	must(t, w.engine().Restart(w.ctx, w.st, d))
	w.eventually("the restart is over", func() bool { return !w.engine().Restarting(d.ResourceID) })
	kept := 0
	for id, handle := range w.old(d.ID) {
		if old[id] == handle {
			kept++
		}
	}
	if kept != 2 {
		t.Errorf("%d of 3 replicas kept their process, want 2", kept)
	}
	if eps := w.spy.endpoints(); len(eps) != 2 || slices.ContainsFunc(w.spy.violations(), func(string) bool { return true }) {
		t.Errorf("in the routes: %v (%v), want the two that run", eps, w.spy.violations())
	}
}

// TestKilledDuringRestart stops Kild in the middle of a restart. The job comes
// back only after its lease. Until then the supervisor finds replicas that ended
// with code 0, as they were told to: with the restart policy "never" a pass that
// takes this for a crash takes the whole service down. Then the restart goes on,
// and starts the one that was deleted already as well.
func TestKilledDuringRestart(t *testing.T) {
	for _, moment := range []string{"stopped", "deleted"} {
		t.Run(moment, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			var armed atomic.Bool
			hit := make(chan struct{})
			var x *witness
			x = w.witness(func(what, _ string) {
				if what == moment && armed.CompareAndSwap(true, false) {
					x.dead.Store(true)
					close(hit)
				}
			})
			w.bootWith(x, nil)
			w.setSpec(strings.Replace(replicas(2), `"config":{`, `"config":{"restartPolicy":"never",`, 1))
			d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			old := w.old(d.ID)
			armed.Store(true)
			must(t, w.engine().Restart(w.ctx, w.st, d))
			select {
			case <-hit:
			case <-time.After(15 * time.Second):
				t.Fatal("the restart never got there")
			}
			w.kill()
			w.eventually("what was told to end has ended", func() bool {
				return !slices.ContainsFunc(w.workloads(d.ID), func(x *containerv1.Workload) bool {
					return x.State == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
				})
			})

			w.bootWithoutJobs()
			for range 3 {
				must(t, w.engine().Supervise(w.ctx))
			}
			if d, err := w.st.GetDeployment(w.ctx, d.ID); err != nil || d.State != domain.DeployActive {
				t.Fatalf("before its job went on, the deployment is %s: %s (%v)", d.State, d.Message, err)
			}
			w.runner.Start(w.ctx)
			w.renewed(d, 2, old)
		})
	}
}

// TestRestartFailsHalfWay: the replica has ended, and its backend does not delete
// it. Long before the job tries again, the supervisor finds it with code 0. That
// is no crash, also not with the restart policy "never": it was told to end. The
// supervisor starts it again as soon as the backend lets it.
func TestRestartFailsHalfWay(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	x := w.witness(nil)
	var stuck atomic.Bool
	x.refuse = func(what, _ string) error {
		if what == "deleted" && stuck.Load() {
			return connect.NewError(connect.CodeUnavailable, errors.New("removal already in progress (test)"))
		}
		return nil
	}
	w.bootWith(x, nil)
	w.setSpec(strings.Replace(replicas(1), `"config":{`, `"config":{"restartPolicy":"never",`, 1))
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	old := w.old(d.ID)
	w.set("jobs.retry.base", 3_600_000)
	w.set("jobs.retry.max", 3_600_000)
	stuck.Store(true)
	must(t, w.engine().Restart(w.ctx, w.st, d))
	w.eventually("the restart failed", func() bool {
		l, err := w.st.ListJobs(w.ctx, store.JobFilter{Kinds: []string{deploy.JobRestart}}, store.Page{Limit: 10})
		return err == nil && len(l.Items) == 1 && l.Items[0].LastError != ""
	})
	for range 3 {
		must(t, w.engine().Supervise(w.ctx))
	}
	if d, err := w.st.GetDeployment(w.ctx, d.ID); err != nil || d.State != domain.DeployActive {
		t.Fatalf("after a restart that failed half way, the deployment is %s: %s (%v)", d.State, d.Message, err)
	}
	stuck.Store(false)
	w.renewed(d, 1, old)
}

// TestRestartWithOneThatHangs: one of three replicas does not end although it was
// killed, or does not even get the signal. It waits in the kernel for a GPU that
// failed, for hours perhaps. The others get their new processes, and once: a try
// again would take them away every time. One that crashes meanwhile is started
// again, and the one that hangs is once it has ended.
func TestRestartWithOneThatHangs(t *testing.T) {
	t.Parallel()
	for _, not := range []string{"deleted", "stopped"} {
		t.Run("not "+not, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			var hangs atomic.Bool
			var mu sync.Mutex
			starts, crashed := map[string]int{}, ""
			x := w.witness(func(what, wid string) {
				if what == "applied" {
					mu.Lock()
					defer mu.Unlock()
					starts[wid]++
				}
			})
			x.refuse = func(what, wid string) error {
				if hangs.Load() && what == not && strings.HasSuffix(wid, "-1") {
					return connect.NewError(connect.CodeInternal, errors.New("it was killed and does not end (test)"))
				}
				return nil
			}
			w.bootWith(x, nil)
			w.setSpec(replicas(3))
			d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			old := w.old(d.ID)
			w.reports(func(ws []*containerv1.Workload) {
				mu.Lock()
				defer mu.Unlock()
				for _, x := range ws {
					switch {
					case hangs.Load() && x.WorkloadId == d.ID+"-1" && x.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
						x.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
					case x.Handle == crashed:
						x.State, x.ExitCode, x.Health = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, 1, 0
					}
				}
			})
			started := func(when string, want ...int) {
				t.Helper()
				mu.Lock()
				defer mu.Unlock()
				for i, n := range want {
					if got := starts[fmt.Sprintf("%s-%d", d.ID, i)]; got != n {
						t.Errorf("%s, replica %d was started %d times, want %d", when, i+1, got, n)
					}
				}
			}
			hangs.Store(true)
			must(t, w.engine().Restart(w.ctx, w.st, d))
			w.eventually("the restart is over", func() bool {
				l, err := w.st.ListJobs(w.ctx, store.JobFilter{Kinds: []string{deploy.JobRestart}}, store.Page{Limit: 10})
				return err == nil && len(l.Items) == 1 && l.Items[0].State != domain.JobPending && l.Items[0].State != domain.JobRunning
			})
			started("after the restart", 2, 1, 2)

			last := w.old(d.ID)[d.ID+"-2"]
			mu.Lock()
			crashed = last
			mu.Unlock()
			w.eventually("one that crashed is started again", func() bool { return w.old(d.ID)[d.ID+"-2"] != last })

			hangs.Store(false)
			if not == "stopped" { // it runs on, and nothing else ends it
				must(t, w.engine().Restart(w.ctx, w.st, d))
			}
			w.renewed(d, 3, old)
		})
	}
}

// TestRestartWhileOneWaits: the first replica has lost its GPU and waits for
// another one. The other two restart without it, and still one after the other.
func TestRestartWhileOneWaits(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big}, "fra")
	c.cards("fra", big, small)
	c.service(oneGPU(map[string]any{"replicas": 3}), false)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("all serve", 20*time.Second, func() bool { return len(c.live()) == 3 })
	if on := c.on(d.ID); on != "server fra fra" {
		t.Fatalf("on %q", on)
	}
	c.cards(placement.Server, broken)
	c.kills(d.ID)
	c.until("the first one waits", 20*time.Second, func() bool { return c.on(d.ID) == "- fra fra" && len(c.live()) == 2 })
	conn, err := c.of("fra").host.Conn("container")
	must(t, err)
	fra := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	serve := func() (handles []string) {
		res, err := fra.List(c.ctx, connect.NewRequest(&containerv1.ListRequest{}))
		if err != nil {
			t.Error(err)
			return nil
		}
		for _, x := range res.Msg.Workloads {
			if x.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && x.Health == containerv1.Health_HEALTH_HEALTHY {
				handles = append(handles, x.Handle)
			}
		}
		return handles
	}
	old := serve()
	c.mmu.Lock()
	c.onCall = func(node string, r *http.Request) {
		if node == "nd_fra" && strings.HasSuffix(r.URL.Path, "ContainerService/Stop") {
			if n := len(serve()); n != 2 {
				t.Errorf("one is told to stop while %d of 2 serve", n)
			}
		}
	}
	c.mmu.Unlock()
	must(t, c.engine().Restart(c.ctx, c.st, d))
	c.until("both have new processes, and the restart is over", 20*time.Second, func() bool {
		now := serve()
		return len(now) == 2 && !c.engine().Restarting(c.resID) && !slices.ContainsFunc(now, func(h string) bool { return slices.Contains(old, h) })
	})
	if on := c.on(d.ID); on != "- fra fra" || c.state(d.ID) != domain.DeployActive {
		t.Errorf("after it, on %q and %s", on, c.state(d.ID))
	}
}

// TestStartThatFails: after a restart the process cannot be started, as on a full
// disk. The backend says so later, of a process that never ran: its exit code 0
// is not an app that is done. Or it refuses the start at once, and nothing is
// there then that could say anything. It is tried again and runs once the cause
// is gone, or is given up after restartMaxRetries.
func TestStartThatFails(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		refused bool
		retries int
	}{
		"until it can":                  {false, 1000},
		"until it is given up":          {false, 3},
		"refused, until it can":         {true, 1000},
		"refused, until it is given up": {true, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			var mu sync.Mutex
			full, tries, failed := false, 0, map[string]bool{}
			x := w.witness(nil)
			x.refuse = func(what, _ string) error {
				mu.Lock()
				defer mu.Unlock()
				if !full || !c.refused || what != "applied" {
					return nil
				}
				tries++
				return connect.NewError(connect.CodeInternal, errors.New("no space left on device"))
			}
			w.bootWith(x, nil)
			w.setSpec(strings.Replace(replicas(1), `"config":{`, fmt.Sprintf(`"config":{"restartMaxRetries":%d,`, c.retries), 1))
			d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			old := w.old(d.ID)
			w.reports(func(ws []*containerv1.Workload) {
				mu.Lock()
				defer mu.Unlock()
				for _, x := range ws {
					if full && x.Handle != old[x.WorkloadId] && !failed[x.Handle] {
						failed[x.Handle] = true
						tries++
					}
					if failed[x.Handle] {
						x.State, x.Health, x.Message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, 0, "no space left on device"
						x.StartedAtMs, x.FinishedAtMs, x.ExitCode = 0, 0, 0
					}
				}
			})
			tried := func() int {
				mu.Lock()
				defer mu.Unlock()
				return tries
			}
			mu.Lock()
			full = true
			mu.Unlock()
			must(t, w.engine().Restart(w.ctx, w.st, d))
			if c.retries == 3 {
				w.waitState(d.ID, domain.DeployCrashed, 15*time.Second)
				if n := tried(); n != 1+c.retries {
					t.Errorf("it was started %d times, want the restart and %d more", n, c.retries)
				}
				return
			}
			w.eventually("it is tried again and again", func() bool { return tried() > 3 })
			mu.Lock()
			full = false
			mu.Unlock()
			w.eventually("it runs", func() bool {
				ws := w.workloads(d.ID)
				mu.Lock()
				defer mu.Unlock()
				return len(ws) == 1 && !failed[ws[0].Handle] && ws[0].State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
			})
			w.renewed(d, 1, old)
		})
	}
}

// TestRefusedStartIsNotRouted: one of two replicas is gone and the backend refuses
// to start it. Visitors are not sent to its address, however often it is tried,
// and are again once it runs.
func TestRefusedStartIsNotRouted(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	x := w.witness(nil)
	var full atomic.Bool
	var tries atomic.Int32
	x.refuse = func(what, _ string) error {
		if what != "applied" || !full.Load() {
			return nil
		}
		tries.Add(1)
		return connect.NewError(connect.CodeInternal, errors.New("no space left on device"))
	}
	w.bootWith(x, nil)
	w.setSpec(strings.Replace(replicas(2), `"config":{`, `"config":{"restartMaxRetries":1000,`, 1))
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.eventually("both serve", func() bool { return len(w.spy.endpoints()) == 2 })
	full.Store(true)
	raw, err := w.spy.HostComponents.Container(w.inst["c"])
	must(t, err)
	_, err = raw.Delete(w.ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.old(d.ID)[d.ID+"-0"]}))
	must(t, err)
	w.eventually("only the other one serves", func() bool { return len(w.spy.endpoints()) == 1 })
	for n := tries.Load() + 5; tries.Load() < n; time.Sleep(5 * time.Millisecond) {
		if got := len(w.spy.endpoints()); got != 1 {
			t.Fatalf("%d addresses in the routes while it is tried again, want 1", got)
		}
	}
	full.Store(false)
	w.eventually("both serve again", func() bool { return len(w.spy.endpoints()) == 2 })
}

// TestCrashAfterARefusedStop: a replica that fails its liveness check could not be
// told to stop, and is well again. When it crashes later it is started at once: the
// long wait is for one that hangs while it ends.
func TestCrashAfterARefusedStop(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	x := w.witness(nil)
	var sick, crashed, asked atomic.Bool
	x.refuse = func(what, _ string) error {
		if what != "stopped" || !sick.Load() {
			return nil
		}
		asked.Store(true)
		return connect.NewError(connect.CodeInternal, errors.New("the signal did not reach the container"))
	}
	w.bootWith(x, nil)
	w.setSpec(strings.Replace(replicas(1), `"config":{`, `"config":{"livenessChecks":true,`, 1))
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	old := w.old(d.ID)
	w.reports(func(ws []*containerv1.Workload) {
		for _, x := range ws {
			switch {
			case x.Handle != old[x.WorkloadId]:
			case crashed.Load():
				x.State, x.ExitCode, x.Health = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, 1, 0
			case sick.Load():
				x.Health = containerv1.Health_HEALTH_UNHEALTHY
			}
		}
	})
	sick.Store(true)
	w.eventually("it was told to stop", asked.Load)
	sick.Store(false)
	crashed.Store(true)
	w.renewed(d, 1, old)
}

// bootWithoutJobs starts an engine with its supervisor; its jobs wait for w.runner.Start.
func (w *world) bootWithoutJobs() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runner = jobs.New(w.st, w.cfg)
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: w.witness(nil), Version: "test",
		Logger: slog.New(slog.DiscardHandler), Logs: w.logs.add})
	w.eng.Start(w.ctx)
}

// TestRestartingEnds: while a service counts as restarting nothing looks after
// it, and nobody can ask for another restart. So that has to end, whatever
// happened to what was asked.
func TestRestartingEnds(t *testing.T) {
	t.Parallel()
	serve := func(t *testing.T) (*world, *domain.Deployment) {
		w := newWorld(t)
		w.bootWith(w.witness(nil), nil)
		w.setSpec(replicas(2))
		return w, w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	}
	over := func(t *testing.T, w *world, d *domain.Deployment) {
		t.Helper()
		w.eventually("its restart jobs are done", func() bool {
			l, err := w.st.ListJobs(w.ctx, store.JobFilter{Kinds: []string{deploy.JobRestart}, States: []domain.JobState{domain.JobPending, domain.JobRunning}}, store.Page{Limit: 10})
			return err == nil && len(l.Items) == 0
		})
		if w.engine().Restarting(d.ResourceID) {
			t.Error("no restart is left, and the service still counts as restarting")
		}
	}
	t.Run("asked twice", func(t *testing.T) {
		t.Parallel()
		w, d := serve(t)
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { // both before the job of the first one begins
			return errors.Join(w.engine().Restart(w.ctx, tx, d), w.engine().Restart(w.ctx, tx, d))
		}))
		over(t, w, d)
	})
	t.Run("its job is faster than the start of Kild", func(t *testing.T) {
		t.Parallel()
		w, d := serve(t)
		w.kill()
		_, err := jobs.Enqueue(w.ctx, w.st, w.cfg, deploy.JobRestart, map[string]string{"deploymentId": d.ID}, jobs.UniqueKey("restart:"+d.ID))
		must(t, err)
		// The server starts its jobs first and the engine seconds later, once its components are up (cmd/kild).
		began, goOn := make(chan struct{}), make(chan struct{})
		var once sync.Once
		x := w.witness(func(what, _ string) {
			if what == "stopped" {
				once.Do(func() { close(began); <-goOn })
			}
		})
		w.mu.Lock()
		w.runner = jobs.New(w.st, w.cfg)
		w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: x, Version: "test", Logger: slog.New(slog.DiscardHandler), Logs: w.logs.add})
		w.mu.Unlock()
		w.runner.Start(w.ctx)
		select {
		case <-began:
		case <-time.After(15 * time.Second):
			t.Fatal("the job never began")
		}
		w.eng.Start(w.ctx)
		close(goOn)
		over(t, w, d)
	})
}

// TestDeployDuringRestart: a service with a volume is deployed while a replica
// of it takes its time to end for a restart. The new version has the volume from
// there on: a process of the old one that starts now would write to it as well.
func TestDeployDuringRestart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.stop.grace", 60_000)
	vol := domain.NewID("res")
	w.doc.Resources[vol] = &domain.Resource{Kind: domain.KindVolume, Name: "data", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
	w.doc.Resources[w.resID].Volumes = []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}}
	w.setSpec(replicas(1))
	var old atomic.Pointer[string] // the id of v1, once it runs
	var leaving, late atomic.Bool
	told := make(chan struct{})
	var once sync.Once
	w.bootWith(w.witness(func(what, wid string) {
		switch id := old.Load(); {
		case id == nil || !strings.HasPrefix(wid, *id):
		case what == "stopped":
			once.Do(func() { close(told) })
		case what == "applied" && leaving.Load():
			late.Store(true)
		}
	}), nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	old.Store(&v1.ID)
	var ends atomic.Bool
	w.reports(func(ws []*containerv1.Workload) { // it takes its time
		for _, x := range ws {
			if strings.HasPrefix(x.WorkloadId, v1.ID) && x.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED && !ends.Load() {
				x.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
			}
		}
	})
	must(t, w.engine().Restart(w.ctx, w.st, v1))
	select {
	case <-told:
	case <-time.After(15 * time.Second):
		t.Fatal("the restart never told it to stop")
	}
	v2 := w.deploy("v2")
	w.waitState(v1.ID, domain.DeployDraining, 15*time.Second)
	leaving.Store(true)
	ends.Store(true)
	w.eventually("the restart is over and v2 serves", func() bool {
		d, err := w.st.GetDeployment(w.ctx, v2.ID)
		return late.Load() || err == nil && d.State == domain.DeployActive && !w.engine().Restarting(v1.ResourceID)
	})
	if late.Load() {
		t.Error("the restart started a process of the old version while the new one takes its volume")
	}
}

// TestLivenessRestartIsGentle: replicas that fail their liveness check are told
// to stop and get their grace period, and end with code 0. Kild is stopped
// meanwhile. They are started again: a service whose restart policy takes an end
// with code 0 for final must not go down because Kild was updated just then.
func TestLivenessRestartIsGentle(t *testing.T) {
	t.Parallel()
	for name, sick := range map[string]int{"one replica": 1, "both replicas": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.set("deploy.stop.grace", 60_000)
			x := w.witness(nil)
			w.bootWith(x, nil)
			w.setSpec(strings.Replace(replicas(2), `"config":{`, `"config":{"livenessChecks":true,`, 1))
			d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			old := w.old(d.ID)
			var ends atomic.Bool
			w.reports(func(ws []*containerv1.Workload) {
				for _, x := range ws {
					if old[x.WorkloadId] != x.Handle || sick == 1 && !strings.HasSuffix(x.WorkloadId, "-0") {
						continue
					}
					switch x.State {
					case containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
						x.Health = containerv1.Health_HEALTH_UNHEALTHY
					case containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
						if !ends.Load() {
							x.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
						}
					}
				}
			})
			w.eventually("one was told to stop, and the deployment says so", func() bool {
				d, err := w.st.GetDeployment(w.ctx, d.ID)
				return err == nil && strings.HasPrefix(d.Message, "Restarting: ")
			})
			for range 3 { // later passes wait for it, and may tell the other one
				must(t, w.engine().Supervise(w.ctx))
			}
			if k := x.kills(); len(k) > 0 {
				t.Fatalf("killed without their grace period: %v", k)
			}
			w.kill()
			ends.Store(true)
			w.bootWith(w.witness(nil), nil)
			w.eventually("they run again, or the deployment ended", func() bool {
				n := 0
				for id, handle := range w.old(d.ID) {
					if old[id] != handle {
						n++
					}
				}
				d, err := w.st.GetDeployment(w.ctx, d.ID)
				return n == sick || err == nil && d.State != domain.DeployActive
			})
			if d, err := w.st.GetDeployment(w.ctx, d.ID); err != nil || d.State != domain.DeployActive {
				t.Errorf("the deployment is %s: %s (%v)", d.State, d.Message, err)
			}
		})
	}
}

// TestNodeLostDuringRestart: a machine goes away after its replica was restarted
// there and before it was ready. The restart must not wait for it: as long as it
// does, nobody gives the replica another machine.
func TestNodeLostDuringRestart(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra", "nyc")
	c.service(map[string]any{"replicas": 2}, false)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	at := strings.Fields(c.on(d.ID))
	lost := at[1]
	if lost == placement.Server {
		t.Fatalf("replicas on %v: the test wants the second one on another machine", at)
	}
	c.until("both serve", 15*time.Second, func() bool { return len(c.live()) == 2 })
	var applied atomic.Bool
	c.mmu.Lock()
	c.onCall = func(node string, r *http.Request) {
		if node != "nd_"+lost {
			return
		}
		if strings.HasSuffix(r.URL.Path, "ContainerService/Apply") {
			applied.Store(true)
		} else if applied.Load() {
			c.lose(lost, 6*time.Minute) // longer than placement.lost_after
		}
	}
	c.mmu.Unlock()
	must(t, c.engine().Restart(c.ctx, c.st, d))
	c.until("the lost replica runs on another machine", 30*time.Second, func() bool {
		return applied.Load() && !strings.Contains(c.on(d.ID), lost) && len(c.live()) == 2
	})
}
