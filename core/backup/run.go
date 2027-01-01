package backup

import (
	"archive/tar"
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

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Triggers.
const (
	TriggerSchedule   = "schedule"
	TriggerManual     = "manual"
	TriggerPreRestore = "pre_restore"
	TriggerExport     = "export"
)

// Request asks for one backup.
type Request struct {
	EnvironmentID string
	ResourceID    string
	Note          string
	Trigger       string // default manual
	DestinationID string // "" = the policy's, else the default destination
	ChainID       string // a base backup of this archive instead (core/pitr)
}

type runArgs struct {
	BackupID string `json:"backupId"`
}

// BackupNow queues a backup of one resource and returns it. When one is
// already queued or running for the resource, that one is returned instead
// (created=false): two backups of one resource never run at once.
func (s *Service) BackupNow(ctx context.Context, req Request) (b *store.Backup, created bool, err error) {
	t, err := s.resolve(ctx, req.EnvironmentID, req.ResourceID)
	if err != nil {
		return nil, false, err
	}
	pol, err := s.st.GetBackupPolicy(ctx, req.EnvironmentID, req.ResourceID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}
	destID := req.DestinationID
	if destID == "" && pol != nil {
		destID = pol.DestinationID
	}
	if destID == "" {
		d, err := s.DefaultDestination(ctx)
		if err != nil {
			return nil, false, err
		}
		destID = d.ID
	} else if _, err := s.st.GetBackupDestination(ctx, destID); err != nil {
		return nil, false, fmt.Errorf("backup destination %s: %w", destID, err)
	}
	if req.Trigger == "" {
		req.Trigger = TriggerManual
	}
	method, engine := "", ""
	if plan, perr := PlanFor(firstOf(policyMethod(pol), "auto"), t.res, t.image, false); perr == nil {
		method = plan.Method
		if plan.Engine != nil {
			engine = plan.Engine.Name
		}
	}
	var meta map[string]string
	if req.ChainID != "" { // base backups run beside dumps, one at a time among themselves
		method, engine, meta = MethodBase, "postgres", map[string]string{"chain": req.ChainID}
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.ListBackups(ctx, store.BackupFilter{EnvironmentID: req.EnvironmentID, ResourceID: req.ResourceID,
			States: []store.BackupState{store.BackupQueued, store.BackupRunning}}, store.Page{Limit: 100})
		if err != nil {
			return err
		}
		for _, x := range cur.Items {
			if (x.Method == MethodBase) == (req.ChainID != "") {
				b = x
				return nil
			}
		}
		b = &store.Backup{ID: domain.NewID("bkp"), ProjectID: t.env.ProjectID, EnvironmentID: req.EnvironmentID, ResourceID: req.ResourceID,
			ResourceName: t.res.Name, Method: method, Engine: engine, Image: t.image, Trigger: req.Trigger, Note: strings.TrimSpace(req.Note),
			DestinationID: destID, State: store.BackupQueued, Meta: meta}
		if err := tx.CreateBackup(ctx, b); err != nil {
			return err
		}
		created = true
		if s.jobs == nil {
			return nil
		}
		// Its own key: the job before it may still be busy with retention, and its key would
		// give that job back instead of a new one. Two at once are ruled out by the rows above.
		_, err = jobs.Enqueue(ctx, tx, s.cfg, JobRun, runArgs{BackupID: b.ID}, jobs.UniqueKey("backup:"+b.ID), jobs.MaxAttempts(3))
		return err
	})
	return b, created, err
}

func policyMethod(p *store.BackupPolicy) string {
	if p == nil {
		return ""
	}
	return p.Method
}

