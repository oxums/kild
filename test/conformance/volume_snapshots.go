package conformance

import (
	"strings"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Snapshot scenarios (capabilities.snapshots; docs/24-p2-storage.md "Volume
// snapshots"). The kit sees volumes only through the contract, so contents are
// not compared: these check records, ids, ordering, filters and the volume
// lifecycle around snapshots.

// snapCleaner deletes what a scenario made from snapshots: snapshots first,
// then the volumes, twice, because on ZFS a restored volume holds the
// snapshot it came from until that snapshot is deleted.
type snapCleaner struct {
	t     *T
	snaps []string
	vols  []string
}

func newSnapCleaner(t *T) *snapCleaner {
	s := &snapCleaner{t: t}
	t.Cleanup(func() {
		c := volumeClient(t)
		for range 2 {
			for _, id := range s.snaps {
				_, _ = c.DeleteSnapshot(t.Context(), connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: id}))
			}
			for _, id := range s.vols {
				_, _ = c.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: id}))
			}
		}
	})
	return s
}

func (s *snapCleaner) snapshot(volumeID string, labels map[string]string) *volumev1.VolumeSnapshot {
	id := "conf-snap-" + randID()
	s.snaps = append(s.snaps, id)
	res, err := volumeClient(s.t).Snapshot(s.t.Context(), connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: volumeID, SnapshotId: id, Labels: labels}))
	s.t.Must(err, "Snapshot "+volumeID)
	snap := res.Msg.GetSnapshot()
	if res.Msg.SnapshotId != id || snap.GetSnapshotId() != id || snap.GetVolumeId() != volumeID || snap.GetCreatedAtMs() == 0 {
		s.t.Errorf("Snapshot answered id %q, snapshot %v; want id %s of volume %s with a creation time", res.Msg.SnapshotId, snap, id, volumeID)
	}
	for k, v := range labels {
		if snap.GetLabels()[k] != v {
			s.t.Errorf("snapshot labels %v miss %s=%s", snap.GetLabels(), k, v)
		}
	}
	return snap
}

