package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// target is one resource of one environment, resolved for a backup or restore.
type target struct {
	env      *domain.Environment
	doc      *domain.Document
	resID    string
	member   string // whose container it is: resID, or a group's primary (D360)
	res      *domain.Resource
	dep      *domain.Deployment // the serving deployment; nil when not deployed
	snap     deploy.Snapshot
	bindings map[string]string
	image    string
	into     string // a run's restore: the environment the new volume is for
}

// home is the environment a restore's new volume belongs to.
func (t *target) home() string { return firstOf(t.into, t.env.ID) }

// resolve loads env, its head document, the resource, its serving
// deployment and its component bindings (few queries: env, head, serving).
func (s *Service) resolve(ctx context.Context, envID, resID string) (*target, error) {
	return s.resolveAs(ctx, envID, resID, true)
}

// resolveAs is resolve; with follow, a database that is a group is its primary.
func (s *Service) resolveAs(ctx context.Context, envID, resID string, follow bool) (*target, error) {
	in, err := s.envNow(ctx, envID)
	if err != nil {
		return nil, err
	}
	return s.resolveIn(ctx, in, resID, follow)
}

// envNow is what resolving any resource of an environment reads.
type envNow struct {
	env     *domain.Environment
	doc     *domain.Document
	serving map[string]*domain.Deployment
}

func (s *Service) envNow(ctx context.Context, envID string) (*envNow, error) {
	env, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, err
	}
	head, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return nil, err
	}
	serving, err := s.st.ServingDeployments(ctx, envID)
	if err != nil {
		return nil, err
	}
	in := &envNow{env, head.Document, serving}
	if in.doc == nil {
		in.doc = domain.NewDocument()
	}
	return in, nil
}

func (s *Service) resolveIn(ctx context.Context, in *envNow, resID string, follow bool) (*target, error) {
	env, serving := in.env, in.serving
	t := &target{env: env, doc: in.doc, resID: resID, member: resID}
	t.res = t.doc.Resources[resID]
	if t.res == nil {
		return t, fmt.Errorf("%w: resource %s is not in environment %s", store.ErrNotFound, resID, env.Name)
	}
	if follow && s.o.Primary != nil && t.res.InHA(domain.HADatabase) {
		if m := s.o.Primary(ctx, t.doc, resID); m != resID && t.doc.Resources[m].InHA(domain.HAMember) {
			r := *t.res // the same database, on that member's volume
			r.Volumes, t.res, t.member = t.doc.Resources[m].Volumes, &r, m
		}
	}
	if d := serving[t.member]; d != nil {
		t.dep, t.snap = d, deploy.ReadSnapshot(d)
		t.bindings = t.snap.Bindings
		t.image = firstOf(d.ImageDigest, t.snap.Image)
	}
	if t.bindings == nil && s.o.Bindings != nil {
		var err error
		if t.bindings, err = s.o.Bindings(ctx, env, t.doc, t.member); err != nil {
			return nil, err
		}
	}
	if t.image == "" {
		t.image = specOf(t.res).Source.Image
	}
	return t, nil
}

// container returns the target's container backend client.
func (s *Service) container(t *target) (containerv1connect.ContainerServiceClient, string, error) {
	id := t.bindings[deploy.KindContainer]
	if id == "" || s.comps == nil {
		return nil, "", problemf("no_container_backend", "No container backend for "+t.res.Name,
			"Backups and restores run commands in the resource's workload, and no container backend is bound to it.",
			"Add one in Settings → Components (kind c) and mark it default, or deploy the resource first.", nil)
	}
	c, err := s.comps.Container(id)
	return c, id, err
}

// volumes returns the target's volume driver client.
func (s *Service) volumes(t *target) (volumev1connect.VolumeServiceClient, string, error) {
	id := t.bindings[deploy.KindVolume]
	if id == "" || s.comps == nil {
		return nil, "", problemf("no_volume_driver", "No volume driver for "+t.res.Name,
			"Restores write into a new volume, and no volume driver is bound to this resource.",
			"Add one in Settings → Components (kind v, e.g. v/dir) and mark it default.", nil)
	}
	v, err := s.comps.Volume(id)
	return v, id, err
}

