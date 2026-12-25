package pgupgrade

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// The switch. Each line is durable before the next one starts. "Where" is the
// name tests crash at, after the line.
//
//	  what happens                                       after a crash here
//	1 the record says the database may be stopped now    intent    stop it, copy (again)
//	2 its deployment is paused, in the database          -         as 1: pausing again does nothing
//	3 its containers are gone, its volume is let go of   stopped   copy
//	4 the volume is attached, read-only, to the helper   -         copy: the same holder, the same number
//	  that copies; who holds it and the number of that
//	  attachment are in the record
//	5 copy, upgrade and comparison on the new volume     copied    delete the copy, copy again: nothing
//	                                                     upgraded  of what it holds is trusted
//	                                                     compared
//	6 the new server was stopped cleanly, its data is    (part of  as 5
//	  in its place, and every file is on the disk        5)
//	7 proof: the volume's holder and number are those    proved    as 5
//	  of 4, so nobody attached it since; and nothing
//	  of the database was deployed
//	8 ONE transaction: the project names the new volume  switched  only forward: wait for the new
//	  and image, the deployment exists, and the record             deployment, or decide to undo
//	  knows it (the project is checked against 7 inside)
//	9 the helpers are gone, both volumes let go of       released  as 8
//	10 the new deployment serves                         started   as 8: it serves already
//	11 the record is "swapped", the time to go back runs -         done
//
// Until 8 the old version comes back by resuming what was paused in 2: the
// same deployment, on the same volume, which nothing has written to. The
// decision to undo is itself a line in the record before anything is undone.
//
// After 8 it comes back only while the new version never served, which the
// undo's own transaction makes sure of: once it did, it may hold writes that
// nothing else has, and only people decide to leave those behind (revert).
//
// Why no write can reach the old database after the copy began: its containers
// are gone (3), a paused deployment is started by nobody but this record
// (Manager.Busy guards resume), a new deployment stays paused, and the volume
// can only be written to by whoever attaches it, which 7 would see.

// run is an upgrade or a revert. ctx ends when Kild stops; rctx also when someone stops the run.
func (j *job) run(ctx, rctx context.Context) error {
	if j.w.NewDeploymentID == "" && !j.w.Undo {
		err := j.forward(rctx)
		if err != nil && interrupted(ctx, err) {
			return err
		}
		if err != nil {
			e := why(rctx, err)
			if !j.w.StopIntent { // the database never noticed
				if err := j.discard(ctx); err != nil {
					return err
				}
				return j.fail(ctx, e, false)
			}
			if err := j.decide(ctx, e); err != nil {
				return err
			}
		}
	}
	for {
		if !j.w.Undo {
			err := j.finish(ctx)
			if err == nil || !errors.Is(err, ErrNotStarted) {
				return err
			}
			e := &store.BackupError{Code: "new_not_started", What: "The new version did not start", Why: scrub(err.Error()), Fix: "Its deployment's logs say why. The old version runs again, and nothing was lost."}
			if err := j.decide(ctx, e); err != nil {
				return err
			}
		}
		err := j.undo(ctx)
		if !errors.Is(err, errServed) {
			return err
		}
		j.log("It has served since, or it is starting again, so it stays: %s", err)
		j.w.Undo, j.w.UndoWhy = false, nil
		if err := j.save(ctx); err != nil {
			return err
		}
	}
}

// errServed: the new version took writes already, or may any moment. Undoing the switch would lose them.
var errServed = errors.New("the new version may have been written to")

// since looks at everything deployed from the switch on, but not at but:
// whether any of it ever served, and the newest one that is not over.
func (j *job) since(ctx context.Context, st store.Ops, but string) (served bool, next string, err error) {
	for after := ""; ; {
		ds, err := st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: j.r.TargetEnvironmentID, ResourceID: j.r.TargetResourceID}, store.Page{After: after, Limit: 100})
		if err != nil {
			return false, "", err
		}
		for _, d := range ds.Items {
			if d.ID != but {
				ts, err := st.ListDeploymentTransitions(ctx, d.ID)
				if err != nil {
					return false, "", err
				}
				for _, t := range ts {
					served = served || t.To == domain.DeployActive
				}
				if next == "" && !d.State.Terminal() && d.State != domain.DeployDraining {
					next = d.ID
				}
			}
			if d.ID == j.w.NewDeploymentID {
				return served, next, nil
			}
		}
		if after = ds.Next; after == "" {
			return served, next, nil
		}
	}
}

