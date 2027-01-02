package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// The supervisor compares what should run (Active deployments) with what
// every container backend reports, on a timer, and converges (docs/03
// "Reconciliation"): a replica that exited is restarted by its restart
// policy with exponential backoff, one that keeps failing its liveness
// check is restarted, a replica the backend lost is started again, a crash
// loop marks the deployment Crashed, and workloads whose deployment ended
// (left by a crash between steps) are deleted. It only touches workloads
// labelled kild.managed=1.
//
// shortcut: restart policy runs in the server, so it pauses while the server
// is down; docs/03 puts it in the agent, which keeps it working then. Move
// it when the agent protocol carries the policy (OXU-633).

var (
	setSuperviseEvery = config.NewDuration("deploy.supervise.interval", 2*time.Second,
		config.Desc("Supervisor interval", "How often running deployments are checked against what the backends report (exits, health, lost or orphaned workloads)."),
		config.UnitOf("ms"), config.Range(100, 600_000), config.IsAdvanced())
	setBackoffBase = config.NewDuration("deploy.restart.backoff.base", time.Second,
		config.Desc("Restart backoff", "Wait before the first automatic restart; it doubles with each restart in a row."), config.UnitOf("ms"), config.Range(0, 3_600_000), scoped)
	setBackoffMax = config.NewDuration("deploy.restart.backoff.max", 5*time.Minute,
		config.Desc("Longest restart backoff", "The doubling restart wait stops growing here."), config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped)
	setRestartReset = config.NewDuration("deploy.restart.reset_after", 10*time.Minute,
		config.Desc("Crash counter reset", "A deployment that has run this long since its last automatic restart starts counting restarts from zero again."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000), scoped)
	setOrphanGrace = config.NewDuration("deploy.orphans.grace", 30*time.Second,
		config.Desc("Orphan grace", "A workload whose deployment is gone or finished is deleted once it is at least this old."),
		config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.IsAdvanced())
)

func (e *Engine) superviseLoop(ctx context.Context) {
	for sleep(ctx, setSuperviseEvery.Get(e.cfg, config.Instance)) {
		if err := e.Supervise(ctx); err != nil && ctx.Err() == nil {
			e.log.Warn("supervise", "err", err)
		}
	}
}

// Supervise runs one supervisor pass (exported for tests).
func (e *Engine) Supervise(ctx context.Context) error {
	ctx = store.WithActor(ctx, "system")
	active := map[string]*domain.Deployment{}
	byInstance := map[string][]*domain.Deployment{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive}}, page)
		if err != nil {
			return err
		}
		for _, d := range list.Items {
			active[d.ID] = d
			cid := ReadSnapshot(d).Bindings[KindContainer]
			byInstance[cid] = append(byInstance[cid], d)
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	if err := e.tend(ctx, active); err != nil { // other machines (place_lost.go)
		return err
	}
	e.applyEgress(ctx, active) // before anything is started again: a machine that is back has the current rules first
	if e.vmPass.TryLock() {    // by itself: an Incus that hangs holds up no service
		vms := vmsOf(active)
		e.wg.Go(func() {
			defer e.vmPass.Unlock()
			e.superviseVMs(ctx, vms)
		})
	}
	instances, err := e.comps.Instances(ctx, KindContainer)
	if err != nil {
		return err
	}
	for _, ci := range instances {
		if !ci.Enabled && len(byInstance[ci.ID]) == 0 {
			continue
		}
		c, err := e.comps.Container(ci.ID)
		if err != nil {
			continue
		}
		res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelManaged: "1"}}))
		if err != nil {
			continue // the backend is down or restarting: nothing is known, so nothing is changed
		}
		byDep := map[string][]*containerv1.Workload{}
		var replicas []*containerv1.Workload
		for _, w := range res.Msg.Workloads {
			lb := w.Spec.GetLabels()
			byDep[lb[LabelDeployment]] = append(byDep[lb[LabelDeployment]], w)
			if active[lb[LabelDeployment]] != nil && lb[LabelCron] == "" {
				replicas = append(replicas, w)
			}
		}
		e.readLogs(ctx, ci.ID, replicas...) // before what is said about an exit, and before a restart deletes it
		for _, d := range byInstance[ci.ID] {
			if err := e.superviseDeployment(ctx, c, d, byDep[d.ID]); err != nil && ctx.Err() == nil {
				e.log.Warn("supervise deployment", "deployment", d.ID, "err", err)
			}
		}
		e.sweepOrphans(ctx, c, byDep, active)
	}
	e.listen.forget(func(id string) bool { return active[id] != nil })
	return nil
}

