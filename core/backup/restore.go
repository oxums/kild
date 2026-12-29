package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Staged restore (docs/08): a restore never writes over live data. It
// restores into a NEW volume through a throwaway workload, verifies the
// result, and stops at "ready". Putting it live is a separate, confirmed
// step (Swap) that stages a changeset pointing the resource at the new
// volume, reviewed and deployed like any change; the old volume stays in
// the document until someone deletes it. Every step is recorded, so a crash
// resumes where it stopped (a half-written volume is wiped and rewritten).
// A restore test is the same pipeline into a scratch volume that is deleted
// at the end, with the result recorded on the backup.

const (
	PurposeRestore = "restore"
	PurposeTest    = "test"
)

const (
	stepCheck     = "check"
	stepPreBackup = "pre_restore_backup"
	stepVolume    = "volume"
	stepWorkload  = "workload"
	stepRestore   = "restore"
	stepVerify    = "verify"
	stepCleanup   = "cleanup"
)

var restoreSteps = []string{stepCheck, stepPreBackup, stepVolume, stepWorkload, stepRestore, stepVerify, stepCleanup}

// RestoreRequest asks for a staged restore (or a restore test).
type RestoreRequest struct {
	BackupID            string
	TargetEnvironmentID string // "" = the backup's environment
	TargetResourceID    string // "" = the backup's resource (by id, else by name) in the target environment
	Purpose             string // restore (default) | test
	// TargetTime restores to a moment (core/pitr): BackupID may then be empty
	// with SourceEnvironmentID and SourceResourceID set instead.
	TargetTime                            *time.Time
	ChainID                               string // "" = the newest archive that holds TargetTime
	SourceEnvironmentID, SourceResourceID string
}

// restoreWork is a restore's private progress (store.Restore.Work).
type restoreWork struct {
	Run        string `json:"run,omitempty"` // whose the restore is, see takeOver
	VolResID   string `json:"volResId"`      // the new volume resource's id (in the document after Swap)
	VolKey     string `json:"volKey"`        // its driver volume id
	MountPath  string `json:"mountPath"`     // where the throwaway workload mounts it
	Image      string `json:"image"`         // what the throwaway workload runs
	WorkloadID string `json:"workloadId"`    // the throwaway workload
	Handle     string `json:"handle"`
	Entries    int    `json:"entries,omitempty"`   // archive: entries extracted
	SwapImage  string `json:"swapImage,omitempty"` // base: the image Swap must put back with the data
	// Deployment is, for a run, the one whose image, variables and volume sizes count (travel_seam.go).
	Deployment string `json:"deployment,omitempty"`
	// Bindings are the target's components, to clean up after it is deleted.
	Bindings map[string]string `json:"bindings,omitempty"`
}

type restoreArgs struct {
	RestoreID string `json:"restoreId"`
}

// openRestoreStates hold a staged volume or a running pipeline.
var openRestoreStates = []string{store.RestorePreparing, store.RestoreRestoring, store.RestoreVerifying, store.RestoreReady, store.RestoreFailed}

// StartRestore validates a restore (backup succeeded, target compatible, not
// busy, no other open restore of the target) and queues it.
func (s *Service) StartRestore(ctx context.Context, req RestoreRequest) (*store.Restore, error) {
	b, err := s.restoreSource(ctx, &req)
	if err != nil {
		return nil, err
	}
	if b.State != store.BackupSucceeded {
		return nil, problemf("backup_not_restorable", "This backup cannot be restored", "Its state is "+string(b.State)+"; only succeeded backups hold data.",
			"Pick a succeeded backup (kild backup list --state succeeded).", nil)
	}
	purpose := firstOf(req.Purpose, PurposeRestore)
	if purpose != PurposeRestore && purpose != PurposeTest {
		return nil, fmt.Errorf("%w: purpose must be restore or test", store.ErrInvalid)
	}
	if purpose == PurposeTest {
		req.TargetEnvironmentID, req.TargetResourceID = b.EnvironmentID, b.ResourceID
	}
	t, err := s.pickTarget(ctx, firstOf(req.TargetEnvironmentID, b.EnvironmentID), req.TargetResourceID, b)
	if err != nil {
		return nil, err
	}
	unfit := compatible(b, t)
	if unfit != nil && unfit.Code != "not_deployed" {
		return nil, unfit
	}
	lost := s.lost(ctx, t)
	r := &store.Restore{ID: domain.NewID("rst"), Purpose: purpose, BackupID: b.ID, SourceEnvironmentID: b.EnvironmentID, SourceResourceID: b.ResourceID,
		TargetEnvironmentID: t.env.ID, TargetResourceID: t.resID, TargetResourceName: t.res.Name, State: store.RestorePreparing, Resumable: true,
		TargetTime: req.TargetTime, ChainID: req.ChainID}
	for _, n := range restoreSteps {
		st := store.RestoreStep{Name: n, State: store.StepPending}
		if n == stepPreBackup && purpose == PurposeTest {
			st.State, st.Message = store.StepSkipped, "Restore tests write into a scratch volume; nothing live changes."
		}
		r.Steps = append(r.Steps, st)
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if purpose == PurposeRestore { // a test touches nothing that runs
			if err := s.busy(ctx, tx, t, lost); err != nil {
				return err
			}
		}
		if unfit != nil { // only now: its first deployment may be on the way
			return unfit
		}
		// Retention may have run since the backup was picked.
		if req.TargetTime != nil {
			if b, err = s.pitr.Still(ctx, tx, req.SourceEnvironmentID, req.SourceResourceID, req.ChainID, *req.TargetTime); err != nil {
				return err
			}
			r.BackupID = b.ID
		} else if cur, err := tx.GetBackup(ctx, b.ID); errors.Is(err, store.ErrNotFound) || err == nil && cur.State != store.BackupSucceeded {
			return errRemoving(b)
		} else if err != nil {
			return err
		}
		var open *store.Restore
		if err := eachRestore(ctx, tx, store.RestoreFilter{EnvironmentID: t.env.ID, Purpose: purpose, States: openRestoreStates}, func(o *store.Restore) {
			if o.TargetResourceID == t.resID && (purpose == PurposeRestore || o.BackupID == b.ID) {
				open = o
			}
		}); err != nil {
			return err
		}
		if open != nil {
			return fmt.Errorf("%w: restore %s of %s is still open (%s): swap, resume or abort it first (kild backup restores abort %s)", store.ErrConflict, open.ID, t.res.Name, open.State, open.ID)
		}
		if err := tx.CreateRestore(ctx, r); err != nil {
			return err
		}
		if purpose == PurposeRestore {
			if err := record(ctx, s.cfg, tx, audit.Entry{Action: "backup.restore", ProjectID: t.env.ProjectID, TargetKind: "restore", TargetID: r.ID, TargetName: t.res.Name,
				Meta: map[string]string{"backupId": b.ID, "source": b.ResourceName, "environmentId": t.env.ID}}); err != nil {
				return err
			}
		}
		return s.enqueueRestore(ctx, tx, r.ID)
	})
	if err != nil {
		return nil, err
	}
	if purpose == PurposeTest {
		_, _ = s.change(ctx, b.ID, func(_ store.Tx, b *store.Backup) error {
			b.RestoreTest = &store.BackupTestResult{State: "queued", At: time.Now().UTC()}
			return nil
		})
	}
	return r, nil
}

