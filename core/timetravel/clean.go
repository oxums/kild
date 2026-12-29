package timetravel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// The only place that deletes data of a run. It is called for one that ended,
// again and again until nothing is left, and keeps everything it isn't sure of:
// what the settings or a deployment use, what anything was deployed on since,
// what has a snapshot, and all of it while something can still be undone.

// clean deletes what a run that ended left behind, once its time is over.
func (m *Manager) clean(ctx context.Context, r *run) error {
	list := r.Work.Old
	switch {
	case r.Mode == ModeCopy && (r.State == Done || r.Step == StepStart):
		list = nil // it all belongs to the new environment
	case r.Work.After == 0: // what it made and never got to use
		for _, it := range r.Items {
			for _, c := range it.Copies {
				if c.Restore != "" {
					if err := m.Backups.EndTravel(ctx, c.Restore, false); err != nil && !errors.Is(err, store.ErrNotFound) {
						return err
					}
				}
			}
		}
		list = r.copies()
	default:
		now, seen := m.now(), r.Work.Over
		switch {
		case r.keeps(now):
			if seen = nil; r.Work.Over == nil {
				return nil
			} // else the clock was ahead when it was looked at
		case seen == nil || seen.After(now):
			seen = &now
		}
		if seen != r.Work.Over {
			var err error
			if r, err = m.step(ctx, r.ID, r.State, func(r *run) { r.Work.Over = seen }); err != nil {
				return err
			}
		}
		if !m.over(r) {
			return nil
		}
		runs, err := all[run](ctx, m.Store, KindRun, r.EnvironmentID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(runs, func(x *run) bool { return x.ID != r.ID && (x.open() || m.held(x)) }) {
			return nil // its undo brings settings back that name these volumes
		}
	}
	late := m.forget(ctx, r) // first: a volume may have to stay for months, because a point lies on it
	left, err := m.drop(ctx, r, list)
	if err = errors.Join(late, err); err != nil || left {
		return err
	}
	_, err = m.step(ctx, r.ID, r.State, func(r *run) { r.Work.Clean = r.Work.Grouped == nil && !r.Work.Held })
	return err
}

// forget deletes, once, what services left outside of their volumes that were
// there before a switch and are not any more. It stayed for the undo (Holds).
func (m *Manager) forget(ctx context.Context, r *run) error {
	if r.Mode != ModeBack || r.Work.After == 0 || r.Work.Forgot {
		return nil
	}
	before, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.Before)
	if err != nil {
		return ignoreGone(err) // all of it went with the environment
	}
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return ignoreGone(err)
	}
	gone := slices.DeleteFunc(sortedIDs(before.Document), func(id string) bool {
		return head.Document.Resources[id] != nil || before.Document.Resources[id].Kind == domain.KindVolume
	})
	if len(gone) > 0 {
		if err := m.Host.Forget(ctx, r.EnvironmentID, gone); err != nil {
			return err
		}
	}
	_, err = m.step(ctx, r.ID, r.State, func(r *run) { r.Work.Forgot = true })
	return err
}

