package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Seam to core/timetravel (D379: a whole environment back to one moment). The
// data one resource had is a restore record of its own purpose: same job, same
// log, same steps. It differs in whom it serves. The run names the volume before
// anything is made, the data is read with the image and the variables of the
// deployment the run chose, and only the run ends it: nobody swaps, resumes or
// aborts it by hand.

// PurposeTravel marks the restores a run of core/timetravel makes.
const PurposeTravel = "travel"

// Travel asks for the data of one resource at a moment, in a new volume.
type Travel struct {
	ID       string     // the record's: asked again with the same one, that one goes on
	BackupID string     // a dump or an archive, or
	At       *time.Time // a moment of the continuous archive
	ChainID  string
	// Whose data: the resource of a deployment, or one volume it mounts. That
	// deployment's image, variables and volume sizes are used.
	EnvironmentID, ResourceID, DeploymentID string
	// The volume resource it becomes, and whose. None of them has to exist yet.
	IntoEnvironmentID, IntoResourceID, IntoVolumeID string
}

// StartTravel queues it. Nothing that runs is touched.
func (s *Service) StartTravel(ctx context.Context, q Travel) (*store.Restore, error) {
	if r, err := s.st.GetRestore(ctx, q.ID); !errors.Is(err, store.ErrNotFound) {
		return r, err
	}
	req := RestoreRequest{BackupID: q.BackupID, TargetTime: q.At, ChainID: q.ChainID, SourceEnvironmentID: q.EnvironmentID, SourceResourceID: q.ResourceID}
	b, err := s.restoreSource(ctx, &req)
	if err != nil {
		return nil, err
	}
	w := restoreWork{VolResID: q.IntoVolumeID, Deployment: q.DeploymentID}
	r := &store.Restore{ID: q.ID, Purpose: PurposeTravel, BackupID: b.ID, SourceEnvironmentID: q.EnvironmentID, SourceResourceID: q.ResourceID,
		TargetEnvironmentID: q.IntoEnvironmentID, TargetResourceID: q.IntoResourceID, State: store.RestorePreparing, Resumable: true, TargetTime: req.TargetTime, ChainID: req.ChainID}
	t, err := s.targetOf(ctx, r, &w)
	if err != nil {
		return nil, err
	}
	if b.Method == MethodMachine {
		return nil, problemf("machine", t.res.Name+" is a virtual machine", "A run can't bring back a machine's disk.", "Restore its backup by itself (kild backup restore "+b.ID+").", nil)
	}
	if p := compatible(b, t); p != nil {
		return nil, p
	}
	r.TargetResourceName = t.res.Name
	for _, n := range restoreSteps {
		st := store.RestoreStep{Name: n, State: store.StepPending}
		if n == stepPreBackup {
			st.State, st.Message = store.StepSkipped, "Not needed: this writes a new volume, and the one in use stays for the undo."
		}
		r.Steps = append(r.Steps, st)
	}
	r.Work, _ = json.Marshal(w)
	return r, s.st.Tx(ctx, func(tx store.Tx) error {
		if req.TargetTime != nil { // retention may have run since it was picked
			b, err := s.pitr.Still(ctx, tx, q.EnvironmentID, q.ResourceID, req.ChainID, *req.TargetTime)
			if err != nil {
				return err
			}
			r.BackupID = b.ID
		} else if cur, err := tx.GetBackup(ctx, b.ID); errors.Is(err, store.ErrNotFound) || err == nil && cur.State != store.BackupSucceeded {
			return errRemoving(b)
		} else if err != nil {
			return err
		}
		if err := tx.CreateRestore(ctx, r); err != nil {
			return err
		}
		return s.enqueueRestore(ctx, tx, r.ID)
	})
}

