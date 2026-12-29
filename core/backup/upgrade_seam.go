package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// Seam to core/pgupgrade (D364, guided Postgres major upgrades). An upgrade is
// a restore record of its own purpose: same job kind, same log, same place for
// its volumes, but another pipeline. Resume, Abort and Swap are not for it.

// PurposeUpgrade marks the restore records core/pgupgrade runs.
const PurposeUpgrade = "upgrade"

// Upgrader runs upgrade records. An error means "again later": the job tries it once more.
type Upgrader interface {
	RunUpgrade(ctx context.Context, id string) error
}

// SetUpgrader connects core/pgupgrade. Call it before the job runner starts.
func (s *Service) SetUpgrader(u Upgrader) { s.upgrader = u }

// EnqueueUpgrade books the job that runs an upgrade record. A database may
// wait stopped for it, so it is never given up.
func (s *Service) EnqueueUpgrade(ctx context.Context, ops store.Ops, id string) error {
	if s.jobs == nil {
		return nil
	}
	_, err := jobs.Enqueue(ctx, ops, s.cfg, JobRestore, restoreArgs{RestoreID: id}, jobs.UniqueKey("restore:"+id), jobs.MaxAttempts(1000))
	return err
}

// againUpgrade is interruptedRestore for an upgrade, which goes on by itself.
func (s *Service) againUpgrade(ctx context.Context, id string) error {
	return s.EnqueueUpgrade(ctx, s.st, id)
}

// byHand refuses what a person asks of a record that another part of Kild runs.
func byHand(r *store.Restore) error {
	switch r.Purpose {
	case PurposeUpgrade:
		return fmt.Errorf("%w: %s is a Postgres upgrade, not a restore; use kild db upgrade %s (Settings, Image)", store.ErrConflict, r.ID, r.TargetResourceName)
	case PurposeTravel:
		return fmt.Errorf("%w: %s belongs to an environment that goes back in time; see what it does, or stop it, with kild environment travel", store.ErrConflict, r.ID)
	}
	return nil
}

// upgradedAt is when the last upgrade of a restore's target, or the way back
// from one, was done. Rehearsals and what failed changed nothing.
func upgradedAt(ctx context.Context, ops store.Ops, r *store.Restore) (at time.Time, err error) {
	err = eachRestore(ctx, ops, store.RestoreFilter{EnvironmentID: r.TargetEnvironmentID, Purpose: PurposeUpgrade, States: []string{store.RestoreSwapped}}, func(o *store.Restore) {
		for _, s := range o.Steps { // not UpdatedAt, which moves when the old volume is deleted
			if o.TargetResourceID == r.TargetResourceID && s.FinishedAt != nil && s.FinishedAt.After(at) {
				at = *s.FinishedAt
			}
		}
	})
	return at, err
}

// Logf writes into a run's log (GET /v1/restores/{id}/logs).
func (s *Service) Logf(id string) func(string, ...any) {
	return func(f string, a ...any) { s.logs.Printf(id, f, a...) }
}

// LiveOf is Live as deployment depID ran it, whatever runs now: an upgrade
// stops the database and still has to find its volume and its machine. A
// resource that was deleted meanwhile is taken from the deployment.
func (s *Service) LiveOf(ctx context.Context, envID, resID, depID string) (*Live, error) {
	d, err := s.st.GetDeployment(ctx, depID)
	if err != nil {
		return nil, err
	}
	t, err := s.resolve(ctx, envID, resID)
	if err != nil && (t == nil || !errors.Is(err, store.ErrNotFound)) {
		return nil, err
	}
	t.dep, t.snap, t.member = d, deploy.ReadSnapshot(d), resID
	t.bindings, t.image = t.snap.Bindings, firstOf(d.ImageDigest, t.snap.Image)
	if t.res = t.snap.Resource; t.res == nil {
		return nil, fmt.Errorf("%w: deployment %s does not say what it ran", store.ErrInvalid, depID)
	}
	l := &Live{ProjectID: t.env.ProjectID, EnvironmentID: envID, ResourceID: resID, Name: t.res.Name, Image: t.image,
		Tag: firstOf(t.snap.Image, specOf(t.res).Source.Image), DeploymentID: d.ID, svc: s, t: t}
	if v, ok := dataVolume(t); ok {
		l.VolumeKey, l.MountPath = deploy.VolumeKey(envID, v.Volume), v.MountPath
	}
	eng, _ := Detect(t.res, t.image)
	l.Postgres = eng != nil && eng.Name == "postgres"
	return l, nil
}

// Backends are the instances that keep a database's containers and its volumes.
type Backends struct {
	Container string `json:"container"`
	Volume    string `json:"volume"`
}

func (l *Live) Backends() Backends {
	return Backends{Container: l.t.bindings[deploy.KindContainer], Volume: l.t.bindings[deploy.KindVolume]}
}

