package api_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

type snapshotView struct{ ID, VolumeID, Name, Reason string }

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
	insts, err := h.st.ListComponentInstances(ctx, "v")
	if err != nil || len(insts) != 1 {
		t.Fatal(insts, err)
	}
	conn, err := h.host.Conn(insts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	drv := volumev1connect.NewVolumeServiceClient(conn.HTTPClient, conn.BaseURL)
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
