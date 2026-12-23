package deploy

// The deploy gate seam (docs/26-p2b-build.md "Seams"): one question, "may
// this deployment start now?", asked by every deploy path at the same place,
// the Queued step, before anything is built. core/gates answers it
// (approvals, freeze and deploy windows, service dependencies); nothing else
// re-implements a gate. A deployment that may not start yet sits in Waiting
// with the reason as its message, the same state GitHub Actions uses for a
// job held by an environment's protection rules, and is resumed by a gate
// job: at a known time (a window opens) or when something changes (an
// approval, a dependency becoming healthy).

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
)

// What started a deployment (Snapshot.Trigger, Request.Trigger).
const (
	TriggerManual    = "manual"    // deploy or redeploy in the dashboard, CLI or API; applying changes with deploy on
	TriggerPush      = "push"      // a git push (core/build)
	TriggerUpdate    = "update"    // automatic updates (core/autoupdate)
	TriggerIaC       = "iac"       // an IaC file applied (kild apply)
	TriggerAssistant = "assistant" // an assistant changeset
	TriggerSchedule  = "schedule"  // a scheduled changeset (core/gates)
	TriggerRollback  = "rollback"  // a rollback to an earlier deployment
	TriggerRotation  = "rotation"  // a secret rotation redeploying its dependents (core/rotation, D205)
	TriggerPlacement = "placement" // the same version on other machines: a drained node, a rebalance (D356)
)

// Triggers lists every trigger, for settings and validation.
var Triggers = []string{TriggerManual, TriggerPush, TriggerUpdate, TriggerIaC, TriggerAssistant, TriggerSchedule, TriggerRollback, TriggerRotation, TriggerPlacement}

// GateVerdict answers "may this deployment start now?".
type GateVerdict struct {
	Wait   bool      // not yet: the deployment waits (Waiting) with Reason as its message
	Reason string    // what it waits for, in one sentence people can act on
	Until  time.Time // when known, the gate is checked again then (a window opens)
	Fail   string    // set: the deployment fails with this explanation instead
	// FailedDeps, with Fail: the dependencies (resource ids) whose failure
	// stopped it. It fails at StepDependency and is redeployed once one of
	// them is active again (SetRedeployDependents, D80).
	FailedDeps []string
}

// StepDependency is the step a deployment fails at when a service it depends
// on failed and nothing of it runs (core/gates).
const StepDependency = "dependency"

// JobDependents redeploys the dependents a deployment's failure had stopped,
// once it is active (args: the active deployment).
const JobDependents = "deploy.dependents"

var SetRedeployDependents = config.NewBool("gates.dependencies.redeploy", true, scoped, config.GroupOf("Deploy gates"),
	config.Desc("Redeploy dependents when a dependency recovers", "A service that failed because a service it depends on failed is redeployed by itself once that service runs again. "+
		"Off: redeploy it yourself."))

// GateFunc decides; an error retries the deployment's job with backoff.
type GateFunc func(ctx context.Context, d *domain.Deployment, snap *Snapshot) (GateVerdict, error)

// SetGate installs the gate. Call before jobs start.
func (e *Engine) SetGate(f GateFunc) { e.gate = f }

const stepGate = "gate"

// checkGate asks the gate; wait reports that the deployment must not go on now.
func (e *Engine) checkGate(ctx context.Context, d *domain.Deployment, snap *Snapshot) (wait bool, err error) {
	var v GateVerdict
	if e.gate != nil {
		if v, err = e.gate(ctx, d, snap); err != nil {
			return true, err
		}
	}
	if v.Fail == "" && !v.Wait { // a release still running: release.on_new_deploy (release_drive.go)
		if v, err = e.releaseOnNewDeploy(ctx, d, snap); err != nil {
			return true, err
		}
	}
	if v.Fail != "" {
		step := d.Step
		if len(v.FailedDeps) > 0 {
			step = StepDependency
		}
		e.logs(d.ResourceID, d.ID, "stderr", v.Fail)
		_, err := e.transition(ctx, d, domain.DeployFailed, step, v.Fail)
		return true, err
	}
	if !v.Wait {
		return false, nil
	}
	first := d.State != domain.DeployWaiting
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		switch {
		case first:
			if _, err := e.transitionTx(ctx, tx, d, domain.DeployWaiting, stepGate, v.Reason); err != nil {
				return err
			}
		case d.Message != v.Reason:
			cur := *d
			cur.Message = v.Reason
			if err := tx.UpdateDeploymentProgress(ctx, &cur); err != nil {
				return err
			}
			evs, err := e.eventsFor(ctx, tx, "deployment.updated", &cur)
			if err != nil {
				return err
			}
			if err := tx.Emit(evs...); err != nil {
				return err
			}
		}
		if v.Until.IsZero() {
			return nil
		}
		_, err := jobs.Enqueue(ctx, tx, e.cfg, JobRun, jobArgs{DeploymentID: d.ID, Resume: true},
			jobs.UniqueKey("gate:"+d.ID+":"+strconv.FormatInt(v.Until.Unix(), 10)), jobs.At(v.Until))
		return err
	})
	if errors.Is(err, store.ErrConflict) {
		return true, nil // it moved meanwhile (cancelled, superseded): nothing to wait for here
	}
	if err == nil && (first || d.Message != v.Reason) {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(v.Reason)) // a step: its stopwatch shows how long each wait lasted
	}
	return true, err
}