// runningWorkload finds the serving deployment's running replica.
func (s *Service) runningWorkload(ctx context.Context, c containerv1connect.ContainerServiceClient, t *target) (*containerv1.Workload, error) {
	if t.dep == nil {
		return nil, problemf("not_deployed", t.res.Name+" is not running",
			"A dump runs inside the database's running workload, and this resource has no active deployment in "+t.env.Name+".",
			"Deploy it (Review → Deploy, or `kild up`), wait until it is Active, and run the backup again.", nil)
	}
	if s.o.Thaw != nil {
		d, err := s.o.Thaw(ctx, t.dep) // nothing can be run in a container that is paused
		if err != nil {
			return nil, problemf("did_not_wake", t.res.Name+" is asleep and did not wake up", err.Error()+".",
				"Its deploy logs say more. Start it from its menu, then run the backup again.", err)
		}
		t.dep = d
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: t.dep.ID}}))
	if err != nil {
		return nil, fmt.Errorf("list workloads: %w", err)
	}
	for _, w := range res.Msg.Workloads {
		if w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && w.Spec.GetLabels()[deploy.LabelCron] != "1" {
			return w, nil
		}
	}
	return nil, problemf("workload_not_running", t.res.Name+" has no running workload",
		fmt.Sprintf("Deployment %s is %s but none of its replicas is running right now (crashed or restarting).", t.dep.ID, t.dep.State),
		"Check the service's logs, fix the crash or restart it, then run the backup again.", nil)
}

// openEnvOf returns the resource's variables, sealed ones opened (the
// throwaway restore workload runs with the target's own credentials).
func (s *Service) openEnvOf(ctx context.Context, t *target) (map[string]string, error) {
	out := map[string]string{}
	if t.dep == nil {
		return out, nil
	}
	for k, v := range t.snap.Env {
		out[k] = v
	}
	open := vars.NewOpener(s.st.Sealer(), s.st, t.env.ID)
	for k, v := range t.snap.SecretEnv {
		pt, err := open(ctx, "deploy."+t.member, k, v)
		if err != nil {
			return nil, err
		}
		out[k] = pt
	}
	return out, nil
}

// dataVolume is the volume a database's data lives on: its first attached
// volume (templates attach the data volume first).
func dataVolume(t *target) (domain.VolumeAttachment, bool) {
	if t.res.Kind == domain.KindVolume {
		return domain.VolumeAttachment{Volume: t.resID, MountPath: "/data"}, true
	}
	if len(t.res.Volumes) == 0 {
		return domain.VolumeAttachment{}, false
	}
	return t.res.Volumes[0], true
}

// runsAs is the user a service was told to run as, or for a volume the one of a
// service that has it; "" is the image's own.
func runsAs(t *target) string {
	of := func(r *domain.Resource) string { return strings.TrimSpace(specOf(r).Config.RunAsUser) }
	if t.res.Kind != domain.KindVolume {
		return of(t.res)
	}
	for _, id := range attachedBy(t.doc, t.resID) {
		if u := of(t.doc.Resources[id]); u != "" {
			return u
		}
	}
	return ""
}

