package api

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

func TestBackendFit(t *testing.T) {
	be := func(id, comp string, provides ...string) backendInstance {
		return backendInstance{ci: &domain.ComponentInstance{ID: id, Kind: "c", Component: comp, Name: id, Enabled: true}, state: string(component.StateServing),
			info: &component.ComponentInfo{ID: comp, Provides: provides}}
	}
	container := be("agent:container", "c/container", "netns", "volume.dir")
	gvisor := be("agent:gvisor", "c/gvisor", "netns", "volume.dir", "checkpoint")
	docker := be("dock", "c/docker", "volume.named", "network.foreign")
	fit := func(b backendInstance, r *domain.Resource, network string, allowed bool, from *backendInstance) (string, []string) {
		driver := func(b backendInstance) string {
			if b.wantsDisks() {
				return "agent:image"
			}
			return "agent:dir"
		}
		var was *deploy.VolumePlace
		if from != nil {
			p := from.place(driver(*from))
			was = &p
		}
		return backendFit(b, r, network, allowed, was, b.place(driver(b)))
	}
	plain := &domain.Resource{Kind: domain.KindService, Name: "web"}
	withVol := &domain.Resource{Kind: domain.KindService, Name: "db", Volumes: []domain.VolumeAttachment{{Volume: "res_v", MountPath: "/data"}}}

	if r, w := fit(gvisor, withVol, "agent:bridge", true, &container); r != "" || len(w) != 0 {
		t.Fatalf("gvisor shares c/container's volumes and netns: %q %v", r, w)
	}
	if r, _ := fit(docker, plain, "agent:bridge", true, nil); !strings.Contains(r, "private network") {
		t.Fatalf("docker can't join the bridge's netns: %q", r)
	}
	r, w := fit(docker, withVol, "", true, &container)
	if r != "" || len(w) != 1 || !strings.Contains(w[0], "empty volumes") {
		t.Fatalf("docker without a network: usable, warned about volume data: %q %v", r, w)
	}
	if r, w := fit(docker, withVol, "", true, nil); r != "" || len(w) != 0 {
		t.Fatalf("nothing deployed yet: no data to warn about: %q %v", r, w)
	}
	novol := be("nv", "c/x", "netns")
	if r, _ := fit(novol, withVol, "", true, nil); !strings.Contains(r, "can't mount volumes") {
		t.Fatalf("no volume support: %q", r)
	}
	off := container
	off.ci = &domain.ComponentInstance{ID: "off", Kind: "c", Component: "c/container", Name: "off"}
	if r, _ := fit(off, plain, "", true, nil); !strings.Contains(r, "turned off") {
		t.Fatalf("disabled: %q", r)
	}
	if r, _ := fit(container, plain, "", false, nil); !strings.Contains(r, "Access") {
		t.Fatalf("not granted: %q", r)
	}
	unknown := container
	unknown.info = nil
	if r, _ := fit(unknown, plain, "", true, nil); r == "" {
		t.Fatal("an instance that can't describe itself is not offered")
	}
	crashed := container
	crashed.state = string(component.StateBackoff)
	if r, w := fit(crashed, plain, "", true, nil); r != "" || len(w) != 1 {
		t.Fatalf("crashed: usable with a warning: %q %v", r, w)
	}

	// A microVM (D357) mounts disk images only, and says why it cannot start before anyone deploys to it.
	vm := be("agent:microvm", "c/microvm", "netns", "volume.block")
	if r, w := fit(vm, plain, "agent:bridge", true, &container); r != "" || len(w) != 0 {
		t.Fatalf("no volumes: %q %v", r, w)
	}
	if r, _ := fit(vm, withVol, "agent:bridge", true, nil); !strings.Contains(r, "Add v/image") {
		t.Fatalf("no driver of disk images: %q", r)
	}
	vm.drivers = []string{"agent:image"}
	if r, w := fit(vm, withVol, "agent:bridge", true, &container); r != "" || len(w) != 1 || !strings.Contains(w[0], "empty volumes") {
		t.Fatalf("directories do not become disks: %q %v", r, w)
	}
	vm.state, vm.why = string(component.StateDegraded), "the processor does not offer virtualization"
	if r, _ := fit(vm, plain, "", true, nil); !strings.Contains(r, vm.why) {
		t.Fatalf("no KVM: %q", r)
	}
}

// TestDriverFor: naming a backend keeps the volume driver the data is with, where the backend can mount what it makes.
func TestDriverFor(t *testing.T) {
	dirs, disks := backendInstance{drivers: []string{"agent:dir", "fast"}, keeps: []string{"agent:dir", "fast", "off"}}, backendInstance{drivers: []string{"agent:image"}, keeps: []string{"agent:image"}}
	for _, c := range []struct {
		name                      string
		b                         backendInstance
		bound, inherited, serving string
		named                     bool
		want                      string
	}{
		{"nothing special", dirs, "", "agent:dir", "", true, "agent:dir"},
		{"its own", dirs, "fast", "agent:dir", "agent:dir", true, "fast"},
		{"its own does not fit", dirs, "agent:image", "agent:dir", "", true, "agent:dir"},
		{"its own is turned off", dirs, "off", "agent:dir", "", true, "off"},
		{"its data is with one that is gone", dirs, "", "agent:dir", "gone", true, "agent:dir"},
		{"the inherited one changed, the backend is named", dirs, "", "agent:image", "fast", true, "fast"},
		{"the same, another of the same kind", dirs, "", "agent:dir", "fast", true, "fast"},
		{"back to the default backend", dirs, "", "agent:dir", "fast", false, "agent:dir"},
		{"to a microVM", disks, "", "agent:dir", "agent:dir", true, "agent:image"},
		{"no driver known", backendInstance{}, "", "agent:dir", "", true, "agent:dir"},
	} {
		if got := c.b.driverFor(c.bound, c.inherited, c.serving, c.named); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestBindingsPatchAndPaths(t *testing.T) {
	id, empty := " agent:gvisor ", ""
	got := bindingsPatch(map[string]*string{"backend": &id})
	if got["backend"] != "agent:gvisor" {
		t.Fatalf("trimmed: %v", got)
	}
	got = bindingsPatch(map[string]*string{"backend": &empty})
	if v, ok := got["backend"]; !ok || v != nil {
		t.Fatalf("\"\" clears: %v", got)
	}
	if p, prefix := uiPathOf("/bindings/backend"); p != "bindings.backend" || prefix != "/bindings/backend" {
		t.Fatalf("uiPathOf: %q %q", p, prefix)
	}
	if s := summarize("bindings.backend", "a", nil); !strings.Contains(s, "default") {
		t.Fatalf("summary: %q", s)
	}
}
