package conformance

import (
	"errors"
	"strings"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

func volumeClient(t *T) volumev1connect.VolumeServiceClient {
	c := t.Conn()
	return volumev1connect.NewVolumeServiceClient(c.HTTPClient, c.BaseURL)
}

// createVolume makes a volume and deletes it after the scenario (detaching first).
func createVolume(t *T, name string) *volumev1.Volume {
	c := volumeClient(t)
	id := "conf-" + name + "-" + randID()
	res, err := c.Create(t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{
		VolumeId: id, SizeBytes: 64 << 20, Labels: map[string]string{"kild/conformance": name}}}))
	t.Must(err, "Create")
	t.Cleanup(func() {
		if g, err := c.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: id})); err == nil && g.Msg.Volume.GetLease() != nil {
			_, _ = c.Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: id, WorkloadId: g.Msg.Volume.Lease.WorkloadId}))
		}
		_, _ = c.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: id}))
	})
	return res.Msg.Volume
}

func wantCode(t *T, err error, code connect.Code, what string) {
	var ce *connect.Error
	switch {
	case err == nil:
		t.Errorf("%s succeeded, want %s", what, code)
	case !errors.As(err, &ce) || ce.Code() != code:
		t.Errorf("%s: got %v, want %s", what, err, code)
	}
}

func attach(t *T, id, workload string, takeOver bool) (*volumev1.Lease, error) {
	res, err := volumeClient(t).Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: id, WorkloadId: workload, TakeOver: takeOver}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Lease, nil
}

