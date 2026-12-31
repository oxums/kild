package deploy_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// create makes a deployment with ctx, which says who asks.
func (w *world) create(ctx context.Context, title string) (d *domain.Deployment, err error) {
	return d, w.st.Tx(ctx, func(tx store.Tx) (err error) {
		d, err = w.engine().Create(ctx, tx, deploy.Request{Project: w.proj, Env: w.env, Doc: w.doc, Revision: 1, Resource: w.resID, Title: title})
		return err
	})
}

// TestTravelHold (D379): what a run makes with hold is built and stays paused,
// also with nothing paused before it. Resume starts it, and a rollback to it
// starts by itself, as every other.
func TestTravelHold(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	v1, err := w.create(deploy.WithTravel(w.ctx, true), "v1")
	must(t, err)
	d := w.waitState(v1.ID, domain.DeployPaused, 15*time.Second)
	if n := len(w.workloads(d.ID)); n != 0 || d.Message != deploy.MsgPausedNew {
		t.Fatalf("held: %d workloads, %q", n, d.Message)
	}
	d, err = w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
	must(t, err)
	if d.ID != v1.ID || d.State != domain.DeployActive {
		t.Fatalf("resumed: %s is %s", d.ID, d.State)
	}
	w.converged(d)

	var back *domain.Deployment
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		back, err = w.engine().Rollback(w.ctx, tx, d, "back")
		return err
	}))
	w.converged(w.waitState(back.ID, domain.DeployActive, 15*time.Second), d)
}

// TestTravelRefuses: while an environment goes back, no deployment is made by
// anybody else, in whatever way it was asked for, and the run's own are.
func TestTravelRefuses(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	running := errors.New("the environment goes back now")
	w.engine().SetTravel(func(_ context.Context, _ store.Ops, envID, resID string) error {
		if envID != w.env.ID || resID != w.resID {
			t.Errorf("asked for %s of %s", resID, envID)
		}
		return running
	}, nil, nil)
	if _, err := w.create(w.ctx, "v2"); !errors.Is(err, running) {
		t.Errorf("a new deployment: %v", err)
	}
	again := func(ctx context.Context) error {
		return w.st.Tx(ctx, func(tx store.Tx) error { _, err := w.engine().Rollback(ctx, tx, v1, "back"); return err })
	}
	if err := again(w.ctx); !errors.Is(err, running) {
		t.Errorf("a rollback: %v", err)
	}
	if err := w.st.Tx(w.ctx, func(tx store.Tx) error { _, err := w.engine().Redeploy(w.ctx, tx, v1, "moved"); return err }); !errors.Is(err, running) {
		t.Errorf("a machine that empties: %v", err)
	}
	list, err := w.st.ListDeployments(w.ctx, store.DeploymentFilter{EnvironmentID: w.env.ID}, store.Page{Limit: 10})
	must(t, err)
	if len(list.Items) != 1 {
		t.Fatalf("%d deployments, want the first only", len(list.Items))
	}
	restart := func(ctx context.Context) error {
		return w.st.Tx(ctx, func(tx store.Tx) error { return w.engine().Restart(ctx, tx, v1) })
	}
	if err := restart(w.ctx); !errors.Is(err, running) || w.engine().Restarting(w.resID) {
		t.Errorf("a restart: %v", err)
	}
	pause := func(ctx context.Context) error {
		_, err := w.engine().PauseResource(ctx, w.env.ID, w.resID, "Ada", nil)
		return err
	}
	if err := pause(w.ctx); !errors.Is(err, running) || len(w.workloads(v1.ID)) != 2 {
		t.Errorf("a pause: %v", err)
	}
	own := deploy.WithTravel(w.ctx, false)
	must(t, pause(own))
	audited := false
	if _, err := w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, func(store.Tx, *domain.Deployment) error { audited = true; return nil }); !errors.Is(err, running) || audited || len(w.workloads(v1.ID)) != 0 {
		t.Errorf("a resume: %v", err)
	}
	_, err = w.engine().ResumeResource(own, w.env.ID, w.resID, nil)
	must(t, err)
	if err := again(own); err != nil {
		t.Errorf("the run's own: %v", err)
	}

	// Later: nothing goes back now, and only the data of v1 is out of use.
	gone := errors.New("its data is out of use")
	w.engine().SetTravel(nil, nil, func(_ context.Context, _ store.Ops, d *domain.Deployment) error {
		if d.ID == v1.ID {
			return gone
		}
		return nil
	})
	if err := again(w.ctx); !errors.Is(err, gone) {
		t.Errorf("a rollback to data that is out of use: %v", err)
	}
	must(t, again(own))
}

