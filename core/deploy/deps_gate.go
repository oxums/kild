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

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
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
)

// Triggers lists every trigger, for settings and validation.
var Triggers = []string{TriggerManual, TriggerPush, TriggerUpdate, TriggerIaC, TriggerAssistant, TriggerSchedule, TriggerRollback}

// GateVerdict answers "may this deployment start now?".
type GateVerdict struct {
	Wait   bool      // not yet: the deployment waits (Waiting) with Reason as its message
	Reason string    // what it waits for, in one sentence people can act on
	Until  time.Time // when known, the gate is checked again then (a window opens)
	Fail   string    // set: the deployment fails with this explanation instead
}

// GateFunc decides; an error retries the deployment's job with backoff.
type GateFunc func(ctx context.Context, d *domain.Deployment, snap *Snapshot) (GateVerdict, error)

// SetGate installs the gate. Call before jobs start.
func (e *Engine) SetGate(f GateFunc) { e.gate = f }

const stepGate = "gate"

// checkGate asks the gate; wait reports that the deployment must not go on now.
func (e *Engine) checkGate(ctx context.Context, d *domain.Deployment, snap *Snapshot) (wait bool, err error) {
	if e.gate == nil {
		return false, nil
	}
	v, err := e.gate(ctx, d, snap)
	if err != nil {
		return true, err
	}
	if v.Fail != "" {
		_, err := e.fail(ctx, d, domain.DeployFailed, v.Fail)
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
		e.logs(d.ResourceID, d.ID, "system", "Waiting: "+v.Reason)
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