func ignoreGone(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// runsHeld begins the note of a run that could not let the workflows go on.
const runsHeld = "Its workflows stay paused: "

// letGo lets the workflows go on when that did not work at the end of the run.
// One that switches now does it at its own end, and has the claim until then.
func (m *Manager) letGo(ctx context.Context, r *run) error {
	if !r.Work.Held {
		return nil
	}
	done, err := m.claim(ctx, r.EnvironmentID)
	if err != nil {
		return err
	}
	defer done()
	switch x, err := m.Open(ctx, m.Store, r.EnvironmentID); {
	case err != nil:
		return err
	case x != nil && x.ID == r.ID: // somebody wants its undo by now
		return errGivenUp
	case x != nil && x.Mode == ModeBack && (x.State == Switching || x.State == Undoing):
		return nil
	}
	if err := m.Host.ResumeRuns(ctx, r.EnvironmentID); err != nil {
		return err
	}
	_, err = m.step(ctx, r.ID, r.State, func(r *run) {
		r.Work.Held = false
		r.Notes = slices.DeleteFunc(r.Notes, func(s string) bool { return strings.HasPrefix(s, runsHeld) })
	})
	return err
}

// loosen takes what is out of use out of its size group when that could not be
// done at the switch.
func (m *Manager) loosen(ctx context.Context, r *run) error {
	if r.Work.Grouped == nil {
		return nil
	}
	later := false
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err == nil {
		later, err = m.ungroup(ctx, r, head.Document)
	}
	if later || err != nil && !errors.Is(err, store.ErrNotFound) { // that is an environment that is gone, with all that would need the room
		return err
	}
	_, err = m.step(ctx, r.ID, r.State, func(r *run) { r.Work.Grouped = nil })
	return err
}

// drop deletes each of list that nothing uses. left: something needs one for now.
func (m *Manager) drop(ctx context.Context, r *run, list []old) (left bool, err error) {
	if len(list) == 0 {
		return false, nil
	}
	use, err := m.uses(ctx, m.Store, r.Into, r.DoneAt)
	if err != nil {
		return false, err
	}
	var stay error // one that can't go now does not keep the others
	for _, o := range list {
		if o.Store != "" {
			if err := m.Stores.DropStore(ctx, r.ProjectID, o.Store); err != nil && !errors.Is(err, store.ErrConflict) { // in use: a resource has it again
				return false, err
			}
			continue
		}
		key := deploy.VolumeKey(r.Into, o.Volume)
		switch {
		case use.settings[o.Volume], use.since[o.Volume]:
			continue // somebody uses it again: it is theirs now, for good
		case use.running[o.Volume]:
			left = true
			continue
		case o.Named:
			if _, err := m.step(ctx, r.ID, r.State, func(r *run) {
				r.Notes = appendOnce(r.Notes, "Docker still has the volume "+key+", and Kild can't delete that one. To free its space: docker volume rm "+key)
			}); err != nil {
				return false, err
			}
			continue
		case o.Driver != "":
			snaps, err := m.listSnapshots(ctx, o.Driver, key, nil)
			if err != nil && !isAway(err) {
				stay = errors.Join(stay, plain(err))
			}
			if err != nil || len(snaps) > 0 { // on ZFS they are part of the volume and would go with it
				left = true
				continue
			}
		}
		if err := m.leave(ctx, r, o.Volume); err != nil {
			return false, err
		}
		if err := m.at("volume out"); err != nil {
			return false, err
		}
		if o.Driver == "" { // nothing ever ran on it
			continue
		}
		stay = errors.Join(stay, m.deleteVolume(ctx, o.Driver, key))
	}
	return left, stay
}

// users are the volumes of an environment that something uses.
type users struct {
	settings map[string]bool // mounted in the settings of now
	running  map[string]bool // mounted by a deployment that is not over
	since    map[string]bool // mounted by a deployment made after a moment
}

// uses says what uses the volumes of an environment. One that is gone uses none by its settings.
func (m *Manager) uses(ctx context.Context, st store.Ops, envID string, since *time.Time) (*users, error) {
	out := &users{map[string]bool{}, map[string]bool{}, map[string]bool{}}
	if _, err := st.GetEnvironment(ctx, envID); err == nil {
		head, err := st.GetRevision(ctx, envID, 0)
		if err != nil {
			return nil, err
		}
		for _, r := range head.Document.Resources {
			if r != nil {
				for _, v := range r.Volumes {
					out.settings[v.Volume] = true
				}
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	add := func(into map[string]bool, d *domain.Deployment) {
		for _, v := range deploy.ReadSnapshot(d).Volumes {
			into[v.VolumeID] = true
		}
	}
	err := eachDeployment(ctx, st, store.DeploymentFilter{EnvironmentID: envID, Unfinished: true}, func(d *domain.Deployment) bool { add(out.running, d); return true })
	if err == nil && since != nil {
		err = eachDeployment(ctx, st, store.DeploymentFilter{EnvironmentID: envID}, func(d *domain.Deployment) bool {
			later := d.CreatedAt.After(*since)
			if later {
				add(out.since, d)
			}
			return later
		})
	}
	return out, err
}

// leave takes a volume nothing mounts out of the settings, right before its
// data is deleted. From then on nobody can attach it.
func (m *Manager) leave(ctx context.Context, r *run, volume string) error {
	head, err := m.Store.GetRevision(ctx, r.Into, 0)
	if errors.Is(err, store.ErrNotFound) || err == nil && head.Document.Resources[volume] == nil {
		return nil
	}
	if err != nil {
		return err
	}
	err = m.Host.Commit(ctx, Commit{EnvironmentID: r.Into, By: "system", Message: "Its time is over: " + head.Document.Resources[volume].Name + " is deleted",
		Edit: func(now *domain.Revision) (*domain.Document, error) {
			if mounted(now.Document, volume) {
				return nil, fmt.Errorf("%w: something mounts the volume by now", store.ErrConflict)
			}
			doc := now.Document.Clone()
			delete(doc.Resources, volume)
			return doc, nil
		},
		After: func(tx store.Tx, _ int64) error { // a run that started just now has a plan for the settings as they were
			if x, err := m.Open(ctx, tx, r.Into); err != nil || x == nil {
				return err
			}
			return fmt.Errorf("%w: another run started", store.ErrConflict)
		}})
	if errors.Is(err, store.ErrNotFound) { // the environment is gone, and its settings with it
		return nil
	}
	return err
}

func (m *Manager) deleteVolume(ctx context.Context, driver, key string) error {
	v, err := m.Host.Volumes(driver)
	if err == nil {
		_, err = v.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: key, KeepSnapshots: true}))
	}
	if err != nil && !isGone(err) {
		return fmt.Errorf("delete the volume %s: %w", key, plain(err))
	}
	return nil
}

// listSnapshots are the snapshots a driver has, of one volume or of all. A
// driver without snapshots has none, and neither has a machine that was removed.
func (m *Manager) listSnapshots(ctx context.Context, driver, key string, labels map[string]string) ([]*volumev1.VolumeSnapshot, error) {
	v, err := m.Host.Volumes(driver)
	var res *connect.Response[volumev1.ListSnapshotsResponse]
	if err == nil {
		res, err = v.ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{VolumeId: key, Labels: labels}))
	}
	switch {
	case isGone(err), connect.CodeOf(err) == connect.CodeUnimplemented:
		return nil, nil
	case err != nil:
		return nil, err
	}
	return res.Msg.Snapshots, nil
}