// decide writes down that this ends where it began.
func (j *job) decide(ctx context.Context, e *store.BackupError) error {
	j.w.Undo, j.w.UndoWhy = true, e
	j.log("Going back to what ran before: %s. %s", e.What, e.Why)
	return j.save(ctx)
}

// forward does everything up to and with the switch's transaction.
func (j *job) forward(ctx context.Context) (err error) {
	ctx, cancel := j.limit(ctx)
	defer func() { err = caused(ctx, err); cancel() }()
	if j.w.Stop {
		return errStopped
	}
	if !j.w.StopIntent {
		if j.w.Mode == ModeRun {
			if err := j.check(ctx); err != nil {
				return err
			}
		} else if err := j.checkRevert(ctx); err != nil {
			return err
		}
	}
	if j.w.Mode == ModeRevert {
		if err := j.begin(ctx, stepSwitch); err != nil {
			return err
		}
		if err := j.halt(ctx); err != nil {
			return err
		}
		return j.commit(ctx)
	}
	if err := j.halt(ctx); err != nil {
		return err
	}
	ctx, stop := j.stopLimit(ctx)
	defer func() { err = caused(ctx, err); stop() }()
	for _, s := range []struct {
		do   func(context.Context) error
		then string
	}{{j.copy, "copied"}, {j.upgrade, "upgraded"}, {j.compare, "compared"}} {
		if err := s.do(ctx); err != nil {
			return err
		}
		if err := j.at(s.then); err != nil {
			return err
		}
	}
	if err := j.begin(ctx, stepSwitch); err != nil {
		return err
	}
	if err := j.prove(ctx); err != nil {
		return err
	}
	if err := j.at("proved"); err != nil {
		return err
	}
	return j.commit(ctx)
}

// stopLimit ends a run that keeps the database stopped for too long.
func (j *job) stopLimit(ctx context.Context) (context.Context, context.CancelFunc) {
	d := stopLimit(j.Config, j.set, j.w)
	what, fix := "It took much longer than the rehearsal", "Rehearse again for a new estimate, at a time when the machine has less to do, or raise pgupgrade.writes_stop_limit."
	if j.w.Unrehearsed {
		what, fix = "The database stood still for too long", "Rehearse it, which measures how long it takes while the database runs. Or raise pgupgrade.writes_stop_limit."
	}
	return context.WithDeadlineCause(ctx, j.w.StoppedAt.Add(d), backup.NewProblem("stopped_too_long", what, "The database had been stopped for "+d.String()+".",
		fix, nil))
}

// halt stops the database for good: lines 1 to 3.
func (j *job) halt(ctx context.Context) error {
	envID, resID := j.r.TargetEnvironmentID, j.r.TargetResourceID
	if !j.w.StopIntent {
		if err := j.asProject(); err != nil {
			return err
		}
		if j.Flush != nil && !j.w.Down {
			j.Flush(ctx, envID, resID, time.Now())
		}
		if w, err := j.live.Workload(ctx); err == nil { // a shorter shutdown; if it fails, a longer one
			_, _ = j.askLive(w)(ctx, "Writing everything to disk", "template1", "CHECKPOINT;")
		}
		if err := j.Store.Tx(ctx, func(tx store.Tx) error {
			if err := settled(ctx, tx, envID, resID, j.w.DeploymentID, j.w.state(domain.DeployActive), ""); err != nil {
				return err
			}
			now := time.Now().UTC()
			j.w.StopIntent, j.w.StoppedAt = true, &now
			if err := j.saveTx(ctx, tx); err != nil {
				return err
			}
			if j.w.Stop { // asked for a moment ago
				return errStopped
			}
			return nil
		}); err != nil {
			j.w.StopIntent, j.w.StoppedAt = false, nil
			return err
		}
		j.log("Writes stop now")
	}
	if err := j.at("intent"); err != nil {
		return err
	}
	if !j.w.Down {
		if err := j.Host.Stop(ctx, envID, resID); err != nil {
			return err
		}
	}
	if err := j.live.StopRest(ctx, setStart.Get(j.Config, j.set)); err != nil {
		return err
	}
	return j.at("stopped")
}

// asProject fails, before anything is stopped, when the project names other
// images or volumes than this started from. The switch looks again.
func (j *job) asProject() error {
	doc := j.live.Project()
	r := doc.Resources[j.r.TargetResourceID]
	switch {
	case r == nil || j.live.ProjectImage() != j.w.FromTag:
		return changed("its image is another one now, and not deployed")
	case !slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return v.Volume == j.w.OldVolume }):
		return changed("its volume is another one now, and not deployed")
	case j.w.Mode == ModeRevert && doc.Resources[j.w.NewVolume] == nil:
		return errNoWayBack
	}
	return nil
}

