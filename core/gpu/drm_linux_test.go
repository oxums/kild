package gpu

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Nobody here has a card, so /sys is made up the way Linux 6.12 fills it
// (Documentation/gpu/amdgpu, Documentation/ABI/testing/sysfs-bus-pci).

const kernel = "6.12.63+deb13-amd64"

// server is a made-up machine with AMD's and Intel's cards and none of NVIDIA's.
func server(t *testing.T) *machine {
	m := bare(t)
	m.write("proc/sys/kernel/osrelease", kernel+"\n")
	m.write("proc/cmdline", "BOOT_IMAGE=/boot/vmlinuz root=UUID=1 ro quiet\n")
	m.write("lib/modules/"+kernel+"/modules.dep", "kernel/drivers/gpu/drm/amd/amdgpu/amdgpu.ko.xz: kernel/x.ko.xz\nkernel/drivers/gpu/drm/i915/i915.ko.xz:\n")
	m.write("usr/share/libdrm/amdgpu.ids", "# List of AMDGPU IDs\n1.0.0\n744C,\tC8,\tAMD Radeon RX 7900 XTX\n744C,\tCC,\tAMD Radeon RX 7900 XT\n74A1,\t00,\tAMD Instinct MI300X\n")
	m.write("usr/share/misc/pci.ids", "# a list\n1002  Advanced Micro Devices, Inc. [AMD/ATI]\n\t164e  Raphael\n\t744c  Navi 31 [Radeon RX 7900 XT/7900 XTX]\n\t\t1002 0e3b  RX 7900 GRE [XFX]\n"+
		"8086  Intel Corporation\n\t164e  not this one\n\t56a0  DG2 [Arc A770]\n\ta780  Raptor Lake-S GT1 [UHD Graphics 770]\n")
	return m
}

// card plugs a card in. node is the number of its render node, 0 when it has
// none; driver "" when none has it.
func (m *machine) card(bus, vendor, device, driver string, node int, more ...string) {
	m.Helper()
	m.pci(bus, map[string]string{"vendor": vendor, "device": device, "class": "0x030000", "revision": "0x00", "power/runtime_status": "active", "config": "\x02\x10"})
	for i := 0; i < len(more); i += 2 {
		m.pci(bus, map[string]string{more[i]: more[i+1]})
	}
	_ = os.Remove(m.at(pciDir + "/" + bus + "/driver"))
	if driver != "" {
		if err := os.Symlink("../../../../bus/pci/drivers/"+driver, m.at(pciDir+"/"+bus+"/driver")); err != nil {
			m.Fatal(err)
		}
	}
	if err := os.RemoveAll(m.at(pciDir + "/" + bus + "/drm")); err != nil {
		m.Fatal(err)
	}
	if node > 0 {
		m.write(fmt.Sprintf("%s/%s/drm/card%d/dev", pciDir, bus, node-128), fmt.Sprintf("226:%d\n", node-128))
		m.write(fmt.Sprintf("%s/%s/drm/renderD%d/dev", pciDir, bus, node), fmt.Sprintf("226:%d\n", node))
	}
}

// drm is one backend of a server.
func (m *machine) drm(backend string, own map[string]Container) *Host {
	h := m.host(backend, own)
	h.Vendors = []Vendor{h.Vendors[0], amdDRM.maker(m.dir), intelDRM.maker(m.dir)}
	h.Make = func(n Node) (string, error) { return fmt.Sprintf("/nodes/%d-%d", n.Major, n.Minor), nil }
	return h
}

func got(g *Given) string {
	var out []string
	for _, m := range g.Edits.Mounts {
		out = append(out, m.Source+">"+m.Destination)
	}
	for _, r := range g.Edits.Rules {
		out = append(out, fmt.Sprintf("%s%d:%d%s", r.Type, *r.Major, *r.Minor, r.Access))
	}
	if len(g.Edits.Env)+len(g.Edits.Hooks)+len(g.Edits.Devices) > 0 {
		out = append(out, fmt.Sprintf("and %+v", g.Edits))
	}
	return strings.Join(out, " ")
}

