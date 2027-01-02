package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/store"
)

// Pause (D128): a running deployment stopped by hand until someone resumes
// it. Unlike Sleeping it never wakes on a request: its routes stay with no
// endpoints and the router answers the Paused page; its replicas stop (an
// isolate function leaves its runner, a cron service's schedule is held,
// a function's schedules are skipped and its queues wait). The state is
// stored, so it survives a restart. A new deploy of a paused service builds
// but does not start: it becomes the paused deployment, and the old one goes.

var setResumeTimeout = config.NewDuration("deploy.pause.resume_timeout", 2*time.Minute,
	config.Desc("Resume wait", "How long Resume (the API call and the button) waits for the service to serve again before answering that it is still starting; the start goes on."),
	config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())

// MsgPausedNew is the message of a deployment held because its service is paused.
const MsgPausedNew = "Paused: built but not started, because the service is paused. Resume it to start this deployment."

// msgOffNew is that of a virtual machine, which is off instead.
const msgOffNew = "The machine is off, so it was not started. Start it to use these settings."

// msgResuming is that of a paused deployment while it starts again.
const msgResuming = "Resuming: starting it again"

// stepUnstarted marks a paused deployment that never ran (its pre-deploy
// command runs on resume); a paused one that ran goes in as stepPreDeployed.
const stepUnstarted = "unstarted"

// NeverRan reports whether a paused deployment starts for the first time when somebody resumes it.
func NeverRan(d *domain.Deployment) bool {
	return d.State == domain.DeployPaused && d.Step == stepUnstarted
}

// pausedOf is the resource's paused deployment other than skip (nil: none).
func (e *Engine) pausedOf(ctx context.Context, envID, resID, skip string) (*domain.Deployment, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, States: []domain.DeploymentState{domain.DeployPaused}}, store.Page{Limit: 10})
	if err != nil {
		return nil, err
	}
	for _, o := range list.Items {
		if o.ID != skip {
			return o, nil
		}
	}
	return nil, nil
}

// holdIfPaused keeps a new deployment of a paused service from starting, or one
// that is to stay paused (Hold): it becomes the paused deployment (the old one
// is retired). held: done here.
func (e *Engine) holdIfPaused(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	if d.State != domain.DeployDeploying {
		return false, nil // a resume: d is the paused one
	}
	old, err := e.pausedOf(ctx, d.EnvironmentID, d.ResourceID, d.ID)
	if err != nil || old == nil && !snap.Hold {
		return false, err
	}
	if slices.ContainsFunc(e.rowsOf(d.ID), func(r store.Placement) bool { return home(r) != "" }) { // paused in the middle of an update that goes from node to node
		if err := e.standDown(ctx, d, snap); err != nil {
			return false, err
		}
	}
	msg := MsgPausedNew
	if isVM(snap) {
		msg = msgOffNew
	}
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := e.transitionTx(ctx, tx, d, domain.DeployPaused, stepUnstarted, msg); err != nil {
			return err
		}
		if old == nil {
			return nil
		}
		return e.retire(ctx, tx, old, 0, "Replaced by "+d.ID+" (paused)")
	})
	if err != nil {
		return false, err
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(msg))
	e.routes.request()
	return true, nil
}

// PauseResource pauses a resource's running (or sleeping) deployment: its
// routes go to the Paused page first, then its replicas stop. onTx runs in
// the transaction of the state change (the API's audit entry).
func (e *Engine) PauseResource(ctx context.Context, envID, resID, by string, onTx func(store.Tx, *domain.Deployment) error) (*domain.Deployment, error) {
	return e.pause(ctx, envID, resID, by, false, onTx)
}