func (s *Service) runJob(ctx context.Context, job *domain.Job) error {
	var a runArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	b, err := s.st.GetBackup(ctx, a.BackupID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if b.State == store.BackupSucceeded || b.State == store.BackupFailed {
		return nil
	}
	return s.Run(store.WithActor(ctx, "system"), b)
}

type runKey struct{}

// InRun reports whether ctx is that of a backup's run, and ends with it.
func InRun(ctx context.Context) bool { return ctx.Value(runKey{}) != nil }

// Run executes a queued (or interrupted) backup to the end and records the
// outcome on it. It returns an error only when the outcome could not be
// recorded (the job runner retries then); a failed backup is a recorded state.
func (s *Service) Run(ctx context.Context, b *store.Backup) error {
	done, err := s.alone(ctx, b.ID)
	if err != nil {
		return err
	}
	defer done()
	limit := setTimeout.Get(s.cfg, s.settings(ctx, b.ProjectID, b.EnvironmentID))
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, runKey{}, true), limit)
	defer cancel()
	logf := func(f string, a ...any) { s.logs.Printf(b.ID, f, a...) }
	now := time.Now().UTC()
	started, err := s.change(ctx, b.ID, func(_ store.Tx, cur *store.Backup) error {
		if cur.State != store.BackupQueued && cur.State != store.BackupRunning {
			return errGivenUp
		}
		again := cur.State == store.BackupRunning
		*b = *cur
		cur.State, cur.StartedAt, cur.FinishedAt, cur.Error = store.BackupRunning, &now, nil, nil
		if cur.ObjectKey = objectKey(cur); again { // the run before may live on in another process: never the same object
			cur.ObjectKey = strings.TrimSuffix(cur.ObjectKey, ".kbk") + "-" + strconv.FormatInt(now.UnixMilli(), 10) + ".kbk"
		}
		return nil
	})
	if errors.Is(err, errGivenUp) {
		return nil
	}
	if err != nil {
		return err
	}
	if b.State == store.BackupRunning {
		logf("Resuming after an interruption: starting the backup over")
		if err := s.deleteObject(ctx, b); err != nil {
			logf("What the interrupted run wrote was not removed, delete %s at the destination by hand: %v", b.ObjectKey, err)
		}
	}
	*b = *started
	logf("Backup %s of %s (%s) started", b.ID, firstOf(b.ResourceName, b.ResourceID), b.Trigger)
	res, err := s.execute(ctx, b, logf)
	if err != nil && ctx.Err() == nil && !errors.Is(err, errGivenUp) && s.o.Failover != nil && s.o.Failover(ctx, b.EnvironmentID, b.ResourceID, now) {
		logf("The database failed over to another machine meanwhile (%v). Starting over on the new primary", err)
		if derr := s.deleteObject(ctx, b); derr != nil {
			logf("What was written so far was not removed yet: %v", derr) // the same object is written again
		}
		res, err = s.execute(ctx, b, logf)
	}
	if errors.Is(err, errGivenUp) {
		return s.disown(ctx, b, logf)
	}
	end := time.Now().UTC()
	b.FinishedAt = &end
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		return err // shutdown: stays running, the job runs it again
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = problemf("backup_timeout", "The backup took too long", "It was still running after backup.timeout ("+limit.String()+").",
				"Raise backup.timeout for this environment, or make the data smaller (retention in the database itself).", err)
		}
		b.State, b.Error = store.BackupFailed, errOf(err, "backup_failed", "The backup failed")
		logf("FAILED: %s — %s Fix: %s", b.Error.What, b.Error.Why, b.Error.Fix)
		if derr := s.deleteObject(context.WithoutCancel(ctx), b); derr == nil { // nothing half-written stays behind
			b.ObjectKey = ""
		}
		if uerr := s.saveRun(context.WithoutCancel(ctx), b); errors.Is(uerr, errGivenUp) {
			return s.disown(ctx, b, logf)
		} else if uerr != nil {
			return uerr
		}
		s.runFailed(context.WithoutCancel(ctx), b)
		return nil
	}
	b.State, b.SizeBytes, b.StoredBytes, b.SHA256, b.KeyID = store.BackupSucceeded, res.PlainBytes, res.StoredBytes, res.SHA256, res.KeyID
	logf("Done in %s: %d bytes of data, %d stored (encrypted with master key %s)", end.Sub(*b.StartedAt).Round(time.Millisecond), res.PlainBytes, res.StoredBytes, res.KeyID)
	if err := s.saveRun(context.WithoutCancel(ctx), b); errors.Is(err, errGivenUp) {
		return s.disown(ctx, b, logf)
	} else if err != nil {
		return err
	}
	if b.Method == MethodBase && s.pitr != nil {
		s.pitr.BaseDone(context.WithoutCancel(ctx), b)
	}
	if err := s.Prune(ctx, b.EnvironmentID, b.ResourceID); err != nil {
		logf("Retention pass failed (will retry with the next pass): %v", err)
	}
	return nil
}