func (e *Engine) superviseDeployment(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, ws []*containerv1.Workload) error {
	snap := ReadSnapshot(d)
	cfg := specOf(snap.Resource).Config
	// An isolate function has no container: its runner keeps it (core/functions puts it back).
	// A virtual machine has a supervisor of its own (vm_seam.go).
	if cfg.CronSchedule != "" || e.Restarting(d.ResourceID) || isolate(&snap) || isVM(&snap) || e.heldVolume(d.EnvironmentID, snap.Volumes) {
		return nil
	}
	e.mu.Lock()
	_, stepping := e.running[d.ID]
	e.mu.Unlock()
	if stepping {
		return nil // its pipeline is still cutting over
	}
	byID := map[string]*containerv1.Workload{}
	for _, w := range ws {
		if w.Spec.GetLabels()[LabelCron] == "" {
			byID[w.WorkloadId] = w
		}
	}
	e.trackReady(ctx, d, &snap, byID)
	e.watchListen(ctx, c, d, &snap, byID) // does the app answer on its ports? (listen.go)
	healthy := 0
	for i := range e.replicasOf(d.ID, cfg) {
		wid := workloadID(d.ID, i)
		w := byID[wid]
		var reason string
		unstarted := false // for want of a GPU mostly, and then it waits for one (autoRestart)
		switch {
		case w != nil && Silent(w):
			continue // nobody knows how it is; replacing it is for place_lost.go
		case w == nil && e.waits(wid):
			continue // no machine can run it now
		case w == nil:
			unlock := e.holdActive(ctx, d.ID)
			if unlock == nil {
				return nil
			}
			e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Replica %d is gone from the backend: starting it again", i+1)))
			err := e.applyReplica(ctx, c, d, &snap, i)
			unlock()
			if err != nil {
				return err
			}
			continue
		case stopped(w):
			if w.OomKilled {
				reason = "was " + lowerFirst(oomText(w, cfg.MemoryLimit))
			} else {
				reason = fmt.Sprintf("exited with code %d", w.ExitCode)
			}
			if unstarted = w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED && e.gpuOf(&snap).Count > 0; unstarted && w.Message != "" {
				reason = "could not start (" + lowerFirst(strings.TrimSuffix(w.Message, ".")) + ")"
			}
		case cfg.LivenessChecks && w.Health == containerv1.Health_HEALTH_UNHEALTHY:
			reason = fmt.Sprintf("failed its liveness check %d times in a row", cfg.livenessFails())
		case w.State == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING:
			continue // it is not healthy, and it is started again once it has ended
		default:
			healthy++
			continue
		}
		node, _ := on(w.Handle)
		snap.Node = nodeName(node) // if this is what ends it
		policy := cfg.restartPolicy()
		clean := stopped(w) && w.ExitCode == 0 && !w.OomKilled && !unstarted
		switch {
		case policy == "never" && stopped(w):
			return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d %s.%s The restart policy is never, so it stays stopped; redeploy to start it.", i+1, reason, e.permHintFor(ctx, c, w, &snap)))
		case policy == "on-failure" && clean:
			return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d exited with code 0. The restart policy restarts only on failure; use always for a service that should keep running.", i+1))
		case policy == "on-failure" && d.Attempt >= cfg.maxRestarts():
			if hint := e.permHintFor(ctx, c, w, &snap); hint != "" {
				return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d %s again after %d restarts in a row, so the restart policy gave up (restartMaxRetries).%s Then redeploy.", i+1, reason, d.Attempt, hint))
			}
			return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d %s again after %d restarts in a row, so the restart policy gave up (restartMaxRetries). "+
				"Check the logs, fix the cause and redeploy.", i+1, reason, d.Attempt))
		}
		unlock := e.holdActive(ctx, d.ID)
		if unlock == nil {
			return nil
		}
		err := e.autoRestart(ctx, c, d, &snap, w, reason)
		unlock()
		if err != nil {
			return err
		}
	}
	// A deployment that ran long enough since its last restart starts its count again.
	if healthy == e.replicasOf(d.ID, cfg) && d.Attempt > 0 && time.Since(d.UpdatedAt) > setRestartReset.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)) {
		cur := *d
		cur.Attempt = 0
		if !saysListen(cur.Message) {
			cur.Message = "Running"
		}
		return e.st.UpdateDeploymentProgress(ctx, &cur)
	}
	return nil
}

