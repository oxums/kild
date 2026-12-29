package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Seam to core/pitr (D351, point-in-time recovery for Postgres). core/pitr
// imports this package, so what this package needs of it goes through the
// PITR interface, set once at start.

const (
	// MethodBase is a Postgres base backup of a continuous archive: a row in
	// the catalog like a dump, kept and restored by core/pitr.
	MethodBase = "base"
	// MethodWAL is one piece of the write-ahead log (an object header's
	// method only: pieces have no catalog row).
	MethodWAL = "wal"
)

// PITR is what backups and restores ask of core/pitr.
type PITR interface {
	// Base writes a base backup of l: open starts the object once the facts in h are known.
	Base(ctx context.Context, l *Live, b *store.Backup, h *Header, open func() (*Sink, error), logf func(string, ...any)) (WriteResult, error)
	// BaseDone runs after a base backup ended; b.State says how.
	BaseDone(ctx context.Context, b *store.Backup)
	// Plan picks the base backup a restore of the resource to at starts from.
	// chainID "" is the newest archive that holds at.
	Plan(ctx context.Context, envID, resID, chainID string, at time.Time) (*store.Backup, error)
	// Need is how many bytes the staged volume holds at most while r recovers.
	Need(ctx context.Context, r *store.Restore, b *store.Backup) (int64, error)
	// Covers reports until when the running archive holds the resource's
	// current data; ok is false when it does not hold it right now.
	Covers(ctx context.Context, envID, resID string) (until time.Time, ok bool)
	// Restore unpacks the base into the staged volume and replays the log to the moment.
	Restore(ctx context.Context, run RestoreRun) (string, error)
	// StartCopy starts Postgres on an already recovered staged volume; StopCopy
	// stops it cleanly.
	StartCopy(ctx context.Context, w *Workload, mount, restoreID string) error
	StopCopy(ctx context.Context, w *Workload, mount, restoreID string) error
	// Try opens a copy of l's data directory that was made while l ran: w only
	// sleeps, on its volume. Postgres starts cut off from the world like a restored
	// copy, check runs, and it stops cleanly. A member of a high-availability group
	// is a plain server afterwards. set are the settings l's command line gives it.
	Try(ctx context.Context, l *Live, w *Workload, id string, set map[string]string, check func() error) error
	// PreviewFor is how long a restored copy stays open to look at.
	PreviewFor(ctx context.Context, projectID, envID string) time.Duration
	// Still is Plan inside the write that starts the restore: retention may have
	// removed what Plan found. It only reads what st holds.
	Still(ctx context.Context, st store.Ops, envID, resID, chainID string, at time.Time) (*store.Backup, error)
	// Prune applies the archive's retention to the resource.
	Prune(ctx context.Context, envID, resID string) error
	// Archived are the resources with an archive, whether they have a backup or not.
	Archived(ctx context.Context) ([]Archived, error)
}

// Archived is a resource with a continuous archive.
type Archived struct{ EnvironmentID, ResourceID string }

// SetPITR connects core/pitr. Call it before the job runner starts.
func (s *Service) SetPITR(p PITR) { s.pitr = p }

var errNoPITR = problemf("pitr_unavailable", "Point-in-time recovery is not running on this server", "This is a base backup of a continuous archive, and the part of Kild that reads those is not loaded.",
	"Restart the Kild server. If it stays, restore a dump instead (kild backup list).", nil)

// RestoreRun is one point-in-time restore for core/pitr to carry out.
type RestoreRun struct {
	Restore   *store.Restore
	Base      *store.Backup
	Workload  *Workload
	MountPath string
	Env       map[string]string // the workload's own variables
	Logf      func(string, ...any)
	Line      func(string)
	Progress  func(string) // shown on the running step
}

// Live is a resource as it runs now.
type Live struct {
	ProjectID, EnvironmentID, ResourceID string
	Name                                 string
	Image                                string // what runs, by digest when known
	Tag                                  string // the image as the project names it
	DeploymentID                         string // "" when not deployed
	Asleep                               bool
	VolumeKey, MountPath                 string // the data volume; empty without one
	Postgres                             bool
	// Member is the resource whose container this is: ResourceID, or the member of
	// its high-availability group that takes the writes now (D360). It changes with
	// a failover, and the volume with it.
	Member string
	Group  bool

	svc *Service
	t   *target
}