// runFailed tells whoever cares about a failed run.
func (s *Service) runFailed(ctx context.Context, b *store.Backup) {
	if b.Method == MethodBase { // core/pitr tries again and tells people once per streak
		if s.pitr != nil {
			s.pitr.BaseDone(ctx, b)
		}
		return
	}
	if b.Trigger == TriggerSchedule {
		s.notify(ctx, Notice{ProjectID: b.ProjectID, EnvironmentID: b.EnvironmentID, ResourceID: b.ResourceID, Kind: "backup.failed", Severity: "error",
			Title: "Backup of " + b.ResourceName + " failed", Body: b.Error.What + ". " + b.Error.Why + " " + b.Error.Fix})
	}
}

// disown ends a run whose row went on without it: what it wrote is nobody's.
func (s *Service) disown(ctx context.Context, b *store.Backup, logf func(string, ...any)) error {
	logf("This run was given up while it went on: another one took over, or the backup counts as failed. What it wrote is removed")
	if err := s.deleteObject(context.WithoutCancel(ctx), b); err != nil {
		s.log.Warn("the object of a backup that was given up was not removed", "backup", b.ID, "object", b.ObjectKey, "err", err)
	}
	return nil
}

// objectKey is where a backup's object lives at its destination.
func objectKey(b *store.Backup) string {
	return fmt.Sprintf("%s/%s/%s/%s.kbk", safeKey(firstOf(b.ProjectID, "project")), safeKey(b.EnvironmentID), safeKey(b.ResourceID), safeKey(b.ID))
}

// execute runs the method and uploads the object.
func (s *Service) execute(ctx context.Context, b *store.Backup, logf func(string, ...any)) (WriteResult, error) {
	t, err := s.resolve(ctx, b.EnvironmentID, b.ResourceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return WriteResult{}, problemf("resource_gone", "The resource no longer exists", err.Error()+".", "Nothing to back up; delete this backup.", err)
		}
		return WriteResult{}, err
	}
	b.ProjectID, b.ResourceName = t.env.ProjectID, t.res.Name
	if b.Method == MethodBase {
		return s.base(ctx, b, logf)
	}
	pol, err := s.st.GetBackupPolicy(ctx, b.EnvironmentID, b.ResourceID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return WriteResult{}, err
	}
	method := firstOf(policyMethod(pol), "auto")
	snapshots := false
	if method == "snapshot" || (method == "auto" && t.res.Kind == domain.KindVolume) {
		snapshots = s.snapshotsFor(ctx, t)
	}
	plan, perr := PlanFor(method, t.res, t.image, snapshots)
	if perr != nil {
		return WriteResult{}, perr
	}
	if plan.Method == "archive" {
		if p := s.liveDatabaseOn(ctx, t); p != nil {
			return WriteResult{}, p
		}
	}
	b.Method = plan.Method
	if plan.Engine != nil {
		b.Engine = plan.Engine.Name
	}
	logf("Method: %s. %s", plan.Method, plan.Reason)
	dst, d, err := s.OpenDestination(ctx, b.DestinationID)
	if err != nil {
		return WriteResult{}, err
	}
	if err := s.ready(ctx, dst, d); err != nil {
		return WriteResult{}, err
	}
	b.DestinationID = d.ID
	h := &Header{BackupID: b.ID, Method: plan.Method, Engine: b.Engine, Image: t.image, ProjectID: b.ProjectID, EnvID: b.EnvironmentID,
		ResourceID: b.ResourceID, Resource: b.ResourceName, Meta: map[string]string{}}
	if vol, ok := dataVolume(t); plan.Method != "dump" && ok {
		h.Meta[MetaVolume] = deploy.VolumeKey(t.env.ID, vol.Volume)
	} else if len(t.snap.Volumes) > 0 { // a dump is of what runs, whatever the settings say by now
		h.Meta[MetaVolume] = deploy.VolumeKey(t.env.ID, t.snap.Volumes[0].VolumeID)
	}
	if err := s.saveRun(ctx, b); err != nil { // the method and destination show while it runs
		return WriteResult{}, err
	}
	logf("Writing to destination %q (%s) as %s", d.Name, d.Kind, b.ObjectKey)
	var res WriteResult
	switch plan.Method {
	case "dump":
		res, err = s.dump(ctx, t, plan.Engine, dst, b, h, logf)
	case "archive":
		res, err = s.archive(ctx, t, dst, b, h, "", logf)
	case "snapshot":
		res, err = s.snapshotArchive(ctx, t, dst, b, h, logf)
	case MethodMachine:
		res, err = s.machine(ctx, t, dst, b, h, logf)
	}
	if err != nil {
		return res, err
	}
	b.Meta, b.EngineVersion, b.Image = h.Meta, h.EngineVer, t.image
	s.writeManifest(ctx, dst, b, h, res)
	return res, nil
}