// TestBeforeDeploy: the hook runs once for a new deployment, before anything of
// it starts, and never stops it. A resume is no new deployment.
func TestBeforeDeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	var calls, started atomic.Int32
	w.engine().SetTravel(nil, func(_ context.Context, d *domain.Deployment) error {
		calls.Add(1)
		started.Add(int32(len(w.workloads(d.ID))))
		return errors.New("the disk is full")
	}, nil)
	v2 := w.waitState(w.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	w.converged(v2, v1)
	if calls.Load() != 1 || started.Load() != 0 {
		t.Errorf("asked %d times, with %d workloads up", calls.Load(), started.Load())
	}
	_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
	must(t, err)
	_, err = w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
	must(t, err)
	if calls.Load() != 1 {
		t.Errorf("asked again for a resume")
	}
}

// TestStopPaused: a pause that ended with a container still up is finished.
func TestStopPaused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.supervise.interval", 600_000)
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if err := w.engine().StopPaused(w.ctx, v1); !errors.Is(err, store.ErrConflict) || len(w.workloads(v1.ID)) != 2 {
		t.Fatalf("one that runs is not paused: %v", err)
	}
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := tx.TransitionDeployment(w.ctx, v1.ID, domain.DeployActive, domain.DeployPaused, "", "Paused by Ada")
		return err
	}))
	silent := true // its machine
	w.spy.mu.Lock()
	w.spy.onList = func(ws []*containerv1.Workload) {
		for _, x := range ws {
			if silent {
				x.Handle, x.State, x.Message = "@node_b/"+x.Handle, containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED, "node b is offline"
			}
		}
	}
	w.spy.mu.Unlock()
	if err := w.engine().StopPaused(w.ctx, v1); !errors.Is(err, deploy.ErrSilent) || !strings.Contains(err.Error(), "node b is offline") {
		t.Fatalf("a machine that does not answer: %v", err)
	}
	silent = false
	if len(w.workloads(v1.ID)) != 2 {
		t.Fatal("the replicas should still be up")
	}
	must(t, w.engine().StopPaused(w.ctx, v1))
	if n := len(w.workloads(v1.ID)); n != 0 {
		t.Errorf("%d replicas left", n)
	}
}

// TestDigests: the images and components of a deployment, for the registry.
func TestDigests(t *testing.T) {
	d := &domain.Deployment{ImageDigest: "r:5000/kild/prj/res:dep@sha256:aa",
		Snapshot: []byte(`{"resource":{"kind":"function","name":"f","spec":{"function":{"artifact":{"manifest":"sha256:bb"}}}}}`)}
	if got := deploy.Digests(d); !slices.Equal(got, []string{"sha256:aa", "sha256:bb"}) {
		t.Errorf("%v", got)
	}
	if got := deploy.Digests(&domain.Deployment{ImageDigest: "postgres:16"}); len(got) != 0 {
		t.Errorf("%v", got)
	}
}

// TestPlaceWith: the fake backend mounts folders, so the driver has the data.
func TestPlaceWith(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	p, err := w.engine().PlaceWith(w.ctx, map[string]string{"c": w.inst["c"], "v": w.inst["v"]})
	if err != nil || p.Named() || p.ID != deploy.Anywhere(w.inst["v"]) {
		t.Errorf("%+v %v", p, err)
	}
	if !deploy.PlaceOf("c", "v", []string{"named"}).Named() {
		t.Error("named volumes are the backend's own")
	}
	if _, err := w.engine().PlaceWith(w.ctx, map[string]string{"c": "cmp_gone"}); err == nil || strings.TrimSpace(err.Error()) == "" {
		t.Error("a backend that is gone has to be an error")
	}
}

// onLook is the key of what a pass of the supervisor calls, with this in its
// context, right after it read which deployments run. Other loops of the engine ask
// for the instances too, and the one of the routes holds them meanwhile.
type onLook struct{}

func (s *spy) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	if f, ok := ctx.Value(onLook{}).(func()); ok {
		f()
	}
	return s.HostComponents.Instances(ctx, kind)
}

// over waits until a job of a kind has ended well.
func (w *world) over(kind string) {
	w.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		l, err := w.st.ListJobs(w.ctx, store.JobFilter{Kinds: []string{kind}, States: []domain.JobState{domain.JobSucceeded}}, store.Page{Limit: 1})
		if must(w.t, err); len(l.Items) > 0 {
			return
		}
	}
	w.t.Fatalf("%s never ended", kind)
}