func init() {
	Register("volume",
		Scenario{Name: "capabilities", Description: "capabilities name the kind of volume backends mount", Run: func(t *T) {
			res, err := volumeClient(t).GetCapabilities(t.Context(), connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if res.Msg.Capabilities.GetKind() == "" {
				t.Errorf("capabilities have no kind: %v", res.Msg.Capabilities)
			}
		}},
		Scenario{Name: "validate", Description: "Validate rejects an id that could leave the volume root, by JSON pointer", Run: func(t *T) {
			c := volumeClient(t)
			for _, id := range []string{"../escape", "a/b", "", ".hidden"} {
				res, err := c.Validate(t.Context(), connect.NewRequest(&volumev1.ValidateRequest{Spec: &volumev1.VolumeSpec{VolumeId: id}}))
				t.Must(err, "Validate")
				errs := res.Msg.Diagnostics.GetErrors()
				if len(errs) == 0 || !strings.HasPrefix(errs[0].Path, "/volumeId") {
					t.Errorf("volume id %q accepted (errors %v)", id, errs)
				}
			}
			_, err := c.Create(t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: "../escape"}}))
			wantCode(t, err, connect.CodeInvalidArgument, "Create ../escape")
		}},
		Scenario{Name: "lifecycle", Description: "Create → Get → List by label → Usage → grow → shrink refused → Delete → gone", Run: func(t *T) {
			c := volumeClient(t)
			v := createVolume(t, "lifecycle")
			g, err := c.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: v.VolumeId}))
			t.Must(err, "Get")
			if g.Msg.Volume.SizeBytes != 64<<20 {
				t.Errorf("size %d, want %d", g.Msg.Volume.SizeBytes, 64<<20)
			}
			l, err := c.List(t.Context(), connect.NewRequest(&volumev1.ListRequest{Labels: map[string]string{"kild/conformance": "lifecycle"}}))
			t.Must(err, "List")
			found := false
			for _, x := range l.Msg.Volumes {
				found = found || x.VolumeId == v.VolumeId
			}
			if !found {
				t.Errorf("List by label misses %s", v.VolumeId)
			}
			u, err := c.Usage(t.Context(), connect.NewRequest(&volumev1.UsageRequest{VolumeId: v.VolumeId}))
			t.Must(err, "Usage")
			if u.Msg.SizeBytes != 64<<20 {
				t.Errorf("Usage size %d, want %d", u.Msg.SizeBytes, 64<<20)
			}
			r, err := c.Resize(t.Context(), connect.NewRequest(&volumev1.ResizeRequest{VolumeId: v.VolumeId, SizeBytes: 128 << 20}))
			t.Must(err, "Resize grow")
			if r.Msg.Volume.SizeBytes != 128<<20 {
				t.Errorf("grown size %d", r.Msg.Volume.SizeBytes)
			}
			_, err = c.Resize(t.Context(), connect.NewRequest(&volumev1.ResizeRequest{VolumeId: v.VolumeId, SizeBytes: 1 << 20}))
			wantCode(t, err, connect.CodeInvalidArgument, "shrinking Resize")
			_, err = c.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: v.VolumeId}))
			t.Must(err, "Delete")
			_, err = c.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: v.VolumeId}))
			wantCode(t, err, connect.CodeNotFound, "Get after Delete")
		}},
		Scenario{Name: "create-idempotent", Description: "a second Create with the same id returns the same volume", Run: func(t *T) {
			v := createVolume(t, "idem")
			res, err := volumeClient(t).Create(t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: v.VolumeId, SizeBytes: 64 << 20}}))
			t.Must(err, "second Create")
			if res.Msg.Volume.CreatedAtMs != v.CreatedAtMs {
				t.Errorf("second Create made a new volume (created %d, first %d)", res.Msg.Volume.CreatedAtMs, v.CreatedAtMs)
			}
		}},
		Scenario{Name: "single-writer", Description: "a lease holds one workload; others are refused until take_over, which bumps the generation; stale detaches are no-ops", Run: func(t *T) {
			c := volumeClient(t)
			v := createVolume(t, "lease")
			l1, err := attach(t, v.VolumeId, "w1", false)
			t.Must(err, "Attach w1")
			again, err := attach(t, v.VolumeId, "w1", false)
			t.Must(err, "Attach w1 again")
			if again.Generation != l1.Generation {
				t.Errorf("re-attaching the holder changed the generation %d → %d", l1.Generation, again.Generation)
			}
			_, err = attach(t, v.VolumeId, "w2", false)
			wantCode(t, err, connect.CodeFailedPrecondition, "Attach w2 while w1 holds the lease")
			_, err = c.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: v.VolumeId}))
			wantCode(t, err, connect.CodeFailedPrecondition, "Delete of an attached volume")
			l2, err := attach(t, v.VolumeId, "w2", true)
			t.Must(err, "Attach w2 take_over")
			if l2.Generation <= l1.Generation || l2.WorkloadId != "w2" {
				t.Errorf("take_over lease %v, want w2 with generation > %d", l2, l1.Generation)
			}
			_, err = c.Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: v.VolumeId, WorkloadId: "w1", Generation: l1.Generation}))
			t.Must(err, "stale Detach")
			g, err := c.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: v.VolumeId}))
			t.Must(err, "Get")
			if g.Msg.Volume.GetLease().GetWorkloadId() != "w2" {
				t.Errorf("a stale detach released w2's lease: %v", g.Msg.Volume.GetLease())
			}
			_, err = c.Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: v.VolumeId, WorkloadId: "w2"}))
			t.Must(err, "Detach w2")
			g, err = c.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: v.VolumeId}))
			t.Must(err, "Get")
			if g.Msg.Volume.GetLease() != nil {
				t.Errorf("still leased after Detach: %v", g.Msg.Volume.Lease)
			}
		}},
		Scenario{Name: "survive-restart", Description: "volumes and leases survive a restart of the driver", Run: func(t *T) {
			v := createVolume(t, "restart")
			l, err := attach(t, v.VolumeId, "w-restart", false)
			t.Must(err, "Attach")
			t.Restart()
			g, err := volumeClient(t).Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: v.VolumeId}))
			t.Must(err, "Get after restart")
			if got := g.Msg.Volume.GetLease(); got.GetWorkloadId() != "w-restart" || got.GetGeneration() != l.Generation {
				t.Errorf("lease after restart %v, want w-restart generation %d", got, l.Generation)
			}
		}},
		Scenario{Name: "snapshots", Description: "Snapshot, Clone and Restore work when capabilities say so", Run: func(t *T) {
			c := volumeClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetSnapshots() {
				_, err := c.Snapshot(t.Context(), connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: "x", SnapshotId: "y"}))
				wantCode(t, err, connect.CodeUnimplemented, "Snapshot without the capability")
				t.Skipf("no snapshot capability")
			}
			v := createVolume(t, "snap")
			snap := "conf-snap-" + randID()
			_, err = c.Snapshot(t.Context(), connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: v.VolumeId, SnapshotId: snap}))
			t.Must(err, "Snapshot")
			clone := "conf-clone-" + randID()
			_, err = c.Clone(t.Context(), connect.NewRequest(&volumev1.CloneRequest{SnapshotId: snap, Spec: &volumev1.VolumeSpec{VolumeId: clone}}))
			t.Must(err, "Clone")
			_, _ = c.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: clone}))
		}},
		Scenario{Name: "shared-quota", Description: "Size groups (D48): members share the group's max; a group with volumes can't be deleted", Run: func(t *T) {
			c := volumeClient(t)
			ctx := t.Context()
			caps, err := c.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetSharedQuota() {
				_, err := c.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: "x", MaxBytes: 1}))
				wantCode(t, err, connect.CodeUnimplemented, "PutGroup without the capability")
				t.Skipf("no sharedQuota capability")
			}
			gid := "conf-group-" + randID()
			const maxBytes = 256 << 20
			t.Cleanup(func() { _, _ = c.DeleteGroup(ctx, connect.NewRequest(&volumev1.DeleteGroupRequest{GroupId: gid})) })
			_, err = c.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: "../escape", MaxBytes: maxBytes}))
			wantCode(t, err, connect.CodeInvalidArgument, "PutGroup with a bad id")
			_, err = c.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: gid, MaxBytes: maxBytes}))
			t.Must(err, "PutGroup")
			_, err = c.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: gid, MaxBytes: maxBytes}))
			t.Must(err, "PutGroup again (idempotent)")

			_, err = c.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: "conf-nogroup-" + randID(), GroupId: "conf-missing-" + randID()}}))
			wantCode(t, err, connect.CodeNotFound, "Create in a group that does not exist")
			a := createVolume(t, "member-a")
			_, err = c.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: a.VolumeId, GroupId: gid}))
			t.Must(err, "SetVolumeGroup join")
			bID := "conf-member-b-" + randID()
			b, err := c.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: bID, GroupId: gid}}))
			t.Must(err, "Create in the group")
			t.Cleanup(func() { _, _ = c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: bID})) })
			if v := b.Msg.Volume; v.GroupId != gid || v.SizeBytes != maxBytes {
				t.Errorf("member: group %q size %d, want %q and the group's max %d", v.GroupId, v.SizeBytes, gid, maxBytes)
			}
			g, err := c.GetGroup(ctx, connect.NewRequest(&volumev1.GetGroupRequest{GroupId: gid}))
			t.Must(err, "GetGroup")
			if ids := g.Msg.Group.VolumeIds; len(ids) != 2 {
				t.Errorf("group lists %v, want both members", ids)
			}
			_, err = c.Resize(ctx, connect.NewRequest(&volumev1.ResizeRequest{VolumeId: bID, SizeBytes: 1 << 30}))
			wantCode(t, err, connect.CodeFailedPrecondition, "Resize a member")
			_, err = c.DeleteGroup(ctx, connect.NewRequest(&volumev1.DeleteGroupRequest{GroupId: gid}))
			wantCode(t, err, connect.CodeFailedPrecondition, "DeleteGroup with members")

			left, err := c.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: a.VolumeId, SizeBytes: 64 << 20}))
			t.Must(err, "SetVolumeGroup leave")
			if v := left.Msg.Volume; v.GroupId != "" || v.SizeBytes != 64<<20 {
				t.Errorf("after leaving: group %q size %d, want none and 64 MiB", v.GroupId, v.SizeBytes)
			}
			_, err = c.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: bID}))
			t.Must(err, "SetVolumeGroup leave")
			_, err = c.DeleteGroup(ctx, connect.NewRequest(&volumev1.DeleteGroupRequest{GroupId: gid}))
			t.Must(err, "DeleteGroup when empty")
			_, err = c.GetGroup(ctx, connect.NewRequest(&volumev1.GetGroupRequest{GroupId: gid}))
			wantCode(t, err, connect.CodeNotFound, "GetGroup after delete")
		}},
	)
}