// Each card has the name it is sold by, and a container gets its nodes and nothing else.
func TestAMDAndIntel(t *testing.T) {
	m := server(t)
	m.write("sys/class/kfd/kfd/dev", "511:0\n")
	m.card("0000:03:00.0", "0x1002", "0x744c", "amdgpu", 128, "revision", "0xc8", "unique_id", "1d2c3b4a5f6e7d8c", "mem_info_vram_total", "25753026560")
	m.card("0000:07:00.0", "0x1002", "0x74a1", "amdgpu", 129, "class", "0x120000", "current_compute_partition", "SPX", "mem_info_vram_total", "206141652992")
	m.card("0000:09:00.0", "0x8086", "0x56a0", "i915", 130)
	m.card("0000:00:02.0", "0x8086", "0xa780", "i915", 131)
	m.pci("0000:09:00.1", map[string]string{"vendor": "0x8086", "device": "0x4f90", "class": "0x040300"}) // its sound
	m.pci("0000:00:0b.0", map[string]string{"vendor": "0x8086", "device": "0xad1d", "class": "0x120000"}) // the processor's part for AI
	m.pci("0000:05:00.0", map[string]string{"vendor": "0x1a03", "device": "0x2000", "class": "0x030000"}) // the server's own screen
	h := m.drm("a", nil)
	s := ready(t, h)
	var list []string
	for _, x := range h.List(t.Context()) {
		list = append(list, fmt.Sprintf("%s %s, %d GB, %s, %v", x.Id, x.Model, (x.MemoryBytes+1<<29)>>30, x.Driver, x.ByName))
	}
	want := []string{"amd.com/gpu=GPU-1d2c3b4a5f6e7d8c Radeon RX 7900 XTX, 24 GB, amdgpu " + kernel + ", false", "amd.com/gpu=0000:07:00.0 Instinct MI300X, 192 GB, amdgpu " + kernel + ", false",
		"intel.com/gpu=0000:00:02.0 UHD Graphics 770, 0 GB, i915 " + kernel + ", true", "intel.com/gpu=0000:09:00.0 Arc A770, 0 GB, i915 " + kernel + ", false"}
	if !slices.Equal(list, want) {
		t.Errorf("the cards are\n%s\nwant\n%s", strings.Join(list, "\n"), strings.Join(want, "\n"))
	}
	if sup := h.Support(t.Context()); !sup.Ready || !slices.Equal(sup.Vendors, []string{"amd", "intel"}) {
		t.Errorf("support is %v", sup)
	}
	if len(s.Steps) != 4 || s.Steps[0].Name != "AMD Radeon RX 7900 XTX (24 GB) [GPU-1d2c3b4a5f6e7d8c]" || s.Steps[0].Message != "It is /dev/dri/renderD128, run by the driver amdgpu "+kernel || !strings.Contains(s.Steps[2].Message, "part of the processor") {
		t.Errorf("the checklist is %v", s.Steps)
	}

	take := func(h *Host, name string, r Request) string {
		t.Helper()
		g, err := h.Take(t.Context(), name, name, r)
		if err != nil {
			return err.Error()
		}
		return got(g)
	}
	other := m.drm("b", nil)
	ready(t, other)
	for _, c := range []struct {
		h    *Host
		name string
		r    Request
		want string
	}{
		{h, "k-1", Request{Count: 1}, "more than one maker: amd, intel"},
		{h, "k-2", Request{Count: 1, Vendor: "amd"}, "/nodes/226-128>/dev/dri/renderD128 /nodes/511-0>/dev/kfd c226:128rw c511:0rw"},
		{other, "k-3", Request{Count: 1, Vendor: "amd"}, "/nodes/226-129>/dev/dri/renderD129 /nodes/511-0>/dev/kfd c226:129rw c511:0rw"},
		{other, "k-4", Request{Count: 1, Vendor: "amd"}, "0 of 2 here can be given to it: 2 in use by other services"},
		{h, "k-5", Request{Count: 1, Model: "Intel Arc A770"}, "/nodes/226-130>/dev/dri/renderD130 c226:130rw"},
		{h, "k-6", Request{Count: 1, Vendor: "intel"}, "0 of 1 here"},
		{other, "k-7", Request{Count: 1, Model: "UHD Graphics 770"}, "/nodes/226-131>/dev/dri/renderD131 c226:131rw"},
	} {
		if says := take(c.h, c.name, c.r); says != c.want && (strings.HasPrefix(c.want, "/") || !strings.Contains(says, c.want)) {
			t.Errorf("%s got %q, want %q", c.name, says, c.want)
		}
	}
	h.Release(t.Context(), "k-2")
	if says := take(h, "k-8", Request{Count: 1, Vendor: "amd", Model: "RX 7900 XTX"}); !strings.HasPrefix(says, "/nodes/226-128>") {
		t.Errorf("after it was given back: %s", says)
	}
	both := server(t)
	both.write("sys/class/kfd/kfd/dev", "511:0\n")
	both.card("0000:03:00.0", "0x1002", "0x744c", "amdgpu", 128)
	both.card("0000:07:00.0", "0x1002", "0x744c", "amdgpu", 129)
	if says := take(both.drm("a", nil), "k", Request{Count: 2}); says != "/nodes/226-128>/dev/dri/renderD128 /nodes/511-0>/dev/kfd /nodes/226-129>/dev/dri/renderD129 c226:128rw c511:0rw c226:129rw" {
		t.Errorf("two cards are %q", says)
	}
}

