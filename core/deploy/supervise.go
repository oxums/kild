package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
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
	e.forgetSeen(func(id string) bool { return active[id] != nil })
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
	set := e.replicaSet(d.ID, cfg)
	rooted := e.rooted(&snap)
	if rooted {
		e.endStandby(ctx, d, &snap, byID)
	}
	healthy := 0
	var failed error
	for _, i := range set {
		wid := workloadID(d.ID, i)
		w := byID[wid]
		node, _ := on(w.GetHandle())
		if w != nil {
			e.noteRefused(wid, nil)
		} else if why := e.refusedWhy(wid); why != "" && !e.waits(wid) { // a start that failed, like one that the backend tells of itself
			w = &containerv1.Workload{WorkloadId: wid, State: containerv1.WorkloadState_WORKLOAD_STATE_FAILED, Message: why,
				Spec: &containerv1.WorkloadSpec{Labels: map[string]string{LabelReplica: strconv.Itoa(i)}}}
			node, _ = e.nodeFor(wid)
		}
		reason, told := e.toldWhy(d, w)
		switch {
		case w != nil && Silent(w):
			e.noteReplica(wid, ReplicaUnreachable, w.Message)
			continue // nobody knows how it is; replacing it is for place_lost.go
		case told: // it ends because of its restart, whatever its exit code says
		case w == nil && e.waits(wid):
			continue // no machine can run it now
		case w == nil:
			unlock := e.holdActive(ctx, d.ID)
			if unlock == nil {
				return nil
			}
			e.noteReplica(wid, ReplicaStarting, "")
			e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Replica %d is gone from the backend: starting it again", i+1)))
			err := e.applyReplica(ctx, c, d, &snap, i)
			unlock()
			if !refused(err) { // else it is a failed start, in the next pass
				failed = errors.Join(failed, err)
			}
			continue
		case stopped(w):
			switch {
			case w.OomKilled:
				reason = "was " + lowerFirst(oomText(w, cfg.MemoryLimit))
			case w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED: // it never ran, so it has no exit code
				if reason = "could not start"; w.Message != "" {
					reason += " (" + lowerFirst(strings.TrimSuffix(w.Message, ".")) + ")"
				}
			default:
				reason = fmt.Sprintf("exited with code %d", w.ExitCode)
			}
		case cfg.LivenessChecks && w.Health == containerv1.Health_HEALTH_UNHEALTHY:
			reason = fmt.Sprintf("failed its liveness check %d times in a row", cfg.livenessFails())
		case w.State == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING:
			e.noteReplica(wid, ReplicaStarting, "")
			continue // it is not healthy, and it is started again once it has ended
		default:
			healthy++
			switch {
			case w.Health == containerv1.Health_HEALTH_UNHEALTHY:
				e.noteReplica(wid, ReplicaUnhealthy, "Its health check fails")
			case w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || w.Health == containerv1.Health_HEALTH_STARTING:
				e.noteReplica(wid, ReplicaStarting, "")
			default:
				e.noteReplica(wid, ReplicaReady, "")
				e.triedLongAgo(wid, setRestartReset.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)))
			}
			continue
		}
		e.noteReplica(wid, ReplicaFailed, upperFirst(reason))
		snap.Node = nodeName(node) // if this is what ends it
		policy := cfg.restartPolicy()
		clean := w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED && w.ExitCode == 0 && !w.OomKilled
		attempt := d.Attempt
		if rooted {
			attempt = e.triesOf(wid)
		}
		switch {
		case told:
		case rooted && e.othersWork(d, set, i, byID, cfg.maxRestarts()): // its trouble is its own: the service goes on
			if policy == "never" && stopped(w) || policy == "on-failure" && clean {
				continue // it stays stopped, as its restart policy says
			}
		case policy == "never" && stopped(w):
			return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d %s.%s The restart policy is never, so it stays stopped; redeploy to start it.", i+1, reason, e.permHintFor(ctx, c, w, &snap)))
		case policy == "on-failure" && clean:
			return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d exited with code 0. The restart policy restarts only on failure; use always for a service that should keep running.", i+1))
		case policy == "on-failure" && attempt >= cfg.maxRestarts():
			if hint := e.permHintFor(ctx, c, w, &snap); hint != "" {
				return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d %s again after %d restarts in a row, so the restart policy gave up (restartMaxRetries).%s Then redeploy.", i+1, reason, attempt, hint))
			}
			return e.crash(ctx, d, &snap, fmt.Sprintf("Replica %d %s again after %d restarts in a row, so the restart policy gave up (restartMaxRetries). "+
				"Check the logs, fix the cause and redeploy.", i+1, reason, attempt))
		}
		unlock := e.holdActive(ctx, d.ID)
		if unlock == nil {
			return nil
		}
		err := e.autoRestart(ctx, c, d, &snap, w, reason, told)
		unlock()
		failed = errors.Join(failed, err) // one that hangs does not keep the others from theirs
	}
	if failed != nil {
		return failed
	}
	if healthy == len(set) && strings.HasPrefix(d.Message, msgEnding) { // the one it names got another machine
		return e.setMessage(ctx, d.ID, func(*domain.Deployment) string { return "Running" })
	}
	// A deployment that ran long enough since its last restart starts its count again.
	if healthy == len(set) && d.Attempt > 0 && time.Since(d.UpdatedAt) > setRestartReset.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)) {
		cur := *d
		cur.Attempt = 0
		if !saysListen(cur.Message) {
			cur.Message = "Running"
		}
		return e.st.UpdateDeploymentProgress(ctx, &cur)
	}
	return nil
}

