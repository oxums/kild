package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
)

// "Switch" at a public port (D438): a service goes to the server on which its port can open.
// The API writes the settings and follows it (core/api/ops_ports_switch.go). Here is whether
// it can run there.

// Elsewhere is where else a service could run.
type Elsewhere struct {
	On   []string          // the machines it runs on now, without those where an older version still ends
	No   string            // why it cannot go anywhere else at all, a sentence without its full stop
	Why  map[string]string // machine → why it cannot run there, "" where it can
	Plan *MovePlan         // its volumes have data, so it goes with them: what that means
}

// Elsewhere looks at every machine for the version of a service that serves. The machines and
// regions its settings name do not count: they are what changes. running: it serves at all.
func (e *Engine) Elsewhere(ctx context.Context, envID, resID string) (out Elsewhere, running bool, err error) {
	serving, err := e.st.ServingDeployments(ctx, envID)
	if err != nil {
		return out, false, err
	}
	d := serving[resID]
	out.On = e.RunsOn(ctx, resID, d)
	switch {
	case d == nil:
		out.No = "It does not run now"
		return out, false, nil
	case !e.fleet.Several():
		out.No = "There is no other server"
		return out, true, nil
	case !e.fleet.Book.Loaded():
		return out, true, errNotLoaded
	}
	snap := ReadSnapshot(d)
	if snap.Foreign {
		out.No = "It runs on a cluster, which decides about its machines"
		return out, true, nil
	}
	if snap.Resource.InHA() {
		out.No = "It is a part of a database's high-availability group, which decides about its machines"
		return out, true, nil
	}
	_, _, agents := ParseAgentID(snap.Bindings[KindVolume])
	for _, m := range snap.Volumes {
		l, ok := e.fleet.Book.Lease(volumeKey(envID, m.VolumeID))
		if !ok && agents { // new, or made while the server was the only machine
			var hold string
			if l, hold, err = e.findVolume(ctx, d, &snap, m); err != nil {
				hold = "Which machine has volume " + m.Name + " is not known now: " + why(err)
			}
			if hold != "" {
				out.No = sentence(hold)
				return out, true, nil
			}
		}
		if l.Node == "" {
			continue // no data yet: it is made where the service starts
		}
		p, err := e.PlanMove(ctx, envID, m.VolumeID)
		switch {
		case errors.Is(err, store.ErrInvalid), errors.Is(err, store.ErrConflict):
			_, why, _ := strings.Cut(err.Error(), ": ")
			out.No = sentence(why)
			return out, true, nil
		case err != nil: // its machine does not answer now; the port can open elsewhere all the same
			out.No = sentence("Volume " + m.Name + " cannot be looked at now: " + why(err))
			return out, true, nil
		case p.Lost:
			out.No = p.FromName + " does not answer, so its data cannot be copied from there"
		case p.CannotCopy != "":
			out.No = p.CannotCopy
		}
		out.Plan, out.Why = p, map[string]string{}
		for _, t := range p.Targets {
			if out.Why[t.Node] = t.Why; t.Node == p.From {
				out.Why[t.Node] = ""
			}
		}
		return out, true, nil
	}
	if snap.Resource.Kind != domain.KindService {
		out.No = "Where it runs cannot be set for it"
		return out, true, nil
	}
	req, nodes, err := e.compare(ctx, d, &snap, snap.Volumes, "")
	if err != nil {
		return out, true, err
	}
	req.Want, req.Replicas, req.Regions, req.Nodes, req.Yield = nil, 1, nil, nil, placement.ThisOnes // a GPU it has now is one it can have
	out.Why = map[string]string{}
	for _, n := range nodes {
		if c := placement.Decide(req.Request, []placement.Node{n}); len(c) == 1 && c[0].Node == "" && len(c[0].Why.Looked) == 1 {
			out.Why[n.ID] = c[0].Why.Looked[0].Reason
		} else {
			out.Why[n.ID] = ""
		}
	}
	return out, true, nil
}

// RunsOn are the machines a service's replicas are on, or were when it went to sleep: the server's own when nothing was
// placed, and none while all of them wait for a machine. serving nil: nothing serves, so whatever is there of it counts.
func (e *Engine) RunsOn(ctx context.Context, resID string, serving *domain.Deployment) (on []string) {
	waits := false
	if e.fleet != nil {
		for _, r := range e.fleet.Book.All() {
			if r.ResourceID != resID || serving != nil && r.DeploymentID != serving.ID || r.Replica < 0 {
				continue
			}
			if r.Node == "" {
				waits = true
			} else if !slices.Contains(on, r.Node) {
				on = append(on, r.Node)
			}
		}
	}
	if len(on) == 0 && serving != nil && serving.State == domain.DeploySleeping {
		on = e.wakesOf(ctx, wakesKey(serving)).Nodes
	}
	if len(on) == 0 && !waits {
		return []string{placement.Server}
	}
	return on
}

// MoveNow is a move by its id, as it is now.
func (e *Engine) MoveNow(ctx context.Context, id string) (*Move, error) {
	return e.readMove(ctx, e.st, id)
}