// state is what the deployment that ran before has to be: running or paused as
// s says, or nothing at all when it had crashed.
func (w *work) state(s domain.DeploymentState) domain.DeploymentState {
	if w.Down {
		return ""
	}
	return s
}

// settled fails unless deployment depID in that state ("": none) is all there
// is of the resource, next to but, which the switch itself makes.
func settled(ctx context.Context, st store.Ops, envID, resID, depID string, state domain.DeploymentState, but string) error {
	ds, err := st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 100})
	if err != nil {
		return err
	}
	found := state == ""
	for _, d := range ds.Items {
		switch {
		case d.ID == but || d.State == domain.DeployDraining && state == domain.DeployActive: // an older one on its way out
		case d.ID == depID && d.State == state:
			found = true
		default:
			return changed("deployment " + d.ID + " is " + string(d.State))
		}
	}
	if !found {
		return changed("deployment " + depID + " is not " + string(state) + " any more")
	}
	return nil
}

func changed(what string) error {
	return backup.NewProblem("changed_meanwhile", "The database was changed meanwhile", "Something else deployed, moved or edited it: "+what+".", "Let that finish and start again.", ErrChanged)
}

// prove is line 7.
func (j *job) prove(ctx context.Context) error {
	who, n, err := j.live.Holder(ctx, j.key(j.w.OldVolume))
	if err != nil {
		return err
	}
	if who != j.w.Holder || n != j.w.Generation {
		return changed(fmt.Sprintf("its volume was attached to %s (%d) after it was copied (%d)", who, n, j.w.Generation))
	}
	if size, enforced, resizable := j.live.VolumeLimit(ctx); enforced && resizable && size > 0 && j.w.Need > size {
		if _, err := j.live.ResizeVolume(ctx, j.w.NewVolume, size); err != nil {
			j.log("The new volume keeps its larger size for now: %s", scrub(err.Error()))
		}
	}
	return settled(ctx, j.Store, j.r.TargetEnvironmentID, j.r.TargetResourceID, j.w.DeploymentID, domain.DeployPaused, "")
}

// commit is line 8.
func (j *job) commit(ctx context.Context) error {
	sw := Switch{EnvironmentID: j.r.TargetEnvironmentID, ResourceID: j.r.TargetResourceID, FromVolume: j.w.OldVolume, ToVolume: j.w.NewVolume, FromImage: j.w.FromTag, ToImage: j.w.ToImage, By: j.w.By}
	if j.w.Mode == ModeRun {
		sw.Suffix, sw.SetPGData = fmt.Sprintf("Postgres %d", j.w.To), j.w.SetPGData
		sw.Message = fmt.Sprintf("Upgrade %s to Postgres %d", j.r.TargetResourceName, j.w.To)
	} else {
		sw.UnsetPGData, sw.Rollback = j.w.SetPGData, j.w.BackID
		sw.Message = fmt.Sprintf("Take %s back to Postgres %d", j.r.TargetResourceName, j.w.To)
	}
	err := j.Host.Switch(ctx, sw, func(tx store.Tx, rev int64, depID string) error {
		if err := settled(ctx, tx, sw.EnvironmentID, sw.ResourceID, j.w.DeploymentID, j.w.state(domain.DeployPaused), depID); err != nil {
			return err
		}
		j.w.Revision, j.w.NewDeploymentID = rev, depID
		if err := j.saveTx(ctx, tx); err != nil {
			return err
		}
		if j.w.Stop { // asked for a moment ago, and answered with yes
			return errStopped
		}
		return nil
	})
	if err != nil {
		// Whatever the transaction answered: what is in the record happened.
		j.w.Revision, j.w.NewDeploymentID = 0, ""
		cur, gerr := j.Store.GetRestore(context.WithoutCancel(ctx), j.r.ID)
		if gerr != nil || workOf(cur).NewDeploymentID != "" {
			return errors.Join(errUnsure, gerr)
		}
		if errors.Is(err, ErrChanged) {
			return changed("its image or its volume is another one now")
		}
		return err
	}
	return j.at("switched")
}

// errUnsure: the transaction may have happened. The record knows, so this run
// ends and the next one reads it.
var errUnsure = errors.New("can't tell yet whether the switch happened")