// The commands that let a driver start again touch nothing but that driver's own words.
func TestTakenBack(t *testing.T) {
	m := server(t)
	m.card("0000:03:00.0", "0x8086", "0x56a0", "", 0)
	m.write("proc/cmdline", "ro modprobe.blacklist=nouveau,i915 module_blacklist=xe\n")
	m.write("etc/default/grub.d/host.cfg", `GRUB_CMDLINE_LINUX="modprobe.blacklist=nouveau,i915 module_blacklist=xe quiet"`+"\n")
	m.write("etc/modprobe.d/x.conf", "blacklist\txe\n  install  i915 /bin/false\nblacklist xen_front\nblacklist nouveau\n# blacklist i915\n")
	command := m.drm("a", nil).Look(t.Context()).Steps[0].Command
	ran := 0
	for rest := command; ; ran++ { // only what changes files, and those of this test: the rest restarts the machine
		_, from, ok := strings.Cut(rest, "sudo sed ")
		if !ok {
			break
		}
		from, rest, _ = strings.Cut(from, " && ")
		if out, err := exec.Command("sh", "-c", "sed "+strings.ReplaceAll(from, " /etc/default/", " "+m.at("etc/default")+"/")).CombinedOutput(); err != nil { //nolint:gosec // as above
			t.Fatalf("%s: %v: %s", from, err, out)
		}
	}
	if got, want := m.read("etc/default/grub.d/host.cfg"), `GRUB_CMDLINE_LINUX="modprobe.blacklist=nouveau  quiet"`+"\n"; ran != 3 || got != want {
		t.Errorf("after %d commands of\n%s\nthe kernel starts with %q, want %q", ran, command, got, want)
	}
	if got, want := m.read("etc/modprobe.d/x.conf"), "#blacklist\txe\n#  install  i915 /bin/false\nblacklist xen_front\nblacklist nouveau\n# blacklist i915\n"; got != want {
		t.Errorf("the drivers' settings are %q, want %q", got, want)
	}
}

// A card disappears, and another one is numbered like it: nobody gets the wrong one.
func TestCardGone(t *testing.T) {
	m := server(t)
	m.card("0000:03:00.0", "0x1002", "0x744c", "amdgpu", 128, "revision", "0xc8", "unique_id", "00000000000000a1")
	m.card("0000:07:00.0", "0x1002", "0x744c", "amdgpu", 129, "revision", "0xcc", "unique_id", "00000000000000a2")
	m.process(100, "/kild/k-web")
	h := m.drm("a", map[string]Container{"k-web": {Workload: "web.1", Cgroup: "/kild/k-web", Devices: []string{"GPU-00000000000000a1"}, Nodes: []string{"/dev/dri/renderD128", "/dev/kfd"}}})
	ready(t, h)
	if got := m.free(h); got != "GPU-00000000000000a2" {
		t.Fatalf("free are %q", got)
	}
	look := func() string { // again, whatever is known
		h.mu.Lock()
		h.last = nil
		h.mu.Unlock()
		h.Look(t.Context())
		var out []string
		for _, x := range h.List(t.Context()) {
			out = append(out, fmt.Sprintf("%s=%s %s", x.Uuid, x.Holder, x.Reason))
		}
		return strings.Join(out, "\n")
	}
	if err := os.RemoveAll(m.at(pciDir + "/0000:03:00.0")); err != nil {
		t.Fatal(err)
	}
	m.card("0000:07:00.0", "0x1002", "0x744c", "amdgpu", 128, "revision", "0xcc", "unique_id", "00000000000000a2") // its driver was started again since the last look
	if _, err := h.Take(t.Context(), "k-2", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "Radeon RX 7900 XT does not have the device /dev/dri/renderD129 any more") {
		t.Errorf("right after that, a start says %v", err)
	}
	if says := look(); !strings.Contains(says, "GPU-00000000000000a2=web.1 \n") || !strings.Contains(says, "GPU-00000000000000a1=web.1 Linux does not see it any more") {
		t.Errorf("the list says\n%s", says)
	}
	if _, err := h.Take(t.Context(), "k-2", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "0 of 2 here can be given to it: 2 in use by other services") {
		t.Errorf("a card another container can open was given away: %v", err)
	}
	m.card("0000:03:00.0", "0x1002", "0x744c", "", 0, "revision", "0xc8") // it is back, without a driver
	if says := look(); strings.Contains(says, "a1=") || !strings.Contains(says, "0000:03:00.0= its driver (amdgpu) does not run") {
		t.Errorf("without its driver the list says\n%s", says)
	}
}