// ---- what others must not delete, or use ----

// Holds is the environment an undo would bring a deleted resource back to, so
// what it left behind has to stay. "": there is none. envID "": it may be any.
// One that is there again counts too: the news that it was deleted can be late.
func (m *Manager) Holds(ctx context.Context, envID, resID string) (string, error) {
	var in []string
	if envID != "" {
		in = append(in, envID)
	}
	runs, err := all[run](ctx, m.Store, KindRun, in...)
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		if r.Mode != ModeBack || !r.open() && !m.held(r) {
			continue
		}
		before := r.Work.Before
		if before == 0 { // it has not switched yet
			before = r.Work.Head
		}
		rev, err := m.Store.GetRevision(ctx, r.EnvironmentID, before)
		if errors.Is(err, store.ErrNotFound) { // the environment is gone, and nothing comes back to it
			continue
		}
		if err != nil {
			return "", err
		}
		if rev.Document.Resources[resID] != nil {
			return r.EnvironmentID, nil
		}
	}
	if envID == "" {
		return "", nil
	}
	head, err := m.Store.GetRevision(ctx, envID, 0)
	if err != nil || head.Document.Resources[resID] == nil {
		return "", ignoreGone(err)
	}
	return envID, nil
}

// Images are the deployments whose images an open run or an undo needs, for the registry's cleanup.
func (m *Manager) Images(ctx context.Context) ([]string, error) {
	runs, err := all[run](ctx, m.Store, KindRun)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range runs {
		if r.open() {
			for _, t := range r.Work.Then {
				out = append(out, t.Deployment)
			}
		}
		if r.open() || m.held(r) {
			for _, w := range slices.Concat(r.Work.Was, r.Work.Ran) {
				out = append(out, w.Deployment)
			}
		}
	}
	return out, nil
}

// OldDeployment says why nobody can roll back to a deployment: the environment
// went back in time since, or that was undone, and it would run on data that is
// out of use and gets deleted.
func (m *Manager) OldDeployment(ctx context.Context, st store.Ops, d *domain.Deployment) error {
	vols := deploy.ReadSnapshot(d).Volumes
	if len(vols) == 0 {
		return nil
	}
	head, err := st.GetRevision(ctx, d.EnvironmentID, 0)
	if err != nil {
		return err
	}
	runs, err := all[run](ctx, st, KindRun, d.EnvironmentID)
	if err != nil {
		return err
	}
	now := head.Document.Resources[d.ResourceID]
	for _, v := range vols {
		if now != nil && slices.ContainsFunc(now.Volumes, func(a domain.VolumeAttachment) bool { return a.Volume == v.VolumeID }) {
			continue
		}
		for _, r := range runs {
			if !r.touched(v.VolumeID) {
				continue
			}
			fix := "To run its version on the data of now, deploy its commit or image as a new deployment."
			if r.undoable(m.now()) {
				fix = "To have the settings and the data from before again, undo that: kild environment travel undo " + r.ID + ". " + fix
			}
			return problem("other_data", "That deployment had other data", fmt.Sprintf("%s went back in time since (%s), and the volume %s of that deployment is out of use. Kild deletes it, and what was written to it would be lost.", r.IntoName, r.At.UTC().Format(time.RFC3339), v.Name), fix, store.ErrConflict)
		}
	}
	return nil
}

// touched says that a run in place made a volume, or took it out of use.
func (r *run) touched(volume string) bool {
	if r.Mode != ModeBack || r.Work.After == 0 {
		return false
	}
	return slices.ContainsFunc(r.Work.Old, func(o old) bool { return o.Volume == volume }) ||
		slices.ContainsFunc(r.Items, func(it *Item) bool {
			return slices.ContainsFunc(it.Copies, func(c Copy) bool { return c.New == volume })
		})
}