// restoreSource is the backup a restore reads: the one named, or for a moment
// the base backup before it. A base backup named without a moment restores to
// the moment it ended.
func (s *Service) restoreSource(ctx context.Context, req *RestoreRequest) (*store.Backup, error) {
	if req.TargetTime == nil {
		b, err := s.st.GetBackup(ctx, req.BackupID)
		if err != nil || b.Method != MethodBase || b.State != store.BackupSucceeded {
			return b, err
		}
		at, err := time.Parse(time.RFC3339Nano, b.Meta["end_time"])
		if err != nil {
			return nil, fmt.Errorf("base backup %s has no end time: %w", b.ID, err)
		}
		req.TargetTime, req.ChainID = &at, b.Meta["chain"]
		req.SourceEnvironmentID, req.SourceResourceID = b.EnvironmentID, b.ResourceID
	}
	if s.pitr == nil {
		return nil, errNoPITR
	}
	b, err := s.pitr.Plan(ctx, req.SourceEnvironmentID, req.SourceResourceID, req.ChainID, *req.TargetTime)
	if err != nil {
		return nil, err
	}
	req.BackupID, req.ChainID = b.ID, b.Meta["chain"]
	return b, nil
}

func (s *Service) enqueueRestore(ctx context.Context, ops store.Ops, id string) error {
	if s.jobs == nil {
		return nil
	}
	_, err := jobs.Enqueue(ctx, ops, s.cfg, JobRestore, restoreArgs{RestoreID: id}, jobs.UniqueKey("restore:"+id), jobs.MaxAttempts(5))
	return err
}

// pickTarget resolves the restore target: resID, else the backup's resource
// id, else a resource with the backup's resource name.
func (s *Service) pickTarget(ctx context.Context, envID, resID string, b *store.Backup) (*target, error) {
	t, err := s.resolve(ctx, envID, firstOf(resID, b.ResourceID))
	if err == nil || resID != "" || t == nil || !errors.Is(err, store.ErrNotFound) {
		return t, err
	}
	for _, id := range sortedIDs(t.doc) {
		if strings.EqualFold(t.doc.Resources[id].Name, b.ResourceName) {
			return s.resolve(ctx, envID, id)
		}
	}
	return nil, problemf("no_target", "No resource to restore into", fmt.Sprintf("Environment %s has no resource %q.", t.env.Name, b.ResourceName),
		"Pass --resource <name> with the resource to restore into (create one from the same template first if needed).", nil)
}

// compatible refuses a target that cannot take the backup.
func compatible(b *store.Backup, t *target) *Problem {
	if b.Method == MethodMachine || isMachine(t.res) {
		return machineCompatible(b, t)
	}
	if _, ok := dataVolume(t); !ok {
		return problemf("no_volume", t.res.Name+" has no data volume", "A restore writes into a new volume that replaces the resource's data volume, and it has none.",
			"Attach a volume at the data path (database templates do), deploy, and retry.", nil)
	}
	if b.Method != "dump" && b.Method != MethodBase {
		return nil
	}
	eng, _ := Detect(t.res, t.image)
	if eng == nil || eng.Name != b.Engine {
		got := "no database Kild recognises"
		if eng != nil {
			got = eng.Name
		}
		return problemf("engine_mismatch", "The target runs a different database", fmt.Sprintf("The backup holds %s data; %s runs %s (%s).", b.Engine, t.res.Name, got, firstOf(t.image, "no image")),
			"Restore into a "+b.Engine+" service: pick another target with --resource, or create one from the "+b.Engine+" template in that environment first.", nil)
	}
	if t.dep == nil {
		return problemf("not_deployed", t.res.Name+" is not deployed", "The restore runs "+b.Engine+" with the target's own image and credentials, and it has no active deployment in "+t.env.Name+".",
			"Deploy it first (Review → Deploy, or `kild up`), then start the restore again.", nil)
	}
	return nil
}

func (s *Service) restoreJob(ctx context.Context, job *domain.Job) error {
	var a restoreArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	r, err := s.st.GetRestore(ctx, a.RestoreID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Terminal() || r.State == store.RestoreReady || r.State == store.RestoreFailed {
		return nil
	}
	if r.Purpose == PurposeUpgrade { // core/pgupgrade (upgrade_seam.go)
		if s.upgrader == nil {
			return errors.New("the part of Kild that upgrades Postgres is not running")
		}
		done, err := s.alone(ctx, r.ID)
		if err != nil {
			return err
		}
		defer done()
		return s.upgrader.RunUpgrade(store.WithActor(ctx, "system"), r.ID)
	}
	return s.RunRestore(store.WithActor(ctx, "system"), r)
}

// targetSettings is the settings chain of a restore's target.
func (s *Service) targetSettings(ctx context.Context, r *store.Restore) config.Chain {
	project, envID := "", r.TargetEnvironmentID
	if r.Purpose == PurposeTravel { // the other one may not exist yet
		envID = r.SourceEnvironmentID
	}
	if e, err := s.st.GetEnvironment(ctx, envID); err == nil {
		project = e.ProjectID
	}
	return s.settings(ctx, project, envID)
}

// RunRestore drives a restore from its first unfinished step to ready (or
// done, for a test). Failures are recorded on it; an error is returned only
// for interruptions (shutdown) so the job resumes it later.
func (s *Service) RunRestore(ctx context.Context, r *store.Restore) error {
	done, err := s.alone(ctx, r.ID)
	if err != nil {
		return err
	}
	defer done()
	if err = s.takeOver(ctx, r, nil); err == nil {
		err = s.runRestore(ctx, r)
	}
	if errors.Is(err, errGivenUp) { // over, or another run does it
		return nil
	}
	return err
}

// takeOver reads a restore that still has to run again and makes it this
// run's: from then on another run of it, on a server that lost the job, writes
// nothing more. may can refuse, in the same write.
func (s *Service) takeOver(ctx context.Context, r *store.Restore, may func(store.Tx) error) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetRestore(ctx, r.ID)
		if err != nil {
			return err
		}
		if !slices.Contains(runningStates, cur.State) {
			return errGivenUp
		}
		if may != nil {
			if err := may(tx); err != nil {
				return err
			}
		}
		var w restoreWork
		if len(cur.Work) > 0 {
			if err := json.Unmarshal(cur.Work, &w); err != nil {
				return fmt.Errorf("the progress of restore %s can't be read: %w", r.ID, err)
			}
		}
		w.Run = domain.NewID("run")
		if cur.Work, err = json.Marshal(w); err != nil {
			return err
		}
		*r = *cur
		return tx.UpdateRestore(ctx, r)
	})
}

func (s *Service) runRestore(ctx context.Context, r *store.Restore) error {
	ctx, cancel := context.WithTimeout(ctx, setRestoreTimeout.Get(s.cfg, s.targetSettings(ctx, r)))
	defer cancel()
	logf := func(f string, a ...any) { s.logs.Printf(r.ID, f, a...) }
	var w restoreWork
	if len(r.Work) > 0 {
		_ = json.Unmarshal(r.Work, &w)
	}
	b, err := s.st.GetBackup(ctx, r.BackupID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return s.failRestore(ctx, r, &w, nil, nil, 0, problemf("backup_gone", "The backup was deleted", "Backup "+r.BackupID+" no longer exists.", "Start a restore from another backup.", err))
		}
		return err
	}
	t, err := s.targetOf(ctx, r, &w)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return s.failRestore(ctx, r, &w, b, nil, 0, problemf("target_gone", "The restore target no longer exists", err.Error()+".", "Abort this restore and start a new one into an existing resource.", err))
		}
		return err
	}
	// Resume rules: a restore step that started but did not finish left a
	// half-written volume: wipe it and redo volume → verify. A finished
	// workload step is redone (adopting the same workload) so the pipeline
	// never assumes a workload survived the crash.
	idx := func(name string) int {
		return slices.IndexFunc(r.Steps, func(x store.RestoreStep) bool { return x.Name == name })
	}
	if st := r.Steps[idx(stepRestore)].State; b.Method == MethodBase && (st == store.StepRunning || st == store.StepFailed) {
		logf("Resuming on the same staged volume: recovery continues where it stopped")
		for _, n := range []string{stepWorkload, stepRestore, stepVerify} {
			r.Steps[idx(n)] = store.RestoreStep{Name: n, State: store.StepPending}
		}
	} else if st == store.StepRunning || st == store.StepFailed {
		logf("Resuming: the previous attempt stopped while writing data; wiping the staged volume and starting the restore over")
		s.dropArtifacts(ctx, r, t, &w, true)
		for _, n := range []string{stepVolume, stepWorkload, stepRestore, stepVerify} {
			r.Steps[idx(n)] = store.RestoreStep{Name: n, State: store.StepPending}
		}
	} else if r.Steps[idx(stepWorkload)].State == store.StepDone && r.Steps[idx(stepCleanup)].State != store.StepDone {
		r.Steps[idx(stepWorkload)].State = store.StepPending
	}
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for i := range r.Steps {
		st := &r.Steps[i]
		if st.State == store.StepDone || st.State == store.StepSkipped {
			continue
		}
		if cur, err := s.st.GetRestore(ctx, r.ID); err == nil && cur.State == store.RestoreAborted {
			s.dropArtifacts(ctx, r, t, &w, true)
			return nil
		}
		if st.Name == stepVolume && release == nil { // the data steps count against backup.concurrency
			if release, err = s.acquire(ctx); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		r.State, r.Error = restoreStateFor(st.Name), nil
		st.State, st.StartedAt, st.FinishedAt, st.Message = store.StepRunning, &now, nil, ""
		if err := s.saveRestore(ctx, r, &w); err != nil {
			return err
		}
		logf("Step %s", st.Name)
		msg, err := s.restoreStep(ctx, st.Name, r, b, t, &w, logf)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return err // shutdown: the job resumes from this step
			}
			if errors.Is(err, context.DeadlineExceeded) {
				err = problemf("restore_timeout", "The restore took too long", "It was still running after backup.restore.timeout.",
					"Raise backup.restore.timeout, then resume the restore.", err)
			}
			return s.failRestore(ctx, r, &w, b, t, i, err)
		}
		end := time.Now().UTC()
		st.State, st.FinishedAt, st.Message = store.StepDone, &end, msg
		if msg != "" {
			logf("  %s", msg)
		}
		if err := s.saveRestore(ctx, r, &w); err != nil {
			return err
		}
	}
	switch r.Purpose {
	case PurposeTest:
		r.State, r.Resumable = store.RestoreDone, false
		s.testResult(ctx, r, b, nil)
	case PurposeTravel:
		r.State, r.Resumable = store.RestoreReady, false
		logf("Ready: the data is in its new volume")
	default:
		r.State, r.Resumable = store.RestoreReady, false
		logf("Ready: the data is in the staged volume. Review it, then swap (kild backup restores swap %s).", r.ID)
	}
	return s.saveRestore(context.WithoutCancel(ctx), r, &w)
}

func restoreStateFor(step string) string {
	switch step {
	case stepRestore:
		return store.RestoreRestoring
	case stepVerify:
		return store.RestoreVerifying
	}
	return store.RestorePreparing
}

// saveRestore writes a run's progress. One that was aborted meanwhile stays
// aborted: RunRestore cleans up at its next step. One that another run took
// over is not this run's to write any more.
func (s *Service) saveRestore(ctx context.Context, r *store.Restore, w *restoreWork) error {
	raw, _ := json.Marshal(w)
	r.Work = raw
	return s.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetRestore(ctx, r.ID)
		if err != nil || cur.State == store.RestoreAborted {
			return err
		}
		var has restoreWork
		if _ = json.Unmarshal(cur.Work, &has); has.Run != w.Run {
			return errGivenUp
		}
		return tx.UpdateRestore(ctx, r)
	})
}

// permanentCodes cannot be fixed by resuming: start a new restore.
var permanentCodes = []string{"engine_mismatch", "version_mismatch", "backup_gone", "target_gone", "backup_corrupt", "no_volume", "clock_jumped"}

func (s *Service) failRestore(ctx context.Context, r *store.Restore, w *restoreWork, b *store.Backup, t *target, step int, err error) error {
	ctx = context.WithoutCancel(ctx)
	if r.Purpose == PurposeTest { // before its scratch volume goes, and as one that still runs: a crash in between tries again
		if err := s.saveRestore(ctx, r, w); err != nil {
			return err // another run took over: the volume is its own now
		}
	}
	now := time.Now().UTC()
	if step < len(r.Steps) && r.Steps[step].State == store.StepRunning {
		r.Steps[step].State, r.Steps[step].FinishedAt = store.StepFailed, &now
		r.Steps[step].Message = err.Error()
	}
	r.Error = errOf(err, "restore_failed", "The restore failed")
	s.logs.Printf(r.ID, "FAILED: %s. %s Fix: %s", r.Error.What, r.Error.Why, r.Error.Fix)
	r.State, r.Resumable = store.RestoreFailed, !slices.Contains(permanentCodes, r.Error.Code)
	if r.Purpose == PurposeTest {
		if t != nil {
			s.dropArtifacts(ctx, r, t, w, true)
		}
		r.State, r.Resumable = store.RestoreDone, false
		if b != nil {
			s.testResult(ctx, r, b, r.Error)
		}
	}
	return s.saveRestore(ctx, r, w)
}

// testResult records a restore test's outcome on the backup and notifies.
func (s *Service) testResult(ctx context.Context, r *store.Restore, b *store.Backup, fail *store.BackupError) {
	ctx = context.WithoutCancel(ctx)
	res := &store.BackupTestResult{State: "passed", At: time.Now().UTC(), DurationMs: time.Since(r.CreatedAt).Milliseconds(), Message: "Restored and verified into a scratch volume."}
	if v := r.Steps[len(r.Steps)-2].Message; fail == nil && v != "" {
		res.Message = v
	}
	n := Notice{ProjectID: b.ProjectID, EnvironmentID: b.EnvironmentID, ResourceID: b.ResourceID, Kind: "restore_test.passed", Severity: "info",
		Title: "Restore test of " + b.ResourceName + " passed", Body: res.Message}
	if fail != nil {
		res.State, res.Message = "failed", fail.What+". "+fail.Why+" "+fail.Fix
		n.Kind, n.Severity, n.Title, n.Body = "restore_test.failed", "error", "Restore test of "+b.ResourceName+" failed", res.Message
	}
	if _, err := s.change(ctx, b.ID, func(_ store.Tx, b *store.Backup) error { b.RestoreTest = res; return nil }); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("recording the restore test result failed", "backup", b.ID, "err", err)
	}
	s.notify(ctx, n)
}

// restoreStep runs one step and returns a message for the step list.
func (s *Service) restoreStep(ctx context.Context, name string, r *store.Restore, b *store.Backup, t *target, w *restoreWork, logf func(string, ...any)) (string, error) {
	if b.Method == MethodMachine {
		return s.machineStep(ctx, name, r, b, t, w)
	}
	c := s.settings(ctx, t.env.ProjectID, t.env.ID)
	switch name {
	case stepCheck:
		if p := compatible(b, t); p != nil {
			return "", p
		}
		vol, _ := dataVolume(t)
		if w.VolResID == "" {
			w.VolResID = domain.NewID(domain.PrefixResource)
		}
		w.VolKey = deploy.VolumeKey(t.home(), w.VolResID)
		w.WorkloadID, w.Bindings = "kbr-"+safeKey(r.ID), t.bindings
		r.StagedVolumeID = w.VolResID
		if b.Method == MethodBase {
			if s.pitr == nil {
				return "", errNoPITR
			}
			if err := s.baseFits(ctx, r, b, t); err != nil {
				return "", err
			}
		}
		if b.Method == "dump" || b.Method == MethodBase {
			w.Image, w.MountPath = firstOf(t.image, b.Image), vol.MountPath
		} else {
			w.Image, w.MountPath = setHelperImage.Get(s.cfg, c), "/data"
		}
		if _, err := s.st.GetBackupDestination(ctx, b.DestinationID); err != nil {
			return "", problemf("destination_gone", "The backup's destination is gone", "Destination "+b.DestinationID+" was removed from Kild.",
				"Add it back with the same settings (kild backup destinations add), then resume.", err)
		}
		return fmt.Sprintf("%s backup of %s (%s) → %s in %s", firstOf(b.Engine, b.Method), b.ResourceName, humanBytes(b.SizeBytes), t.res.Name, t.env.Name), nil

	case stepPreBackup:
		if r.PreRestoreBackupID == "" && b.Method == MethodBase && t.env.ID == r.SourceEnvironmentID && t.resID == r.SourceResourceID {
			// Its own archive holds the current data, and the old volume stays after a swap.
			if until, ok := s.pitr.Covers(ctx, t.env.ID, t.resID); ok {
				return "Not needed: the continuous archive holds the current data until " + until.UTC().Format(time.RFC3339), nil
			}
		}
		if r.PreRestoreBackupID == "" && s.o.Lost != nil { // nothing can read it, and it stays where it is: the restore writes a new volume
			if why := s.o.Lost(ctx, t.env.ID, t.resID); why != "" {
				return "Not possible: " + why + ". The data there is not touched", nil
			}
		}
		if r.PreRestoreBackupID == "" {
			pb, _, err := s.BackupNow(ctx, Request{EnvironmentID: t.env.ID, ResourceID: t.resID, Trigger: TriggerPreRestore, Note: "Before restore " + r.ID})
			if err != nil {
				return "", s.preBackupFailed(err)
			}
			r.PreRestoreBackupID = pb.ID
			if err := s.saveRestore(ctx, r, w); err != nil {
				return "", err
			}
		}
		for {
			pb, err := s.st.GetBackup(ctx, r.PreRestoreBackupID)
			if err != nil {
				return "", err
			}
			if s.jobs == nil && (pb.State == store.BackupQueued || pb.State == store.BackupRunning) {
				if err := s.Run(ctx, pb); err != nil { // no job runner (tests, tools): run it here
					return "", err
				}
				continue
			}
			switch pb.State {
			case store.BackupSucceeded:
				return "Backup " + pb.ID + " of the current data (" + humanBytes(pb.SizeBytes) + ")", nil
			case store.BackupFailed:
				r.PreRestoreBackupID = "" // a resume tries again
				return "", s.preBackupFailed(problemf(pb.Error.Code, pb.Error.What, pb.Error.Why, pb.Error.Fix, nil))
			}
			if !sleepCtx(ctx, setPoll.Get(s.cfg, c)) {
				return "", ctx.Err()
			}
		}

	case stepVolume:
		v, _, err := s.volumes(t)
		if err != nil {
			return "", err
		}
		vol, _ := dataVolume(t)
		size := volumeSize(t.doc.Resources[vol.Volume])
		if _, err := v.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: w.VolKey, SizeBytes: uint64(max(size, 0)),
			Labels: map[string]string{deploy.LabelProject: t.env.ProjectID, deploy.LabelEnvironment: t.home(), deploy.LabelResource: w.VolResID, LabelBackup: r.ID}}})); err != nil {
			return "", fmt.Errorf("the volume driver could not create the staged volume: %s", connectMsg(err))
		}
		if u, err := v.Usage(ctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: w.VolKey})); err == nil && u.Msg.GetFreeBytes() > 0 && int64(u.Msg.GetFreeBytes()) < b.SizeBytes {
			return "", problemf("disk_full", "Not enough disk space for the restore",
				fmt.Sprintf("The staged volume has %s free and the backup holds %s of data.", humanBytes(int64(u.Msg.GetFreeBytes())), humanBytes(b.SizeBytes)),
				"Free space on the host (old backups: kild backup list; unused images and volumes), or give the volume a larger size, then resume.", nil)
		}
		return "Staged volume " + w.VolKey + " created", nil

	case stepWorkload:
		cc, _, err := s.container(t)
		if err != nil {
			return "", err
		}
		v, _, err := s.volumes(t)
		if err != nil {
			return "", err
		}
		env, cmd := map[string]string{"KILD_DATA": w.MountPath}, sleeper
		var eng *Engine
		if b.Method == "dump" || b.Method == MethodBase {
			eng = EngineByName(b.Engine)
			if env, err = s.openEnvOf(ctx, t); err != nil {
				return "", err
			}
			if eng.Mode == "exec" && b.Method == "dump" {
				cmd = nil // the image's own server, initialised with the target's credentials
			}
		}
		wl, err := s.startWorkload(registry.InProject(ctx, t.env.ProjectID), cc, v, w.WorkloadID, w.Image, env, cmd, w.VolKey, w.MountPath, r.ID, t.resID, runsAs(t), setStartTimeout.Get(s.cfg, c))
		if wl != nil {
			w.Handle = wl.handle
		}
		if err != nil {
			return "", err
		}
		if eng == nil {
			return "Helper " + w.Image + " running", nil
		}
		if b.EngineVersion != "" {
			if got, _, err := execText(ctx, cc, w.Handle, eng.Version, nil, nil); err == nil && got != "" {
				got = strings.Fields(got)[0]
				if b.Method == MethodBase && major(got) > 0 && major(got) != major(b.EngineVersion) {
					if r.Purpose == PurposeTravel {
						return "", otherImage(t, fmt.Sprintf("Its image runs %s %s and the base backup needs %d.", eng.Name, got, major(b.EngineVersion)), b)
					}
					if w.SwapImage != "" {
						return "", problemf("version_mismatch", fmt.Sprintf("The base backup's image runs %s %s, not %s", eng.Name, got, b.EngineVersion),
							"A base backup only starts on its own major version, and the tag it was taken with now points at another one.", "Restore a dump instead (kild backup list).", nil)
					}
					s.dropArtifacts(ctx, r, t, w, false)
					s.baseImage(b, w)
					logf("%s runs %s %s now and the base backup needs %d: using %s", t.res.Name, eng.Name, got, major(b.EngineVersion), w.Image)
					return s.restoreStep(ctx, name, r, b, t, w, logf)
				}
				if want := b.Meta["libc"]; b.Method == MethodBase && want != "" && w.SwapImage == "" {
					if libc, _, err := execText(ctx, cc, w.Handle, ScriptLibc, nil, nil); err == nil && libc != want {
						if r.Purpose == PurposeTravel {
							return "", otherImage(t, fmt.Sprintf("Its image sorts text with %s and the base backup's indexes need %s.", libc, want), b)
						}
						s.dropArtifacts(ctx, r, t, w, false)
						s.baseImage(b, w)
						logf("%s's image sorts text with %s now and the base backup's indexes need %s: using %s", t.res.Name, libc, want, w.Image)
						return s.restoreStep(ctx, name, r, b, t, w, logf)
					}
				}
				if major(got) > 0 && major(got) < major(b.EngineVersion) {
					return "", problemf("version_mismatch", fmt.Sprintf("The target runs %s %s, older than the backup's %s", eng.Name, got, b.EngineVersion),
						"A dump from a newer server often uses features an older one does not have.",
						fmt.Sprintf("Upgrade %s to %s %d or later (its image tag), deploy, and start a new restore.", t.res.Name, eng.Name, major(b.EngineVersion)), nil)
				}
			}
		}
		if eng.Mode == "exec" && b.Method == "dump" {
			if err := s.waitReady(ctx, cc, w.Handle, eng, env, setReadyTimeout.Get(s.cfg, c)); err != nil {
				return "", err
			}
		}
		return fmt.Sprintf("%s running in %s", eng.Name, w.Image), nil

	case stepRestore:
		if b.Method == MethodBase {
			return s.replay(ctx, r, b, t, w, logf)
		}
		return s.restoreData(ctx, r, b, t, w)

	case stepVerify:
		return s.verify(ctx, r, b, t, w, logf)

	case stepCleanup:
		if b.Method == MethodBase && r.Purpose == PurposeRestore {
			until := time.Now().UTC().Add(s.pitr.PreviewFor(ctx, t.env.ProjectID, t.env.ID))
			r.PreviewUntil = &until
			return "The restored copy runs until " + until.Format(time.RFC3339) + " so you can look at it; swapping or aborting stops it", nil
		}
		if b.Method == MethodBase && r.Purpose == PurposeTravel {
			cc, _, err := s.container(t)
			if err != nil {
				return "", err
			}
			if err := s.pitr.StopCopy(ctx, &Workload{Client: cc, Handle: w.Handle}, w.MountPath, r.ID); err != nil {
				logf("The copy did not stop cleanly, so its next start recovers it: %v", err)
			}
		}
		s.dropArtifacts(ctx, r, t, w, r.Purpose == PurposeTest)
		if r.Purpose == PurposeTest {
			return "Scratch workload and volume removed", nil
		}
		return "Throwaway workload removed; the staged volume stays until you swap or abort", nil
	}
	return "", fmt.Errorf("unknown restore step %q", name)
}

// otherImage: a base backup whose image is not the one a run brings back with the data.
func otherImage(t *target, why string, b *store.Backup) *Problem {
	return problemf("version_mismatch", t.res.Name+"'s data does not start with the image it goes back to", why,
		"Restore it by itself first (kild backup restore "+b.ID+"): that brings the right image back with the data.", nil)
}

func (s *Service) preBackupFailed(err error) error {
	p := AsProblem(err, "pre_restore_backup_failed", "The safety backup failed")
	return problemf("pre_restore_backup_failed", "The backup of the current data failed, so nothing was restored",
		"Every restore first backs up what is there now. That backup failed: "+p.What+". "+p.Why, p.Fix+" Then resume the restore.", err)
}

// waitReady polls the engine's readiness check in the workload.
func (s *Service) waitReady(ctx context.Context, cc containerv1connect.ContainerServiceClient, handle string, eng *Engine, env map[string]string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		out, r, err := execText(ctx, cc, handle, eng.Ready, env, nil)
		if err == nil && r.Code == 0 {
			return nil
		}
		last = firstOf(strings.TrimSpace(r.Stderr), strings.TrimSpace(out))
		if err != nil {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return problemf("not_ready", eng.Name+" did not become ready in the restore workload", "After "+timeout.String()+": "+firstOf(last, "no output")+".",
				"Check the target's variables (credentials the image needs), or raise backup.restore.ready_timeout, then resume.", nil)
		}
		if !sleepCtx(ctx, PollInterval(s.cfg)) {
			return ctx.Err()
		}
	}
}

// restoreData streams the backup into the staged volume.
func (s *Service) restoreData(ctx context.Context, r *store.Restore, b *store.Backup, t *target, w *restoreWork) (string, error) {
	cc, _, err := s.container(t)
	if err != nil {
		return "", err
	}
	dst, _, err := s.OpenDestination(ctx, b.DestinationID)
	if err != nil {
		return "", err
	}
	src, err := s.Open(ctx, dst, b.ObjectKey)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	env := map[string]string{"KILD_DATA": w.MountPath}
	line := s.logs.Line(r.ID, "| ")
	var res execResult
	switch b.Method {
	case "dump":
		eng := EngineByName(b.Engine)
		res, err = execIn(ctx, cc, w.Handle, firstOf(b.Meta["restore"], eng.Restore), env, src, nil, line)
		if err == nil && res.Code != 0 {
			err = restoreFailed(eng.Name, eng.Tools, res)
		}
	default:
		tc := newTarCounter()
		res, err = execIn(ctx, cc, w.Handle, `cd "$KILD_DATA" && exec tar -xpf -`, env, io.TeeReader(src, tc), nil, line)
		w.Entries = tc.Close()
		if err == nil && res.Code != 0 {
			err = restoreFailed("tar", "tar", res)
		}
	}
	if err != nil {
		return "", err
	}
	// The command may stop reading before the end (psql ignores trailing
	// comments): read on so the trailer checksum is always verified.
	if _, err := io.Copy(io.Discard, src); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s restored and checksum verified", humanBytes(b.SizeBytes)), nil
}

// replay hands the staged volume to core/pitr, which unpacks the base backup
// and replays the log to the moment.
func (s *Service) replay(ctx context.Context, r *store.Restore, b *store.Backup, t *target, w *restoreWork, logf func(string, ...any)) (string, error) {
	cc, _, err := s.container(t)
	if err != nil {
		return "", err
	}
	env, err := s.openEnvOf(ctx, t)
	if err != nil {
		return "", err
	}
	step := slices.IndexFunc(r.Steps, func(x store.RestoreStep) bool { return x.Name == stepRestore })
	return s.pitr.Restore(ctx, RestoreRun{Restore: r, Base: b, Workload: &Workload{Client: cc, Handle: w.Handle}, MountPath: w.MountPath, Env: env,
		Logf: logf, Line: s.logs.Line(r.ID, "| "), Progress: func(msg string) {
			if r.Steps[step].Message == msg {
				return
			}
			r.Steps[step].Message = msg
			if err := s.saveRestore(ctx, r, w); err != nil {
				s.log.Warn("saving a restore's progress failed", "restore", r.ID, "err", err)
			}
		}})
}

func restoreFailed(what, tools string, r execResult) error {
	tail := lastLines(r.Stderr, 3)
	switch {
	case r.Code == 127:
		return problemf("missing_tools", "The restore tools are missing", "The command was not found (exit 127): "+tail, "Use an image that ships "+tools+".", nil)
	case strings.Contains(r.Stderr, "No space left") || strings.Contains(r.Stderr, "could not extend file") || strings.Contains(r.Stderr, "ENOSPC"):
		return problemf("disk_full", "The disk filled up during the restore", tail, "Free space on the host or give the volume more room, then resume (the staged volume is rewritten from scratch).", nil)
	}
	return problemf("restore_failed", fmt.Sprintf("%s exited with code %d", what, r.Code), firstOf(tail, "It printed nothing on stderr."),
		"Read the full output with `kild backup restores logs <id>`, fix the cause, then resume.", nil)
}

// verify checks the restored data against the facts recorded at backup time.
func (s *Service) verify(ctx context.Context, r *store.Restore, b *store.Backup, t *target, w *restoreWork, logf func(string, ...any)) (string, error) {
	if b.Method != "dump" && b.Method != MethodBase {
		if want := b.Meta["entries"]; want != "" && want != strconv.Itoa(w.Entries) {
			return "", problemf("verify_failed", "The restored files do not match the backup", fmt.Sprintf("The backup lists %s entries; %d were extracted.", want, w.Entries),
				"Resume to restore again; if it repeats, test an older backup.", nil)
		}
		return fmt.Sprintf("%d files and directories restored", w.Entries), nil
	}
	cc, _, err := s.container(t)
	if err != nil {
		return "", err
	}
	eng := EngineByName(b.Engine)
	env := map[string]string{"KILD_DATA": w.MountPath}
	if eng.Mode == "file" {
		if err := s.waitReady(ctx, cc, w.Handle, eng, env, setReadyTimeout.Get(s.cfg, s.settings(ctx, t.env.ProjectID, t.env.ID))); err != nil {
			return "", err
		}
	}
	msg := "Restored"
	if want := b.Meta["facts"]; eng.Facts != "" && want != "" {
		got, res, err := execText(ctx, cc, w.Handle, eng.Facts, env, nil)
		if err != nil {
			return "", err
		}
		if res.Code != 0 {
			return "", problemf("verify_failed", "Could not read the restored data", lastLines(res.Stderr, 3), "Resume to try again; read `kild backup restores logs <id>`.", nil)
		}
		if missing := missingFacts(want, got); len(missing) > 0 {
			return "", problemf("verify_failed", "The restored data does not match the backup", fmt.Sprintf("Expected %s, found %s (missing: %s).", want, firstOf(got, "nothing"), strings.Join(missing, ", ")),
				"Read `kild backup restores logs <id>` for errors during the restore, then resume.", nil)
		}
		msg = "Verified: " + got
	} else if b.Method == MethodBase && r.TargetTime != nil {
		got, _, err := execText(ctx, cc, w.Handle, eng.Facts, env, nil)
		if err != nil {
			return "", err
		}
		msg = "Restored to " + r.TargetTime.UTC().Format(time.RFC3339Nano) + ": " + firstOf(got, "no databases")
	}
	if eng.Post != "" && r.Purpose != PurposeTest {
		res, err := execIn(ctx, cc, w.Handle, eng.Post, env, nil, nil, s.logs.Line(r.ID, "| "))
		if err != nil {
			return "", err
		}
		if res.Code != 0 {
			return "", problemf("post_restore_failed", "The target's credentials could not be re-applied", lastLines(res.Stderr, 3),
				"Apps connect with the target's own password; check its variables, then resume.", nil)
		}
		logf("  re-applied %s's own credentials", t.res.Name)
	}
	return msg, nil
}

// missingFacts lists items of want (comma separated) not in got.
func missingFacts(want, got string) []string {
	have := map[string]bool{}
	for _, x := range strings.Split(strings.TrimSpace(got), ",") {
		have[strings.TrimSpace(x)] = true
	}
	var out []string
	for _, x := range strings.Split(strings.TrimSpace(want), ",") {
		if x = strings.TrimSpace(x); x != "" && !have[x] {
			out = append(out, x)
		}
	}
	return out
}

// dropArtifacts removes the throwaway workload and, with volume, the staged volume.
func (s *Service) dropArtifacts(ctx context.Context, r *store.Restore, t *target, w *restoreWork, volume bool) {
	ctx = context.WithoutCancel(ctx)
	cc, _, cerr := s.container(t)
	v, _, verr := s.volumes(t)
	if cerr == nil {
		if wls, err := workloadsOf(ctx, cc, r.ID); err == nil {
			for _, x := range wls {
				(&workload{c: cc, v: v, id: x.WorkloadId, handle: x.Handle, volKey: w.VolKey}).stop(ctx)
			}
		}
	}
	w.Handle = ""
	if verr == nil && w.VolKey != "" {
		_, _ = v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: w.VolKey, WorkloadId: w.WorkloadID}))
		if volume {
			if _, err := v.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: w.VolKey})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
				s.logs.Printf(r.ID, "Could not delete the staged volume %s: %s (delete it by hand)", w.VolKey, connectMsg(err))
			}
		}
	}
}

// Resume restarts a failed restore from its failed step.
func (s *Service) Resume(ctx context.Context, id string) (*store.Restore, error) {
	var r *store.Restore
	if err := s.st.Tx(ctx, func(tx store.Tx) (err error) { // one read and write: an abort in between would be undone
		if r, err = tx.GetRestore(ctx, id); err != nil {
			return err
		}
		if err := byHand(r); err != nil {
			return err
		}
		if r.State != store.RestoreFailed || !r.Resumable {
			return fmt.Errorf("%w: restore %s is %s and cannot be resumed (only failed, resumable restores can); start a new restore instead", store.ErrConflict, id, r.State)
		}
		r.State, r.Error = store.RestorePreparing, nil
		if err := tx.UpdateRestore(ctx, r); err != nil {
			return err
		}
		return s.enqueueRestore(ctx, tx, r.ID)
	}); err != nil {
		return nil, err
	}
	return r, nil
}

// Abort stops a restore and removes its throwaway workload and staged volume.
func (s *Service) Abort(ctx context.Context, id string) (*store.Restore, error) {
	var r *store.Restore
	if err := s.st.Tx(ctx, func(tx store.Tx) (err error) { // one read and write: a swap in between would keep a volume this deletes
		if r, err = tx.GetRestore(ctx, id); err != nil {
			return err
		}
		if err := byHand(r); err != nil {
			return err
		}
		if r.Terminal() {
			return fmt.Errorf("%w: restore %s is already %s", store.ErrConflict, id, r.State)
		}
		r.State, r.Resumable, r.PreviewUntil = store.RestoreAborted, false, nil
		return tx.UpdateRestore(ctx, r)
	}); err != nil {
		return nil, err
	}
	var w restoreWork
	_ = json.Unmarshal(r.Work, &w)
	if t, err := s.cleanupTarget(ctx, r, &w); err == nil {
		s.dropArtifacts(ctx, r, t, &w, true)
	}
	s.logs.Printf(r.ID, "Aborted; throwaway workload and staged volume removed")
	return r, nil
}

// Swap stages the restored volume as the target's data volume: a changeset
// (by author) that adds the new volume resource and repoints the resource
// at it. Nothing changes until the changeset is reviewed and deployed; the
// old volume stays in the document, detached, until someone deletes it.
// confirm must be the target resource's name.
func (s *Service) Swap(ctx context.Context, id, confirm, author string) (*store.Restore, error) {
	r, err := s.st.GetRestore(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := byHand(r); err != nil {
		return nil, err
	}
	if r.Purpose != PurposeRestore || r.State != store.RestoreReady {
		return nil, fmt.Errorf("%w: restore %s is %s; only a ready restore can be swapped in", store.ErrConflict, id, r.State)
	}
	if strings.TrimSpace(confirm) != r.TargetResourceName {
		return nil, problemf("confirm_mismatch", "Type the resource name to confirm", fmt.Sprintf("Swapping replaces the data %s serves; the confirmation must be %q.", r.TargetResourceName, r.TargetResourceName),
			fmt.Sprintf("Send confirm: %q (CLI: --yes after reading the prompt).", r.TargetResourceName), nil)
	}
	if err := s.StopPreview(ctx, r); err != nil { // the volume must be free for the next deployment
		return nil, err
	}
	var w restoreWork
	_ = json.Unmarshal(r.Work, &w)
	if w.VolResID != "" && w.WorkloadID == deploy.VMWorkload(w.VolResID) {
		return s.swapMachine(ctx, r, &w, author)
	}
	head, err := s.st.GetRevision(ctx, r.TargetEnvironmentID, 0)
	if err != nil {
		return nil, err
	}
	doc := head.Document
	if doc == nil || doc.Resources[r.TargetResourceID] == nil {
		return nil, problemf("target_gone", "The restore target no longer exists", "Resource "+r.TargetResourceID+" was removed from the environment.", "Abort this restore.", nil)
	}
	tres := doc.Resources[r.TargetResourceID]
	oldVol := ""
	if tres.Kind == domain.KindVolume {
		oldVol = r.TargetResourceID
	} else if len(tres.Volumes) > 0 {
		oldVol = tres.Volumes[0].Volume
	}
	old := doc.Resources[oldVol]
	if old == nil {
		return nil, problemf("no_volume", tres.Name+" has no data volume any more", "The volume the restore replaces was removed.", "Abort this restore and start a new one.", nil)
	}
	var nv domain.Resource
	raw, _ := json.Marshal(old)
	_ = json.Unmarshal(raw, &nv)
	nv.Hostname = ""
	nv.Name = fmt.Sprintf("%s (restored %s)", old.Name, ShortID(r.BackupID))
	if err := s.st.Tx(ctx, func(tx store.Tx) error {
		// Stopping the copy took a while: an abort meanwhile deleted the volume.
		if cur, err := readyRestore(ctx, tx, id); err != nil {
			return err
		} else if cur.PreviewUntil != nil {
			return fmt.Errorf("%w: someone started the restored copy of %s again; swap it once more", store.ErrConflict, id)
		}
		if at, err := upgradedAt(ctx, tx, r); err != nil {
			return err
		} else if at.After(r.CreatedAt) {
			return problemf("upgraded_meanwhile", tres.Name+" got another Postgres version after this restore began", "The restored copy has the files of the version before, and the version that runs now does not start with them.",
				"Abort it (kild backup restores abort "+r.ID+") and start the restore again: Kild then prepares the copy for the version that runs.", nil)
		}
		if tres.InHA(domain.HADatabase) { // every member has to start again from this data (core/pgha)
			if s.o.SwapGroup == nil || w.SwapImage != "" {
				return problemf("group_image", tres.Name+" is a high-availability group on another Postgres version", "This backup only starts with "+firstOf(w.SwapImage, "its own image")+", and every member of the group runs the group's image.",
					"Go back to a single Postgres first (kild db ha "+tres.Name+" --revert), then swap this restore in.", nil)
			}
			r.State, nv.Name = store.RestoreSwapped, uniqueName(doc, nv.Name)
			if err := s.o.SwapGroup(ctx, tx, GroupSwap{EnvironmentID: r.TargetEnvironmentID, ResourceID: r.TargetResourceID, RestoreID: r.ID, VolumeID: w.VolResID, Volume: &nv, By: author}); err != nil {
				return err
			}
			if err := tx.UpdateRestore(ctx, r); err != nil {
				return err
			}
			return record(ctx, s.cfg, tx, audit.Entry{Action: "backup.restore.swap", TargetKind: "restore", TargetID: r.ID, TargetName: r.TargetResourceName, Meta: map[string]string{"volume": nv.Name, "environmentId": r.TargetEnvironmentID}})
		}
		cs, next, err := StageSwap(ctx, tx, r.TargetEnvironmentID, author, doc, NewVolume{Old: oldVol, ID: w.VolResID, Volume: &nv})
		if err != nil {
			return err
		}
		nv.Name = next.Resources[w.VolResID].Name
		if w.SwapImage != "" {
			patch, _ := json.Marshal(swapImage(w.SwapImage))
			if _, err := tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: r.TargetResourceID, Op: domain.PatchUpdate, Value: patch}); err != nil {
				return err
			}
		}
		r.State, r.ChangesetID = store.RestoreSwapped, cs.ID
		if err := tx.UpdateRestore(ctx, r); err != nil {
			return err
		}
		env, err := tx.GetEnvironment(ctx, r.TargetEnvironmentID)
		if err != nil {
			return err
		}
		return record(ctx, s.cfg, tx, audit.Entry{Action: "backup.restore.swap", ProjectID: env.ProjectID, TargetKind: "restore", TargetID: r.ID, TargetName: r.TargetResourceName,
			Meta: map[string]string{"changesetId": cs.ID, "volume": nv.Name, "environmentId": env.ID}})
	}); err != nil {
		return nil, err
	}
	if r.ChangesetID == "" {
		s.logs.Printf(r.ID, "Swapped: the group of %s restarts from the restored volume, and its other members copy it.", r.TargetResourceName)
		return r, nil
	}
	s.logs.Printf(r.ID, "Swapped: changeset %s points %s at the restored volume. Review and deploy it to go live.", r.ChangesetID, r.TargetResourceName)
	return r, nil
}

// GroupSwap is a restored volume that takes the place of a high-availability group's data (D360).
type GroupSwap struct {
	EnvironmentID, ResourceID, RestoreID, By string
	VolumeID                                 string           // the restored volume's resource id to be
	Volume                                   *domain.Resource // and that resource
}

func uniqueName(doc *domain.Document, base string) string {
	taken := map[string]bool{}
	for _, r := range doc.Resources {
		taken[strings.ToLower(r.Name)] = true
	}
	name := base
	for i := 2; taken[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s %d", base, i)
	}
	return name
}

// volumeSize is a volume resource's config.sizeBytes (0: driver default).
func volumeSize(r *domain.Resource) int64 {
	var sp struct {
		Config struct {
			SizeBytes int64 `json:"sizeBytes"`
		} `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &sp)
	}
	return sp.Config.SizeBytes
}

// major is a version's leading number ("17.2" → 17; unknown → 0).
func major(v string) int {
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