// Live resolves a resource of an environment. A resource that is gone is store.ErrNotFound.
func (s *Service) Live(ctx context.Context, envID, resID string) (*Live, error) {
	return s.live(ctx, envID, resID, true)
}

// LiveMember is Live for one member of a group, whether it is the primary or not.
func (s *Service) LiveMember(ctx context.Context, envID, resID string) (*Live, error) {
	return s.live(ctx, envID, resID, false)
}

// LiveMembers is LiveMember for several resources of one environment, with one
// set of reads. A resource that is gone is not in the answer.
func (s *Service) LiveMembers(ctx context.Context, envID string, ids []string) (map[string]*Live, error) {
	in, err := s.envNow(ctx, envID)
	if err != nil {
		return nil, err
	}
	out := map[string]*Live{}
	for _, id := range ids {
		t, err := s.resolveIn(ctx, in, id, false)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[id] = s.liveAt(t)
	}
	return out, nil
}

func (s *Service) live(ctx context.Context, envID, resID string, follow bool) (*Live, error) {
	t, err := s.resolveAs(ctx, envID, resID, follow)
	if err != nil {
		return nil, err
	}
	return s.liveAt(t), nil
}

func (s *Service) liveAt(t *target) *Live {
	envID := t.env.ID
	l := &Live{ProjectID: t.env.ProjectID, EnvironmentID: envID, ResourceID: t.resID, Name: t.res.Name, Image: t.image,
		Tag: firstOf(t.snap.Image, specOf(t.res).Source.Image), Member: t.member, Group: t.res.InHA(domain.HADatabase), svc: s, t: t}
	if t.dep != nil {
		l.DeploymentID, l.Asleep = t.dep.ID, t.dep.State == domain.DeploySleeping
	}
	if v, ok := dataVolume(t); ok {
		l.VolumeKey, l.MountPath = deploy.VolumeKey(envID, v.Volume), v.MountPath
	}
	eng, _ := Detect(t.res, t.image)
	l.Postgres = eng != nil && eng.Name == "postgres"
	return l
}

// Vars are the variables the running deployment was started with, secrets opened.
func (l *Live) Vars(ctx context.Context) (map[string]string, error) { return l.svc.openEnvOf(ctx, l.t) }

// Workload is the running container, or a Problem saying why there is none.
func (l *Live) Workload(ctx context.Context) (*Workload, error) {
	c, _, err := l.svc.container(l.t)
	if err != nil {
		return nil, err
	}
	w, err := l.svc.runningWorkload(ctx, c, l.t)
	if err != nil {
		return nil, err
	}
	return &Workload{Client: c, Handle: w.Handle}, nil
}

// Usage is what the data volume holds and has left; zero where the driver
// cannot tell. Where its size is enforced (a quota, a size group), left is what
// fits in it, not what the disk below has.
func (l *Live) Usage(ctx context.Context) (used, size, free int64, err error) {
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return 0, 0, 0, err
	}
	u, err := v.Usage(ctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: l.VolumeKey}))
	if err != nil {
		return 0, 0, 0, fmt.Errorf("read the size of volume %s: %s", l.VolumeKey, connectMsg(err))
	}
	used, size, free = int64(u.Msg.GetUsedBytes()), int64(u.Msg.GetSizeBytes()), int64(u.Msg.GetFreeBytes())
	caps, err := v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	if err != nil {
		return used, size, free, nil // old drivers: what they said is the best there is
	}
	left := int64(-1)
	if caps.Msg.GetCapabilities().GetQuota() && size > 0 {
		left = size - used
	}
	if caps.Msg.GetCapabilities().GetSharedQuota() {
		if vol, err := v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: l.VolumeKey})); err == nil && vol.Msg.GetVolume().GetGroupId() != "" {
			if g, err := v.GetGroup(ctx, connect.NewRequest(&volumev1.GetGroupRequest{GroupId: vol.Msg.GetVolume().GetGroupId()})); err == nil && g.Msg.GetGroup().GetMaxBytes() > 0 {
				left = int64(g.Msg.GetGroup().GetMaxBytes()) - int64(g.Msg.GetGroup().GetUsedBytes())
			}
		}
	}
	if left != -1 && (free <= 0 || left < free) {
		free = max(left, 1) // 0 means unknown
	}
	return used, size, free, nil
}