// fromSnapshot is Clone, or Restore with restore set.
func (s *snapCleaner) fromSnapshot(snapID, volumeID string, restore bool, labels map[string]string) (*volumev1.Volume, error) {
	s.vols = append(s.vols, volumeID)
	c := volumeClient(s.t)
	spec := &volumev1.VolumeSpec{VolumeId: volumeID, Labels: labels}
	if restore {
		res, err := c.Restore(s.t.Context(), connect.NewRequest(&volumev1.RestoreRequest{SnapshotId: snapID, Spec: spec}))
		if err != nil {
			return nil, err
		}
		return res.Msg.Volume, nil
	}
	res, err := c.Clone(s.t.Context(), connect.NewRequest(&volumev1.CloneRequest{SnapshotId: snapID, Spec: spec}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Volume, nil
}

func listSnapshots(t *T, volumeID string, labels map[string]string) []*volumev1.VolumeSnapshot {
	res, err := volumeClient(t).ListSnapshots(t.Context(), connect.NewRequest(&volumev1.ListSnapshotsRequest{VolumeId: volumeID, Labels: labels}))
	t.Must(err, "ListSnapshots")
	return res.Msg.Snapshots
}

func snapshotIDs(snaps []*volumev1.VolumeSnapshot) []string {
	out := make([]string, len(snaps))
	for i, s := range snaps {
		out[i] = s.SnapshotId
	}
	return out
}

func hasSnapshot(snaps []*volumev1.VolumeSnapshot, id string) bool {
	for _, s := range snaps {
		if s.SnapshotId == id {
			return true
		}
	}
	return false
}

// needSnapshots skips the scenario without capabilities.snapshots.
func needSnapshots(t *T) {
	caps, err := volumeClient(t).GetCapabilities(t.Context(), connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	if !caps.Msg.Capabilities.GetSnapshots() {
		t.Skipf("no snapshot capability")
	}
}

// snapshotsBasic is the "snapshots" scenario.
func snapshotsBasic(t *T) {
	c := volumeClient(t)
	ctx := t.Context()
	caps, err := c.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	if !caps.Msg.Capabilities.GetSnapshots() {
		_, err := c.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: "x", SnapshotId: "y"}))
		wantCode(t, err, connect.CodeUnimplemented, "Snapshot without the capability")
		_, err = c.Clone(ctx, connect.NewRequest(&volumev1.CloneRequest{SnapshotId: "y", Spec: &volumev1.VolumeSpec{VolumeId: "z"}}))
		wantCode(t, err, connect.CodeUnimplemented, "Clone without the capability")
		_, err = c.Restore(ctx, connect.NewRequest(&volumev1.RestoreRequest{SnapshotId: "y", Spec: &volumev1.VolumeSpec{VolumeId: "z"}}))
		wantCode(t, err, connect.CodeUnimplemented, "Restore without the capability")
		_, err = c.ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{}))
		wantCode(t, err, connect.CodeUnimplemented, "ListSnapshots without the capability")
		_, err = c.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: "y"}))
		wantCode(t, err, connect.CodeUnimplemented, "DeleteSnapshot without the capability")
		t.Skipf("no snapshot capability")
	}
	v := createVolume(t, "snap")
	s := newSnapCleaner(t)
	snap := s.snapshot(v.VolumeId, map[string]string{"kild/reason": "manual"})
	if snap.ReferencedBytes != 0 && snap.UsedBytes > snap.ReferencedBytes {
		t.Errorf("snapshot holds %d bytes of its own but references only %d", snap.UsedBytes, snap.ReferencedBytes)
	}
	clone := "conf-clone-" + randID()
	cv, err := s.fromSnapshot(snap.SnapshotId, clone, false, map[string]string{"kild/conformance": "clone"})
	t.Must(err, "Clone")
	if cv.GetVolumeId() != clone || cv.GetLabels()["kild/conformance"] != "clone" || cv.GetLease() != nil {
		t.Errorf("Clone answered %v, want an unattached volume %s with its labels", cv, clone)
	}
	if cv.GetSizeBytes() < v.SizeBytes {
		t.Errorf("clone size %d is smaller than the source's %d", cv.GetSizeBytes(), v.SizeBytes)
	}
	_, err = c.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: clone}))
	t.Must(err, "Get the clone")
	_, err = c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: clone}))
	t.Must(err, "Delete the clone (its snapshot and source stay)")
	_, err = c.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: v.VolumeId}))
	t.Must(err, "Get the source after deleting its clone")
	if !hasSnapshot(listSnapshots(t, v.VolumeId, nil), snap.SnapshotId) {
		t.Errorf("deleting a clone took its snapshot %s with it", snap.SnapshotId)
	}
}