// finish goes on after line 8, as often as it takes.
func (j *job) finish(ctx context.Context) error {
	if j.w.Mode == ModeRun {
		if err := j.again(ctx, func() error { return j.clean(ctx, false) }); err != nil {
			return err
		}
	}
	if err := j.at("released"); err != nil {
		return err
	}
	gone := "" // it served, and does not any more
	for {
		dep := cmp.Or(j.w.Follow, j.w.NewDeploymentID)
		err := j.Host.Start(ctx, j.r.TargetEnvironmentID, j.r.TargetResourceID, dep)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrNotStarted) {
			return err
		}
		served, next, serr := j.since(ctx, j.Store, "")
		if serr != nil {
			return serr
		}
		if served {
			gone = scrub(err.Error())
			break
		}
		if next == "" || next == dep {
			return err
		}
		j.log("Deployment %s took its place, so that one counts", next)
		j.w.Follow = next
		if err := j.save(ctx); err != nil {
			return err
		}
	}
	if err := j.at("started"); err != nil {
		return err
	}
	now := time.Now().UTC()
	until := now.Add(setWindow.Get(j.Config, j.set))
	j.w.StartedAt, j.w.Spare, j.w.SpareUntil = &now, j.w.OldVolume, &until
	s := &j.r.Steps[len(j.r.Steps)-1]
	s.State, s.FinishedAt = store.StepDone, &now
	if s.StartedAt == nil {
		s.StartedAt = &now
	}
	j.r.State, j.r.Error = store.RestoreSwapped, nil
	stopped := now.Sub(*j.w.StoppedAt).Round(time.Second)
	j.log("Postgres %d serves. Writes had stopped for %s.", j.w.To, stopped)
	also := ""
	if gone != "" {
		also = " It served and has stopped since, so it is not put back by itself: " + gone + ". Look at its deployment's logs; you can go back."
		j.log("%s", strings.TrimSpace(also))
	}
	err := j.Store.Tx(ctx, func(tx store.Tx) error {
		if err := j.saveTx(ctx, tx); err != nil {
			return err
		}
		if j.w.Of == "" {
			return nil
		}
		of, err := tx.GetRestore(ctx, j.w.Of) // its old volume is in use again: nothing of it expires any more
		if err != nil {
			return err
		}
		w := workOf(of)
		w.Spare, w.SpareUntil, w.Reverted = "", nil, j.r.ID
		of.Work = marshal(w)
		return tx.UpdateRestore(ctx, of)
	})
	if err != nil {
		return err
	}
	severity := cond(gone != "", "warning", "info")
	if j.w.Mode == ModeRun {
		j.tell(ctx, "pgupgrade.finished", fmt.Sprintf("upgraded to Postgres %d", j.w.To), fmt.Sprintf("Writes had stopped for %s. You can go back until %s.", stopped, until.Format("2 January 15:04 MST"))+also, severity)
	} else {
		j.tell(ctx, "pgupgrade.finished", fmt.Sprintf("back on Postgres %d", j.w.To), fmt.Sprintf("Writes had stopped for %s. The newer data is kept until %s.", stopped, until.Format("2 January 15:04 MST"))+also, severity)
	}
	return nil
}

// undo puts back what ran before. It can be interrupted anywhere and done again.
func (j *job) undo(ctx context.Context) error {
	envID, resID := j.r.TargetEnvironmentID, j.r.TargetResourceID
	if j.w.NewDeploymentID == "" {
		if err := j.discard(ctx); err != nil {
			return err
		}
		return j.comeBack(ctx, "")
	}
	if err := j.again(ctx, func() error { return j.clean(ctx, false) }); err != nil {
		return err
	}
	if j.w.Undone == "" {
		sw := Switch{EnvironmentID: envID, ResourceID: resID, FromVolume: j.w.NewVolume, ToVolume: j.w.OldVolume, FromImage: j.w.ToImage, ToImage: j.w.FromTag, Rollback: j.w.DeploymentID, By: j.w.By,
			Message: fmt.Sprintf("Put %s back on Postgres %d", j.r.TargetResourceName, j.w.From)}
		if j.w.Mode == ModeRun {
			sw.UnsetPGData = j.w.SetPGData
		} else {
			sw.SetPGData = j.w.SetPGData
		}
		err := j.again(ctx, func() error {
			err := j.Host.Switch(ctx, sw, func(tx store.Tx, _ int64, depID string) error {
				if served, next, err := j.since(ctx, tx, depID); err != nil {
					return err
				} else if served || next != "" {
					return errServed
				}
				until := time.Now().UTC().Add(setWindow.Get(j.Config, j.set))
				j.w.Undone, j.w.Spare, j.w.SpareUntil = depID, j.w.NewVolume, &until
				if j.w.Mode == ModeRevert { // the volume it would have gone back to is still the upgrade's
					j.w.Spare, j.w.SpareUntil = "", nil
				}
				return j.saveTx(ctx, tx)
			})
			if err != nil {
				j.w.Undone, j.w.Spare, j.w.SpareUntil = "", "", nil
				if cur, gerr := j.Store.GetRestore(ctx, j.r.ID); gerr != nil || workOf(cur).Undone != "" {
					return errors.Join(errUnsure, gerr)
				}
			}
			return err
		})
		if errors.Is(err, ErrChanged) { // someone decided otherwise: theirs is what counts
			e := *j.w.UndoWhy
			e.Fix = "Someone changed the database's image or volume meanwhile, so it was left as it is. The old data is in the volume it had before. " + e.Fix
			return j.fail(ctx, &e, true)
		}
		if err != nil {
			return err
		}
	}
	if err := j.at("undone"); err != nil {
		return err
	}
	return j.comeBack(ctx, j.w.Undone)
}