// Workload is a container to run commands in and connect to.
type Workload struct {
	Client containerv1connect.ContainerServiceClient
	Handle string
}

// Exec runs `sh -c script`; see execIn.
func (w *Workload) Exec(ctx context.Context, script string, env map[string]string, stdin io.Reader, out io.Writer, line func(string)) (code int32, stderr string, err error) {
	r, err := execIn(ctx, w.Client, w.Handle, script, env, stdin, out, line)
	return r.Code, r.Stderr, err
}

// Output runs a short command and returns its trimmed stdout.
func (w *Workload) Output(ctx context.Context, script string, env map[string]string) (out string, code int32, stderr string, err error) {
	out, r, err := execText(ctx, w.Client, w.Handle, script, env, nil)
	return out, r.Code, r.Stderr, err
}

// ScriptLibc names the C library family of an image. Text is sorted by it, so
// the files of a database (its indexes) do not fit the other one.
const ScriptLibc = `ls /lib/ld-musl-* >/dev/null 2>&1 && echo musl || echo glibc`

// NewProblem builds a Problem for core/pitr.
func NewProblem(code, what, why, fix string, err error) *Problem {
	return problemf(code, what, why, fix, err)
}

// HumanBytes is a size for messages ("1.2 GiB").
func HumanBytes(n int64) string { return humanBytes(n) }

// SafeKey makes a string usable as one part of an object key.
func SafeKey(s string) string { return safeKey(s) }

// baseImage switches the staged copy to the base's image. A base backup only starts on its own major
// version, so when the target runs another one (it was upgraded since) the
// restored copy runs the image the base was taken with, and Swap puts that
// image back too.
func (s *Service) baseImage(b *store.Backup, w *restoreWork) {
	w.Image, w.SwapImage = b.Image, firstOf(b.Meta["tag"], b.Image)
}

// baseFits checks the staged volume's room before it is made, with both numbers.
func (s *Service) baseFits(ctx context.Context, r *store.Restore, b *store.Backup, t *target) error {
	need, err := s.pitr.Need(ctx, r, b)
	if err != nil {
		return err
	}
	vol, _ := dataVolume(t)
	v, _, err := s.volumes(t)
	if err != nil {
		return err
	}
	caps, err := v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	enforced := err != nil || caps.Msg.GetCapabilities().GetQuota()
	if size := volumeSize(t.doc.Resources[vol.Volume]); enforced && size > 0 && need > size {
		return problemf("disk_full", "The volume is too small for this restore",
			fmt.Sprintf("The base backup and the log to replay take up to %s while it recovers, and %s's volume is limited to %s.", humanBytes(need), t.res.Name, humanBytes(size)),
			"Give the volume more room (its Size setting), deploy, then resume.", nil)
	}
	// The disk's own room, not what is left in the volume in use: the data goes into a new one.
	u, err := v.Usage(ctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: deploy.VolumeKey(t.env.ID, vol.Volume)}))
	if err != nil {
		return nil // a driver that can't tell stops nothing
	}
	if free := int64(u.Msg.GetFreeBytes()); free > 0 && free < need {
		return problemf("disk_full", "Not enough disk space for the restore",
			fmt.Sprintf("The base backup and the log to replay take up to %s while it recovers, with the room the databases on it keep, and %s is free.", humanBytes(need), humanBytes(free)),
			"Free space on the host (old backups: kild backup list; unused images and volumes), then resume. A moment closer to a base backup needs less.", nil)
	}
	return nil
}

// baseWorkload runs the staged copy's container.
func (s *Service) baseWorkload(ctx context.Context, r *store.Restore) (*Workload, *restoreWork, error) {
	var w restoreWork
	_ = json.Unmarshal(r.Work, &w)
	t, err := s.cleanupTarget(ctx, r, &w)
	if err != nil {
		return nil, nil, err
	}
	c, _, err := s.container(t)
	if err != nil {
		return nil, nil, err
	}
	return &Workload{Client: c, Handle: w.Handle}, &w, nil
}

