package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

func chainOf(e *domain.Environment, wsID string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if wsID != "" {
		c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: wsID})
	}
	c = append(c, config.Ref{Scope: config.ScopeProject, ID: e.ProjectID})
	return append(c, config.Ref{Scope: config.ScopeEnvironment, ID: e.ID})
}

func triggerOf(snap *deploy.Snapshot) string {
	if snap.Trigger == "" {
		return deploy.TriggerManual // deployments created before gates existed
	}
	return snap.Trigger
}

// MayStart asks the windows, before anything is created, whether work started
// by trigger may begin in envID now: automatic updates ask it before they take
// a backup, environment life before it sleeps, wakes or tears down. It is the
// window half of Check (approvals still apply to the deployment itself, which
// waits and asks for them). Blocked: a 423 problem with the reason and when to
// try again.
func (g *Gates) MayStart(ctx context.Context, envID, trigger string) error {
	if g == nil {
		return nil // servers built without routes (unit tests)
	}
	e, err := g.o.Store.GetEnvironment(ctx, envID)
	if err != nil {
		return err
	}
	proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	pol, err := g.policies(ctx, g.o.Store, e, proj.WorkspaceID)
	if err != nil {
		return err
	}
	st := Evaluate(pol.Windows, trigger, time.Now())
	if !st.Blocked {
		return nil
	}
	return problem(http.StatusLocked, "deploys_held", "Held by a deploy window",
		st.Reason+". It is retried then; to go now, edit the environment's Deploy gates or exempt \""+trigger+"\" from the window.")
}

// Check is the deploy gate (deploy.GateFunc): approvals, then windows, then
// dependencies. Every reason that holds is shown, so people see the whole
// picture at once ("waits for approval; the freeze … holds deploys until …").
// A break-glass override skips approvals and windows, never dependencies; one
// that Let wrote skips those too.
func (g *Gates) Check(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot) (deploy.GateVerdict, error) {
	e, err := g.o.Store.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return deploy.GateVerdict{}, err
	}
	proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
	if err != nil {
		return deploy.GateVerdict{}, err
	}
	pol, err := g.policies(ctx, g.o.Store, e, proj.WorkspaceID)
	if err != nil {
		return deploy.GateVerdict{}, err
	}
	trigger := triggerOf(snap)
	var reasons []string
	var until time.Time
	depends := snap.Resource != nil && len(snap.Resource.DependsOn) > 0
	if pol.Approval.Needs(trigger) || len(pol.Windows) > 0 || depends {
		if rec, err := g.o.Store.GetRecord(ctx, KindOverride, d.ID); err == nil {
			pol.Approval, pol.Windows = nil, nil // break glass: audited when it was given
			var o Override
			_ = json.Unmarshal(rec.Data, &o)
			depends = depends && !o.Dependencies
		} else if !errors.Is(err, store.ErrNotFound) {
			return deploy.GateVerdict{}, err
		}
	}
	if a := pol.Approval; a.Needs(trigger) {
		destructive := true
		if a.DestructiveOnly {
			if destructive, err = g.destructive(ctx, d); err != nil {
				return deploy.GateVerdict{}, err
			}
		}
		if destructive {
			r, fail, err := g.approvalFor(ctx, d, snap, e, proj, a)
			if err != nil {
				return deploy.GateVerdict{}, err
			}
			if fail != "" {
				return deploy.GateVerdict{Fail: fail}, nil
			}
			if r != nil {
				reasons = append(reasons, fmt.Sprintf("Waiting for approval (%d of %d so far): approve it in Change requests, with `kild approve %s`, or on GitHub",
					len(r.Approvals), max(r.Required, 1), r.ID))
				if r.Source != "" && SetGitHubApprovals.Get(g.o.Config, chainOf(e, proj.WorkspaceID)) {
					// Cached (gates.github.access_recheck): at most one forge read per interval.
					if acc, _ := g.Access(ctx, r.Source, false); acc != nil && acc.Help != "" {
						reasons = append(reasons, strings.TrimSuffix(acc.Help, "."))
					}
				}
			}
		}
	}
	if ws := Evaluate(pol.Windows, trigger, time.Now()); ws.Blocked {
		reasons, until = append(reasons, ws.Reason), ws.Until
	}
	if depends {
		wait, fail, err := g.dependencies(ctx, d, snap, e, proj)
		if err != nil {
			return deploy.GateVerdict{}, err
		}
		if fail.msg != "" {
			return deploy.GateVerdict{Fail: fail.msg, FailedDeps: fail.deps}, nil
		}
		if wait != "" {
			reasons = append(reasons, wait)
		}
	}
	if v, err := g.scanVerdict(ctx, d, snap); err != nil || v.Fail != "" { // the image scan (scan.go)
		return v, err
	} else if v.Wait {
		reasons = append(reasons, v.Reason)
	}
	if len(reasons) == 0 {
		return deploy.GateVerdict{}, nil
	}
	return deploy.GateVerdict{Wait: true, Reason: strings.Join(reasons, ". ") + ".", Until: until}, nil
}

