package api

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/telemetry"
)

func usageDoc() *domain.Document {
	vol := func(name string) *domain.Resource {
		return &domain.Resource{Kind: domain.KindVolume, Name: name, Spec: mustJSON(resourceSpec{Config: map[string]any{"sizeBytes": float64(10 << 30)}})}
	}
	return &domain.Document{Resources: map[string]*domain.Resource{
		"svc":   {Kind: domain.KindService, Name: "Minecraft", Volumes: []domain.VolumeAttachment{{Volume: "data", MountPath: "/data"}}},
		"data":  vol("minecraft-data"),
		"loose": vol("loose"),
	}}
}

// Where a volume's usage comes from: the driver's answer when there is one,
// else "not deployed" for volumes with nothing on disk yet, else "unknown".
func TestVolumeUsageSource(t *testing.T) {
	doc := usageDoc()
	deployed := map[string]*domain.Deployment{"svc": {ID: "dep_1"}}
	for _, c := range []struct {
		name    string
		vols    map[string]volUsage
		applied *domain.Document
		latest  map[string]*domain.Deployment
		id      string
		want    volUsage
	}{
		{"measured by the driver", map[string]volUsage{"data": {used: 42, state: usageMeasured}}, doc, deployed, "data", volUsage{used: 42, state: usageMeasured}},
		{"driver has no such volume", map[string]volUsage{"data": {state: usageNotDeployed}}, doc, deployed, "data", volUsage{state: usageNotDeployed}},
		{"staged, not applied", nil, &domain.Document{Resources: map[string]*domain.Resource{}}, deployed, "data", volUsage{state: usageNotDeployed}},
		{"service never deployed", nil, doc, nil, "data", volUsage{state: usageNotDeployed}},
		{"not attached to anything", nil, doc, deployed, "loose", volUsage{state: usageNotDeployed}},
		{"deployed, not measured yet", nil, doc, deployed, "data", volUsage{state: usageUnknown}},
	} {
		if got := volumeUsageIn(c.vols, c.applied, c.latest, doc, c.id); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A refresh keeps the last known usage of volumes the driver did not answer
// for and drops volumes no longer in the document.
func TestMergeUsage(t *testing.T) {
	doc := usageDoc()
	prev := map[string]volUsage{"data": {used: 5, state: usageMeasured}, "loose": {used: 7, state: usageMeasured}, "gone": {used: 1, state: usageMeasured}}
	got := map[string]volUsage{"data": measuredOrNot(true, 9)}
	next := mergeUsage(prev, got, doc)
	if len(next) != 2 || next["data"] != (volUsage{used: 9, state: usageMeasured}) || next["loose"] != prev["loose"] {
		t.Fatalf("merged: %+v", next)
	}
	if u := measuredOrNot(false, 123); u != (volUsage{state: usageNotDeployed}) {
		t.Fatalf("not on disk: %+v", u)
	}
}

// A real install shows measured numbers or nothing: no simulated volume usage,
// CPU, memory or traffic unless telemetry.fake.enabled (kild dev) is on.
func TestNoSimulationOnRealInstalls(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	s := &Server{cfg: cfg, obs: &obs{live: telemetry.NewLive()}}
	doc := usageDoc()
	vc := &viewCtx{envID: "env", doc: doc, applied: doc, latest: map[string]*domain.Deployment{"svc": {ID: "dep_1"}}, vols: s.volumeUsages("env")}
	r := vc.resource("svc", doc.Resources["svc"])
	if v := r.Volumes[0]; v.UsedBytes != 0 || v.Usage != usageUnknown || v.SizeBytes != 10<<30 {
		t.Fatalf("attached volume before any measurement: %+v", v)
	}
	if lv := vc.resource("loose", doc.Resources["loose"]); lv.UsedBytes != 0 || lv.Usage != usageNotDeployed {
		t.Fatalf("standalone volume: used %d, usage %q", lv.UsedBytes, lv.Usage)
	}
	if g := volumeGroupViews(&domain.Document{VolumeGroups: map[string]domain.VolumeGroup{"g": {Name: "media", MaxBytes: 1 << 30}},
		Resources: map[string]*domain.Resource{"v": {Kind: domain.KindVolume, VolumeGroup: "g"}}}, s.usedFn("env")); g[0].UsedBytes != 0 {
		t.Fatalf("group usage before any measurement: %+v", g[0])
	}

	now := time.Now()
	if m := s.sampleAt("svc", doc.Resources["svc"], now, true); m.CPU != 0 || m.Mem != 0 || m.Rx != 0 || m.Tx != 0 {
		t.Fatalf("simulated metrics on a real install: %+v", m)
	}
	if !s.realLogs("svc") {
		t.Fatal("the fake request log and wire producers must stay quiet on a real install")
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "telemetry.fake.enabled", true, "test"); err != nil {
		t.Fatal(err)
	}
	if m := s.sampleAt("svc", doc.Resources["svc"], now, true); m.CPU == 0 {
		t.Fatalf("kild dev keeps the simulation: %+v", m)
	}
}

// A size group's max can't go below what its volumes measurably use, and a
// volume can't join a group without room for its data.
func TestGroupBelowUsage(t *testing.T) {
	doc := &domain.Document{VolumeGroups: map[string]domain.VolumeGroup{"g": {Name: "media", MaxBytes: 10 << 30}}, Resources: map[string]*domain.Resource{
		"a": {Kind: domain.KindVolume, Name: "a", VolumeGroup: "g"},
		"b": {Kind: domain.KindVolume, Name: "b", Spec: mustJSON(resourceSpec{Config: map[string]any{"sizeBytes": float64(1 << 30)}})},
	}}
	used := map[string]int64{"a": 6 << 30, "b": 5 << 30}
	usedOf := func(id string) int64 { return used[id] }
	small := int64(1 << 30)
	if _, err := groupPatches(doc, &VolumeGroupChange{ID: "g", MaxBytes: &small}, usedOf); err == nil {
		t.Fatal("max below measured usage was accepted")
	}
	if _, err := groupPatches(doc, &VolumeGroupChange{ID: "g", MaxBytes: &small}, func(string) int64 { return 0 }); err != nil {
		t.Fatalf("nothing measured (not deployed): %v", err)
	}
	if err := groupMembership(doc, "b", doc.Resources["b"], "g", map[string]any{}, map[string]any{}, usedOf); err == nil {
		t.Fatal("joined a group without room for its data")
	}
}