// MetaVolume in a backup's Meta is the driver's name of the volume it was read
// from. After going back in time a resource has another one, and its older
// backups are not of what came after (core/timetravel).
const MetaVolume = "volume"

// base runs a base backup through core/pitr, into an object like any other.
func (s *Service) base(ctx context.Context, b *store.Backup, logf func(string, ...any)) (WriteResult, error) {
	if s.pitr == nil {
		return WriteResult{}, errNoPITR
	}
	l, err := s.Live(ctx, b.EnvironmentID, b.ResourceID)
	if err != nil {
		return WriteResult{}, err
	}
	dst, d, err := s.OpenDestination(ctx, b.DestinationID)
	if err != nil {
		return WriteResult{}, err
	}
	if err := s.ready(ctx, dst, d); err != nil {
		return WriteResult{}, err
	}
	b.DestinationID = d.ID
	if err := s.saveRun(ctx, b); err != nil {
		return WriteResult{}, err
	}
	logf("Writing to destination %q (%s) as %s", d.Name, d.Kind, b.ObjectKey)
	h := &Header{BackupID: b.ID, Method: MethodBase, Engine: b.Engine, Image: l.Image, ProjectID: b.ProjectID, EnvID: b.EnvironmentID,
		ResourceID: b.ResourceID, Resource: b.ResourceName, Meta: map[string]string{"chain": b.Meta["chain"], "tag": l.Tag}}
	res, err := s.pitr.Base(ctx, l, b, h, func() (*Sink, error) { return s.NewSink(ctx, dst, b.ObjectKey, h, true) }, logf)
	if err != nil {
		return res, err
	}
	b.Meta, b.EngineVersion, b.Image = h.Meta, h.EngineVer, l.Image
	s.writeManifest(ctx, dst, b, h, res)
	return res, nil
}

// manifest is the cleartext sidecar next to each object (<key>.json): what
// a fresh host lists before it has a catalog. It holds no key material and
// no plaintext checksum.
type manifest struct {
	Header      Header    `json:"header"`
	StoredBytes int64     `json:"storedBytes"`
	PlainBytes  int64     `json:"plainBytes"`
	FinishedAt  time.Time `json:"finishedAt"`
}

func (s *Service) writeManifest(ctx context.Context, dst Destination, b *store.Backup, h *Header, res WriteResult) {
	m := manifest{Header: *h, StoredBytes: res.StoredBytes, PlainBytes: res.PlainBytes, FinishedAt: time.Now().UTC()}
	m.Header.WrappedKey = nil
	raw, _ := json.MarshalIndent(m, "", "  ")
	if err := dst.Put(ctx, b.ObjectKey+".json", strings.NewReader(string(raw)), int64(len(raw))); err != nil {
		s.logs.Printf(b.ID, "Could not write the manifest %s.json (the backup itself is fine): %v", b.ObjectKey, err)
	}
}

