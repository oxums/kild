package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// A backup's row has several writers: the run itself, people (the pin),
// retention, restore tests, and another Kild server when this one lost the
// job. Each of them reads the row again in the write that changes it.

// errGivenUp: the row is not this run's any more.
var errGivenUp = errors.New("this backup was given up, or another run of it took over")

// change reads a backup again and changes it in the same write.
func (s *Service) change(ctx context.Context, id string, f func(tx store.Tx, b *store.Backup) error) (*store.Backup, error) {
	var b *store.Backup
	err := s.st.Tx(ctx, func(tx store.Tx) (err error) {
		if b, err = tx.GetBackup(ctx, id); err != nil {
			return err
		}
		if err := f(tx, b); err != nil {
			return err
		}
		return tx.UpdateBackup(ctx, b)
	})
	return b, err
}

// saveRun writes the row of a run. What people changed meanwhile stays, and a
// run that is not the row's any more writes nothing: StartedAt says whose it is.
func (s *Service) saveRun(ctx context.Context, b *store.Backup) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetBackup(ctx, b.ID)
		if errors.Is(err, store.ErrNotFound) || err == nil && (cur.State != store.BackupRunning || cur.StartedAt == nil || !cur.StartedAt.Equal(*b.StartedAt)) {
			return errGivenUp
		}
		if err != nil {
			return err
		}
		b.Pinned = cur.Pinned
		return tx.UpdateBackup(ctx, b)
	})
}

// Pin protects a backup from retention, or stops protecting it.
func (s *Service) Pin(ctx context.Context, id string, on bool) (*store.Backup, error) {
	return s.change(ctx, id, func(_ store.Tx, b *store.Backup) error {
		if on && removing(b) {
			return errRemoving(b)
		}
		b.Pinned = on
		return nil
	})
}

// codeRemoving marks a backup whose object is being deleted.
const codeRemoving = "removing"

// Removing is removing for core/pitr.
func Removing(b *store.Backup) bool { return removing(b) }

// removing reports a backup that was being deleted when something stopped Kild
// or its destination: it can't be restored, and the next pass deletes the rest.
func removing(b *store.Backup) bool {
	return b.State == store.BackupFailed && b.Error != nil && b.Error.Code == codeRemoving
}

func errRemoving(b *store.Backup) error {
	return problemf("backup_gone", "This backup is being deleted", "Its retention ended or someone deleted it, a moment ago, so "+b.ID+" can't be kept or restored any more.",
		"Pick another backup (kild backup list).", nil)
}

// Delete removes a backup: first its row says so, then its object and manifest
// go, then the row. Whatever stops this half way, nothing is offered that is
// not there, and the next retention pass goes on with it. An object already
// gone is fine.
func (s *Service) Delete(ctx context.Context, b *store.Backup) error {
	if err := s.mounted(ctx, b.ID); err != nil {
		return err
	}
	_, err := s.remove(ctx, b.ID, func(store.Tx, *store.Backup) (bool, error) { return true, nil })
	return err
}

// DeleteByHand is Delete for a person: they may also delete what is not at its
// destination any more, but nothing that is pinned or that a restore reads.
func (s *Service) DeleteByHand(ctx context.Context, id string) error {
	_, err := s.remove(ctx, id, func(tx store.Tx, b *store.Backup) (bool, error) {
		if b.Pinned {
			return false, fmt.Errorf("%w: backup %s is pinned, so it is protected; unpin it first: kild backup pin %s --off", store.ErrConflict, id, id)
		}
		var by *store.Restore
		if err := eachRestore(ctx, tx, store.RestoreFilter{BackupIDs: []string{id}, States: ReadingStates}, func(r *store.Restore) {
			if r.State != store.RestoreFailed || r.Resumable {
				by = r
			}
		}); err != nil {
			return false, err
		}
		if by != nil {
			return false, fmt.Errorf("%w: restore %s still reads backup %s (it is %s); wait until it is ready, or abort it first: kild backup restores abort %s", store.ErrConflict, by.ID, id, by.State, by.ID)
		}
		return true, nil
	})
	return err
}

