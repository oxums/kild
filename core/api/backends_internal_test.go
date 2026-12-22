package api

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/component"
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
	plain := &domain.Resource{Kind: domain.KindService, Name: "web"}
	withVol := &domain.Resource{Kind: domain.KindService, Name: "db", Volumes: []domain.VolumeAttachment{{Volume: "res_v", MountPath: "/data"}}}

	if r, w := backendFit(gvisor, withVol, "agent:bridge", true, &container); r != "" || len(w) != 0 {
		t.Fatalf("gvisor shares c/container's volumes and netns: %q %v", r, w)
	}
	if r, _ := backendFit(docker, plain, "agent:bridge", true, nil); !strings.Contains(r, "private network") {
		t.Fatalf("docker can't join the bridge's netns: %q", r)
	}
	r, w := backendFit(docker, withVol, "", true, &container)
	if r != "" || len(w) != 1 || !strings.Contains(w[0], "empty volumes") {
		t.Fatalf("docker without a network: usable, warned about volume data: %q %v", r, w)
	}
	if r, w := backendFit(docker, withVol, "", true, nil); r != "" || len(w) != 0 {
		t.Fatalf("nothing deployed yet: no data to warn about: %q %v", r, w)
	}
	novol := be("nv", "c/x", "netns")
	if r, _ := backendFit(novol, withVol, "", true, nil); !strings.Contains(r, "can't mount volumes") {
		t.Fatalf("no volume support: %q", r)
	}
	off := container
	off.ci = &domain.ComponentInstance{ID: "off", Kind: "c", Component: "c/container", Name: "off"}
	if r, _ := backendFit(off, plain, "", true, nil); !strings.Contains(r, "turned off") {
		t.Fatalf("disabled: %q", r)
	}
	if r, _ := backendFit(container, plain, "", false, nil); !strings.Contains(r, "Access") {
		t.Fatalf("not granted: %q", r)
	}
	unknown := container
	unknown.info = nil
	if r, _ := backendFit(unknown, plain, "", true, nil); r == "" {
		t.Fatal("an instance that can't describe itself is not offered")
	}
	crashed := container
	crashed.state = string(component.StateBackoff)
	if r, w := backendFit(crashed, plain, "", true, nil); r != "" || len(w) != 1 {
		t.Fatalf("crashed: usable with a warning: %q %v", r, w)
	}

	// A microVM (D357) mounts disk images only, and says why it cannot start before anyone deploys to it.
	vm := be("agent:microvm", "c/microvm", "netns", "volume.block")
	if r, w := backendFit(vm, plain, "agent:bridge", true, &container); r != "" || len(w) != 0 {
		t.Fatalf("no volumes: %q %v", r, w)
	}
	if r, _ := backendFit(vm, withVol, "agent:bridge", true, nil); !strings.Contains(r, "Add v/image") {
		t.Fatalf("no driver of disk images: %q", r)
	}
	vm.disks = []string{"agent:image"}
	if r, w := backendFit(vm, withVol, "agent:bridge", true, &container); r != "" || len(w) != 1 || !strings.Contains(w[0], "empty volumes") {
		t.Fatalf("directories do not become disks: %q %v", r, w)
	}
	vm.state, vm.why = string(component.StateDegraded), "the processor does not offer virtualization"
	if r, _ := backendFit(vm, plain, "", true, nil); !strings.Contains(r, vm.why) {
		t.Fatalf("no KVM: %q", r)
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