// dump streams the engine's dump from the running workload into dest.
func (s *Service) dump(ctx context.Context, t *target, eng *Engine, dst Destination, b *store.Backup, h *Header, logf func(string, ...any)) (WriteResult, error) {
	c, _, err := s.container(t)
	if err != nil {
		return WriteResult{}, err
	}
	w, err := s.runningWorkload(ctx, c, t)
	if err != nil {
		return WriteResult{}, err
	}
	if v, _, err := execText(ctx, c, w.Handle, eng.Version, nil, nil); err == nil && v != "" {
		h.EngineVer = strings.Fields(v)[0]
		logf("%s %s in workload %s", eng.Name, h.EngineVer, w.Handle)
	}
	if eng.Facts != "" {
		if f, r, err := execText(ctx, c, w.Handle, eng.Facts, nil, nil); err == nil && r.Code == 0 {
			h.Meta["facts"] = f
			logf("Contents: %s", f)
		}
	}
	if def := EngineByName(eng.Name); def != nil && eng.Restore != def.Restore {
		h.Meta["restore"] = eng.Restore // the template's own format (pg_dump -Fc…): restores must read it back the same way
	}
	sink, err := s.NewSink(ctx, dst, b.ObjectKey, h, !eng.Compressed)
	if err != nil {
		return WriteResult{}, err
	}
	r, err := execIn(ctx, c, w.Handle, eng.Dump, nil, nil, sink, s.logs.Line(b.ID, "| "))
	if err == nil && r.Code != 0 {
		err = dumpFailed(eng, t, r)
	}
	if err != nil {
		sink.Abort(err)
		return WriteResult{}, err
	}
	return sink.Close()
}

func dumpFailed(eng *Engine, t *target, r execResult) error {
	if r.Code == 127 {
		return problemf("missing_tools", "The image has no "+eng.Tools,
			fmt.Sprintf("The dump command was not found in %s (exit 127): %s", firstOf(t.image, "the image"), lastLine(r.Stderr)),
			"Use an image that ships them (the official "+eng.Name+" images do), or add an x-kild backup block {dump, restore} with commands that exist in the image.", nil)
	}
	return problemf("dump_failed", fmt.Sprintf("The %s dump failed (exit code %d)", eng.Name, r.Code), firstOf(lastLines(r.Stderr, 3), "It printed nothing on stderr."),
		"Read the full output with `kild backup logs <id>`, fix the cause in the database (credentials in its variables, disk space), and run the backup again.", nil)
}

func lastLine(s string) string { return lastLines(s, 1) }

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " ⏎ "))
}

// tarCounter counts the entries of a tar stream written to it (verify data).
type tarCounter struct {
	pw   *io.PipeWriter
	done chan int
}

func newTarCounter() *tarCounter {
	pr, pw := io.Pipe()
	tc := &tarCounter{pw: pw, done: make(chan int, 1)}
	go func() {
		n := 0
		tr := tar.NewReader(pr)
		for {
			if _, err := tr.Next(); err != nil {
				break
			}
			n++
		}
		_, _ = io.Copy(io.Discard, pr)
		tc.done <- n
	}()
	return tc
}

func (tc *tarCounter) Write(p []byte) (int, error) { return tc.pw.Write(p) }
func (tc *tarCounter) Close() int                  { _ = tc.pw.Close(); return <-tc.done }