// TestPauseBeatsSupervisor: a pass of the supervisor that began before a pause
// does not start the replicas again that the pause stopped. Nothing would stop
// them: a paused deployment is not over, so the sweep for orphans leaves it alone.
func TestPauseBeatsSupervisor(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.supervise.interval", 600_000)
	must(t, w.st.CreateComponentInstance(w.ctx, &domain.ComponentInstance{ID: w.inst["c"], Kind: "c", Component: "c/fake", Name: "c", Enabled: true})) // what a pass looks through
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.over(deploy.JobRun) // until then a pass leaves it alone
	paused := false
	must(t, w.engine().Supervise(context.WithValue(w.ctx, onLook{}, sync.OnceFunc(func() {
		_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
		must(t, err)
		paused = true
	}))))
	if n := len(w.workloads(v1.ID)); !paused || n != 0 {
		t.Errorf("paused: %v, and %d replicas run", paused, n)
	}
}

// TestPauseDuringRestart: a pause in the middle of a restart stops the replicas
// that the restart starts after it too. The restart is over then, also when it
// never got to see how they ended.
func TestPauseDuringRestart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.supervise.interval", 600_000)
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	done := make(chan error, 1)
	var asked atomic.Bool
	w.spy.mu.Lock()
	w.spy.onApply = func() error { // the old replica is gone, and the new one is not there yet
		if asked.CompareAndSwap(false, true) {
			go func() {
				_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
				done <- err
			}()
			time.Sleep(300 * time.Millisecond)
		}
		return nil
	}
	w.spy.onList = func(ws []*containerv1.Workload) { // it looks a moment too late each time
		for _, x := range ws {
			if x.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
				x.State = containerv1.WorkloadState_WORKLOAD_STATE_CREATING
			}
		}
	}
	w.spy.mu.Unlock()
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return w.engine().Restart(w.ctx, tx, v1) }))
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("the pause never ended")
	}
	for end := time.Now().Add(15 * time.Second); w.engine().Restarting(w.resID) && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(w.workloads(v1.ID)); n != 0 || w.engine().Restarting(w.resID) {
		t.Errorf("%d replicas run in a paused service", n)
	}
	w.waitState(v1.ID, domain.DeployPaused, time.Second)
}