// cleanupTarget is a restore's target, also when it was deleted meanwhile:
// what the restore made is still there and has to go.
func (s *Service) cleanupTarget(ctx context.Context, r *store.Restore, w *restoreWork) (*target, error) {
	t, err := s.targetOf(ctx, r, w)
	if errors.Is(err, store.ErrNotFound) && w.Bindings != nil {
		return &target{res: &domain.Resource{Name: r.TargetResourceName}, resID: r.TargetResourceID, bindings: w.Bindings}, nil
	}
	return t, err
}

// Preview is the running restored copy of a restore that is ready, with the
// variables to log in with (any password works: it trusts its own loopback).
func (s *Service) Preview(ctx context.Context, r *store.Restore) (*Workload, map[string]string, error) {
	if r.State != store.RestoreReady || r.TargetTime == nil {
		return nil, nil, problemf("no_preview", "There is no restored copy to look at", "The restore is "+r.State+". Only a point-in-time restore that is ready keeps its copy running.",
			"Wait until it is ready, or start a new restore.", nil)
	}
	if r.PreviewUntil == nil || time.Now().After(*r.PreviewUntil) {
		return nil, nil, problemf("preview_stopped", "The restored copy is stopped", "It runs for a limited time (pitr.preview.ttl) so that it does not use memory for nothing. Its data is still there.",
			"Start it again from the restore, or swap it in.", nil)
	}
	w, _, err := s.baseWorkload(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	t, err := s.resolve(ctx, r.TargetEnvironmentID, r.TargetResourceID)
	if err != nil {
		return nil, nil, err
	}
	env, err := s.openEnvOf(ctx, t)
	return w, env, err
}

// StartPreview starts a ready restore's copy again, for the full time. One that
// runs is started over: it may have died with its host.
func (s *Service) StartPreview(ctx context.Context, id string) (_ *store.Restore, err error) {
	r, err := s.st.GetRestore(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.pitr == nil {
		return nil, errNoPITR
	}
	if r.State != store.RestoreReady || r.TargetTime == nil {
		return nil, fmt.Errorf("%w: restore %s is %s; only a point-in-time restore that is ready has a copy to start", store.ErrConflict, id, r.State)
	}
	if err := s.StopPreview(ctx, r); err != nil {
		return nil, err
	}
	var w restoreWork
	_ = json.Unmarshal(r.Work, &w)
	t, err := s.resolve(ctx, r.TargetEnvironmentID, r.TargetResourceID)
	if err != nil {
		return nil, err
	}
	c, _, err := s.container(t)
	if err != nil {
		return nil, err
	}
	v, _, err := s.volumes(t)
	if err != nil {
		return nil, err
	}
	env, err := s.openEnvOf(ctx, t)
	if err != nil {
		return nil, err
	}
	defer func() { // what is not on the row nobody would stop: it would keep the volume from the next deployment
		if err != nil {
			cur, e := readyRestore(context.WithoutCancel(ctx), s.st, id)
			if errors.Is(e, store.ErrConflict) { // swapped or aborted meanwhile: that is why
				err = e
			}
			s.dropArtifacts(ctx, r, t, &w, cur != nil && cur.State == store.RestoreAborted)
		}
	}()
	wl, err := s.startWorkload(registry.InProject(ctx, t.env.ProjectID), c, v, w.WorkloadID, w.Image, env, sleeper, w.VolKey, w.MountPath, r.ID, t.resID, runsAs(t), setStartTimeout.Get(s.cfg, s.settings(ctx, t.env.ProjectID, t.env.ID)))
	if err != nil {
		return nil, err
	}
	w.Handle = wl.handle
	if err := s.pitr.StartCopy(ctx, &Workload{Client: c, Handle: w.Handle}, w.MountPath, r.ID); err != nil {
		return nil, err
	}
	until := time.Now().UTC().Add(s.pitr.PreviewFor(ctx, t.env.ProjectID, t.env.ID))
	r.PreviewUntil = &until
	r.Work, _ = json.Marshal(&w)
	return r, s.st.Tx(ctx, func(tx store.Tx) error { // starting took a while: someone may have swapped or aborted it since
		cur, err := readyRestore(ctx, tx, id)
		if err != nil {
			return err
		}
		cur.PreviewUntil, cur.Work = r.PreviewUntil, r.Work
		return tx.UpdateRestore(ctx, cur)
	})
}

// readyRestore reads a restore again, inside the write that depends on it being ready.
func readyRestore(ctx context.Context, st store.Ops, id string) (*store.Restore, error) {
	r, err := st.GetRestore(ctx, id)
	if err == nil && r.State != store.RestoreReady {
		err = fmt.Errorf("%w: restore %s is %s since a moment ago; read it again (kild backup restores)", store.ErrConflict, id, r.State)
	}
	return r, err
}

// StopPreview stops a restored copy cleanly and gives its volume back. The
// data stays until the restore is swapped or aborted. It also looks for a copy
// the row does not know of: Kild may have stopped while it started one.
func (s *Service) StopPreview(ctx context.Context, r *store.Restore) error {
	if r.TargetTime == nil || s.pitr == nil {
		return nil
	}
	w, work, err := s.baseWorkload(ctx, r)
	if err != nil {
		return err
	}
	t, err := s.cleanupTarget(ctx, r, work)
	if err != nil {
		return err
	}
	if work.Handle != "" {
		if err := s.pitr.StopCopy(ctx, w, work.MountPath, r.ID); err != nil {
			// Postgres recovers from a kill at its next start: worth a line, not a failure.
			s.logs.Printf(r.ID, "The restored copy did not stop cleanly: %v", err)
		}
	}
	s.dropArtifacts(ctx, r, t, work, false)
	was := r.PreviewUntil
	r.PreviewUntil = nil
	r.Work, _ = json.Marshal(work)
	// Stopping took a while: someone may have swapped, aborted or started it since.
	return s.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetRestore(ctx, r.ID)
		if err != nil || cur.State != store.RestoreReady || cur.PreviewUntil != nil && (was == nil || !was.Equal(*cur.PreviewUntil)) {
			return err
		}
		cur.PreviewUntil, cur.Work = nil, r.Work
		return tx.UpdateRestore(ctx, cur)
	})
}