// archive tars a volume. volKeyOverride archives another driver volume (a
// snapshot clone) through a helper workload.
func (s *Service) archive(ctx context.Context, t *target, dst Destination, b *store.Backup, h *Header, volKeyOverride string, logf func(string, ...any)) (WriteResult, error) {
	vol, ok := dataVolume(t)
	if !ok {
		return WriteResult{}, problemf("no_volume", t.res.Name+" has no volume", "There is nothing on disk to archive.", "Attach a volume, or back up the database with method dump.", nil)
	}
	c, _, err := s.container(t)
	if err != nil {
		return WriteResult{}, err
	}
	handle, mount, stop, err := s.archiveSource(ctx, c, t, vol, volKeyOverride, b.ID, logf)
	if err != nil {
		return WriteResult{}, err
	}
	defer stop()
	sink, err := s.NewSink(ctx, dst, b.ObjectKey, h, true)
	if err != nil {
		return WriteResult{}, err
	}
	tc := newTarCounter()
	r, err := execIn(ctx, c, handle, `cd "$KILD_DATA" && exec tar -cf - .`, map[string]string{"KILD_DATA": mount}, nil, io.MultiWriter(sink, tc), s.logs.Line(b.ID, "| "))
	entries := tc.Close()
	if err == nil && r.Code != 0 {
		err = problemf("archive_failed", fmt.Sprintf("tar failed (exit code %d)", r.Code), firstOf(lastLines(r.Stderr, 3), "No output."),
			"Check that the image has tar (busybox and most distro images do; set backup.helper.image otherwise) and read `kild backup logs <id>`.", nil)
	}
	if err != nil {
		sink.Abort(err)
		return WriteResult{}, err
	}
	h.Meta["entries"] = strconv.Itoa(entries)
	logf("Archived %d files and directories", entries)
	return sink.Close()
}

// archiveSource finds where to run tar: a running workload that mounts the
// volume (any resource attaching it), else a helper workload with the volume
// leased to it. stop releases the helper.
func (s *Service) archiveSource(ctx context.Context, c containerv1connect.ContainerServiceClient, t *target, vol domain.VolumeAttachment, volKeyOverride, owner string,
	logf func(string, ...any)) (handle, mount string, stop func(), err error) {
	noop := func() {}
	if volKeyOverride == "" {
		serving, err := s.st.ServingDeployments(ctx, t.env.ID)
		if err != nil {
			return "", "", noop, err
		}
		holders := attachedBy(t.doc, vol.Volume)
		slices.Sort(holders)
		for _, rid := range holders {
			d := serving[rid]
			if d == nil {
				continue
			}
			ht := &target{env: t.env, doc: t.doc, resID: rid, res: t.doc.Resources[rid], dep: d, snap: deploy.ReadSnapshot(d)}
			if w, err := s.runningWorkload(ctx, c, ht); err == nil {
				for _, m := range ht.res.Volumes {
					if m.Volume == vol.Volume {
						logf("Archiving through %s's running workload (mounted at %s)", ht.res.Name, m.MountPath)
						return w.Handle, m.MountPath, noop, nil
					}
				}
			}
		}
	}
	v, _, err := s.volumes(t)
	if err != nil {
		return "", "", noop, err
	}
	key := firstOf(volKeyOverride, deploy.VolumeKey(t.env.ID, vol.Volume))
	wid := "kbk-" + safeKey(owner)
	set := s.settings(ctx, t.env.ProjectID, t.env.ID)
	logf("No running workload mounts the volume: starting a helper (%s)", setHelperImage.Get(s.cfg, set))
	w, err := s.startWorkload(registry.InProject(ctx, t.env.ProjectID), c, v, wid, setHelperImage.Get(s.cfg, set), nil, sleeper, key, "/data", owner, t.resID, runsAs(t), setStartTimeout.Get(s.cfg, set))
	if err != nil {
		w.stop(ctx)
		return "", "", noop, err
	}
	return w.handle, "/data", func() { w.stop(ctx) }, nil
}

// sleeper keeps a throwaway workload alive until it is stopped.
var sleeper = []string{"/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"}

