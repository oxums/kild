package backup

import (
	"context"
	"fmt"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Busy refuses, with store.ErrConflict, while something changes the resource
// that data would be restored into. All of it ends by itself or can be stopped.
func (s *Service) Busy(ctx context.Context, envID, resID string) error {
	t, err := s.resolve(ctx, envID, resID)
	if err != nil {
		return err
	}
	return s.busy(ctx, s.st, t, s.lost(ctx, t))
}

// lost says why the data t has now can't be read any more; "": it can.
func (s *Service) lost(ctx context.Context, t *target) string {
	if s.o.Lost == nil {
		return ""
	}
	return s.o.Lost(ctx, t.env.ID, t.resID)
}

// busy is Busy inside a transaction. A restore backs up the running data and
// makes its copy for the running image, so neither may change under it.
func (s *Service) busy(ctx context.Context, ops store.Ops, t *target, lost string) error {
	users := []string{t.resID}
	if t.res.Kind == domain.KindVolume {
		users = attachedBy(t.doc, t.resID)
	}
	for _, id := range users {
		if s.o.Changing != nil {
			of := id
			if r := t.doc.Resources[id]; r.InHA() {
				of = r.HA.Of
			}
			if err := s.o.Changing(ctx, ops, t.env.ID, of); err != nil {
				return err
			}
		}
		if lost != "" { // a deployment may wait for that machine for ever, and the restore is the way out
			continue
		}
		if id == t.resID {
			id = t.member
		}
		// Not one that waits for an approval or a window: it changes nothing until it goes on, which can take days.
		ds, err := ops.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: t.env.ID, ResourceID: id,
			States: []domain.DeploymentState{domain.DeployQueued, domain.DeployBuilding, domain.DeployDeploying}}, store.Page{Limit: 1})
		if err != nil {
			return err
		}
		if len(ds.Items) > 0 {
			name := t.doc.Resources[id].Name
			return problemf("deploying", name+" is being deployed", fmt.Sprintf("Deployment %s is %s, and a restore needs to know which image and data it replaces.", ds.Items[0].ID, ds.Items[0].State),
				fmt.Sprintf("Wait until it is over, or stop it: kild service %q deployments abort. Then try again.", name), store.ErrConflict)
		}
	}
	v, ok := dataVolume(t)
	if !ok {
		return nil
	}
	m, err := deploy.LiveMove(ctx, ops, t.env.ID, v.Volume)
	if err != nil || m == nil {
		return err
	}
	name := v.Volume
	if r := t.doc.Resources[v.Volume]; r != nil {
		name = r.Name
	}
	return problemf("volume_moving", "Volume "+name+" moves to another machine", fmt.Sprintf("It is on its way from %s to %s, and a restore makes its copy where the volume is.", m.FromName, m.ToName),
		fmt.Sprintf("Wait until it is there, or cancel the move: kild volumes move %q --cancel. Then try again.", name), store.ErrConflict)
}