// replicaTries are the restarts in a row of one replica on a chosen node. Only in
// memory: after a restart of Kild it is given its tries again.
type replicaTries struct {
	n  int
	at time.Time // of the last
}

func (e *Engine) triesOf(wid string) int {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	return e.pl.tries[wid].n
}

func (e *Engine) tried(wid string) {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	if e.pl.tries == nil {
		e.pl.tries = map[string]replicaTries{}
	}
	e.pl.tries[wid] = replicaTries{e.pl.tries[wid].n + 1, time.Now()}
}

// triedLongAgo starts the count of a replica again once it has run that long.
func (e *Engine) triedLongAgo(wid string, reset time.Duration) {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	if t, ok := e.pl.tries[wid]; ok && time.Since(t.at) > reset {
		delete(e.pl.tries, wid)
	}
}

// othersWork reports whether a service still has a replica that works besides
// replica i: then the trouble of i does not end the deployment. One that keeps
// crashing does not count while it happens to run. Nor does a silent one.
func (e *Engine) othersWork(d *domain.Deployment, set []int, i int, byID map[string]*containerv1.Workload, most int) bool {
	if len(e.yieldedOf(d.ID)) > 0 {
		return true // an update is under way, and may need this version again
	}
	return slices.ContainsFunc(set, func(o int) bool {
		wid := workloadID(d.ID, o)
		return o != i && ready(byID[wid]) && e.triesOf(wid) < max(most, 1)
	})
}

