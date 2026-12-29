package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Time travel (D379, core/timetravel). While an environment goes back in place
// nobody else may make a deployment in it, and what was paused at the moment it
// goes back to is built and stays paused. Set by core/api.
type travelSeam struct {
	refuse func(ctx context.Context, st store.Ops, envID, resID string) error
	before func(ctx context.Context, d *domain.Deployment) error
	old    func(ctx context.Context, st store.Ops, d *domain.Deployment) error
}

// SetTravel installs the hooks. Call before jobs start. refuse is asked in the
// transaction of every new deployment, whoever makes it (a person, a push, an
// update, a machine that empties), and before a restart, a pause, a resume and
// a volume's move. before runs right before a deployment starts; an error of it
// is a line in the deploy logs, and the deployment goes on. old says why nobody
// may roll back to a deployment: its data is out of use.
func (e *Engine) SetTravel(refuse func(ctx context.Context, st store.Ops, envID, resID string) error, before func(ctx context.Context, d *domain.Deployment) error,
	old func(ctx context.Context, st store.Ops, d *domain.Deployment) error) {
	e.travel = travelSeam{refuse, before, old}
}

type travelKey struct{}

// WithTravel marks what a run does itself, so that nothing refuses it. hold: its
// deployments are built and stay paused until somebody resumes them.
func WithTravel(ctx context.Context, hold bool) context.Context {
	return context.WithValue(ctx, travelKey{}, hold)
}

// Travels reports whether ctx is a run's (WithTravel).
func Travels(ctx context.Context) bool { return ctx.Value(travelKey{}) != nil }

// mayCreate is asked before every new deployment (insert).
func (e *Engine) mayCreate(ctx context.Context, tx store.Tx, envID, resID string, snap *Snapshot) error {
	snap.Hold, _ = ctx.Value(travelKey{}).(bool) // a rollback comes with that of the old one
	return e.travelling(ctx, tx, envID, resID)
}

// travelling refuses what a run keeps everybody but itself from.
func (e *Engine) travelling(ctx context.Context, st store.Ops, envID, resID string) error {
	if e.travel.refuse == nil || Travels(ctx) {
		return nil
	}
	return e.travel.refuse(ctx, st, envID, resID)
}

// oldData refuses a rollback to data that is out of use since a run.
func (e *Engine) oldData(ctx context.Context, st store.Ops, d *domain.Deployment) error {
	if e.travel.old == nil || Travels(ctx) {
		return nil
	}
	return e.travel.old(ctx, st, d)
}

// beforeStart lets an environment that wants it keep its data as it is right
// before a new deployment changes it (timetravel.before_deploy).
func (e *Engine) beforeStart(ctx context.Context, d *domain.Deployment, snap *Snapshot) {
	if e.travel.before == nil || d.State != domain.DeployDeploying || staticSite(snap) || isVM(snap) {
		return
	}
	if err := e.travel.before(ctx, d); err != nil && ctx.Err() == nil {
		e.logs(d.ResourceID, d.ID, "system", logmark.Color("yellow", "Time travel: "+err.Error()))
	}
}

// ErrSilent: a machine does not answer, and may still run a replica.
var ErrSilent = errors.New("its machine does not answer")

// StopPaused stops the replicas a paused deployment still has: a pause changes
// the state first, and can end with a container that did not stop. The same for
// an old version that is kept for its workflow runs (Kept), which rests then. An
// error is store.ErrConflict when it is neither any more, and ErrSilent when all
// is stopped but what is on a machine that does not answer.
func (e *Engine) StopPaused(ctx context.Context, d *domain.Deployment) error {
	unlock, err := e.lockAwake(ctx, d.ID) // somebody may be resuming it this very moment
	if err != nil {
		return err
	}
	defer unlock()
	if d, err = e.st.GetDeployment(ctx, d.ID); err != nil {
		return err
	}
	if d.State != domain.DeployPaused && !Kept(d) {
		return fmt.Errorf("%w: its deployment is %s now", store.ErrConflict, d.State)
	}
	e.markRestarting(resting(d.ID), 1) // Ended
	defer e.markRestarting(resting(d.ID), -1)
	snap := ReadSnapshot(d)
	e.rememberNodes(ctx, d)
	silent := ""
	if err := e.stopWorkloads(ctx, d, &snap, func(w *containerv1.Workload) bool {
		if Silent(w) {
			silent = replicaName(w) + " may still run there (" + w.Message + ")"
		}
		return false
	}); err != nil {
		return err
	}
	if Awake(d) {
		if err := e.rest(ctx, d, &snap, "Stopped: the environment goes back in time"); err != nil {
			return err
		}
	}
	if silent != "" {
		return fmt.Errorf("%w: %s", ErrSilent, silent)
	}
	return nil
}