// LiveGone is LiveOf for a database whose environment was deleted: good for
// removing helpers and volumes, which outlive the rows that named them.
func (s *Service) LiveGone(envID, resID, name string, on Backends) *Live {
	return &Live{EnvironmentID: envID, ResourceID: resID, Name: name, svc: s, t: &target{resID: resID, member: resID, res: &domain.Resource{Name: name},
		bindings: map[string]string{deploy.KindContainer: on.Container, deploy.KindVolume: on.Volume}}}
}

// VolumeID is the resource id of the data volume, "" without one.
func (l *Live) VolumeID() string {
	v, _ := dataVolume(l.t)
	return v.Volume
}

// InCluster: it runs in a cluster of its own (c/kubernetes), not on Kild's machines.
func (l *Live) InCluster() bool { return l.t.snap.Foreign }

// ProjectImage is the image the project names now, whatever runs.
func (l *Live) ProjectImage() string {
	if r := l.t.doc.Resources[l.ResourceID]; r != nil {
		return specOf(r).Source.Image
	}
	return ""
}

// Project is the environment as it is in the project now, whatever runs.
func (l *Live) Project() *domain.Document { return l.t.doc }

// StopRest makes sure nothing of the deployment runs any more and lets go of
// its volumes: Kild may have stopped between pausing it and stopping its
// containers. Each gets grace to end by itself.
func (l *Live) StopRest(ctx context.Context, grace time.Duration) error {
	c, _, err := l.svc.container(l.t)
	if err != nil {
		return err
	}
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return err
	}
	asked := map[string]bool{}
	for deadline := time.Now().Add(grace + time.Minute); ; {
		res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: l.DeploymentID}}))
		if err != nil {
			return fmt.Errorf("list the containers of %s: %s", l.Name, connectMsg(err))
		}
		running := 0
		for _, w := range res.Msg.Workloads {
			if w.State == containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED { // its machine does not answer, or the runtime can't say
				return problemf("state_unknown", "Nobody can tell whether "+l.Name+" still runs", firstOf(w.Message, "Its machine does not answer."), "Bring its machine back (kild nodes list) or restart its container backend, then try again.", nil)
			}
			if w.State != containerv1.WorkloadState_WORKLOAD_STATE_EXITED && w.State != containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
				running++
				if !asked[w.WorkloadId] {
					asked[w.WorkloadId] = true
					if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: uint32(grace.Milliseconds())})); err != nil && !isNotFound(err) {
						return fmt.Errorf("stop %s: %s", w.WorkloadId, connectMsg(err))
					}
				}
				continue
			}
			if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil && !isNotFound(err) {
				return fmt.Errorf("remove %s: %s", w.WorkloadId, connectMsg(err))
			}
			for _, m := range w.GetSpec().GetMounts() {
				if m.VolumeId == "" {
					continue
				}
				if _, err := v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: m.VolumeId, WorkloadId: w.WorkloadId})); err != nil && !isNotFound(err) {
					return fmt.Errorf("let go of volume %s: %s", m.VolumeId, connectMsg(err))
				}
			}
		}
		if running == 0 {
			return l.releaseGone(ctx, c, v)
		}
		if time.Now().After(deadline) {
			return problemf("still_running", l.Name+" does not stop", fmt.Sprintf("It was still running %s after it was asked to.", (grace+time.Minute).String()), "Look at its logs, stop it by hand, then try again.", nil)
		}
		if !sleepCtx(ctx, 200*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// releaseGone lets go of a data volume whose holder does not exist any more: a
// container that was removed by hand, or with its machine's reinstall.
func (l *Live) releaseGone(ctx context.Context, c containerv1connect.ContainerServiceClient, v volumev1connect.VolumeServiceClient) error {
	holder, _, err := l.Holder(ctx, l.VolumeKey)
	if err != nil || holder == "" {
		return err
	}
	all, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil {
		return fmt.Errorf("list the containers: %s", connectMsg(err))
	}
	for _, w := range all.Msg.Workloads {
		if w.WorkloadId == holder {
			return nil
		}
	}
	if _, err := v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: l.VolumeKey, WorkloadId: holder})); err != nil && !isNotFound(err) {
		return fmt.Errorf("let go of volume %s: %s", l.VolumeKey, connectMsg(err))
	}
	return nil
}

// HelperMount is a volume in a helper container. Without a path it is not
// mounted: the helper only runs on the same machine.
type HelperMount struct {
	Volume, Path string
	ReadOnly     bool
}

// Helper starts a container that only sleeps, on the machine of its volumes,
// and waits until it runs. owner is the record it works for. It holds the
// volumes until they are let go of (Release).
func (l *Live) Helper(ctx context.Context, owner, id, image string, mounts []HelperMount) (*Workload, error) {
	c, _, err := l.svc.container(l.t)
	if err != nil {
		return nil, err
	}
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return nil, err
	}
	w, err := l.svc.startMounted(registry.InProject(ctx, l.ProjectID), c, v, id, image, nil, runs(sleeper), mounts, owner, l.ResourceID, runsAs(l.t), setStartTimeout.Get(l.svc.cfg, l.svc.settings(ctx, l.ProjectID, l.EnvironmentID)))
	if err != nil {
		return nil, err
	}
	return &Workload{Client: c, Handle: w.handle}, nil
}

