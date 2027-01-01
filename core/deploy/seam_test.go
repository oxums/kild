package deploy_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// TestVolumeGroup: a volume in a size group (D48) is created in the driver's
// group, mounted with its lease, and the environment view reads the group back.
func TestVolumeGroup(t *testing.T) {
	w := newWorld(t)
	volID := domain.NewID("res")
	w.doc.VolumeGroups = map[string]domain.VolumeGroup{"vg1": {Name: "shared", MaxBytes: 1 << 30}}
	w.doc.Resources[volID] = &domain.Resource{Kind: domain.KindVolume, Name: "data", VolumeGroup: "vg1",
		Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
	r := w.doc.Resources[w.resID]
	r.Spec = json.RawMessage(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"healthcheckPath":"/health","replicas":1}}`)
	r.Volumes = []domain.VolumeAttachment{{Volume: volID, MountPath: "/data"}}
	w.boot(nil)
	d := w.waitState(w.deploy("first").ID, domain.DeployActive, 10*time.Second)
	wl := w.workloads(d.ID)
	if len(wl) != 1 {
		t.Fatalf("%d workloads", len(wl))
	}
	m := wl[0].GetSpec().GetMounts()
	if len(m) != 1 || m[0].GetName() != "data" || m[0].GetLeaseGeneration() == 0 {
		t.Fatalf("mounts %v", m)
	}
	g := w.engine().VolumeGroups(w.ctx, w.env, w.doc)["vg1"]
	if g == nil || g.MaxBytes != 1<<30 || !slices.Contains(g.VolumeIds, m[0].GetVolumeId()) {
		t.Fatalf("group %v", g)
	}
}

// TestVolumeDriverOfMount: a volume is asked of the driver its service is bound to
// (disk images for a microVM, D357), not of the environment's.
func TestVolumeDriverOfMount(t *testing.T) {
	w := newWorld(t)
	disks, err := w.spy.Host.Create(w.ctx, component.CreateRequest{Component: "v/fake", Name: "disks"})
	must(t, err)
	allServe(t, w.spy.Host)
	volID, loose := domain.NewID("res"), domain.NewID("res")
	for _, id := range []string{volID, loose} {
		w.doc.Resources[id] = &domain.Resource{Kind: domain.KindVolume, Name: "data-" + id[len(id)-4:],
			Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
	}
	r := w.doc.Resources[w.resID]
	r.Spec = json.RawMessage(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"healthcheckPath":"/health","replicas":1}}`)
	r.Volumes = []domain.VolumeAttachment{{Volume: volID, MountPath: "/data"}}
	r.Bindings = map[string]string{"volumeDriver": disks.ID}
	w.boot(nil)
	w.waitState(w.deploy("first").ID, domain.DeployActive, 10*time.Second)

	for id, want := range map[string]string{volID: disks.ID, loose: w.inst["v"], w.resID: disks.ID} {
		b, err := w.engine().ResourceBindings(w.ctx, w.env, w.doc, id)
		if must(t, err); b[deploy.KindVolume] != want {
			t.Errorf("%s is kept by %q, want %q", w.doc.Resources[id].Name, b[deploy.KindVolume], want)
		}
	}
	usage := w.engine().VolumeUsage(w.ctx, w.env, w.doc)
	if !usage[volID].Exists || usage[loose].Exists {
		t.Errorf("usage %+v", usage)
	}
}
