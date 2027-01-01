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
	if err := e.freeVolumes(ctx, d, snap); err != nil { // frozen.go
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
		lease, err := e.mayWrite(ctx, d, snap, spec.WorkloadId, sv, m.VolumeId) // which machine may (place_volumes.go)
		if err != nil {
			return err
		}
		res, err := v.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: vs}))
		if err != nil {
			return volumeErr(err, "could not create volume %q: %s", sv.Name, connectMsg(err))
		}
		if lease, err = e.written(ctx, lease); err != nil {
			return volumeErr(err, "made volume %q, and noting that failed: %v", sv.Name, err)
		}
		if res.Msg.GetVolume().GetGroupId() != vs.GroupId { // created before it joined or left a group
			if _, err := v.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: m.VolumeId, GroupId: vs.GroupId, SizeBytes: vs.SizeBytes})); err != nil {
				return fmt.Errorf("the volume driver could not move volume %q into its size group: %s", sv.Name, connectMsg(err))
			}
		}
		att, err := v.Attach(ctx, connect.NewRequest(&volumev1.AttachRequest{VolumeId: m.VolumeId, WorkloadId: spec.WorkloadId, TakeOver: true,
			Fence: lease.Generation, Reopen: lease.Generation > 0}))
		if err != nil && lease.Generation > 0 && connect.CodeOf(err) == connect.CodeFailedPrecondition {
			return fmt.Errorf("volume %q was not attached on %s: %s. If this copy is the one to go on with, say so: kild volumes move %s --to %s --use-copy",
				sv.Name, e.nodeTitle(lease.Node), connectMsg(err), cmdArg(sv.Name), cmdArg(e.nodeTitle(lease.Node)))
		}
		if err != nil {
			return volumeErr(err, "could not attach volume %q: %s", sv.Name, connectMsg(err))
		}
		m.LeaseGeneration = att.Msg.GetLease().GetGeneration()
	}
	return nil
}

// volumeErr keeps "try again" apart from "this cannot work": a machine that does not answer just now is no reason to fail a deployment.
func volumeErr(err error, format string, args ...any) error {
	out := fmt.Errorf("the volume driver "+format, args...)
	if unavailable(err) {
		return connect.NewError(connect.CodeUnavailable, out)
	}
	return out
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

// setCopyUp is volume initialisation's copy (D71): Docker's volume copy-up.
var setCopyUp = config.NewBool("volumes.copy_up", true,
	config.Desc("Copy the image's files into new volumes", "Like Docker: a new, empty volume mounted where the image has files gets those files with their owners and modes before the service first starts, "+
		"so images that run as a non-root user (n8n, Odoo, LibreChat…) can write their data. Off: new volumes start empty, their root owned by the service's user. "+
		"Volumes that already hold data are never touched either way."),
	scoped)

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

// mountedBy maps each volume of doc to the service that mounts it.
func mountedBy(doc *domain.Document) map[string]*domain.Resource {
	out := map[string]*domain.Resource{}
	for _, r := range doc.Resources {
		if r == nil {
			continue
		}
		for _, va := range r.Volumes {
			out[va.Volume] = r
		}
	}
	return out
}

// VolumeUsage is what the volume driver says of one volume's data.
type VolumeUsage struct {
	UsedBytes uint64
	Exists    bool // false: the driver has no such volume (never deployed, or deleted)
}

// VolumeUsage asks the environment's volume driver how much each volume of
// doc uses, keyed by volume resource id. The drivers measure cheaply on their
// side (zfs "used", btrfs qgroups, else a directory walk cached for the
// driver's usageCacheSeconds). Volumes the driver could not answer for, and
// every volume when no driver is bound, are left out: callers keep what they
// knew. ctx bounds the whole call. shortcut: one call per volume, sequential
// (the contract has no batch call); parallelise if environments get many volumes.
func (e *Engine) VolumeUsage(ctx context.Context, env *domain.Environment, doc *domain.Document) map[string]VolumeUsage {
	if doc == nil {
		return nil
	}
	b, err := e.bindings(ctx, e.chain(env.ProjectID, env.ID), doc, &domain.Resource{})
	if err != nil {
		return nil
	}
	out, by := map[string]VolumeUsage{}, mountedBy(doc)
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindVolume {
			continue
		}
		driver := b[KindVolume]
		if s := by[id]; s != nil {
			driver = firstOf(s.Bindings[aspects[KindVolume]], driver) // a microVM's volumes are disks of another driver (D357)
		}
		if driver == "" {
			continue
		}
		v, err := e.comps.Volume(driver)
		if err != nil {
			continue
		}
		res, err := v.Usage(ctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: volumeKey(env.ID, id)}))
		switch {
		case err == nil:
			out[id] = VolumeUsage{UsedBytes: res.Msg.UsedBytes, Exists: true}
		case connect.CodeOf(err) == connect.CodeNotFound:
			out[id] = VolumeUsage{}
		case ctx.Err() != nil:
			return out
		}
	}
	return out
}