// holdActive takes a deployment's lock before a pass starts a replica of it. nil:
// it must not. Somebody pauses it or puts it to sleep, or has since the pass read
// that it runs: a replica started now would run on, and nothing would stop it.
func (e *Engine) holdActive(ctx context.Context, id string) (unlock func()) {
	l := e.sleep.lock(id)
	if !l.TryLock() {
		return nil
	}
	if d, err := e.st.GetDeployment(ctx, id); err != nil || d.State != domain.DeployActive {
		l.Unlock()
		return nil
	}
	return l.Unlock
}

// lockRunning is holdActive for one that somebody asked for: it waits its turn.
// unlock is nil when the deployment does not run any more.
func (e *Engine) lockRunning(ctx context.Context, id string) (unlock func(), err error) {
	if unlock, err = e.lockAwake(ctx, id); err != nil {
		return nil, err
	}
	if d, err := e.st.GetDeployment(ctx, id); err != nil || d.State != domain.DeployActive {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// msgRestarted starts the message of a deployment whose replica was restarted by itself.
const msgRestarted = "Restarted: "

// autoRestart restarts one replica after its backoff, counting the restart on the deployment.
func (e *Engine) autoRestart(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, w *containerv1.Workload, reason string) error {
	now := time.Now()
	e.mu.Lock()
	next, waiting := e.backoff[w.WorkloadId]
	e.mu.Unlock()
	chain := e.chain(snap.ProjectID, d.EnvironmentID)
	if !waiting {
		delay := setBackoffBase.Get(e.cfg, chain) << min(d.Attempt, 30)
		if limit := setBackoffMax.Get(e.cfg, chain); delay > limit || delay < 0 {
			delay = limit
		}
		e.mu.Lock()
		e.backoff[w.WorkloadId] = now.Add(delay)
		e.mu.Unlock()
		if delay > 0 {
			e.logs(d.ResourceID, d.ID, "stderr", logmark.Killed(fmt.Sprintf("%s %s.%s", replicaName(w), reason, e.permHintFor(ctx, c, w, snap))))
			e.logs(d.ResourceID, d.ID, "system", logmark.Wait(delay, fmt.Sprintf("Restarting %s in %s (restart policy backoff)", lowerFirst(replicaName(w)), delay.Round(time.Millisecond))))
			return nil
		}
	} else if now.Before(next) {
		return nil
	}
	e.mu.Lock()
	delete(e.backoff, w.WorkloadId)
	e.mu.Unlock()
	if !stopped(w) {
		if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: uint32(e.stopGrace(snap).Milliseconds())})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return err
		}
	}
	if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return err
	}
	if gone, err := e.lostCard(ctx, d, snap, w.WorkloadId); err != nil || gone { // gpu.go
		return err
	}
	if _, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: w.Spec})); err != nil {
		return err
	}
	attempt := d.Attempt + 1
	msg := fmt.Sprintf(msgRestarted+"%s %s (restart %d)", replicaName(w), reason, attempt)
	e.logs(d.ResourceID, d.ID, "system", msg)
	return e.st.Tx(ctx, func(tx store.Tx) error {
		cur := *d
		cur.Attempt, cur.Message = attempt, e.listen.restarted(d, msg)
		if err := tx.UpdateDeploymentProgress(ctx, &cur); err != nil {
			return err
		}
		*d = cur
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", &cur)
		if err != nil {
			return err
		}
		evs = append(evs, activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.DeployRestarted, EnvironmentID: d.EnvironmentID,
			ResourceID: d.ResourceID, DeploymentID: d.ID, Revision: d.Revision, ActorID: "system", Text: resName(snap) + " restarted automatically", Message: msg}))
		return tx.Emit(evs...)
	})
}