// snapshotArchive snapshots the volume, clones the snapshot into a temporary
// volume and archives the clone, so a running workload keeps writing while
// the archive reads a crash-consistent copy.
func (s *Service) snapshotArchive(ctx context.Context, t *target, dst Destination, b *store.Backup, h *Header, logf func(string, ...any)) (WriteResult, error) {
	vol, ok := dataVolume(t)
	if !ok {
		return WriteResult{}, problemf("no_volume", t.res.Name+" has no volume", "There is nothing to snapshot.", "Attach a volume first.", nil)
	}
	v, _, err := s.volumes(t)
	if err != nil {
		return WriteResult{}, err
	}
	key := deploy.VolumeKey(t.env.ID, vol.Volume)
	snapID := "kbk-" + safeKey(b.ID)
	cloneKey := "kbk-clone-" + safeKey(b.ID)
	bg := context.WithoutCancel(ctx)
	if _, err := v.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: key, SnapshotId: snapID, Labels: map[string]string{"kild/reason": "backup", LabelBackup: b.ID}})); err != nil {
		return WriteResult{}, problemf("snapshot_failed", "The volume driver could not take a snapshot", connectMsg(err), "Check the driver's health in Settings → Components, or use method archive.", err)
	}
	defer func() {
		_, _ = v.DeleteSnapshot(bg, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: snapID}))
	}()
	logf("Snapshot %s taken", snapID)
	if _, err := v.Clone(ctx, connect.NewRequest(&volumev1.CloneRequest{SnapshotId: snapID, Spec: &volumev1.VolumeSpec{VolumeId: cloneKey,
		Labels: map[string]string{LabelBackup: b.ID}}})); err != nil {
		return WriteResult{}, problemf("snapshot_clone_failed", "The snapshot could not be mounted for archiving", connectMsg(err), "Check the volume driver, or use method archive.", err)
	}
	defer func() { _, _ = v.Delete(bg, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: cloneKey})) }()
	return s.archive(ctx, t, dst, b, h, cloneKey, logf)
}

// snapshotsFor asks the target's volume driver whether it takes snapshots.
func (s *Service) snapshotsFor(ctx context.Context, t *target) bool {
	v, _, err := s.volumes(t)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	return err == nil && res.Msg.GetCapabilities().GetSnapshots()
}

func (s *Service) notify(ctx context.Context, n Notice) {
	if s.o.Notify != nil {
		s.o.Notify(ctx, n)
	}
}

// imageOfDeployment is what a deployment runs.
func imageOfDeployment(d *domain.Deployment) string {
	snap := deploy.ReadSnapshot(d)
	return firstOf(d.ImageDigest, snap.Image)
}

func sortedIDs(doc *domain.Document) []string {
	ids := make([]string, 0, len(doc.Resources))
	for id := range doc.Resources {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// workloadsOf lists throwaway workloads owned by a run (restores resume and abort with it).
func workloadsOf(ctx context.Context, c containerv1connect.ContainerServiceClient, owner string) ([]*containerv1.Workload, error) {
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelBackup: owner}}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Workloads, nil
}

// liveDatabaseOn refuses archiving a volume a running database writes to:
// a file copy of a live data directory is usually corrupt.
func (s *Service) liveDatabaseOn(ctx context.Context, t *target) *Problem {
	if t.res.Kind != domain.KindVolume {
		return nil
	}
	serving, err := s.st.ServingDeployments(ctx, t.env.ID)
	if err != nil {
		return nil // the archive step reports store errors itself
	}
	for _, rid := range attachedBy(t.doc, t.resID) {
		d := serving[rid]
		if d == nil {
			continue
		}
		holder := t.doc.Resources[rid]
		if eng, _ := Detect(holder, firstOf(imageOfDeployment(d), specOf(holder).Source.Image)); eng != nil {
			return problemf("live_database_archive", "A file copy of a running database is refused",
				fmt.Sprintf("%s (%s) is running on this volume. Copying the files of a live database directory gives a backup that is usually corrupt.", holder.Name, eng.Name),
				"Back up "+holder.Name+" itself (a consistent "+eng.Name+" dump), or bind the volume to a driver with snapshots and use method snapshot.", nil)
		}
	}
	return nil
}