// EndTravel ends a run's restore: with keep its volume is the run's own from now
// on, else everything it made goes. Asked again it does nothing more.
func (s *Service) EndTravel(ctx context.Context, id string, keep bool) error {
	var r *store.Restore
	mine := true
	if err := s.st.Tx(ctx, func(tx store.Tx) (err error) {
		if r, err = tx.GetRestore(ctx, id); err != nil {
			return err
		}
		switch {
		case r.Purpose != PurposeTravel || keep && r.State != store.RestoreReady && r.State != store.RestoreDone:
			return fmt.Errorf("%w: restore %s is %s", store.ErrConflict, id, r.State)
		case r.State == store.RestoreDone: // its volume was handed over: not this one's to delete any more
			mine = false
			return nil
		case keep:
			r.State = store.RestoreDone
		default:
			r.State = store.RestoreAborted
		}
		r.Resumable = false
		return tx.UpdateRestore(ctx, r)
	}); err != nil || keep || !mine {
		return err
	}
	var w restoreWork
	_ = json.Unmarshal(r.Work, &w)
	t, err := s.cleanupTarget(ctx, r, &w)
	if err != nil {
		return err
	}
	s.dropArtifacts(ctx, r, t, &w, true) // what a running step works in is gone, so it ends
	done, err := s.alone(ctx, id)        // and once it did, nothing makes the volume again
	if err != nil {
		return err
	}
	defer done()
	s.dropArtifacts(ctx, r, t, &w, true)
	s.logs.Printf(r.ID, "Not needed any more; throwaway workload and volume removed")
	return nil
}

// targetOf is a restore's target. One for a run is the resource as the
// deployment it names ran it, whatever the project says now or whether it still
// has it: the resource and its volumes come from what that deployment wrote down.
func (s *Service) targetOf(ctx context.Context, r *store.Restore, w *restoreWork) (*target, error) {
	if r.Purpose != PurposeTravel {
		return s.resolve(ctx, r.TargetEnvironmentID, r.TargetResourceID)
	}
	t, err := s.asDeployed(ctx, r.SourceEnvironmentID, r.SourceResourceID, w.Deployment)
	if err == nil {
		t.into = r.TargetEnvironmentID
	}
	return t, err
}

// asDeployed is a resource, or one volume it mounted, as a deployment ran it.
func (s *Service) asDeployed(ctx context.Context, envID, resID, depID string) (*target, error) {
	d, err := s.st.GetDeployment(ctx, depID)
	if err != nil {
		return nil, err
	}
	l, err := s.LiveOf(ctx, envID, d.ResourceID, depID)
	if err != nil {
		return nil, err
	}
	t := l.t
	t.doc = domain.NewDocument()
	t.doc.Resources[d.ResourceID] = t.res
	for _, m := range t.snap.Volumes {
		spec, _ := json.Marshal(map[string]any{"config": map[string]any{"sizeBytes": m.SizeBytes}})
		t.doc.Resources[m.VolumeID] = &domain.Resource{Kind: domain.KindVolume, Name: m.Name, Spec: spec}
	}
	if resID == d.ResourceID {
		return t, nil
	}
	if !slices.ContainsFunc(t.snap.Volumes, func(m deploy.Mount) bool { return m.VolumeID == resID }) {
		return nil, fmt.Errorf("%w: deployment %s did not mount volume %s", store.ErrNotFound, depID, resID)
	}
	t.resID, t.res = resID, t.doc.Resources[resID]
	return t, nil
}

// TravelBeside is a volume whose machine the new one of a run's restore belongs
// on: the one that deployment mounted, wherever that is now.
func (s *Service) TravelBeside(ctx context.Context, r *store.Restore) (envID, volID string, err error) {
	var w restoreWork
	_ = json.Unmarshal(r.Work, &w)
	t, err := s.asDeployed(ctx, r.SourceEnvironmentID, r.SourceResourceID, w.Deployment)
	if err != nil {
		return "", "", err
	}
	vol, _ := dataVolume(t)
	return t.env.ID, vol.Volume, nil
}

// TravelFailed is why a run's restore failed, for the run: there is nothing to
// resume by hand, so the fix says to start again.
func TravelFailed(r *store.Restore) *Problem {
	if r.Error == nil {
		return problemf("restore_"+r.State, "The restore of "+r.TargetResourceName+" is "+r.State, "It was ended before its data was ready.", "Start again.", nil)
	}
	fix := strings.NewReplacer("resume the restore", "start again", "resume it", "start again", "resume", "start again", "Resume", "Start again").Replace(r.Error.Fix)
	return problemf(r.Error.Code, r.Error.What, r.Error.Why, fix, nil)
}