// Underway is what has to end before an environment can be stopped: a
// deployment on its way, a release, a restart, a volume that moves, a machine
// that does not answer. An old version that is kept for its workflow runs, or
// ends because none needs it any more, is not in the way: it can stay for months,
// has no volume, and rests as soon as its service does. resID "": nothing. skip
// leaves a resource out.
func (e *Engine) Underway(ctx context.Context, st store.Ops, envID string, skip func(resID string) bool) (resID, why, fix string, err error) {
	const soon = "Wait a moment, then try again."
	runs := map[string]string{} // deployment → resource
	for p := (store.Page{Limit: 1000}); ; {
		l, err := st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, Unfinished: true}, p)
		if err != nil {
			return "", "", "", err
		}
		for _, d := range l.Items {
			if skip(d.ResourceID) {
				continue
			}
			switch d.State {
			case domain.DeployActive, domain.DeploySleeping, domain.DeployPaused:
				if e.Restarting(d.ResourceID) || d.State == domain.DeployPaused && d.Message == msgResuming {
					return d.ResourceID, "It is starting again.", soon, nil
				}
				runs[d.ID] = d.ResourceID
			case domain.DeployDraining:
				if d.Step == stepFinishing {
					return d.ResourceID, "A workflow step still runs in its last version.", "Wait until it has ended (at most " + shortDur(setHoldFinish.Get(e.cfg, e.chain(ReadSnapshot(d).ProjectID, envID))) +
						", deploy.hold.finish_timeout), or cancel its run, then try again. Its runs: kild workflows runs --deployment " + d.ID, nil
				}
				if !Kept(d) && d.Step != stepEnding {
					return d.ResourceID, "Its last version still stops.", soon, nil
				}
				if d.Step != stepHeld { // something of it may run
					runs[d.ID] = d.ResourceID
				}
			default:
				return d.ResourceID, "Its deployment " + d.ID + " is " + string(d.State) + ".", "Wait until it is done, or cancel it in its Deployments.", nil
			}
		}
		if p.After = l.Next; p.After == "" {
			break
		}
	}
	if e.fleet.On() {
		rows := slices.DeleteFunc(e.fleet.Book.All(), func(r store.Placement) bool { return runs[r.DeploymentID] == "" })
		health := e.fleet.Health(machinesOf(rows))
		for _, r := range rows {
			if h := health[r.Node]; h.Gone {
				return runs[r.DeploymentID], e.nodeTitle(r.Node) + " " + goneSince(h) + ", and it may still run there.", "Bring that machine back, or remove it under Settings, Machines.", nil
			}
		}
	}
	recs, err := st.ListRecords(ctx, store.RecordFilter{Kind: KindRollout, Scope: scopeLive, ScopeIDs: []string{envID}}, store.Page{Limit: 1000})
	if err != nil {
		return "", "", "", err
	}
	for _, rec := range recs.Items {
		var r Rollout
		if err := json.Unmarshal(rec.Data, &r); err != nil {
			return "", "", "", err
		}
		if !r.Terminal() && !skip(r.ResourceID) {
			return r.ResourceID, "A new version of it is being released step by step.", "Wait until that is done, or end the release in its Deployments.", nil
		}
	}
	ms, err := moves(ctx, st, envID, true, 1000)
	if err != nil {
		return "", "", "", err
	}
	for _, m := range ms {
		if res := firstOf(m.ServiceID, m.VolumeID); !skip(res) {
			return res, "Its data is being moved to " + m.ToName + ".", "Wait until the move is done, or cancel it.", nil
		}
	}
	return "", "", "", nil
}

// PlaceWith is where a service with these bindings keeps its volumes.
func (e *Engine) PlaceWith(ctx context.Context, bindings map[string]string) (VolumePlace, error) {
	kinds, err := e.volumeKinds(ctx, &Snapshot{Bindings: bindings}, bindings[KindContainer])
	if err != nil {
		return VolumePlace{}, err
	}
	return PlaceOf(bindings[KindContainer], bindings[KindVolume], kinds), nil
}

// Named: the backend's own volumes, which no driver knows.
func (p VolumePlace) Named() bool { return p.How == namedVolumes }

// Claims: Kubernetes volume claims, which belong to the environment's namespace.
func (p VolumePlace) Claims() bool { return p.How == volumeClaims }