func init() {
	Register("volume",
		Scenario{Name: "snapshot-ids", Description: "snapshot ids follow the volume id rules, are unique, and DeleteSnapshot is idempotent", Run: func(t *T) {
			needSnapshots(t)
			c := volumeClient(t)
			ctx := t.Context()
			v := createVolume(t, "snapids")
			w := createVolume(t, "snapids2")
			_, err := c.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: v.VolumeId, SnapshotId: "../escape"}))
			wantCode(t, err, connect.CodeInvalidArgument, "Snapshot with id ../escape")
			_, err = c.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: "conf-missing-" + randID(), SnapshotId: "conf-snap-" + randID()}))
			wantCode(t, err, connect.CodeNotFound, "Snapshot of a volume that does not exist")
			s := newSnapCleaner(t)
			snap := s.snapshot(v.VolumeId, nil)
			_, err = c.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: v.VolumeId, SnapshotId: snap.SnapshotId}))
			wantCode(t, err, connect.CodeAlreadyExists, "Snapshot with a taken id")
			_, err = c.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: w.VolumeId, SnapshotId: snap.SnapshotId}))
			wantCode(t, err, connect.CodeAlreadyExists, "Snapshot of another volume with a taken id")
			_, err = c.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: snap.SnapshotId}))
			t.Must(err, "DeleteSnapshot")
			_, err = c.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: snap.SnapshotId}))
			t.Must(err, "DeleteSnapshot again (idempotent)")
			_, err = c.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: "conf-never-" + randID()}))
			t.Must(err, "DeleteSnapshot of an id never used")
			if hasSnapshot(listSnapshots(t, "", nil), snap.SnapshotId) {
				t.Errorf("deleted snapshot %s is still listed", snap.SnapshotId)
			}
			_, err = c.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: w.VolumeId, SnapshotId: snap.SnapshotId}))
			t.Must(err, "Snapshot reusing a deleted snapshot's id")
		}},
		Scenario{Name: "snapshot-list", Description: "ListSnapshots is newest first and filters by volume and labels", Run: func(t *T) {
			needSnapshots(t)
			a := createVolume(t, "snaplist-a")
			b := createVolume(t, "snaplist-b")
			run := randID()
			s := newSnapCleaner(t)
			s1 := s.snapshot(a.VolumeId, map[string]string{"kild/conformance-run": run, "kild/reason": "manual"})
			s2 := s.snapshot(a.VolumeId, map[string]string{"kild/conformance-run": run, "kild/reason": "backup"})
			s3 := s.snapshot(b.VolumeId, map[string]string{"kild/conformance-run": run, "kild/reason": "backup"})

			got := listSnapshots(t, a.VolumeId, nil)
			if ids := snapshotIDs(got); len(ids) != 2 || !hasSnapshot(got, s1.SnapshotId) || !hasSnapshot(got, s2.SnapshotId) {
				t.Errorf("ListSnapshots for %s: %v, want %s and %s", a.VolumeId, ids, s1.SnapshotId, s2.SnapshotId)
			}
			for i := 1; i < len(got); i++ {
				if got[i].CreatedAtMs > got[i-1].CreatedAtMs {
					t.Errorf("ListSnapshots is not newest first: %v", snapshotIDs(got))
				}
			}
			for _, x := range got {
				if x.VolumeId != a.VolumeId || x.Labels["kild/conformance-run"] != run {
					t.Errorf("listed snapshot %v: want volume %s and its labels", x, a.VolumeId)
				}
			}
			if ids := snapshotIDs(listSnapshots(t, b.VolumeId, nil)); len(ids) != 1 || ids[0] != s3.SnapshotId {
				t.Errorf("ListSnapshots for %s: %v, want only %s", b.VolumeId, ids, s3.SnapshotId)
			}
			backups := listSnapshots(t, "", map[string]string{"kild/conformance-run": run, "kild/reason": "backup"})
			if ids := snapshotIDs(backups); len(ids) != 2 || !hasSnapshot(backups, s2.SnapshotId) || !hasSnapshot(backups, s3.SnapshotId) {
				t.Errorf("ListSnapshots by labels: %v, want %s and %s", ids, s2.SnapshotId, s3.SnapshotId)
			}
			if ids := snapshotIDs(listSnapshots(t, a.VolumeId, map[string]string{"kild/conformance-run": run, "kild/reason": "backup"})); len(ids) != 1 || ids[0] != s2.SnapshotId {
				t.Errorf("ListSnapshots by volume and labels: %v, want only %s", ids, s2.SnapshotId)
			}
			all := listSnapshots(t, "", nil)
			for _, id := range []string{s1.SnapshotId, s2.SnapshotId, s3.SnapshotId} {
				if !hasSnapshot(all, id) {
					t.Errorf("ListSnapshots without filters misses %s", id)
				}
			}
		}},
		Scenario{Name: "snapshot-restore", Description: "Clone and Restore always make a new volume; a restored volume outlives its source", Run: func(t *T) {
			needSnapshots(t)
			c := volumeClient(t)
			ctx := t.Context()
			a := createVolume(t, "restore")
			s := newSnapCleaner(t)
			snap := s.snapshot(a.VolumeId, nil)
			_, err := s.fromSnapshot(snap.SnapshotId, a.VolumeId, true, nil)
			wantCode(t, err, connect.CodeAlreadyExists, "Restore into an existing volume")
			_, err = s.fromSnapshot(snap.SnapshotId, a.VolumeId, false, nil)
			wantCode(t, err, connect.CodeAlreadyExists, "Clone into an existing volume")
			_, err = s.fromSnapshot("conf-missing-"+randID(), "conf-restore-"+randID(), true, nil)
			wantCode(t, err, connect.CodeNotFound, "Restore from a snapshot that does not exist")
			_, err = s.fromSnapshot(snap.SnapshotId, "../escape", true, nil)
			wantCode(t, err, connect.CodeInvalidArgument, "Restore into id ../escape")

			r := "conf-restore-" + randID()
			rv, err := s.fromSnapshot(snap.SnapshotId, r, true, map[string]string{"kild/conformance": "restore"})
			t.Must(err, "Restore")
			if rv.GetVolumeId() != r || rv.GetLabels()["kild/conformance"] != "restore" {
				t.Errorf("Restore answered %v, want volume %s with its labels", rv, r)
			}
			l, err := attach(t, r, "w-restore", false)
			t.Must(err, "Attach the restored volume")
			_, err = c.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: r, WorkloadId: "w-restore", Generation: l.Generation}))
			t.Must(err, "Detach the restored volume")

			_, err = c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: a.VolumeId}))
			t.Must(err, "Delete the source of a restored volume")
			_, err = c.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: r}))
			t.Must(err, "Get the restored volume after deleting its source")
			if !hasSnapshot(listSnapshots(t, "", nil), snap.SnapshotId) {
				t.Errorf("snapshot %s vanished with its source volume, though a volume was restored from it", snap.SnapshotId)
			}
			_, err = s.fromSnapshot(snap.SnapshotId, "conf-restore2-"+randID(), true, nil)
			t.Must(err, "Restore again after the source is gone")
		}},
		Scenario{Name: "snapshot-delete-volume", Description: "deleting a volume with snapshots either keeps them restorable or is refused until they are deleted", Run: func(t *T) {
			needSnapshots(t)
			c := volumeClient(t)
			ctx := t.Context()
			v := createVolume(t, "snapdel")
			s := newSnapCleaner(t)
			snap := s.snapshot(v.VolumeId, nil)
			_, err := c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: v.VolumeId}))
			switch connect.CodeOf(err) {
			case connect.CodeFailedPrecondition: // ZFS: snapshots die with their dataset
				if !strings.Contains(err.Error(), snap.SnapshotId) {
					t.Errorf("the refusal does not name the snapshot %s: %v", snap.SnapshotId, err)
				}
				_, err = c.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: snap.SnapshotId}))
				t.Must(err, "DeleteSnapshot")
				_, err = c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: v.VolumeId}))
				t.Must(err, "Delete once its snapshots are gone")
			case connect.CodeUnknown:
				if err != nil {
					t.Fatalf("Delete: %v", err)
				}
				got := listSnapshots(t, v.VolumeId, nil)
				if !hasSnapshot(got, snap.SnapshotId) {
					t.Fatalf("Delete succeeded but took snapshot %s with it: refuse instead (FailedPrecondition)", snap.SnapshotId)
				}
				_, err = s.fromSnapshot(snap.SnapshotId, "conf-afterdel-"+randID(), true, nil)
				t.Must(err, "Restore a snapshot of a deleted volume")
			default:
				t.Errorf("Delete of a volume with snapshots: %v, want success or FailedPrecondition", err)
			}
		}},
		Scenario{Name: "snapshot-group", Description: "SnapshotGroup takes a snapshot of every volume it is asked for or of none (Unimplemented without the capability)", Run: snapshotGroup},
		Scenario{Name: "snapshot-survive-restart", Description: "snapshots and their labels survive a restart of the driver", Run: func(t *T) {
			needSnapshots(t)
			v := createVolume(t, "snaprestart")
			s := newSnapCleaner(t)
			snap := s.snapshot(v.VolumeId, map[string]string{"kild/reason": "pre-restore"})
			t.Restart()
			got := listSnapshots(t, v.VolumeId, nil)
			if len(got) != 1 || got[0].SnapshotId != snap.SnapshotId || got[0].Labels["kild/reason"] != "pre-restore" || got[0].CreatedAtMs != snap.CreatedAtMs {
				t.Errorf("after restart ListSnapshots gives %v, want %v", got, snap)
			}
			_, err := s.fromSnapshot(snap.SnapshotId, "conf-clone-"+randID(), false, nil)
			t.Must(err, "Clone after restart")
		}},
	)
}