// force: a virtual machine that ignores being asked to shut down is cut off.
func (e *Engine) pause(ctx context.Context, envID, resID, by string, force bool, onTx func(store.Tx, *domain.Deployment) error) (*domain.Deployment, error) {
	if err := e.releaseStop(ctx, envID, resID, "the service was paused by "+firstOf(by, "someone")); err != nil { // the old version pauses, the new one stops
		return nil, err
	}
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping}}, store.Page{Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		if p, _ := e.pausedOf(ctx, envID, resID, ""); p != nil {
			return nil, fmt.Errorf("%w: it is paused already; resume it to start it again", store.ErrConflict)
		}
		if old, _ := e.OldRun(ctx, envID, resID); old { // hold.go
			return nil, fmt.Errorf("%w: nothing of it serves, and older versions only go on for their workflow runs. Pause those: kild workflows pause --all --service %s", store.ErrConflict, resID)
		}
		return nil, fmt.Errorf("%w: it has no running deployment to pause; deploy it first", store.ErrConflict)
	}
	d := list.Items[0]
	unlock, err := e.lockCut(ctx, d, force) // one pause, sleep or wake of a deployment at a time; a wake ends for it
	if err != nil {
		return nil, err
	}
	defer unlock()
	if d, err = e.st.GetDeployment(ctx, d.ID); err != nil {
		return nil, err
	}
	if force && d.State == domain.DeployPaused { // its power is cut, and whoever watches it noted that first (superviseVM)
		if onTx != nil {
			err = e.st.Tx(ctx, func(tx store.Tx) error { return onTx(tx, d) })
		}
		return d, err
	}
	if d.State != domain.DeployActive && d.State != domain.DeploySleeping {
		return nil, fmt.Errorf("%w: its deployment is %s now; try again", store.ErrConflict, d.State)
	}
	snap := ReadSnapshot(d)
	up, err := e.updateOf(ctx, envID, resID) // some nodes have the new version already
	if err != nil {
		return nil, err
	}
	msg := "Paused by " + firstOf(by, "someone")
	if isVM(&snap) { // first, since it may refuse: then nothing has changed (vm_seam.go)
		msg = "Stopped by " + firstOf(by, "someone")
		if err := e.stopVM(ctx, d, &snap, force); err != nil {
			return nil, err
		}
	}
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		err := e.travelling(ctx, tx, envID, resID) // travel_seam.go
		if err != nil {
			return err
		}
		// stepPreDeployed: it ran, so resuming doesn't run its pre-deploy command again.
		if d, err = e.transitionTx(ctx, tx, d, domain.DeployPaused, stepPreDeployed, msg); err != nil {
			return err
		}
		if onTx != nil {
			return onTx(tx, d)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !isVM(&snap) {
		msg += ": it stops serving until it is resumed"
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(msg))
	if up != nil {
		e.turn(up.ID) // its replicas stop too, and it is the paused one then (holdIfPaused)
	}
	if err := e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-")); err != nil {
		e.log.Warn("routes before pausing (the route loop retries)", "deployment", d.ID, "err", err)
	}
	if !sleep(ctx, setSettle.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))) {
		return nil, ctx.Err()
	}
	e.rememberNodes(ctx, d)
	if err := e.stopWorkloads(context.WithoutCancel(ctx), d, &snap, nil); err != nil {
		return nil, fmt.Errorf("paused, but stopping its replicas failed (the next try stops them): %w", err)
	}
	if err := e.restOld(context.WithoutCancel(ctx), envID, resID); err != nil { // no new step begins in them, so they end by themselves too
		e.log.Warn("an old version of a paused service goes on until it has nothing to do", "resource", resID, "err", err)
	}
	if !isVM(&snap) {
		e.logs(d.ResourceID, d.ID, "system", "Stopped. Resume it to start this deployment again; new deploys stay paused until then")
	}
	if up != nil {
		if now := e.awaitTurned(ctx, up); now != nil && now.State == domain.DeployPaused {
			return now, nil
		}
	}
	return d, nil
}

// ResumeResource starts a resource's paused deployment again (its replicas,
// health check and routes, as a deploy does) and waits up to
// deploy.pause.resume_timeout for it to serve. onTx runs in a transaction
// before the start (the API's audit entry).
func (e *Engine) ResumeResource(ctx context.Context, envID, resID string, onTx func(store.Tx, *domain.Deployment) error) (*domain.Deployment, error) {
	d, err := e.pausedOf(ctx, envID, resID, "")
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, fmt.Errorf("%w: it is not paused", store.ErrConflict)
	}
	if err := e.st.Tx(ctx, func(tx store.Tx) error {
		if err := e.travelling(ctx, tx, envID, resID); err != nil || onTx == nil { // travel_seam.go
			return err
		}
		return onTx(tx, d)
	}); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { // the start goes on when the caller stops waiting
		done <- e.resume(store.WithActor(context.WithoutCancel(ctx), "system"), d.ID)
	}()
	wait, cancel := context.WithTimeout(ctx, setResumeTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
	case <-wait.Done():
		return nil, fmt.Errorf("%w: still starting after %s; its deploy logs show the progress", ErrStillStarting, setResumeTimeout.Get(e.cfg, config.Instance))
	}
	return e.st.GetDeployment(ctx, d.ID)
}

// ErrStillStarting: Resume stopped waiting; the start goes on.
var ErrStillStarting = errors.New("resuming")

// ErrStartFailed: the resumed deployment did not start (it is failed or crashed now, with the reason).
var ErrStartFailed = errors.New("could not start it")

// resume runs the paused deployment's start (deploy: pre-deploy command if
// it never ran, replicas, health, cutover; or its function runner or cron
// schedule). A start that fails ends the deployment as a deploy would.
func (e *Engine) resume(ctx context.Context, depID string) error {
	l := e.sleep.lock(depID)
	l.Lock()
	defer l.Unlock()
	d, err := e.st.GetDeployment(ctx, depID)
	if err != nil {
		return err
	}
	if d.State == domain.DeployActive {
		return nil // resumed by another call
	}
	if d.State != domain.DeployPaused {
		return fmt.Errorf("%w: its deployment is %s now", store.ErrConflict, d.State)
	}
	snap := ReadSnapshot(d)
	err = e.st.Tx(ctx, func(tx store.Tx) error { // every open tab shows it is starting
		if err := e.travelling(ctx, tx, d.EnvironmentID, d.ResourceID); err != nil { // a run that started since
			return err
		}
		cur := *d
		cur.Message = msgResuming
		if err := tx.UpdateDeploymentProgress(ctx, &cur); err != nil {
			return err
		}
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", &cur)
		if err != nil {
			return err
		}
		*d = cur
		return tx.Emit(evs...)
	})
	if err != nil {
		return err
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(msgResuming))
	if err := e.deploy(ctx, d, &snap); err != nil {
		return err
	}
	if d, err = e.st.GetDeployment(ctx, depID); err != nil {
		return err
	}
	if d.State != domain.DeployActive {
		return fmt.Errorf("%w: %s", ErrStartFailed, firstOf(d.Message, string(d.State)))
	}
	return nil
}