// mounted fails when the destination of a backup is a folder with nothing in
// it. Deleting now would leave the object on a disk that is away for ever,
// with nothing pointing to it.
func (s *Service) mounted(ctx context.Context, id string) error {
	b, err := s.st.GetBackup(ctx, id)
	if err != nil || b.ObjectKey == "" {
		return ignoreNotFound(err)
	}
	dst, d, err := s.OpenDestination(ctx, b.DestinationID)
	if err != nil {
		return ignoreNotFound(err)
	}
	if l, ok := dst.(*localDest); ok && l.empty() {
		return notMounted(l, d)
	}
	return nil
}

// ready is mounted for a run about to write. What it wrote would lie under the
// mount point, unseen once the disk is back, and the folder would look used:
// retention would then delete the rows of everything on the disk.
func (s *Service) ready(ctx context.Context, dst Destination, d *store.BackupDestination) error {
	l, ok := dst.(*localDest)
	if !ok || !l.empty() {
		return nil
	}
	there, err := s.st.ListBackups(ctx, store.BackupFilter{DestinationID: d.ID, States: []store.BackupState{store.BackupSucceeded}}, store.Page{Limit: 1})
	if err != nil || len(there.Items) == 0 { // a new one
		return err
	}
	return notMounted(l, d)
}

func notMounted(l *localDest, d *store.BackupDestination) *Problem {
	return problemf("destination_empty", "Destination "+d.Name+" is empty, so its disk is probably not mounted", l.root+" holds nothing at all, though Kild stored backups there. Nothing was written or deleted.",
		fmt.Sprintf("Mount the disk and try again; scheduled backups and retention do so by themselves. If you emptied or moved the folder yourself, put any file in it and Kild goes on: mkdir -p %s && touch %s/keep", l.root, l.root), nil)
}

func ignoreNotFound(err error) error {
	if isNotFound(err) {
		return nil
	}
	return err
}

// ReadingStates are those in which a restore still reads its backup; one that
// is ready has its own copy.
var ReadingStates = append([]string{store.RestoreFailed}, runningStates...)

// runningStates need a job that goes on with them.
var runningStates = []string{store.RestorePreparing, store.RestoreRestoring, store.RestoreVerifying}

// Expire is Delete for retention, which decides from what it read a while ago:
// it looks again in the write that takes the backup, and leaves one alone that
// was pinned, or that a restore in one of states uses, since.
func (s *Service) Expire(ctx context.Context, id string, states []string) (gone bool, err error) {
	if err := s.mounted(ctx, id); err != nil {
		return false, err
	}
	return s.remove(ctx, id, func(tx store.Tx, b *store.Backup) (bool, error) {
		if b.Pinned {
			return false, nil
		}
		used, err := OpenRestores(ctx, tx, []string{id}, states)
		return !used[id], err
	})
}