// attachedBy lists the resources of doc that mount volume volID.
func attachedBy(doc *domain.Document, volID string) []string {
	var out []string
	for id, r := range doc.Resources {
		for _, v := range r.Volumes {
			if v.Volume == volID {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// workload is a throwaway workload (restores, restore tests, archive helper).
type workload struct {
	c      containerv1connect.ContainerServiceClient
	v      volumev1connect.VolumeServiceClient
	id     string // workload id
	handle string
	volKey string
}

// LabelBackup marks Kild's throwaway backup workloads (never kild.managed,
// so the deploy engine's orphan sweep leaves them to us).
const LabelBackup = "kild.backup"

// startWorkload leases volKey to a new workload running image and waits
// until it runs. Apply is idempotent on id, so a resumed restore adopts it.
// resID is the resource it works for: the container backend keys its user
// namespace ID range on kild.resource, so the workload reuses that
// resource's range and already-remapped image instead of taking a new range
// (never freed) and copying the whole image again on every restore.
func (s *Service) startWorkload(ctx context.Context, c containerv1connect.ContainerServiceClient, v volumev1connect.VolumeServiceClient,
	id, image string, env map[string]string, cmd []string, volKey, mountPath, owner, resID, user string, timeout time.Duration) (*workload, error) {
	w, err := s.startMounted(ctx, c, v, id, image, env, runs(cmd), []HelperMount{{Volume: volKey, Path: mountPath}}, owner, resID, user, timeout)
	if w != nil {
		w.volKey = volKey
	} else { // refused, so nothing runs with the volume; a leased one could not be deleted
		_, _ = v.Detach(context.WithoutCancel(ctx), connect.NewRequest(&volumev1.DetachRequest{VolumeId: volKey, WorkloadId: id}))
	}
	return w, err
}

// runs is a command behind the image's entrypoint, nil for the image's own.
func runs(cmd []string) *containerv1.Process {
	if len(cmd) == 0 {
		return nil
	}
	return &containerv1.Process{Command: cmd}
}

// startMounted is startWorkload with any number of volumes. user is whom the
// service runs as (runsAs). Only a cluster gets it: root may not run there, and
// could not give the files away; elsewhere the helper is root, as it always was.
func (s *Service) startMounted(ctx context.Context, c containerv1connect.ContainerServiceClient, v volumev1connect.VolumeServiceClient,
	id, image string, env map[string]string, proc *containerv1.Process, vols []HelperMount, owner, resID, user string, timeout time.Duration) (*workload, error) {
	var mounts []*containerv1.Mount
	labels := map[string]string{LabelBackup: owner, deploy.LabelResource: resID}
	for i, m := range vols {
		if m.Path == "" {
			labels[deploy.LabelBeside] = m.Volume
			continue
		}
		att, err := v.Attach(ctx, connect.NewRequest(&volumev1.AttachRequest{VolumeId: m.Volume, WorkloadId: id}))
		if err != nil {
			if connect.CodeOf(err) == connect.CodeFailedPrecondition {
				return nil, problemf("volume_in_use", "The volume is attached to another workload", connectMsg(err),
					"Stop the workload that mounts it (or let its deployment finish) and retry.", err)
			}
			return nil, fmt.Errorf("attach volume %s: %s", m.Volume, connectMsg(err))
		}
		name := "restore"
		if i > 0 {
			name = fmt.Sprintf("restore-%d", i)
		}
		mounts = append(mounts, &containerv1.Mount{VolumeId: m.Volume, Path: m.Path, Name: name, ReadOnly: m.ReadOnly, LeaseGeneration: att.Msg.GetLease().GetGeneration()})
	}
	spec := &containerv1.WorkloadSpec{
		WorkloadId: id,
		Image:      &containerv1.Image{Ref: image},
		Env:        env,
		Mounts:     mounts,
		Labels:     labels,
		Process:    proc,
		Stop:       &containerv1.StopPolicy{Signal: "SIGTERM", GracePeriodMs: 10_000},
	}
	if _, digest, ok := strings.Cut(image, "@"); ok {
		spec.Image.Digest = digest
	}
	if user != "" {
		if res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{})); err == nil && deploy.OwnCluster(res.Msg.GetCapabilities()) {
			if spec.Process == nil {
				spec.Process = &containerv1.Process{}
			}
			spec.Process.User = user
		}
	}
	res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	if err != nil {
		return nil, problemf("workload_start", "The restore workload could not be created", connectMsg(err),
			"Check that the image "+image+" exists and the container backend is healthy (Settings → Components), then resume.", err)
	}
	w := &workload{c: c, v: v, id: id, handle: res.Msg.GetWorkload().GetHandle()}
	deadline := time.Now().Add(timeout)
	for {
		lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelBackup: owner}}))
		if err == nil {
			for _, x := range lr.Msg.Workloads {
				if x.WorkloadId != id {
					continue
				}
				w.handle = x.Handle
				switch x.State {
				case containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
					return w, nil
				case containerv1.WorkloadState_WORKLOAD_STATE_EXITED, containerv1.WorkloadState_WORKLOAD_STATE_FAILED:
					return w, problemf("workload_exited", "The restore workload stopped right after starting",
						fmt.Sprintf("It exited (code %d): %s", x.ExitCode, firstOf(x.Message, "no message from the backend")),
						"Check the image "+image+" runs with this volume (its logs are in the backup log), then resume.", nil)
				}
			}
		}
		if time.Now().After(deadline) {
			return w, problemf("workload_timeout", "The restore workload did not start in time",
				"It was not running after "+timeout.String()+" (a slow image pull, or the host is out of resources).",
				"Retry with more time: raise backup.workload.start_timeout, then resume.", nil)
		}
		if !sleepCtx(ctx, time.Second) {
			return w, ctx.Err()
		}
	}
}

// stop deletes the workload and gives back its lease (best effort, idempotent).
func (w *workload) stop(ctx context.Context) {
	if w == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if w.handle != "" {
		_, _ = w.c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.handle, GracePeriodMs: 5000}))
		_, _ = w.c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.handle}))
	}
	if w.volKey != "" {
		_, _ = w.v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: w.volKey, WorkloadId: w.id}))
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func isNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound) || connect.CodeOf(err) == connect.CodeNotFound
}