// TestPauseBeatsCron: a scheduled run that was about to start when the service
// was paused does not start.
func TestPauseBeatsCron(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.supervise.interval", 600_000)
	w.boot(nil)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"cronSchedule":"0 0 1 1 *"}}`)
	d := w.waitState(w.deploy("cron").ID, domain.DeployActive, 15*time.Second)
	var asked atomic.Bool
	w.spy.mu.Lock()
	before := len(w.spy.applied)
	w.spy.onList = func([]*containerv1.Workload) { // the run looks whether a crash left it running
		if asked.CompareAndSwap(false, true) {
			_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
			must(t, err)
		}
	}
	w.spy.mu.Unlock()
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := w.engine().RunCronNow(w.ctx, tx, w.env.ID, w.resID)
		return err
	}))
	w.over(deploy.JobCron)
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	if n := len(w.spy.applied) - before; !asked.Load() || n != 0 {
		t.Errorf("paused %v, and %d containers started after it", asked.Load(), n)
	}
	h, err := w.engine().CronHistory(w.ctx, w.proj.ID, w.env.ID, w.resID)
	if err != nil || len(h) != 0 {
		t.Errorf("a run that never was is no failed one: %+v %v", h, err)
	}
	w.waitState(d.ID, domain.DeployPaused, time.Second)
}

// TestTravelMachines: a machine that does not answer may still run something,
// so nothing goes back meanwhile, and no volume moves while something does.
func TestTravelMachines(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol := c.service(nil, true)
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	running := errors.New("the environment goes back now")
	c.engine().SetTravel(func(_ context.Context, _ store.Ops, _, resID string) error {
		if resID != c.resID {
			t.Errorf("asked for %s, not for the service that has the volume", resID)
		}
		return running
	}, nil, nil)
	if _, err := c.engine().MoveVolume(c.ctx, deploy.MoveRequest{EnvironmentID: c.env.ID, VolumeID: vol, To: "fra"}); !errors.Is(err, running) {
		t.Fatalf("a move: %v", err)
	}
	c.engine().SetTravel(nil, nil, nil)
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	ask := func() (res, why, fix string) {
		t.Helper()
		res, why, fix, err := c.engine().Underway(c.ctx, c.st, c.env.ID, func(string) bool { return false })
		must(t, err)
		return res, why, fix
	}
	c.until("nothing is under way", 10*time.Second, func() bool { res, _, _ := ask(); return res == "" })
	c.lose("fra", time.Hour)
	if res, why, fix := ask(); res != c.resID || !strings.Contains(why, "fra") || !strings.Contains(why, "may still run there") || !strings.Contains(fix, "Bring that machine back") {
		t.Errorf("%q %q %q", res, why, fix)
	}
}

// TestUnderway: what keeps an environment from being stopped is named.
func TestUnderway(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	ask := func(skip bool) string {
		t.Helper()
		res, why, fix, err := w.engine().Underway(w.ctx, w.st, w.env.ID, func(string) bool { return skip })
		must(t, err)
		if res != "" && (res != w.resID || why == "" || fix == "") {
			t.Fatalf("%q %q %q", res, why, fix)
		}
		return why
	}
	v1 := w.deploy("v1")
	if why := ask(false); !strings.Contains(why, v1.ID) {
		t.Errorf("a deployment on its way: %q", why)
	}
	if why := ask(true); why != "" {
		t.Errorf("one that is left out: %q", why)
	}
	v1 = w.waitState(v1.ID, domain.DeployActive, 15*time.Second)
	if why := ask(false); why != "" {
		t.Errorf("nothing is under way: %q", why)
	}
	_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
	must(t, err)
	if why := ask(false); why != "" {
		t.Errorf("a pause is over: %q", why)
	}
	d := *v1
	d.State, d.Message = domain.DeployPaused, "Resuming: starting it again"
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.UpdateDeploymentProgress(w.ctx, &d) }))
	if why := ask(false); why == "" {
		t.Error("a paused one that somebody resumes is starting")
	}
	d.Message = "Paused by Ada"
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.UpdateDeploymentProgress(w.ctx, &d) }))
	for _, rec := range []*store.Record{
		{Kind: deploy.KindRollout, ID: "dep_x", Scope: "release.live", ScopeID: w.env.ID, Data: []byte(`{"id":"dep_x","resourceId":"` + w.resID + `","state":"progressing"}`)},
		{Kind: deploy.KindMove, ID: "mov_x", Scope: "volume.move.live", ScopeID: w.env.ID, Data: []byte(`{"id":"mov_x","serviceId":"` + w.resID + `","toName":"b","state":"copying"}`)},
	} {
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.PutRecord(w.ctx, rec) }))
		if why := ask(false); why == "" {
			t.Errorf("%s is not seen", rec.Kind)
		}
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.DeleteRecord(w.ctx, rec.Kind, rec.ID) }))
	}
}

// TestTravelPastOldVersions (D434): an old version that is kept for its workflow
// runs, for days perhaps, is not in the way, asleep or awake. One whose steps
// still end is. A run stops one that is awake as it stops a paused one.
func TestTravelPastOldVersions(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	var ends atomic.Bool
	ended := make(chan struct{})
	k.start(func(_ context.Context, step, _ string) error {
		if step == "draining" && ends.Load() {
			<-ended
		}
		return nil
	})
	ask := func() string {
		t.Helper()
		_, why, fix, err := k.engine().Underway(k.ctx, k.st, k.env.ID, func(string) bool { return false })
		must(t, err)
		return strings.TrimSpace(why + " " + fix)
	}
	v1 := k.up("v1")
	k.needs(v1.ID)
	step := k.engine().Busy(v1.ID)
	v2 := k.up("v2")
	k.at(v1.ID, "finishing")
	if why := ask(); why != "A workflow step still runs in its last version. Wait until it has ended (at most 5m, deploy.hold.finish_timeout), or cancel its run, then try again. Its runs: kild workflows runs --deployment "+v1.ID {
		t.Errorf("one that finishes its steps: %q", why)
	}
	if err := k.engine().StopPaused(k.ctx, v1); !errors.Is(err, store.ErrConflict) {
		t.Errorf("one that finishes its steps was stopped: %v", err)
	}
	step()
	k.at(v1.ID, "held")
	if why := ask(); why != "" {
		t.Errorf("one that sleeps: %q", why)
	}
	must(t, k.ask(v1.ID))
	if why := ask(); why != "" {
		t.Errorf("one that is awake: %q", why)
	}
	must(t, k.engine().StopPaused(k.ctx, v1))
	k.at(v1.ID, "held")
	if n := len(k.workloads(v1.ID)); n != 0 {
		t.Errorf("%d replicas left", n)
	}
	must(t, k.engine().StopPaused(k.ctx, v1)) // and once more
	must(t, k.ask(v1.ID))
	ends.Store(true)
	k.needs()
	k.check()
	k.at(v1.ID, "ending")
	if why := ask(); why != "" {
		t.Errorf("one that no run needs any more: %q", why)
	}
	close(ended)
	k.converged(v2, v1)
	if s := k.log.all(); !strings.Contains(s, "Removed: no workflow run needs this version any more") {
		t.Errorf("the log does not say why it ended:\n%s", s)
	}
}