// destructive reports whether d's revision deleted resources (two reads).
func (g *Gates) destructive(ctx context.Context, d *domain.Deployment) (bool, error) {
	if d.Revision <= 1 {
		return false, nil
	}
	cur, err := g.o.Store.GetRevision(ctx, d.EnvironmentID, d.Revision)
	if err != nil {
		return false, err
	}
	prev, err := g.o.Store.GetRevision(ctx, d.EnvironmentID, d.Revision-1)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, rd := range domain.Diff(prev.Document, cur.Document).Resources {
		if rd.Change == domain.ResourceRemoved {
			return true, nil
		}
	}
	return false, nil
}

// depFail ends a deployment held by its dependencies: msg is the reason;
// deps, when set, are the failed dependencies (resource ids) that stopped it,
// so it is redeployed once they run again (deploy.SetRedeployDependents).
type depFail struct {
	msg  string
	deps []string
}

// dependencies checks d's dependsOn against the environment's newest
// deployments (two queries). wait is why it must wait; fail ends it: at once
// when a dependency failed and nothing of it runs (gates.dependencies.on_failure
// fail, D80), else once gates.dependencies.timeout passes.
func (g *Gates) dependencies(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, e *domain.Environment, proj *domain.Project) (wait string, fail depFail, err error) {
	latest, err := g.o.Store.LatestDeployments(ctx, e.ID)
	if err != nil {
		return "", fail, err
	}
	serving, err := g.o.Store.ServingDeployments(ctx, e.ID)
	if err != nil {
		return "", fail, err
	}
	chain := chainOf(e, proj.WorkspaceID)
	failFast := SetDepsOnFailure.Get(g.o.Config, chain) == "fail"
	var waits, failedNames []string
	for _, dep := range snap.Resource.DependsOn {
		cond := dep.Condition
		if cond == "" {
			cond = domain.DependHealthy
		}
		l := latest[dep.Service]
		if l == nil {
			continue // never deployed: nothing will come to wait for
		}
		name := depName(l)
		ok, why := false, "" // why: the dependency's state, in brackets after "<name> to be healthy"
		switch deploy.StateOf(l) {
		case domain.DeployActive:
			ok = true
		case domain.DeployRemoved:
			ok, why = cond == domain.DependCompleted, "it was removed"
		case domain.DeployDeploying:
			ok, why = cond == domain.DependStarted, "starting"
		case domain.DeploySleeping:
			why = "asleep, waking it"
			if _, err := g.o.Deploy.WakeResource(ctx, e.ID, dep.Service); err != nil {
				why = fmt.Sprintf("asleep and could not be woken: %v; wake it from its panel", err)
			}
		case domain.DeployPaused:
			why = "paused: resume it to let this deploy go on"
		case domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding:
			why = string(l.State)
		default: // failed, crashed, cancelled, skipped: an older version may still run
			if s := serving[dep.Service]; s != nil && s.State == domain.DeployActive {
				ok = true
			} else if failFast {
				failedNames, fail.deps = append(failedNames, name), append(fail.deps, dep.Service)
			} else {
				why = fmt.Sprintf("%s and nothing of it runs: redeploy it or remove the dependency", l.State)
			}
		}
		if !ok && why != "" {
			waits = append(waits, fmt.Sprintf("%s to %s (%s)", name, condGoal(cond), why))
		}
	}
	if len(failedNames) > 0 {
		names := joinNames(failedNames)
		then := "this redeploys with it"
		if !deploy.SetRedeployDependents.Get(g.o.Config, chain) {
			then = "then redeploy this one"
		}
		fail.msg = fmt.Sprintf("%s failed, so this didn't start. Fix %s and redeploy it; %s. "+
			"(To keep waiting instead, set gates.dependencies.on_failure to wait.)", names, names, then)
		return "", fail, nil
	}
	if len(waits) == 0 {
		return "", fail, nil
	}
	limit := SetDepsTimeout.Get(g.o.Config, chain)
	if time.Since(d.CreatedAt) > limit {
		fail.msg = fmt.Sprintf("Waited %s for %s, which did not happen. "+
			"Fix the dependency and redeploy, remove it in the service's Settings › Depends on, or raise gates.dependencies.timeout.",
			limit.Round(time.Second), joinNames(waits))
		return "", fail, nil
	}
	return "Waiting for " + joinNames(waits), fail, nil
}

// condGoal is a dependsOn condition as the end of "waiting for mysql to …".
func condGoal(cond string) string {
	switch cond {
	case domain.DependStarted:
		return "start"
	case domain.DependCompleted:
		return "complete"
	}
	return "be healthy"
}

// joinNames is "A", "A and B", "A, B and C".
func joinNames(n []string) string {
	if len(n) < 2 {
		return strings.Join(n, "")
	}
	return strings.Join(n[:len(n)-1], ", ") + " and " + n[len(n)-1]
}

func depName(d *domain.Deployment) string {
	if s := deploy.ReadSnapshot(d); s.Resource != nil && s.Resource.Name != "" {
		return s.Resource.Name
	}
	return d.ResourceID
}
