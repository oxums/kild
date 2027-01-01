package api

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func volDoc() *domain.Document {
	d := domain.NewDocument()
	d.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "API"}
	d.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "Web"}
	for _, id := range []string{"res_v1", "res_v2", "res_v3", "res_v4"} {
		d.Resources[id] = &domain.Resource{Kind: domain.KindVolume, Name: id}
	}
	return d
}

func TestCheckVolumes(t *testing.T) {
	d := volDoc()
	api := d.Resources["res_api"]
	m := func(id, p string) VolumeMount { return VolumeMount{Volume: id, MountPath: p} }

	got, err := checkVolumes(d, "res_api", api, []VolumeMount{m("res_v1", "/data/"), m("res_v2", " /cache")}, 3)
	must(t, err)
	if !reflect.DeepEqual(got, []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/data"}, {Volume: "res_v2", MountPath: "/cache"}}) {
		t.Fatalf("cleaned %+v", got)
	}
	bad := map[string][]VolumeMount{
		"over the limit":   {m("res_v1", "/a"), m("res_v2", "/b"), m("res_v3", "/c"), m("res_v4", "/d")},
		"same mount path":  {m("res_v1", "/data"), m("res_v2", "/data/")},
		"relative path":    {m("res_v1", "data")},
		"root":             {m("res_v1", "/")},
		"not a volume":     {m("res_web", "/w")},
		"listed twice":     {m("res_v1", "/a"), m("res_v1", "/b")},
		"unknown resource": {m("res_nope", "/a")},
	}
	for name, mounts := range bad {
		if _, err := checkVolumes(d, "res_api", api, mounts, 3); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	_, err = checkVolumes(d, "res_api", api, []VolumeMount{m("res_v1", "/a"), m("res_v1", "/b")}, 3)
	if err == nil || !strings.Contains(err.Error(), "already attached to this service at /a") {
		t.Errorf("listed twice: %v, want where it is mounted and what to do", err)
	}
	// Single writer: a volume attached elsewhere is refused.
	d.Resources["res_web"].Volumes = []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/data"}}
	if _, err := checkVolumes(d, "res_api", api, []VolumeMount{m("res_v1", "/data")}, 3); err == nil {
		t.Error("volume attached twice accepted")
	}
	// A volume can't take volumes.
	if _, err := checkVolumes(d, "res_v2", d.Resources["res_v2"], []VolumeMount{m("res_v3", "/x")}, 3); err == nil {
		t.Error("volume on a volume accepted")
	}
	// The document rules agree: duplicate mount paths and double attachment fail validation.
	d.Resources["res_api"].Volumes = []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/data"}}
	if d.Validate() == nil {
		t.Error("document with a volume on two services validated")
	}
	d.Resources["res_api"].Volumes = []domain.VolumeAttachment{{Volume: "res_v2", MountPath: "/data"}, {Volume: "res_v3", MountPath: "/data"}}
	d.Resources["res_web"].Volumes = nil
	if d.Validate() == nil {
		t.Error("duplicate mount path validated")
	}
}

func TestResizeAndDetach(t *testing.T) {
	d := volDoc()
	v := d.Resources["res_v1"]
	v.Spec = mustJSON(resourceSpec{Config: map[string]any{"sizeBytes": float64(5 << 30)}})
	if volumeSize(v) != 5<<30 {
		t.Fatalf("size %d", volumeSize(v))
	}
	if checkResize(v, map[string]any{"sizeBytes": float64(4 << 30)}) == nil {
		t.Error("shrink accepted")
	}
	must(t, checkResize(v, map[string]any{"sizeBytes": float64(6 << 30)}))
	d.Resources["res_api"].Volumes = []domain.VolumeAttachment{{Volume: "res_v1", MountPath: "/a"}, {Volume: "res_v2", MountPath: "/b"}}
	ps := detachPatches(d, "res_v1")
	if len(ps) != 1 || ps[0].ResourceID != "res_api" || string(ps[0].Value) != `{"volumes":[{"volume":"res_v2","mountPath":"/b"}]}` {
		t.Fatalf("detach %+v %s", ps, ps[0].Value)
	}
}