// comeBack starts the old version again and ends the record.
func (j *job) comeBack(ctx context.Context, depID string) error {
	if depID == "" && j.w.Down {
		e := *j.w.UndoWhy
		e.Fix = "The new version had stopped before this began, and still is: nothing was changed. " + e.Fix
		return j.fail(ctx, &e, true)
	}
	err := j.Host.Start(ctx, j.r.TargetEnvironmentID, j.r.TargetResourceID, depID)
	e := *j.w.UndoWhy
	if errors.Is(err, ErrNotStarted) {
		e.Fix = "The version that ran before did not start again either: " + scrub(err.Error()) + " Its data is untouched. Deploy it again, and look at its deployment's logs. " + e.Fix
		return j.fail(ctx, &e, true)
	}
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	j.w.StartedAt = &now
	j.log("Postgres %d serves again. Writes had stopped for %s.", j.w.From, now.Sub(*j.w.StoppedAt).Round(time.Second))
	return j.fail(ctx, &e, false)
}

// checkRevert makes sure there is something to go back to, and saves the newer data first when asked to.
func (j *job) checkRevert(ctx context.Context) error {
	if err := j.begin(ctx, stepCheck); err != nil {
		return err
	}
	of, err := j.Store.GetRestore(ctx, j.w.Of)
	if err != nil {
		return err
	}
	if w := workOf(of); w.Spare != j.w.NewVolume || w.SpareUntil == nil {
		return errNoWayBack
	}
	if _, _, err := j.live.Holder(ctx, j.key(j.w.NewVolume)); err != nil {
		return backup.NewProblem("no_way_back", "The old volume is not there", scrub(err.Error()), "Restore a backup from before the upgrade: kild backup list.", nil)
	}
	if err := j.end(ctx, fmt.Sprintf("The data of Postgres %d is still there", j.w.To)); err != nil {
		return err
	}
	if !j.w.SaveFirst {
		return nil
	}
	if err := j.begin(ctx, stepSave); err != nil {
		return err
	}
	if j.r.PreRestoreBackupID == "" {
		b, _, err := j.Backups.BackupNow(ctx, backup.Request{EnvironmentID: j.r.TargetEnvironmentID, ResourceID: j.r.TargetResourceID, Trigger: backup.TriggerManual})
		if err != nil {
			return err
		}
		j.r.PreRestoreBackupID = b.ID
		if err := j.save(ctx); err != nil {
			return err
		}
	}
	for {
		b, err := j.Store.GetBackup(ctx, j.r.PreRestoreBackupID)
		if err != nil {
			return err
		}
		switch b.State {
		case store.BackupSucceeded:
			return j.end(ctx, "Saved as backup "+b.ID)
		case store.BackupQueued, store.BackupRunning:
		default:
			e := backup.NewProblem("save_failed", "The newer data could not be saved", "The backup "+b.ID+" is "+string(b.State)+".", "Look at it (kild backup logs "+b.ID+"), or go back without saving.", nil)
			if b.Error != nil {
				e.Why = b.Error.What + ". " + b.Error.Why
			}
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

var errNoWayBack = backup.NewProblem("no_way_back", "There is no way back any more", "The volume with the old version's data was deleted, or its time was over.", "Restore a backup from before the upgrade: kild backup list.", nil)