// DropHelper removes a helper; its volumes stay attached to its name.
func (l *Live) DropHelper(ctx context.Context, owner, id string) error {
	c, _, err := l.svc.container(l.t)
	if err != nil {
		return err
	}
	ws, err := workloadsOf(ctx, c, owner)
	if err != nil {
		return err
	}
	for _, x := range ws {
		if id != "" && x.WorkloadId != id {
			continue
		}
		if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: x.Handle, GracePeriodMs: 5000})); err != nil && !isNotFound(err) {
			return fmt.Errorf("stop the helper %s: %w", x.WorkloadId, rpcError{err})
		}
		if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: x.Handle})); err != nil && !isNotFound(err) {
			return fmt.Errorf("remove the helper %s: %w", x.WorkloadId, rpcError{err})
		}
	}
	return nil
}

// MakeVolume creates an empty volume next to the data volume, for resource resID to be.
func (l *Live) MakeVolume(ctx context.Context, owner, resID string, size int64) error {
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return err
	}
	_, err = v.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: deploy.VolumeKey(l.EnvironmentID, resID), SizeBytes: uint64(max(size, 0)),
		Labels: map[string]string{deploy.LabelProject: l.ProjectID, deploy.LabelEnvironment: l.EnvironmentID, deploy.LabelResource: resID, LabelBackup: owner}}}))
	if err != nil {
		return fmt.Errorf("the volume driver could not create a volume for the copy: %s", connectMsg(err))
	}
	return nil
}

// ResizeVolume sets a volume's limit; ok is false where the driver has none.
func (l *Live) ResizeVolume(ctx context.Context, resID string, size int64) (ok bool, err error) {
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return false, err
	}
	caps, err := v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	if err != nil || !caps.Msg.GetCapabilities().GetResize() || size <= 0 {
		return false, nil
	}
	_, err = v.Resize(ctx, connect.NewRequest(&volumev1.ResizeRequest{VolumeId: deploy.VolumeKey(l.EnvironmentID, resID), SizeBytes: uint64(size)}))
	return err == nil, err
}

// VolumeLimit is the size the project gives the data volume, and whether the driver enforces it.
func (l *Live) VolumeLimit(ctx context.Context) (size int64, enforced, resizable bool) {
	if vol, ok := dataVolume(l.t); ok {
		size = volumeSize(l.t.doc.Resources[vol.Volume])
	}
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return size, false, false
	}
	caps, err := v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	return size, err == nil && caps.Msg.GetCapabilities().GetQuota(), err == nil && caps.Msg.GetCapabilities().GetResize()
}

// DeleteVolume removes the data of volume resource resID. One that is gone is fine.
func (l *Live) DeleteVolume(ctx context.Context, resID string) error {
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return err
	}
	if _, err := v.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: deploy.VolumeKey(l.EnvironmentID, resID)})); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete volume %s: %w", resID, rpcError{err})
	}
	return nil
}

// Holder says who may write a volume now, and the number of that decision:
// anybody who mounted it since would have got a higher one.
func (l *Live) Holder(ctx context.Context, key string) (workload string, generation uint64, err error) {
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return "", 0, err
	}
	g, err := v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: key}))
	if err != nil {
		return "", 0, fmt.Errorf("read who holds volume %s: %s", key, connectMsg(err))
	}
	return g.Msg.GetVolume().GetLease().GetWorkloadId(), g.Msg.GetVolume().GetGeneration(), nil
}

// Release lets go of a volume a helper held.
func (l *Live) Release(ctx context.Context, key, id string) error {
	v, _, err := l.svc.volumes(l.t)
	if err != nil {
		return err
	}
	if _, err := v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: key, WorkloadId: id})); err != nil && !isNotFound(err) {
		return fmt.Errorf("let go of volume %s: %w", key, rpcError{err})
	}
	return nil
}

// ExecTo is Exec for output that is not text: a tar from one container into another.
func ExecTo(ctx context.Context, from, to *Workload, script, sink string, env, sinkEnv map[string]string, line func(string)) error {
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		code, stderr, err := from.Exec(ctx, script, env, nil, pw, line)
		if err == nil && code != 0 {
			err = &ExitError{Code: code, Stderr: stderr}
		}
		_ = pw.CloseWithError(err) // nil: a clean end. Anything else breaks the sink off, which then never sees one
		done <- err
	}()
	code, stderr, err := to.Exec(ctx, sink, sinkEnv, pr, nil, line)
	_ = pr.CloseWithError(errors.New("the receiving end stopped"))
	if ferr := <-done; ferr != nil && (err != nil || code == 0) {
		return ferr
	}
	if err == nil && code != 0 {
		err = &ExitError{Code: code, Stderr: stderr}
	}
	return err
}

// ExitError is a command that ended badly.
type ExitError struct {
	Code   int32
	Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("exit code %d: %s", e.Code, firstOf(lastLines(e.Stderr, 3), "it printed nothing"))
}
