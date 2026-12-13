package deploy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// volumeKey is the driver's id for a volume resource in one environment
// (each environment has its own data). Ids are lowercase ULIDs, so this
// fits the contract's [a-z0-9][a-z0-9._-]{0,62}.
func volumeKey(envID, resID string) string {
	return strings.ReplaceAll(envID+"."+resID, "_", "-")
}

// leaseMounts creates each mounted volume (idempotent) and takes its
// single-writer lease for the workload, writing the lease generation into
// the spec so a backend that enforces leases refuses a stale holder.
// take_over is safe: the previous deployment was stopped first (stopPrevious).
func (e *Engine) leaseMounts(ctx context.Context, d *domain.Deployment, snap *Snapshot, spec *containerv1.WorkloadSpec) error {
	if len(spec.Mounts) == 0 {
		return nil
	}
	id := snap.Bindings[KindVolume]
	if id == "" {
		return fmt.Errorf("%s", missingBinding(KindVolume))
	}
	v, err := e.comps.Volume(id)
	if err != nil {
		return err
	}
	groups := map[string]bool{} // size groups put in this call
	for i, m := range spec.Mounts {
		sv := snap.Volumes[i]
		vs := &volumev1.VolumeSpec{VolumeId: m.VolumeId, SizeBytes: uint64(max(sv.SizeBytes, 0)),
			Labels: map[string]string{LabelProject: snap.ProjectID, LabelEnvironment: d.EnvironmentID, LabelResource: sv.VolumeID}}
		if sv.GroupID != "" {
			vs.GroupId = volumeKey(d.EnvironmentID, sv.GroupID)
			if !groups[vs.GroupId] {
				if _, err := v.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: vs.GroupId, MaxBytes: uint64(max(sv.GroupMaxBytes, 0))})); err != nil {
					return fmt.Errorf("the volume driver could not set up the size group of volume %q (%s); a driver without size groups cannot run it: use v/dir, or take the volume out of its group", sv.Name, connectMsg(err))
				}
				groups[vs.GroupId] = true
			}
		}
		res, err := v.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: vs}))
		if err != nil {
			return fmt.Errorf("the volume driver could not create volume %q: %s", sv.Name, connectMsg(err))
		}
		if res.Msg.GetVolume().GetGroupId() != vs.GroupId { // created before it joined or left a group
			if _, err := v.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: m.VolumeId, GroupId: vs.GroupId, SizeBytes: vs.SizeBytes})); err != nil {
				return fmt.Errorf("the volume driver could not move volume %q into its size group: %s", sv.Name, connectMsg(err))
			}
		}
		att, err := v.Attach(ctx, connect.NewRequest(&volumev1.AttachRequest{VolumeId: m.VolumeId, WorkloadId: spec.WorkloadId, TakeOver: true}))
		if err != nil {
			return fmt.Errorf("the volume driver could not attach volume %q: %s", sv.Name, connectMsg(err))
		}
		m.LeaseGeneration = att.Msg.GetLease().GetGeneration()
	}
	return nil
}

// releaseMounts gives back the leases a deleted workload held. A lease
// already taken over by a newer workload is left alone (generation 0 means
// "whatever this workload holds", a no-op when it holds nothing).
func (e *Engine) releaseMounts(ctx context.Context, snap *Snapshot, w *containerv1.Workload) error {
	id := snap.Bindings[KindVolume]
	if id == "" || len(w.GetSpec().GetMounts()) == 0 {
		return nil
	}
	v, err := e.comps.Volume(id)
	if err != nil {
		return err
	}
	for _, m := range w.Spec.Mounts {
		_, err := v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: m.VolumeId, WorkloadId: w.Spec.WorkloadId}))
		if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return err
		}
	}
	return nil
}

var setGroupTimeout = config.NewDuration("deploy.volumes.group_timeout", 2*time.Second, config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(),
	config.Desc("Size group lookup timeout", "How long the environment view waits for the volume driver to report its size groups' usage before showing estimates."))

// VolumeGroups asks the environment's volume driver for its size groups
// (D48), keyed by their document id: real usage and whether the host
// enforces the max. Groups the driver does not know yet (nothing deployed)
// or cannot report are left out. One call per group: the contract has no
// list call. shortcut: sequential; parallelise if environments get many groups.
func (e *Engine) VolumeGroups(ctx context.Context, env *domain.Environment, doc *domain.Document) map[string]*volumev1.Group {
	if doc == nil || len(doc.VolumeGroups) == 0 {
		return nil
	}
	b, err := e.bindings(ctx, e.chain(env.ProjectID, env.ID), doc, &domain.Resource{})
	if err != nil || b[KindVolume] == "" {
		return nil
	}
	v, err := e.comps.Volume(b[KindVolume])
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, setGroupTimeout.Get(e.cfg, e.chain(env.ProjectID, env.ID)))
	defer cancel()
	out := map[string]*volumev1.Group{}
	for gid := range doc.VolumeGroups {
		res, err := v.GetGroup(ctx, connect.NewRequest(&volumev1.GetGroupRequest{GroupId: volumeKey(env.ID, gid)}))
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			continue
		}
		out[gid] = res.Msg.Group
	}
	return out
}