// snapshotGroup: all of them or none, whatever is wrong with one of them.
func snapshotGroup(t *T) {
	needSnapshots(t)
	c := volumeClient(t)
	ctx := t.Context()
	caps, err := c.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	group := func(reqs ...*volumev1.SnapshotRequest) (*connect.Response[volumev1.SnapshotGroupResponse], error) {
		return c.SnapshotGroup(ctx, connect.NewRequest(&volumev1.SnapshotGroupRequest{Snapshots: reqs}))
	}
	if !caps.Msg.Capabilities.GetSnapshotGroup() {
		_, err := group(&volumev1.SnapshotRequest{VolumeId: "x", SnapshotId: "y"})
		wantCode(t, err, connect.CodeUnimplemented, "SnapshotGroup without the capability")
		t.Skipf("no snapshotGroup capability")
	}
	a, b := createVolume(t, "group-a"), createVolume(t, "group-b")
	s := newSnapCleaner(t)
	id := func() string {
		x := "conf-snap-" + randID()
		s.snaps = append(s.snaps, x)
		return x
	}
	one, two := id(), id()
	labels := map[string]string{"kild/reason": "point"}
	res, err := group(&volumev1.SnapshotRequest{VolumeId: a.VolumeId, SnapshotId: one, Labels: labels}, &volumev1.SnapshotRequest{VolumeId: b.VolumeId, SnapshotId: two, Labels: labels})
	t.Must(err, "SnapshotGroup")
	if got := res.Msg.Snapshots; len(got) != 2 || got[0].GetSnapshotId() != one || got[0].GetVolumeId() != a.VolumeId || got[1].GetSnapshotId() != two || got[1].GetVolumeId() != b.VolumeId ||
		got[0].GetCreatedAtMs() == 0 || res.Msg.SpreadMs < 0 {
		t.Errorf("SnapshotGroup answered %v with a spread of %d ms, want %s of %s and %s of %s, in the order asked", got, res.Msg.SpreadMs, one, a.VolumeId, two, b.VolumeId)
	}
	if atomic := caps.Msg.Capabilities.GetSnapshotAtomic(); atomic != (res.Msg.SpreadMs == 0) {
		t.Errorf("snapshotAtomic is %v and the spread is %d ms: 0 is for all of them in one step, and for nothing else", atomic, res.Msg.SpreadMs)
	}
	for v, want := range map[string]string{a.VolumeId: one, b.VolumeId: two} {
		if got := listSnapshots(t, v, labels); len(got) != 1 || got[0].SnapshotId != want {
			t.Errorf("ListSnapshots for %s after a group: %v, want %s with its labels", v, snapshotIDs(got), want)
		}
	}
	_, err = s.fromSnapshot(two, "conf-clone-"+randID(), false, nil)
	t.Must(err, "Clone a snapshot of a group")

	// Whatever is wrong with one of them, the others are not taken either.
	for _, x := range []struct {
		what string
		code connect.Code
		bad  *volumev1.SnapshotRequest
	}{
		{"a volume that does not exist", connect.CodeNotFound, &volumev1.SnapshotRequest{VolumeId: "conf-missing-" + randID(), SnapshotId: id()}},
		{"the same volume twice", connect.CodeInvalidArgument, &volumev1.SnapshotRequest{VolumeId: a.VolumeId, SnapshotId: id()}},
		{"a taken snapshot id", connect.CodeAlreadyExists, &volumev1.SnapshotRequest{VolumeId: b.VolumeId, SnapshotId: two}},
		{"a bad snapshot id", connect.CodeInvalidArgument, &volumev1.SnapshotRequest{VolumeId: b.VolumeId, SnapshotId: "../escape"}},
	} {
		first := id()
		_, err := group(&volumev1.SnapshotRequest{VolumeId: a.VolumeId, SnapshotId: first}, x.bad)
		wantCode(t, err, x.code, "SnapshotGroup with "+x.what)
		if hasSnapshot(listSnapshots(t, "", nil), first) {
			t.Errorf("SnapshotGroup with %s failed and still left snapshot %s", x.what, first)
		}
	}
	if !hasSnapshot(listSnapshots(t, "", nil), two) {
		t.Errorf("a refused group took the snapshot %s that was there before with it", two)
	}
	_, err = group()
	wantCode(t, err, connect.CodeInvalidArgument, "SnapshotGroup of nothing")
}