func (s *Service) remove(ctx context.Context, id string, may func(store.Tx, *store.Backup) (bool, error)) (bool, error) {
	kept := errors.New("kept")
	b, err := s.change(ctx, id, func(tx store.Tx, b *store.Backup) error {
		if removing(b) {
			return nil
		}
		if ok, err := may(tx, b); err != nil {
			return err
		} else if !ok {
			return kept
		}
		b.State, b.Error = store.BackupFailed, &store.BackupError{Code: codeRemoving, What: "This backup is being deleted", Why: "Its retention ended, or someone deleted it.",
			Fix: "Nothing to do. If its destination can't be reached now, the next retention pass deletes the rest."}
		return nil
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return true, nil
	case errors.Is(err, kept):
		return false, nil
	case err != nil:
		return false, err
	}
	if err := s.deleteObject(ctx, b); err != nil {
		return false, err
	}
	if err := s.st.DeleteBackup(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	s.logs.Remove(id)
	return true, nil
}

// deleteObject removes a backup's object and manifest. A destination that was
// removed took them along.
func (s *Service) deleteObject(ctx context.Context, b *store.Backup) error {
	if b.ObjectKey == "" {
		return nil
	}
	dst, _, err := s.OpenDestination(ctx, b.DestinationID)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, k := range []string{b.ObjectKey, b.ObjectKey + ".json"} {
		if err := dst.Delete(ctx, k); err != nil && !errors.Is(err, ErrObjectNotFound) {
			return err
		}
	}
	return nil
}

// OpenRestores says which of these backups a restore in one of states still
// reads. One that failed for good reads nothing any more.
func OpenRestores(ctx context.Context, st store.Ops, backupIDs, states []string) (map[string]bool, error) {
	used := map[string]bool{}
	if len(backupIDs) == 0 {
		return used, nil // an empty filter would mean all of them
	}
	return used, eachRestore(ctx, st, store.RestoreFilter{BackupIDs: backupIDs, States: states}, func(r *store.Restore) {
		if r.State != store.RestoreFailed || r.Resumable {
			used[r.BackupID] = true
		}
	})
}

// eachRestore goes through every page.
func eachRestore(ctx context.Context, st store.Ops, f store.RestoreFilter, do func(*store.Restore)) error {
	for after := ""; ; {
		page, err := st.ListRestores(ctx, f, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, r := range page.Items {
			do(r)
		}
		if page.Next == "" {
			return nil
		}
		after = page.Next
	}
}

// settleInterrupted marks backups and restores failed that say they wait or
// run though no job is left to do it: Kild crashed in the job's last attempt,
// or someone cancelled it. Such a backup would stop every later one of its
// resource and could not be deleted. Such a restore could not be resumed, and
// retention would keep all it might still read.
//
// A job that is waiting or leased, by any Kild server, keeps its row alive.
// After it ended, backup.interrupted_after passes first, on a clock nobody can
// set: a server that lost its lease may still be uploading. If it does so for
// even longer, saveRun and saveRestore stop it from writing the row.
func (s *Service) settleInterrupted(ctx context.Context) error {
	if s.jobs == nil {
		return nil // whoever runs the backups knows
	}
	open := map[string]func(context.Context, string) error{}
	for after := ""; ; {
		page, err := s.st.ListBackups(ctx, store.BackupFilter{States: []store.BackupState{store.BackupQueued, store.BackupRunning}}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, b := range page.Items {
			open[b.ID] = s.interrupted
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	if err := eachRestore(ctx, s.st, store.RestoreFilter{States: runningStates}, func(r *store.Restore) {
		open[r.ID] = s.interruptedRestore
		if r.Purpose == PurposeUpgrade {
			open[r.ID] = s.againUpgrade
		}
	}); err != nil {
		return err
	}
	s.orphanMu.Lock()
	defer s.orphanMu.Unlock()
	was := s.orphans
	s.orphans = map[string]time.Time{}
	if len(open) == 0 {
		return nil
	}
	busy, err := unfinishedRuns(ctx, s.st)
	if err != nil {
		s.orphans = was
		return err
	}
	var errs []error
	for id, end := range open {
		if _, here := s.running.Load(id); here || busy[id] {
			continue
		}
		since, known := was[id]
		if !known {
			since = time.Now()
		}
		s.orphans[id] = since
		if time.Since(since) >= setInterrupted.Get(s.cfg, config.Instance) {
			errs = append(errs, end(ctx, id))
		}
	}
	return errors.Join(errs...)
}

// unfinishedRuns are the backups and restores that a waiting or running job will still do.
func unfinishedRuns(ctx context.Context, st store.Ops) (map[string]bool, error) {
	out := map[string]bool{}
	for after := ""; ; {
		page, err := st.ListJobs(ctx, store.JobFilter{Kinds: []string{JobRun, JobRestore}, States: []domain.JobState{domain.JobPending, domain.JobRunning}}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, j := range page.Items {
			var a struct {
				runArgs
				restoreArgs
			}
			if err := json.Unmarshal(j.Args, &a); err != nil {
				return nil, fmt.Errorf("job %s does not say what it runs: %w", j.ID, err)
			}
			out[a.BackupID+a.RestoreID] = true
		}
		if page.Next == "" {
			return out, nil
		}
		after = page.Next
	}
}

func (s *Service) interrupted(ctx context.Context, id string) error {
	alive := errors.New("alive")
	b, err := s.change(ctx, id, func(tx store.Tx, b *store.Backup) error {
		busy, err := unfinishedRuns(ctx, tx)
		if err != nil {
			return err
		}
		if busy[id] || !slices.Contains([]store.BackupState{store.BackupQueued, store.BackupRunning}, b.State) {
			return alive
		}
		now := time.Now().UTC()
		b.State, b.FinishedAt = store.BackupFailed, &now
		b.Error = &store.BackupError{Code: "backup_interrupted", What: "The backup was interrupted", Why: "Kild stopped while it ran, more often than it tries again, or its job was cancelled. Nothing is left that would finish it.",
			Fix: "Start it again: kild backup now " + firstOf(b.ResourceName, b.ResourceID) + ". Scheduled backups go on by themselves."}
		if b.Method == MethodBase {
			b.Error.Fix = "Nothing to do: the next base backup starts by itself. To start one now: kild backup pitr base " + firstOf(b.ResourceName, b.ResourceID) + "."
		}
		return nil
	})
	if errors.Is(err, alive) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	s.logs.Printf(id, "FAILED: %s: %s Fix: %s", b.Error.What, b.Error.Why, b.Error.Fix)
	if err := s.deleteObject(ctx, b); err != nil { // its key stays on the row, so deleting the row tries again
		s.log.Warn("what an interrupted backup wrote was not removed", "backup", id, "err", err)
	}
	s.runFailed(ctx, b)
	return nil
}

// interruptedRestore ends a restore like any other failure: it can be resumed.
func (s *Service) interruptedRestore(ctx context.Context, id string) error {
	r := &store.Restore{ID: id}
	err := s.takeOver(ctx, r, func(tx store.Tx) error {
		busy, err := unfinishedRuns(ctx, tx)
		if err == nil && busy[id] {
			err = errGivenUp
		}
		return err
	})
	if errors.Is(err, errGivenUp) {
		return nil
	}
	if err != nil {
		return ignoreNotFound(err)
	}
	b, err := s.st.GetBackup(ctx, r.BackupID)
	if err != nil {
		b = nil // the restore ends all the same
	}
	var w restoreWork
	_ = json.Unmarshal(r.Work, &w)
	t, err := s.cleanupTarget(ctx, r, &w)
	if err != nil {
		t = nil
	}
	step := slices.IndexFunc(r.Steps, func(x store.RestoreStep) bool { return x.State == store.StepRunning })
	return s.failRestore(ctx, r, &w, b, t, max(step, 0), problemf("restore_interrupted", "The restore was interrupted", "Kild stopped while it ran, more often than it tries again, or its job was cancelled. Nothing is left that would finish it.",
		"Go on with it (kild backup restores resume "+id+"), or give it up (kild backup restores abort "+id+").", nil))
}

// alone waits until no other run of this backup or restore goes on in this
// process. The job runner takes a job again once its lease ran out, its own
// ones too: after the host slept, or its clock was set. The run before goes on
// then, and ends the job for both.
func (s *Service) alone(ctx context.Context, id string) (done func(), err error) {
	mine := make(chan struct{})
	for {
		other, busy := s.running.LoadOrStore(id, mine)
		if !busy {
			return func() { s.running.Delete(id); close(mine) }, nil
		}
		select {
		case <-other.(chan struct{}):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