// endStandby stops a replica that is on standby and runs: Kild was ended while it put it back.
func (e *Engine) endStandby(ctx context.Context, d *domain.Deployment, snap *Snapshot, byID map[string]*containerv1.Workload) {
	left := slices.DeleteFunc(e.rowsOf(d.ID), func(r store.Placement) bool {
		w := byID[r.Workload]
		return r.State != placement.StateStandby || w == nil || Silent(w)
	})
	if len(left) == 0 {
		return
	}
	unlock := e.holdActive(ctx, d.ID)
	if unlock == nil {
		return // RestReplica is at it
	}
	defer unlock()
	left = slices.DeleteFunc(left, func(r store.Placement) bool {
		now, _ := e.placeOf(r.Workload)
		return now.State != placement.StateStandby
	}) // it was started since
	if err := e.takeOff(ctx, d, snap, left, placement.StateStandby); err != nil && ctx.Err() == nil {
		e.log.Warn("stopping a replica that is not needed (tried again)", "deployment", d.ID, "err", err)
	}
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

// msgEnding starts the message of a deployment while replicas of it that are
// restarted by themselves shut down: "Restarting: Replica 1 <why>; Replica 2 <why>".
const msgEnding = "Restarting: "

// endings reads such a message: why the replica ends, if it is one of them, and what it says of the others.
func endings(msg, replica string) (why string, told bool, others []string) {
	all, ok := strings.CutPrefix(msg, msgEnding)
	if !ok {
		return "", false, nil
	}
	for _, s := range strings.Split(all, "; ") {
		if r, is := strings.CutPrefix(s, replica+" "); is {
			why, told = r, true
		} else {
			others = append(others, s)
		}
	}
	return why, told, others
}

// sayEnding has the deployment's message name a replica that ends for its restart.
func (e *Engine) sayEnding(ctx context.Context, d *domain.Deployment, w *containerv1.Workload, reason string) error {
	return e.setMessage(ctx, d.ID, func(cur *domain.Deployment) string {
		_, _, others := endings(cur.Message, replicaName(w))
		d.Message = msgEnding + strings.Join(append(others, replicaName(w)+" "+reason), "; ") // also for who goes on with d
		return d.Message
	})
}

// ends is a workload that was told to stop for its restart.
type ends struct {
	born   int64     // CreatedAtMs: another workload gets its id
	by     time.Time // it was killed by then
	reason string
}

// end tells a workload to stop and reports whether it has ended, or had all of
// its grace period. A pass does not wait for it: a later one asks again.
func (e *Engine) end(ctx context.Context, c containerv1connect.ContainerServiceClient, w *containerv1.Workload, grace time.Duration, reason string) (over bool, err error) {
	if stopped(w) {
		return true, nil
	}
	e.mu.Lock()
	t, told := e.ends[w.WorkloadId]
	e.mu.Unlock()
	if told && t.born == w.CreatedAtMs {
		return time.Now().After(t.by), nil
	}
	if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: uint32(grace.Milliseconds())})); err != nil {
		return connect.CodeOf(err) == connect.CodeNotFound, err
	}
	e.mu.Lock()
	e.ends[w.WorkloadId] = ends{born: w.CreatedAtMs, by: time.Now().Add(grace + setSuperviseEvery.Get(e.cfg, config.Instance)), reason: reason}
	e.mu.Unlock()
	return false, nil
}

// refused reports whether a backend said no to a start, rather than nothing.
func refused(err error) bool {
	var said *connect.Error
	return errors.As(err, &said) && !unavailable(err) && said.Code() != connect.CodeCanceled
}

// noteRefused keeps why a start was refused (err nil, or another error: it was
// not). Nothing is there then that could say so, and without a note the replica
// would only look gone, and be started again in every pass for ever.
func (e *Engine) noteRefused(wid string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if delete(e.refused, wid); refused(err) {
		e.refused[wid] = connectMsg(err)
	}
}

func (e *Engine) refusedWhy(wid string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.refused[wid]
}

func (e *Engine) forgetEnd(wid string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.ends, wid)
	delete(e.backoff, wid) // it may have hung (autoRestart)
}

// toldWhy is why a replica was told to stop for a restart. After a restart of
// Kild the deployment's message knows it.
func (e *Engine) toldWhy(d *domain.Deployment, w *containerv1.Workload) (reason string, told bool) {
	if w == nil {
		return "", false
	}
	e.mu.Lock()
	t, ok := e.ends[w.WorkloadId]
	e.mu.Unlock()
	if ok && t.born == w.CreatedAtMs {
		return t.reason, true
	}
	if !ending(w) {
		return "", false
	}
	reason, told, _ = endings(d.Message, replicaName(w))
	return reason, told
}

