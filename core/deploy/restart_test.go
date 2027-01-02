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
	after func(what, workload string)
	dead  atomic.Bool // the server was stopped: nothing it still asks for happens
	stuck atomic.Bool // the backend refuses to delete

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

func (c *witnessed) done(what, workload string, err error) {
	if err == nil && c.x.after != nil {
		c.x.after(what, workload)
	}
}

func (c *witnessed) Apply(ctx context.Context, r *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	if c.x.dead.Load() {
		return nil, errStopped
	}
	res, err := c.ContainerServiceClient.Apply(ctx, r)
	c.done("applied", r.Msg.Spec.WorkloadId, err)
	return res, err
}

func (c *witnessed) Stop(ctx context.Context, r *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	if c.x.dead.Load() {
		return nil, errStopped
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
	if c.x.stuck.Load() {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("removal already in progress (test)"))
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
	w.bootWith(x, nil)
	w.setSpec(strings.Replace(replicas(1), `"config":{`, `"config":{"restartPolicy":"never",`, 1))
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	old := w.old(d.ID)
	w.set("jobs.retry.base", 3_600_000)
	w.set("jobs.retry.max", 3_600_000)
	x.stuck.Store(true)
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
	x.stuck.Store(false)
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
