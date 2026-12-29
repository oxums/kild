package functions

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// Run reconciles until ctx ends: at start, after every deployment change
// (Kick) and every functions.reconcile.interval.
func (s *Service) Run(ctx context.Context) {
	defer s.FlushRecords(context.Background()) // last: answers still going out queue theirs
	defer s.late.Wait()
	defer s.stopBuilds()
	defer s.closeDoor() // functions that still answer may use it
	defer s.stopConsumers()
	defer s.closeGateway()
	t := time.NewTimer(0)
	defer t.Stop()
	var pruned time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kick:
		}
		if err := s.Reconcile(ctx); err != nil && ctx.Err() == nil {
			s.Log.Warn("functions reconcile", "err", err)
		}
		if time.Since(pruned) > time.Hour {
			pruned = time.Now()
			if _, err := s.Store.PruneRecords(ctx, RecordKind, time.Now().Add(-SetRetention.Get(s.Config, config.Instance))); err != nil {
				s.Log.Warn("prune function invocations", "err", err)
			}
		}
		t.Reset(min(SetReconcile.Get(s.Config, config.Instance), s.tokenPause()))
	}
}

var live = []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying,
	domain.DeployDraining} // only those that run for their workflow runs

// Reconcile makes runners, schedules and queue consumers follow what is
// deployed: every serving function deployment's schedules are booked and
// its queues consumed; an isolate runner that lost a serving function gets
// it back, and one that keeps a function nothing deploys any more drops it.
func (s *Service) Reconcile(ctx context.Context) error {
	type fn struct {
		d    *domain.Deployment
		snap deploy.Snapshot
	}
	listed := time.Now()
	serving := map[string]fn{} // env/res → newest active or sleeping
	var old []fn               // versions that were replaced and run for their workflow runs (runnerID)
	pending := map[string]bool{}
	moving := map[string]bool{}   // functions whose newer version may be on its runner already
	var devs []*domain.Deployment // process-tier development copies (devproc.go)
	for after := ""; ; {
		page, err := s.Store.ListDeployments(ctx, store.DeploymentFilter{States: live}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, d := range page.Items {
			snap := deploy.ReadSnapshot(d)
			if snap.Resource == nil || snap.Resource.Kind != domain.KindFunction {
				continue
			}
			if d.State == domain.DeployDraining {
				switch {
				case !deploy.Awake(d) || Of(snap.Resource).Tier != TierIsolate:
				case s.Engine.Waking(d.ID):
					pending[runnerID(d)] = true
				default:
					old = append(old, fn{d, snap})
				}
				continue
			}
			if isDevCopy(d.ResourceID, snap.Title) { // no schedules, no queue consumers: they would take the real function's work
				devs = append(devs, d)
				continue
			}
			pending[d.ResourceID] = true
			k := d.EnvironmentID + "/" + d.ResourceID
			if d.State != domain.DeployActive && d.State != domain.DeploySleeping {
				// Not the states before it: a deployment can wait for approval for days,
				// and the version that serves must follow a stricter policy meanwhile.
				moving[d.ResourceID] = moving[d.ResourceID] || d.State == domain.DeployDeploying
			} else if _, seen := serving[k]; !seen {
				serving[k] = fn{d, snap} // newest first
			}
		}
		if after = page.Next; after == "" {
			break
		}
	}
	s.reapDev(ctx, devs)
	consumers := map[string]consumerSpec{}
	onRunner := map[string]map[string]fn{} // runner → function → serving deployment
	for _, f := range serving {
		sp := Of(f.snap.Resource)
		for _, sc := range sp.Schedules {
			if err := s.book(ctx, f.snap.ProjectID, f.d.EnvironmentID, f.d.ResourceID, sc, time.Now()); err != nil {
				s.Log.Warn("book a schedule", "function", f.d.ResourceID, "cron", sc.Cron, "err", err)
			}
		}
		for _, c := range sp.Queues {
			cs := consumerSpec{Env: f.d.EnvironmentID, Res: f.d.ResourceID, Project: f.snap.ProjectID, Consumer: c}
			consumers[cs.key()] = cs
		}
		if sp.Tier == TierIsolate { // also a sleeping one: calls reach it without waking it
			if runner, err := s.Runner(ctx, nil, nil, f.snap.Resource); err == nil {
				if onRunner[runner] == nil {
					onRunner[runner] = map[string]fn{}
				}
				onRunner[runner][f.d.ResourceID] = f
			}
		}
	}
	for _, f := range old {
		if runner, err := s.Runner(ctx, nil, nil, f.snap.Resource); err == nil {
			if onRunner[runner] == nil {
				onRunner[runner] = map[string]fn{}
			}
			onRunner[runner][runnerID(f.d)] = f
		}
	}
	s.syncConsumers(context.WithoutCancel(ctx), consumers)
	runners, err := s.Runners(ctx)
	if err != nil {
		return err
	}
	for _, ri := range runners {
		if !ri.Enabled {
			continue
		}
		c, err := s.Client(ri.ID)
		if err != nil {
			continue // stopped: nothing to sync until it runs
		}
		caps, err := s.Capabilities(ctx, ri.ID)
		if err != nil || caps.GetTier() != functionv1.Tier_TIER_ISOLATE {
			continue
		}
		list, err := c.List(ctx, connect.NewRequest(&functionv1.ListRequest{}))
		if err != nil {
			continue
		}
		has := map[string]*functionv1.Deployment{}
		for _, dep := range list.Msg.Deployments {
			if d := dep.NativeDigest; d != "" && !slices.Contains(s.trusted(), d) {
				if _, err := c.Remove(ctx, connect.NewRequest(&functionv1.RemoveRequest{FunctionId: dep.FunctionId})); err != nil {
					s.Log.Error("a function runs a precompiled component that no admin trusts any more and could not be stopped; trying again at the next reconcile", "runner", ri.ID, "function", dep.FunctionId, "err", err)
				} else {
					s.Logs(unversioned(dep.FunctionId), dep.Version, "system", "Stopped: its precompiled component "+d+" is no longer in "+SetPrecompiled.Key+". Upload the .wasm file it was compiled from, or have an admin add the digest again")
				}
				continue // if it is to run, it is put back below, and the runner says why not
			}
			has[dep.FunctionId] = dep
			s.setExports(dep.FunctionId, dep.Exports)
			if _, want := onRunner[ri.ID][dep.FunctionId]; !want && !pending[dep.FunctionId] && !s.keepDev(dep.FunctionId) && !s.keptOn(ctx, dep) { // keepDev: dev.go
				if caps.EgressPolicy {
					if ok, err := s.leave(ctx, ri.ID, dep.FunctionId, listed); err != nil {
						s.Log.Warn("give back a removed function's egress tunnel; trying again at the next reconcile", "runner", ri.ID, "function", dep.FunctionId, "err", err)
						continue
					} else if !ok {
						continue
					}
				}
				if _, err := c.Remove(ctx, connect.NewRequest(&functionv1.RemoveRequest{FunctionId: dep.FunctionId})); err != nil {
					s.Log.Warn("remove a function nothing deploys", "runner", ri.ID, "function", dep.FunctionId, "err", err)
				}
			}
		}
		tokens := map[string]tokenFor{}
		for fid, f := range onRunner[ri.ID] {
			tokens[fid] = tokenFor{fid, f.d.EnvironmentID, f.snap.ProjectID}
		}
		s.renewTokens(ctx, ri.ID, caps, has, tokens)
		// Only a missing function is put back: a different version is a deployment in flight.
		for fid, f := range onRunner[ri.ID] {
			if caps.EgressPolicy {
				if moving[fid] {
					continue // its deploy decides
				}
				if err := s.followEgress(ctx, ri.ID, caps, f.d, &f.snap, has[fid], listed); err != nil {
					s.Log.Warn("a function's egress policy or tunnel is not current; trying again at the next reconcile", "runner", ri.ID, "function", fid, "err", err)
				}
			} else if has[fid] == nil {
				if err := s.Redeploy(ctx, f.d); err != nil {
					s.Log.Warn("put a function back on its runner", "runner", ri.ID, "function", fid, "err", err)
				}
			}
		}
	}
	return nil
}