// ExpirePreviews stops every restored copy whose time is over (core/pitr's loop).
func (s *Service) ExpirePreviews(ctx context.Context, now time.Time) error {
	for after := ""; ; {
		page, err := s.st.ListRestores(ctx, store.RestoreFilter{Purpose: PurposeRestore, States: []string{store.RestoreReady}}, store.Page{After: after, Limit: 200})
		if err != nil {
			return err
		}
		var errs []error
		for _, r := range page.Items {
			if r.PreviewUntil != nil && now.After(*r.PreviewUntil) {
				errs = append(errs, s.StopPreview(ctx, r))
			}
		}
		if err := errors.Join(errs...); err != nil || page.Next == "" {
			return err
		}
		after = page.Next
	}
}

// swapImage is the extra change a swap stages when the restored copy needs
// the image its base was taken with.
func swapImage(img string) map[string]any {
	return map[string]any{"spec": map[string]any{"source": map[string]any{"image": img}}}
}

// notBase drops base backups: dumps and archives have their own retention, tests and counts.
func notBase(list []*store.Backup) []*store.Backup {
	return slices.DeleteFunc(slices.Clone(list), func(b *store.Backup) bool { return b.Method == MethodBase })
}

// Notify tells people through the channels they chose.
func (s *Service) Notify(ctx context.Context, n Notice) { s.notify(ctx, n) }

// Concurrency is backup.concurrency.
func Concurrency(cfg *config.Resolver) int { return setConcurrency.Get(cfg, config.Instance) }

// Timezone is the backup timezone of an environment.
func Timezone(cfg *config.Resolver, c config.Chain) *time.Location {
	loc, err := Location(setTimezone.Get(cfg, c))
	if err != nil {
		return time.Local
	}
	return loc
}

// PollInterval is backup.poll.interval.
func PollInterval(cfg *config.Resolver) time.Duration { return setPoll.Get(cfg, config.Instance) }