// Resume asks for a waiting deployment's gate to be checked again now
// (inside ops: a Tx to commit it with a change). Duplicate calls coalesce.
func (e *Engine) Resume(ctx context.Context, ops store.Ops, depID string) error {
	_, err := jobs.Enqueue(ctx, ops, e.cfg, JobRun, jobArgs{DeploymentID: depID, Resume: true}, jobs.UniqueKey("resume:"+depID))
	return err
}

// CancelWaiting cancels a deployment that has not gone live with msg as the
// reason (a rejected or expired approval).
func (e *Engine) CancelWaiting(ctx context.Context, d *domain.Deployment, msg string) error {
	if _, err := e.transition(ctx, d, domain.DeployCancelled, d.Step, msg); err != nil {
		return err
	}
	e.cancelLocal(d.ID, errCancelled)
	e.logs(d.ResourceID, d.ID, "system", msg)
	return nil
}

type triggerKey struct{}

// WithTrigger marks deployments created under ctx with a trigger, for paths
// that create them through shared helpers (IaC apply, scheduled changesets).
// Request.Trigger, when set, wins.
func WithTrigger(ctx context.Context, trigger string) context.Context {
	return context.WithValue(ctx, triggerKey{}, trigger)
}

// triggerOf is the deployment trigger of a request.
func triggerOf(ctx context.Context, req Request) string {
	if req.Trigger != "" {
		return req.Trigger
	}
	if t, _ := ctx.Value(triggerKey{}).(string); t != "" {
		return t
	}
	return TriggerManual
}

// dependentsJob redeploys, at the head revision, the services whose newest
// deployment failed at StepDependency and that depend on the now-active
// deployment's resource. Each goes through its gate again, so one still
// held by another failed dependency fails again at once, naming that one.
// A part of a high-availability group is left out: its group starts it again,
// after it has looked at its data (core/pgha, heal and meet).
func (e *Engine) dependentsJob(ctx context.Context, job *domain.Job) error {
	a, err := parseArgs(job)
	if err != nil {
		return err
	}
	ctx = store.WithActor(ctx, "system")
	d, err := e.st.GetDeployment(ctx, a.DeploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || d.State != domain.DeployActive {
		return err
	}
	env, err := e.st.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return err
	}
	if !SetRedeployDependents.Get(e.cfg, e.chain(env.ProjectID, env.ID)) {
		return nil
	}
	snap := ReadSnapshot(d)
	name := resName(&snap)
	return e.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, env.ID, 0)
		if err != nil {
			return err
		}
		latest, err := tx.LatestDeployments(ctx, env.ID)
		if err != nil {
			return err
		}
		for id, r := range head.Document.Resources {
			l := latest[id]
			if r == nil || r.InHA() || l == nil || l.State != domain.DeployFailed || l.Step != StepDependency || !dependsOn(r, d.ResourceID) {
				continue
			}
			nd, err := e.Create(ctx, tx, Request{Env: env, Doc: head.Document, Revision: head.Number, Resource: id,
				Title: name + " runs again: redeploy", Trigger: ReadSnapshot(l).Trigger})
			if err != nil {
				return err
			}
			e.logs(id, nd.ID, "system", name+" is running again, so this redeploys (gates.dependencies.redeploy)")
		}
		return nil
	})
}

func dependsOn(r *domain.Resource, resID string) bool {
	for _, dep := range r.DependsOn {
		if dep.Service == resID {
			return true
		}
	}
	return false
}
