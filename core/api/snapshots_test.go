package api_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

type snapshotView struct{ ID, VolumeID, Name, Reason string }

// volumes is the fake volume driver itself.
func (h *harness) volumes() volumev1connect.VolumeServiceClient {
	h.t.Helper()
	insts, err := h.st.ListComponentInstances(context.Background(), "v")
	if err != nil || len(insts) != 1 {
		h.t.Fatal(insts, err)
	}
	conn, err := h.host.Conn(insts[0].ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return volumev1connect.NewVolumeServiceClient(conn.HTTPClient, conn.BaseURL)
}

// TestVolumeSnapshots takes, lists, restores, clones and deletes snapshots of
// a volume on v/fake through the API.
func TestVolumeSnapshots(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("data")
	env := "/v1/environments/" + p.Environment.ID
	var cs changeset
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "pgdata", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}}}, &cs)
	volID := cs.Changes[0].ResourceID
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	base := env + "/volumes/" + volID + "/snapshots"

	var capab struct {
		Supported bool
		Driver    string
	}
	owner.ok("GET", base+"/capability", nil, &capab)
	if !capab.Supported || capab.Driver != "v/fake" {
		t.Fatalf("capability %+v", capab)
	}
	// Not deployed yet: the driver has no volume to snapshot.
	owner.fails(409, "volume_not_created", "POST", base, map[string]any{"name": "before"})

	ctx := context.Background()
	drv := h.volumes()
	if _, err := drv.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: deploy.VolumeKey(p.Environment.ID, volID)}})); err != nil {
		t.Fatal(err)
	}

	var snap snapshotView
	owner.ok("POST", base, map[string]any{"name": "before migration", "reason": "manual"}, &snap)
	if snap.ID == "" || snap.Name != "before migration" || snap.VolumeID != volID {
		t.Fatalf("snapshot %+v", snap)
	}
	var list struct{ Items []snapshotView }
	owner.ok("GET", base, nil, &list)
	if len(list.Items) != 1 || list.Items[0].ID != snap.ID {
		t.Fatalf("list %+v", list.Items)
	}

	// Restore and clone stage new volumes the driver already holds.
	for _, path := range []string{"/restore", "/clone"} {
		var out struct{ VolumeID string }
		owner.ok("POST", base+"/"+snap.ID+path, map[string]any{"name": "pgdata copy"}, &out)
		if out.VolumeID == "" || out.VolumeID == volID {
			t.Fatalf("%s: %+v", path, out)
		}
		if _, err := drv.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: deploy.VolumeKey(p.Environment.ID, out.VolumeID)})); err != nil {
			t.Fatalf("%s: driver has no volume: %v", path, err)
		}
	}

	owner.fails(422, "confirmation_required", "DELETE", base+"/"+snap.ID, nil)
	owner.ok("DELETE", base+"/"+snap.ID+"?confirm=true", nil, nil)
	owner.ok("GET", base, nil, &list)
	if len(list.Items) != 0 {
		t.Fatalf("after delete %+v", list.Items)
	}
}

// The snapshots of a service's two volumes go back one after the other before
// a deploy, and neither puts the other's old volume back. A volume that can't
// take its place is not made.
func TestSnapshotsReplaceTwoVolumes(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("data")
	env := "/v1/environments/" + p.Environment.ID
	web, _ := owner.stageService(p.Environment.ID, "web")
	ctx, drv := context.Background(), h.volumes()
	var vols, restore []string
	for _, name := range []string{"uploads", "cache"} {
		var cs changeset
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": name, "kind": "volume"}}, &cs)
		vols = append(vols, cs.Changes[len(cs.Changes)-1].ResourceID)
	}
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"volumes": []map[string]any{
		{"volume": vols[0], "mountPath": "/uploads"}, {"volume": vols[1], "mountPath": "/cache"}}}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	for _, id := range vols {
		if _, err := drv.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: deploy.VolumeKey(p.Environment.ID, id)}})); err != nil {
			t.Fatal(err)
		}
		var snap snapshotView
		owner.ok("POST", env+"/volumes/"+id+"/snapshots", map[string]any{"name": "before"}, &snap)
		restore = append(restore, env+"/volumes/"+id+"/snapshots/"+snap.ID+"/restore")
	}
	replace := map[string]any{"mode": "replace", "name": "from a snapshot"}
	var a, b, again struct{ VolumeID string }
	owner.ok("POST", restore[0], replace, &a)
	owner.ok("POST", restore[1], replace, &b)
	owner.ok("POST", restore[0], replace, &again)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	rev, err := h.st.GetRevision(ctx, p.Environment.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	doc := rev.Document
	if v := doc.Resources[web].Volumes; len(v) != 2 || v[0].Volume != again.VolumeID || v[0].MountPath != "/uploads" || v[1].Volume != b.VolumeID || v[1].MountPath != "/cache" {
		t.Fatalf("%+v, want %s and %s", v, again.VolumeID, b.VolumeID)
	}
	if doc.Resources[vols[0]] == nil || doc.Resources[vols[1]] == nil || doc.Resources[a.VolumeID].Name != "from a snapshot" || doc.Resources[again.VolumeID].Name != "from a snapshot 3" {
		t.Fatalf("%+v", doc.Resources)
	}

	count := func() int {
		t.Helper()
		list, err := drv.List(ctx, connect.NewRequest(&volumev1.ListRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		return len(list.Msg.Volumes)
	}
	owner.ok("POST", env+"/volumes/"+b.VolumeID+"/snapshots", map[string]any{"name": "now"}, &struct{}{})
	var list struct{ Items []snapshotView }
	owner.ok("GET", env+"/volumes/"+b.VolumeID+"/snapshots", nil, &list)
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "delete", "resourceId": web}, nil)
	was := count()
	if d := owner.fails(409, "place_gone", "POST", env+"/volumes/"+b.VolumeID+"/snapshots/"+list.Items[0].ID+"/restore", replace).Detail; !strings.Contains(d, "Open Review and discard the change to web") {
		t.Fatal(d)
	}
	if n := count(); n != was {
		t.Fatalf("%d volumes, there were %d", n, was)
	}
}
