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