// autoRestart restarts one replica after its backoff, counting the restart on
// the deployment. One that still runs gets its grace period first: told is set
// in the passes after that.
func (e *Engine) autoRestart(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, w *containerv1.Workload, reason string, told bool) error {
	now := time.Now()
	e.mu.Lock()
	next, waiting := e.backoff[w.WorkloadId]
	e.mu.Unlock()
	chain := e.chain(snap.ProjectID, d.EnvironmentID)
	hangs := func(err error) error { // for hours perhaps: asked again now and then, and started as soon as it has ended
		if told && !stopped(w) && !unavailable(err) {
			e.mu.Lock()
			e.backoff[w.WorkloadId] = time.Now().Add(setBackoffMax.Get(e.cfg, chain))
			e.mu.Unlock()
		}
		return err
	}
	if waiting && now.Before(next) && (!told || !stopped(w)) {
		return nil
	} else if !waiting && !told { // one that was told had its wait before
		attempt := d.Attempt
		if e.rooted(snap) { // each replica waits for its own restarts only
			attempt = e.triesOf(w.WorkloadId)
		}
		delay := setBackoffBase.Get(e.cfg, chain) << min(attempt, 30)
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
	}
	e.mu.Lock()
	delete(e.backoff, w.WorkloadId)
	e.mu.Unlock()
	if over, err := e.end(ctx, c, w, e.stopGrace(d, snap), reason); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return hangs(err)
	} else if !over {
		if told {
			return nil
		}
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(msgEnding+replicaName(w)+" "+reason+". Stopping it first (SIGTERM)"))
		return e.sayEnding(ctx, d, w, reason)
	}
	there := w.Handle != "" // else its last start was refused
	if there {
		if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return hangs(err)
		}
	}
	if gone, err := e.lostCard(ctx, d, snap, w.WorkloadId); err != nil || gone { // gpu.go
		return err
	}
	var err error
	if there {
		_, err = c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: w.Spec}))
		e.noteRefused(w.WorkloadId, err)
	} else {
		i, _ := strconv.Atoi(w.Spec.Labels[LabelReplica])
		err = e.applyReplica(ctx, c, d, snap, i)
	}
	if err != nil && !refused(err) {
		return err
	}
	e.forgetEnd(w.WorkloadId)
	e.tried(w.WorkloadId)
	attempt := d.Attempt + 1
	msg := fmt.Sprintf(msgRestarted+"%s %s (restart %d)", replicaName(w), reason, attempt)
	e.logs(d.ResourceID, d.ID, "system", msg)
	return e.st.Tx(ctx, func(tx store.Tx) error {
		cur := *d
		cur.Attempt, cur.Message = attempt, e.listen.restarted(d, msg)
		if _, _, others := endings(d.Message, replicaName(w)); len(others) > 0 {
			cur.Message = msgEnding + strings.Join(others, "; ") // needed after a restart of Kild (toldWhy)
		}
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

// replicaName is a replica's name for people: they count from 1, labels from 0.
func replicaName(w *containerv1.Workload) string {
	if i, err := strconv.Atoi(w.Spec.GetLabels()[LabelReplica]); err == nil {
		return "Replica " + strconv.Itoa(i+1)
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

// applyReplica (re)creates one replica from the deployment's snapshot. One that
// is out of rotation stays out until it is ready (trackReady).
func (e *Engine) applyReplica(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, i int) (err error) {
	wid := workloadID(d.ID, i)
	defer func() { e.noteRefused(wid, err) }()
	env, err := e.openMarked(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		return err
	}
	net, _, err := e.attachAs(ctx, d, snap, wid, e.namesOf(d, snap, i, !e.lb.isOut(wid)), false)
	if err != nil {
		return err
	}
	spec := e.workloadSpec(d, snap, firstOf(d.ImageDigest, snap.Image), env, i, wid, net)
	files, err := e.specFiles(ctx, d, snap)
	if err != nil {
		return err
	}
	spec.Files = e.replicaFiles(d, snap, wid, i, files)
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
			if over, err := e.end(ctx, c, w, setStopGrace.Get(e.cfg, config.Instance), ""); err == nil && !over {
				continue // a later pass deletes it
			}
			if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err == nil {
				e.forgetEnd(w.WorkloadId)
			}
		}
	}
}

func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }
