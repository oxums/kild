package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
)

func (r *rig) now() *store.Backup {
	r.t.Helper()
	b, _, err := r.svc.BackupNow(r.ctx, Request{EnvironmentID: r.prod.ID, ResourceID: r.dbID})
	must(r.t, err)
	return b
}

func (r *rig) row(id string) *store.Backup {
	r.t.Helper()
	b, err := r.st.GetBackup(r.ctx, id)
	must(r.t, err)
	return b
}

func (r *rig) objects() []string {
	r.t.Helper()
	d, err := r.svc.DefaultDestination(r.ctx)
	must(r.t, err)
	dst, _, err := r.svc.OpenDestination(r.ctx, d.ID)
	must(r.t, err)
	l, err := dst.List(r.ctx, "")
	must(r.t, err)
	var out []string
	for _, o := range l {
		out = append(out, o.Key)
	}
	return out
}

// settle looks for interrupted backups; late: long after it first saw them.
func (r *rig) settle(late bool) {
	r.t.Helper()
	if late {
		for id := range r.svc.orphans {
			r.svc.orphans[id] = time.Now().Add(-time.Hour)
		}
	}
	must(r.t, r.svc.tickJob(r.ctx, nil))
}

// F16: Kild crashes in the job's last attempt. The backup that says it runs
// counts as failed, once no job of any Kild server is left that could do it.
func TestInterruptedBackup(t *testing.T) {
	r := newRig(t)
	r.svc.jobs = jobs.New(r.st, r.svc.cfg)
	b := r.now()
	claim := func(owner string, at time.Duration) *domain.Job {
		t.Helper()
		js, err := r.st.ClaimJobs(r.ctx, owner, []string{JobRun}, 1, time.Now().Add(at), time.Minute)
		must(t, err)
		if len(js) == 0 {
			return nil
		}
		return js[0]
	}
	alive := func(when string) {
		t.Helper()
		r.settle(false)
		r.settle(true)
		if x := r.row(b.ID); x.State != store.BackupQueued && x.State != store.BackupRunning {
			t.Fatalf("%s: %s, %+v", when, x.State, x.Error)
		}
	}
	alive("its job waits")
	job := claim("another server", 0)
	started := time.Now().UTC()
	b = r.row(b.ID)
	b.State, b.StartedAt, b.ObjectKey = store.BackupRunning, &started, objectKey(b)
	must(t, r.st.UpdateBackup(r.ctx, b))
	d, _, err := r.svc.OpenDestination(r.ctx, b.DestinationID)
	must(t, err)
	must(t, d.Put(r.ctx, b.ObjectKey, strings.NewReader("half"), 4))
	alive("another server runs it")
	for i := time.Duration(1); i < 3; i++ { // each crashes, and its lease runs out
		if claim("server "+fmt.Sprint(i), 2*i*time.Minute) == nil {
			t.Fatal("the job is not tried again")
		}
		alive("it is tried again")
	}
	if claim("the last", 10*time.Minute) != nil {
		t.Fatal("a fourth attempt")
	}
	if j, err := r.st.GetJob(r.ctx, job.ID); err != nil || j.State != domain.JobFailed {
		t.Fatalf("job: %+v %v", j, err)
	}
	r.settle(false) // a server that lost its lease may still be at it
	if x := r.row(b.ID); x.State != store.BackupRunning || r.now().ID != b.ID {
		t.Fatalf("given up at once: %s", x.State)
	}
	r.svc.running.Store(b.ID, true)
	r.settle(true)
	if x := r.row(b.ID); x.State != store.BackupRunning {
		t.Fatal("this process runs it, and it counts as failed")
	}
	r.svc.running.Delete(b.ID)
	r.settle(false)
	r.settle(true)
	x := r.row(b.ID)
	if x.State != store.BackupFailed || x.Error == nil || x.Error.Code != "backup_interrupted" || x.Error.Why == "" || x.Error.Fix == "" || x.FinishedAt == nil {
		t.Fatalf("%s: %+v", x.State, x.Error)
	}
	if left := r.objects(); len(left) != 0 {
		t.Fatalf("half a backup is left: %v", left)
	}
	next := r.now()
	if next.ID == b.ID {
		t.Fatal("the old row still stops the next backup")
	}
	must(t, r.svc.Delete(r.ctx, x))
	// One whose job someone cancelled is over, too.
	l, err := r.st.ListJobs(r.ctx, store.JobFilter{Kinds: []string{JobRun}, States: []domain.JobState{domain.JobPending}}, store.Page{Limit: 10})
	must(t, err)
	if len(l.Items) != 1 {
		t.Fatalf("%d jobs", len(l.Items))
	}
	_, err = r.st.CancelJob(r.ctx, l.Items[0].ID)
	must(t, err)
	r.settle(false)
	r.settle(true)
	if x := r.row(next.ID); x.State != store.BackupFailed {
		t.Fatalf("cancelled: %s", x.State)
	}
}

// A backup asked for while the one before it is busy with retention gets a job
// of its own, else it would wait for ever.
func TestBackupWhileTheLastOneCleansUp(t *testing.T) {
	r := newRig(t)
	r.svc.jobs = jobs.New(r.st, r.svc.cfg)
	first := r.now()
	js, err := r.st.ClaimJobs(r.ctx, "me", []string{JobRun}, 1, time.Now(), time.Minute)
	must(t, err)
	if len(js) != 1 {
		t.Fatalf("%d jobs", len(js))
	}
	must(t, r.svc.Run(r.ctx, r.row(first.ID))) // its job did not end yet
	next := r.now()
	busy, err := unfinishedRuns(r.ctx, r.st)
	must(t, err)
	if next.ID == first.ID || !busy[next.ID] {
		t.Fatalf("backup %s has no job: %v", next.ID, busy)
	}
}

// onKey runs something while a backup is being written.
type onKey struct {
	MasterKeys
	f func()
}

func (k *onKey) Primary() (string, []byte) {
	if f := k.f; f != nil {
		k.f = nil
		f()
	}
	return k.MasterKeys.Primary()
}

func (r *rig) during(f func()) (b *store.Backup) {
	r.t.Helper()
	keys := r.svc.o.Keys
	r.svc.o.Keys = &onKey{keys, f}
	defer func() { r.svc.o.Keys = keys }()
	b = r.now()
	must(r.t, r.svc.Run(r.ctx, b))
	return r.row(b.ID)
}

// Someone pins a backup while it runs, or its retention or restore test is written down.
func TestPinSurvivesOtherWriters(t *testing.T) {
	r := newRig(t)
	b := r.during(func() {
		l, err := r.st.ListBackups(r.ctx, store.BackupFilter{States: []store.BackupState{store.BackupRunning}}, store.Page{Limit: 1})
		must(t, err)
		_, err = r.svc.Pin(r.ctx, l.Items[0].ID, true)
		must(t, err)
	})
	if b.State != store.BackupSucceeded || !b.Pinned {
		t.Fatalf("%s, pinned %v", b.State, b.Pinned)
	}
}

// A run that was given up, or taken over, neither writes the row nor leaves its object.
func TestGivenUpRunWritesNothing(t *testing.T) {
	r := newRig(t)
	var id string
	b := r.during(func() {
		l, err := r.st.ListBackups(r.ctx, store.BackupFilter{States: []store.BackupState{store.BackupRunning}}, store.Page{Limit: 1})
		must(t, err)
		id = l.Items[0].ID
		must(t, r.svc.interrupted(r.ctx, id))
	})
	if b.State != store.BackupFailed || b.Error == nil || b.Error.Code != "backup_interrupted" || len(r.objects()) != 0 {
		t.Fatalf("%s %+v, objects %v", b.State, b.Error, r.objects())
	}
	mine := r.now()
	at := time.Now().UTC()
	mine.State, mine.StartedAt = store.BackupRunning, &at
	theirs, later := *mine, at.Add(time.Second)
	theirs.StartedAt = &later
	must(t, r.st.UpdateBackup(r.ctx, &theirs))
	mine.State = store.BackupSucceeded
	if err := r.svc.saveRun(r.ctx, mine); !errors.Is(err, errGivenUp) {
		t.Fatalf("a run that was taken over wrote its result: %v", err)
	}
}

// move changes the default destination's config.
func (r *rig) move(config string) (back func()) {
	r.t.Helper()
	d, err := r.svc.DefaultDestination(r.ctx)
	must(r.t, err)
	set := func(raw json.RawMessage) {
		cur, err := r.st.GetBackupDestination(r.ctx, d.ID)
		must(r.t, err)
		cur.Config = raw
		must(r.t, r.st.UpdateBackupDestination(r.ctx, cur))
	}
	set(json.RawMessage(config))
	return func() { set(d.Config) }
}

// The destination fails while a backup is deleted: it is not offered any more,
// and the next pass deletes the rest.
func TestHalfDeletedBackup(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	back := r.move(`{"path": 5}`)
	if _, err := r.svc.Expire(r.ctx, b.ID, openRestoreStates); err == nil || r.row(b.ID).State != store.BackupSucceeded {
		t.Fatalf("retention gives up a backup at a destination that can't be opened: %v", err)
	}
	if err := r.svc.DeleteByHand(r.ctx, b.ID); err == nil {
		t.Fatal("deleted at a destination that can't be opened")
	}
	if x := r.row(b.ID); !Removing(x) || x.Error.Fix == "" {
		t.Fatalf("%s %+v", x.State, x.Error)
	}
	_, err := r.svc.Pin(r.ctx, b.ID, true)
	wantProblem(t, err, "backup_gone")
	if _, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID}); err == nil {
		t.Fatal("a restore from it starts")
	}
	back()
	must(t, r.svc.pruneJob(r.ctx, nil))
	if _, err := r.st.GetBackup(r.ctx, b.ID); !errors.Is(err, store.ErrNotFound) || len(r.objects()) != 0 {
		t.Fatalf("left: %v %v", err, r.objects())
	}
}

// old adds finished backups, a day apart, oldest first.
func (r *rig) old(n int) (ids []string) {
	r.t.Helper()
	d, err := r.svc.DefaultDestination(r.ctx)
	must(r.t, err)
	for i := range n {
		at := time.Now().UTC().Add(-time.Duration(n-i) * 24 * time.Hour)
		b := &store.Backup{ID: domain.NewID("bkp"), ProjectID: r.prod.ProjectID, EnvironmentID: r.prod.ID, ResourceID: r.dbID, ResourceName: "db", Method: "dump", Engine: "postgres", DestinationID: d.ID,
			State: store.BackupSucceeded, StartedAt: &at, FinishedAt: &at}
		must(r.t, r.st.CreateBackup(r.ctx, b))
		ids = append(ids, b.ID)
	}
	return ids
}

func (r *rig) left(ids []string) (n int) {
	r.t.Helper()
	for _, id := range ids {
		if _, err := r.st.GetBackup(r.ctx, id); err == nil {
			n++
		} else if !errors.Is(err, store.ErrNotFound) {
			r.t.Fatal(err)
		}
	}
	return n
}

// noSettings is a settings table that can't be read right now.
type noSettings struct{ config.Store }

func (noSettings) ListOverrides([]config.Ref) ([]config.Override, error) {
	return nil, errors.New("database is locked")
}

// F1 and F3 for dumps: a workspace's retention counts, and nothing is deleted
// while nobody can say what it is.
func TestWorkspaceRetention(t *testing.T) {
	r := newRig(t)
	p, err := r.st.GetProject(r.ctx, r.prod.ProjectID)
	must(t, err)
	ws := config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID}
	set := func(ref config.Ref, last int) {
		t.Helper()
		must(t, r.svc.cfg.Set(ref, setKeepLast.Key, last, ""))
	}
	for _, k := range []string{setKeepHourly.Key, setKeepDaily.Key, setKeepWeekly.Key, setKeepMonthly.Key} {
		must(t, r.svc.cfg.Set(config.Instance[0], k, 0, ""))
	}
	ids := r.old(8)
	set(ws, 6) // the default is 3
	pol, err := r.svc.PolicyFor(r.ctx, r.prod.ID, r.dbID)
	must(t, err)
	if pol.Retention.KeepLast != 6 {
		t.Fatalf("the policy keeps %d", pol.Retention.KeepLast)
	}
	good := r.svc.cfg
	r.svc.cfg = config.NewResolver(noSettings{r.st.ConfigStore()}, nil)
	wantProblem(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID), "retention_unknown", setKeepLast.Key)
	r.svc.cfg = good
	if n := r.left(ids); n != 8 {
		t.Fatalf("%d of 8 are left, and nobody knew how many to keep", n)
	}
	must(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID))
	if n := r.left(ids); n != 6 {
		t.Fatalf("%d are left, the workspace keeps 6", n)
	}
	set(config.Ref{Scope: config.ScopeEnvironment, ID: r.prod.ID}, 1)
	must(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID))
	if n := r.left(ids); n != 1 {
		t.Fatalf("%d are left, the environment keeps 1", n)
	}
}

// F6 for dumps: the oldest backup's restore is on the second page.
func TestRetentionSeesEveryRestore(t *testing.T) {
	r := newRig(t)
	for _, k := range []string{setKeepHourly.Key, setKeepDaily.Key, setKeepWeekly.Key, setKeepMonthly.Key} {
		must(t, r.svc.cfg.Set(config.Instance[0], k, 0, ""))
	}
	ids := r.old(5)
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		for i := range 501 {
			id := ids[4]
			if i == 0 {
				id = ids[0]
			}
			if err := tx.CreateRestore(r.ctx, &store.Restore{ID: domain.NewID("rst"), Purpose: PurposeTest, BackupID: id, TargetEnvironmentID: r.prod.ID, TargetResourceID: r.dbID, State: store.RestorePreparing}); err != nil {
				return err
			}
		}
		return nil
	}))
	must(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID))
	if r.left(ids[:1]) != 1 || r.left(ids[1:2]) != 0 || r.left(ids) != 4 {
		t.Fatalf("%d are left", r.left(ids))
	}
}

// archives stands in for core/pitr.
type archives struct {
	PITR
	pruned []Archived
}

func (a *archives) Archived(context.Context) ([]Archived, error) {
	return []Archived{{"env_x", "res_x"}, {"env_y", "res_y"}}, nil
}

func (a *archives) Prune(_ context.Context, envID, resID string) error {
	a.pruned = append(a.pruned, Archived{envID, resID})
	return nil
}

// F18: the hourly pass also visits an archive without any backup.
func TestPruneVisitsArchives(t *testing.T) {
	r := newRig(t)
	r.old(1)
	a := &archives{}
	r.svc.SetPITR(a)
	must(t, r.svc.pruneJob(r.ctx, nil))
	if want := []Archived{{r.prod.ID, r.dbID}, {"env_x", "res_x"}, {"env_y", "res_y"}}; !slices.Equal(a.pruned, want) {
		t.Fatalf("visited %v, want %v", a.pruned, want)
	}
}

// F21: a list that is cut off must not look like a whole one.
func TestHalfAList(t *testing.T) {
	f, s3 := startFake(t)
	f.maxKeys, f.noToken = 2, true
	g := &fakeStorage{multipart: true, minPart: 5, buckets: map[string]map[string][]byte{}, uploads: map[string]map[uint32][]byte{}, noToken: true}
	bucket, _ := startStorage(t, g)
	for name, d := range map[string]Destination{"s3": s3, "bucket": bucket} {
		for _, k := range []string{"a/1", "a/2", "a/3"} {
			must(t, d.Put(context.Background(), k, strings.NewReader(k), 3))
		}
		l, err := d.List(context.Background(), "a/")
		if err == nil {
			t.Errorf("%s: %d of 3 objects, and no error", name, len(l))
			continue
		}
		wantProblem(t, err, "list_incomplete")
	}
}

// F22: a server that crashed left a half-written file.
func TestSweepLeftovers(t *testing.T) {
	root := t.TempDir()
	d := &localDest{root: root}
	must(t, d.Put(context.Background(), "a/b.kbk", strings.NewReader("x"), 1))
	old := time.Now().Add(-10 * 24 * time.Hour)
	for name, at := range map[string]time.Time{".upload-old": old, ".upload-new": time.Now(), "b.kbk": old} {
		p := filepath.Join(root, "a", name)
		must(t, os.WriteFile(p, []byte("x"), 0o600))
		must(t, os.Chtimes(p, at, at))
	}
	must(t, d.sweep(context.Background(), 8*24*time.Hour))
	es, err := os.ReadDir(filepath.Join(root, "a"))
	must(t, err)
	var got []string
	for _, e := range es {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, []string{".upload-new", "b.kbk"}) {
		t.Fatalf("left: %v", got)
	}
	must(t, (&localDest{root: filepath.Join(root, "none")}).sweep(context.Background(), time.Hour))
}

// keepLast makes retention keep the newest n backups and nothing else.
func (r *rig) keepLast(n int) {
	r.t.Helper()
	for _, k := range []string{setKeepHourly.Key, setKeepDaily.Key, setKeepWeekly.Key, setKeepMonthly.Key} {
		must(r.t, r.svc.cfg.Set(config.Instance[0], k, 0, ""))
	}
	must(r.t, r.svc.cfg.Set(config.Instance[0], setKeepLast.Key, n, ""))
}

// A backup made while the clock was ahead must not push out every one after it.
func TestBackupsFromTheFuture(t *testing.T) {
	r := newRig(t)
	r.keepLast(2)
	ids := r.old(5)
	for _, id := range ids[:2] {
		b, at := r.row(id), time.Now().UTC().Add(100*24*time.Hour)
		b.FinishedAt = &at
		must(t, r.st.UpdateBackup(r.ctx, b))
	}
	must(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID))
	if r.left(ids[:2]) != 2 || r.left(ids[2:3]) != 0 || r.left(ids[3:]) != 2 {
		t.Fatalf("from the future %d, the oldest %d, the newest two %d", r.left(ids[:2]), r.left(ids[2:3]), r.left(ids[3:]))
	}
}

// Retention finishes what was half deleted, also when the resource or its
// environment is gone. Whole backups of those stay.
func TestHalfDeletedOfADeletedResource(t *testing.T) {
	r := newRig(t)
	ids := r.old(4)
	for i, id := range ids {
		b := r.row(id)
		if b.ResourceID = "res_gone"; i%2 == 1 {
			b.EnvironmentID = "env_gone"
		}
		must(t, r.st.DeleteBackup(r.ctx, id))
		if i < 2 {
			b.State, b.Error = store.BackupFailed, &store.BackupError{Code: codeRemoving}
		}
		must(t, r.st.CreateBackup(r.ctx, b))
	}
	must(t, r.svc.pruneJob(r.ctx, nil))
	if r.left(ids[:2]) != 0 || r.left(ids[2:]) != 2 {
		t.Fatalf("half deleted %d, whole %d", r.left(ids[:2]), r.left(ids[2:]))
	}
	must(t, r.svc.Prune(r.ctx, "env_gone", "res_gone"))
}

// The destination's disk is not mounted: retention waits for it, because a row
// deleted now would leave its object there for ever. A person can still delete.
func TestRetentionWaitsForTheDisk(t *testing.T) {
	r := newRig(t)
	r.keepLast(3)
	a, b, c := r.backup(), r.backup(), r.backup()
	r.keepLast(2)
	empty, err := json.Marshal(map[string]string{"path": t.TempDir()})
	must(t, err)
	back := r.move(string(empty))
	wantProblem(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID), "destination_empty", "touch ")
	if x := r.row(a.ID); x.State != store.BackupSucceeded {
		t.Fatalf("%s %+v", x.State, x.Error)
	}
	must(t, r.svc.DeleteByHand(r.ctx, b.ID))
	back()
	r.keepLast(1)
	must(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID))
	if r.left([]string{a.ID, b.ID}) != 0 || r.left([]string{c.ID}) != 1 {
		t.Fatal("the disk is back, and retention does not go on")
	}
}

// Backups go on while the disk is away. Nothing may land under its mount
// point: the folder would look used, and retention would forget the disk's.
func TestNoBackupIntoTheMountPoint(t *testing.T) {
	r := newRig(t)
	r.keepLast(2)
	a, b := r.backup(), r.backup()
	dir := t.TempDir()
	empty, err := json.Marshal(map[string]string{"path": dir})
	must(t, err)
	back := r.move(string(empty))
	d, err := r.svc.DefaultDestination(r.ctx)
	must(t, err)
	r.svc.TestDestination(r.ctx, d) // writes, and leaves a folder
	for range 2 {
		x := r.now()
		must(t, r.svc.Run(r.ctx, x))
		if x = r.row(x.ID); x.State != store.BackupFailed || x.Error.Code != "destination_empty" {
			t.Fatalf("%s %+v", x.State, x.Error)
		}
	}
	back()
	c := r.backup()
	if r.left([]string{a.ID}) != 0 || r.left([]string{b.ID, c.ID}) != 2 {
		t.Fatal("the disk is back, and retention does not go on")
	}
	// Someone wants the empty folder: any file in it says so.
	r.move(string(empty))
	must(t, os.WriteFile(filepath.Join(dir, "keep"), nil, 0o600))
	r.backup()
}

// A stored retention value that is not valid any more stops deleting, not backing up.
func TestBadRetentionKeepsTheSchedule(t *testing.T) {
	r := newRig(t)
	ref := config.Ref{Scope: config.ScopeEnvironment, ID: r.prod.ID}
	must(t, r.st.ConfigStore().SetOverride(config.Override{Ref: ref, Key: setKeepDaily.Key, Value: json.RawMessage(`20000`), UpdatedAt: time.Now()}))
	r.svc.cfg.Invalidate(ref, setKeepDaily.Key)
	must(t, r.st.PutBackupPolicy(r.ctx, &store.BackupPolicy{EnvironmentID: r.prod.ID, ResourceID: r.dbID, Enabled: true, Schedule: "* * * * *", Method: "auto", Retention: store.BackupRetention{KeepLast: 5}}))
	slot := time.Now().Truncate(time.Minute).Add(time.Minute).Unix()
	if ok, err := r.svc.slotStillDue(r.ctx, slotArgs{r.prod.ID, r.dbID, slot}, false); err != nil || !ok {
		t.Fatalf("no scheduled backup runs: %v %v", ok, err)
	}
	_, err := r.svc.SurePolicyFor(r.ctx, r.prod.ID, r.dbID)
	wantProblem(t, err, "retention_unknown")
}

// Kild is killed while a failed restore test cleans up: the test is still one that runs.
func TestCrashWhileARestoreTestCleansUp(t *testing.T) {
	r := newRig(t)
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: r.backup().ID, Purpose: PurposeTest})
	must(t, err)
	during := ""
	r.at("exec:restore", func() {
		r.at("delete", func() {
			x, err := r.st.GetRestore(r.ctx, rs.ID)
			must(t, err)
			during = x.State
		})
	})
	must(t, r.svc.RunRestore(r.ctx, rs))
	if !slices.Contains(runningStates, during) {
		t.Fatalf("while its workload goes it is %q, and nobody would go on with it", during)
	}
}

// A person can't delete what is pinned or what a restore still reads, also
// when that happened since they looked.
func TestDeleteByHand(t *testing.T) {
	r := newRig(t)
	r.keepLast(9)
	b := r.backup()
	refused := func(want string) {
		t.Helper()
		if err := r.svc.DeleteByHand(r.ctx, b.ID); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want a conflict with %q", err, want)
		}
	}
	_, err := r.svc.Pin(r.ctx, b.ID, true)
	must(t, err)
	refused("kild backup pin " + b.ID + " --off")
	_, err = r.svc.Pin(r.ctx, b.ID, false)
	must(t, err)
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID})
	must(t, err)
	refused("kild backup restores abort " + rs.ID)
	rs.State = store.RestoreFailed
	must(t, r.st.UpdateRestore(r.ctx, rs))
	refused(rs.ID)
	rs.State = store.RestoreReady // it has its own copy
	must(t, r.st.UpdateRestore(r.ctx, rs))
	must(t, r.svc.DeleteByHand(r.ctx, b.ID))
	if len(r.objects()) != 0 {
		t.Fatalf("left: %v", r.objects())
	}
}

// The job runner takes a job a second time when its lease ran out while its
// own process slept. The second run waits, and finds the work done.
func TestSameRunTwiceInOneProcess(t *testing.T) {
	r := newRig(t)
	done := make(chan error, 1)
	b := r.during(func() {
		id := r.objectsOpen()
		was := *r.row(id).StartedAt
		go func() { done <- r.svc.Run(r.ctx, r.row(id)) }()
		time.Sleep(300 * time.Millisecond)
		if at := *r.row(id).StartedAt; !at.Equal(was) {
			t.Error("the second run took the backup from the one that works on it")
		}
	})
	must(t, <-done)
	if b.State != store.BackupSucceeded || len(r.objects()) != 2 {
		t.Fatalf("%s, %v", b.State, r.objects())
	}

	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, Purpose: PurposeTest})
	must(t, err)
	r.at("exec:restore", func() {
		was := r.run(rs.ID)
		go func() { done <- r.svc.RunRestore(r.ctx, &store.Restore{ID: rs.ID}) }()
		time.Sleep(300 * time.Millisecond)
		if r.run(rs.ID) != was {
			t.Error("the second run took the restore from the one that works on it")
		}
	})
	must(t, r.svc.RunRestore(r.ctx, rs))
	must(t, <-done)
}

// objectsOpen is the id of the backup that runs.
func (r *rig) objectsOpen() string {
	r.t.Helper()
	l, err := r.st.ListBackups(r.ctx, store.BackupFilter{States: []store.BackupState{store.BackupRunning}}, store.Page{Limit: 5})
	must(r.t, err)
	if len(l.Items) != 1 {
		r.t.Fatalf("%d backups run", len(l.Items))
	}
	return l.Items[0].ID
}

// at runs f in the middle of an operation of the host, which then fails.
func (r *rig) at(op string, f func()) {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	r.host.crashAt, r.host.onCrash = op, f
}

// run says whose a restore is.
func (r *rig) run(id string) string {
	r.t.Helper()
	x, err := r.st.GetRestore(r.ctx, id)
	must(r.t, err)
	var w restoreWork
	must(r.t, json.Unmarshal(x.Work, &w))
	return w.Run
}

// Another server took a restore over. The run that lost it says nothing about
// it any more, and leaves its volume alone.
func TestRestoreTakenOver(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, Purpose: PurposeTest})
	must(t, err)
	r.at("exec:restore", func() { must(t, r.svc.takeOver(r.ctx, &store.Restore{ID: rs.ID}, nil)) })
	must(t, r.svc.RunRestore(r.ctx, rs))
	x, err := r.st.GetRestore(r.ctx, rs.ID)
	must(t, err)
	var w restoreWork
	must(t, json.Unmarshal(x.Work, &w))
	r.host.mu.Lock()
	vol := r.host.vols[w.VolKey]
	r.host.mu.Unlock()
	if x.State != store.RestoreRestoring || x.Error != nil || vol == nil {
		t.Fatalf("%s %+v, its volume %v", x.State, x.Error, vol)
	}
	must(t, r.svc.RunRestore(r.ctx, x))
	if x, _ = r.st.GetRestore(r.ctx, rs.ID); x.State != store.RestoreDone || r.row(b.ID).RestoreTest.State != "passed" {
		t.Fatalf("the other one: %s %+v", x.State, r.row(b.ID).RestoreTest)
	}
}

// Kild crashed in a restore's last attempt, or someone cancelled its job.
func TestInterruptedRestore(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	r.svc.jobs = jobs.New(r.st, r.svc.cfg)
	start := func(q RestoreRequest) *store.Restore {
		t.Helper()
		q.BackupID = b.ID
		rs, err := r.svc.StartRestore(r.ctx, q)
		must(t, err)
		return rs
	}
	get := func(id string) *store.Restore {
		t.Helper()
		x, err := r.st.GetRestore(r.ctx, id)
		must(t, err)
		return x
	}
	cancel := func() {
		t.Helper()
		l, err := r.st.ListJobs(r.ctx, store.JobFilter{Kinds: []string{JobRestore}, States: []domain.JobState{domain.JobPending}}, store.Page{Limit: 10})
		must(t, err)
		if len(l.Items) != 1 {
			t.Fatalf("%d jobs", len(l.Items))
		}
		_, err = r.st.CancelJob(r.ctx, l.Items[0].ID)
		must(t, err)
	}
	rs := start(RestoreRequest{TargetEnvironmentID: r.staging.ID})
	r.settle(false)
	r.settle(true)
	if x := get(rs.ID); x.State != store.RestorePreparing {
		t.Fatalf("its job waits: %s", x.State)
	}
	cancel()
	r.settle(false)
	if x := get(rs.ID); x.State != store.RestorePreparing {
		t.Fatalf("given up at once: %s", x.State)
	}
	r.settle(true)
	if x := get(rs.ID); x.State != store.RestoreFailed || !x.Resumable || x.Error == nil || x.Error.Code != "restore_interrupted" || !strings.Contains(x.Error.Fix, "resume "+rs.ID) {
		t.Fatalf("%s %v %+v", x.State, x.Resumable, x.Error)
	}
	_, err := r.svc.Resume(r.ctx, rs.ID)
	must(t, err)
	cancel()
	r.svc.jobs = nil // run it here
	must(t, r.svc.RunRestore(r.ctx, get(rs.ID)))
	if x := get(rs.ID); x.State != store.RestoreReady {
		t.Fatalf("resumed: %s %+v", x.State, x.Error)
	}
	_, err = r.svc.Abort(r.ctx, rs.ID)
	must(t, err)

	// A restore test ends as failed, and its scratch volume goes.
	r.svc.jobs = jobs.New(r.st, r.svc.cfg)
	rs = start(RestoreRequest{Purpose: PurposeTest})
	ctx, crash := context.WithCancel(r.ctx)
	r.at("exec:restore", crash)
	if err := r.svc.RunRestore(ctx, rs); err == nil {
		t.Fatal("no crash")
	}
	cancel()
	r.settle(false)
	r.settle(true)
	var w restoreWork
	x := get(rs.ID)
	must(t, json.Unmarshal(x.Work, &w))
	r.host.mu.Lock()
	_, kept := r.host.vols[w.VolKey]
	r.host.mu.Unlock()
	if x.State != store.RestoreDone || r.row(b.ID).RestoreTest.State != "failed" || kept || len(r.leftovers()) != 0 {
		t.Fatalf("%s %+v, volume kept %v, workloads %v", x.State, r.row(b.ID).RestoreTest, kept, r.leftovers())
	}
}

// afterRead runs something right after a restore was read outside a write.
type afterRead struct {
	store.Store
	f func()
}

func (a *afterRead) GetRestore(ctx context.Context, id string) (*store.Restore, error) {
	x, err := a.Store.GetRestore(ctx, id)
	if f := a.f; f != nil {
		a.f = nil
		f()
	}
	return x, err
}

// An abort while someone resumes: the restore must not come back without its volume.
func TestResumeAfterAbort(t *testing.T) {
	r := newRig(t)
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: r.backup().ID, TargetEnvironmentID: r.staging.ID})
	must(t, err)
	rs.State = store.RestoreFailed
	must(t, r.st.UpdateRestore(r.ctx, rs))
	abort := func() {
		x, err := r.st.GetRestore(r.ctx, rs.ID)
		must(t, err)
		x.State, x.Resumable = store.RestoreAborted, false
		must(t, r.st.UpdateRestore(r.ctx, x))
	}
	hook := &afterRead{r.st, abort}
	r.svc.st = hook
	_, _ = r.svc.Resume(r.ctx, rs.ID)
	if hook.f != nil { // it reads in its own write, so the abort comes before or after it
		abort()
	}
	if x, _ := r.st.GetRestore(r.ctx, rs.ID); x.State != store.RestoreAborted {
		t.Fatalf("aborted, and it is %s", x.State)
	}
}

// The next tick is gone, or far away because the clock was ahead when it was booked.
func TestTicksGoOn(t *testing.T) {
	r := newRig(t)
	r.svc.jobs = jobs.New(r.st, r.svc.cfg)
	must(t, r.svc.cfg.Set(config.Instance[0], setTick.Key, 5000, ""))
	ctx, stop := context.WithCancel(r.ctx)
	defer stop()
	must(t, r.svc.Start(ctx))
	ticks := func() []*domain.Job {
		l, err := r.st.ListJobs(r.ctx, store.JobFilter{Kinds: []string{JobTick}, States: []domain.JobState{domain.JobPending}}, store.Page{Limit: 10})
		must(t, err)
		return l.Items
	}
	for _, j := range ticks() {
		_, err := r.st.CancelJob(r.ctx, j.ID)
		must(t, err)
	}
	for end := time.Now().Add(20 * time.Second); len(ticks()) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no tick is booked any more")
		}
	}
}

// A lower number says first what it deletes, and it is what retention then deletes.
func TestLessRetention(t *testing.T) {
	r := newRig(t)
	for _, k := range []string{setKeepHourly.Key, setKeepDaily.Key, setKeepWeekly.Key, setKeepMonthly.Key} {
		must(t, r.svc.cfg.Set(config.Instance[0], k, 0, ""))
	}
	must(t, r.svc.cfg.Set(config.Instance[0], setKeepLast.Key, 0, "")) // everything
	ids := r.old(8)
	less := func(key string, v any) int {
		t.Helper()
		now, err := r.svc.cfg.With(config.Instance[0], key, v)
		must(t, err)
		ls, err := r.svc.Less(r.ctx, now)
		must(t, err)
		n := 0
		for _, l := range ls {
			n += l.Count
			if l.Env != r.prod.ID || l.Resource != r.dbID || time.Since(l.Oldest) < 7*24*time.Hour {
				t.Fatalf("%+v", l)
			}
		}
		return n
	}
	// From everything to anything is less; so is a first rule.
	if a, b, c := less(setKeepLast.Key, 5), less(setKeepLast.Key, nil), less(setKeepLast.Key, 8); a != 3 || b != 5 || c != 0 {
		t.Fatalf("%d, %d, %d go, want 3, 5, 0", a, b, c)
	}
	p := &store.BackupPolicy{EnvironmentID: r.prod.ID, ResourceID: r.dbID, Enabled: true, Schedule: "@daily", Method: "auto", Retention: store.BackupRetention{KeepLast: 6}}
	if l, err := r.svc.LessPolicy(r.ctx, r.prod.ID, r.dbID, p); err != nil || l.Count != 2 {
		t.Fatalf("%+v %v", l, err)
	}
	if n := r.left(ids); n != 8 {
		t.Fatalf("asking deleted %d", 8-n)
	}
	must(t, r.st.PutBackupPolicy(r.ctx, p))
	if n := less(setKeepLast.Key, 1); n != 0 {
		t.Fatalf("%d go, and the database has a policy of its own", n)
	}
	must(t, r.svc.Prune(r.ctx, r.prod.ID, r.dbID))
	if n := r.left(ids); n != 6 {
		t.Fatalf("%d are left, want the 6 it said", n)
	}
}