func replicaName(w *containerv1.Workload) string {
	if r := w.Spec.GetLabels()[LabelReplica]; r != "" && r != "0" {
		return "Replica " + r
	}
	return "The process"
}

// crash ends a running deployment whose restart policy gave up.
func (e *Engine) crash(ctx context.Context, d *domain.Deployment, snap *Snapshot, msg string) error {
	e.releaseCrashed(ctx, d, msg) // a crashing new version: its share goes to 0 first (release_drive.go)
	if _, err := e.failOn(ctx, d, snap.Node, domain.DeployCrashed, msg); err != nil {
		return err
	}
	e.rememberNodes(ctx, d) // where its image is, for the prunes
	e.cleanup(ctx, d, snap)
	e.releaseRemoved(ctx, d)
	return nil
}

// applyReplica (re)creates one replica from the deployment's snapshot.
func (e *Engine) applyReplica(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, i int) error {
	env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		return err
	}
	net, _, err := e.attach(ctx, d, snap, workloadID(d.ID, i), i)
	if err != nil {
		return err
	}
	spec := e.workloadSpec(d, snap, firstOf(d.ImageDigest, snap.Image), env, i, workloadID(d.ID, i), net)
	if spec.Files, err = e.specFiles(ctx, d, snap); err != nil {
		return err
	}
	if err := e.leaseMounts(ctx, d, snap, spec); err != nil {
		return err
	}
	_, err = c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	return err
}

// sweepOrphans deletes managed workloads whose deployment is gone or finished.
func (e *Engine) sweepOrphans(ctx context.Context, c containerv1connect.ContainerServiceClient, byDep map[string][]*containerv1.Workload, active map[string]*domain.Deployment) {
	grace := setOrphanGrace.Get(e.cfg, config.Instance)
	for depID, ws := range byDep {
		if active[depID] != nil {
			continue
		}
		if depID != "" {
			d, err := e.st.GetDeployment(ctx, depID) // only for workloads not of an Active deployment: rare
			if err == nil && !d.State.Terminal() {
				continue // in its pipeline, or draining: its job owns it
			}
			if err != nil && !isNotFound(err) {
				continue
			}
		}
		for _, w := range ws {
			born := time.UnixMilli(w.CreatedAtMs)
			if e.fleet != nil {
				if r, ok := e.fleet.Book.At(w.WorkloadId); ok {
					born = r.UpdatedAt // by this server's clock: another machine's may be hours off
				}
			}
			if time.Since(born) < grace || Silent(w) {
				continue
			}
			if w.State != containerv1.WorkloadState_WORKLOAD_STATE_STOPPING { // one that does not end is tried again in every pass
				e.log.Info("deleting orphaned workload", "handle", w.Handle, "deployment", depID)
			}
			if !stopped(w) {
				_, _ = c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle}))
			}
			_, _ = c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle}))
		}
	}
}

func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }
