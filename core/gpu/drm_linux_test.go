package gpu

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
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

// Graphics that come with a processor are no GPU to somebody who asks for one.
func TestIntegratedGPU(t *testing.T) {
	m := server(t)
	m.card("0000:c5:00.0", "0x1002", "0x164e", "amdgpu", 128, "mem_info_vram_total", "536870912")
	m.pci("0000:c5:00.2", map[string]string{"vendor": "0x1022", "device": "0x1649", "class": "0x108000"}) // the processor's security processor
	h := m.drm("a", nil)
	ready(t, h)
	if _, err := h.Take(t.Context(), "k-1", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "this machine only has Raphael.") {
		t.Errorf("somebody who asks for a GPU is told %v", err)
	}
	if g, err := h.Take(t.Context(), "k-1", "w", Request{Count: 1, Model: "raphael"}); err != nil || got(g) != "/nodes/226-128>/dev/dri/renderD128 c226:128rw" {
		t.Errorf("by its name: %v, %v", g, err)
	}
}

// The graphics of the processor work and the real card does not: that is no
// good end for somebody who bought the card, and the graphics can be had all the same.
func TestCardBesideIntegratedGPU(t *testing.T) {
	m := newMachine(t)
	m.write("proc/sys/kernel/osrelease", kernel)
	m.write("usr/share/hwdata/pci.ids", "8086  Intel Corporation\n\ta780  Raptor Lake-S GT1 [UHD Graphics 770]\n")
	m.card("0000:00:02.0", "0x8086", "0xa780", "i915", 128)
	m.program("nvidia-ctk", "NVIDIA Container Toolkit CLI version 1.17.0", 0)
	h := m.drm("a", nil)
	res := (&Trial{}).Test(t.Context(), h, func(_ context.Context, v Vendor, model string) (string, func(), error) {
		return v.Name + " " + model, func() {}, nil
	})
	var got []string
	for _, x := range res.Steps {
		got = append(got, x.Id+" "+x.State)
	}
	if want := []string{"gpu-driver ok", "gpu-toolkit error", "gpu-file skipped", "gpu-0000:00:02.0 ok", "gpu-test-intel ok"}; !slices.Equal(got, want) || res.Ok || !strings.Contains(res.Message, "CVE-2026-24260") {
		t.Errorf("the checklist is %q, %s", got, res.Message)
	}
	if _, err := h.Take(t.Context(), "k-1", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "0 of 2 here can be given to it; 2 cannot be used: NVIDIA's container toolkit is version 1.17.0") {
		t.Errorf("a service that asks for a GPU is told %v", err)
	}
	if g, err := h.Take(t.Context(), "k-1", "w", Request{Count: 1, Model: "UHD Graphics 770"}); err != nil || g.Devices[0].Vendor != "intel" {
		t.Errorf("one that asks for the graphics gets %v, %v", g, err)
	}
}

// Whatever keeps a card from running is found, and the way out of it is a command.
func TestCardTrouble(t *testing.T) {
	const bus = "0000:03:00.0"
	for name, c := range map[string]struct {
		change func(m *machine)
		want   []string
	}{
		"no driver": {func(m *machine) { m.card(bus, "0x1002", "0x744c", "", 0) }, []string{"its driver (amdgpu) does not run: it is part of this machine's kernel (" + kernel + "), so either its firmware is missing", "restart the machine", "dmesg"}},
		"a kernel without drivers": {func(m *machine) {
			m.card(bus, "0x8086", "0x56a0", "", 0)
			m.write("lib/modules/"+kernel+"/modules.dep", "kernel/drivers/net/virtio_net.ko.xz:\n")
		}, []string{"its driver (i915 or xe) does not run: this machine's kernel (" + kernel + ") came without it", "An Arc A card needs Linux 6.2"}},
		"a server without a screen": {func(m *machine) {
			m.card(bus, "0x1002", "0x744c", "", 0)
			m.write("proc/cmdline", "root=/dev/md1 ro nomodeset consoleblank=0\n")
			m.write("etc/modprobe.d/blacklist-host.conf", "# no screen\nblacklist amdgpu\n")
		}, []string{"starts with nomodeset, which turns it off, and DIR/etc/modprobe.d/blacklist-host.conf forbids it", "grubby --update-kernel=ALL --remove-args='nomodeset'", "systemd-boot in /etc/kernel/cmdline", "sudo sed -i -E 's/^[[:space:]]*(blacklist|install)[[:space:]]+(amdgpu)([[:space:]]|$)/#&/' DIR/etc/modprobe.d/blacklist-host.conf", "sudo reboot"}},
		"forbidden at the start": {func(m *machine) {
			m.card(bus, "0x8086", "0x56a0", "", 0)
			m.write("proc/cmdline", "ro modprobe.blacklist=nouveau,i915\n")
		}, []string{"starts with modprobe.blacklist=nouveau,i915, which turns it off", "--remove-args='modprobe.blacklist=nouveau,i915' --args='modprobe.blacklist=nouveau'; else"}},
		"the old driver":        {func(m *machine) { m.card(bus, "0x1002", "0x6798", "radeon", 128) }, []string{"leaves what was in the card's memory to the next program", "amdgpu si_support=1", "sudo reboot"}},
		"for a virtual machine": {func(m *machine) { m.card(bus, "0x1002", "0x744c", "vfio-pci", 0) }, []string{"kept for virtual machines (the driver vfio-pci has it)", "its number 1002:744c", "grep -rn 'vfio-pci' /etc/modprobe.d"}},
		"fallen off the bus":    {func(m *machine) { m.card(bus, "0x1002", "0x744c", "amdgpu", 128, "config", "\xff\xff\xff\xff") }, []string{"does not answer any more", "heat or too little power", "restart the machine"}},
		"did not start":         {func(m *machine) { m.card(bus, "0x8086", "0xe20b", "xe", 0) }, []string{"its driver (xe) runs and made no device for it", "an Arc B card 6.12", "dmesg"}},
		"split":                 {func(m *machine) { m.card(bus, "0x1002", "0x74a1", "amdgpu", 128, "current_compute_partition", "CPX") }, []string{"split into parts (CPX)", "echo SPX | sudo tee /sys/bus/pci/devices/" + bus + "/current_compute_partition"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := server(t)
			c.change(m)
			h := m.drm("a", nil)
			why := h.Look(t.Context()).Why()
			for _, want := range c.want {
				if !strings.Contains(why, strings.ReplaceAll(want, "DIR/", m.dir+"/")) {
					t.Errorf("it says %q, without %q", why, want)
				}
			}
			if _, err := h.Take(t.Context(), "k", "w", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), why) {
				t.Errorf("and a service is told %v", err)
			}
			if sup, list := h.Support(t.Context()), h.List(t.Context()); sup.Ready || len(list) != 1 || list[0].Healthy || list[0].Uuid != bus {
				t.Errorf("support is %v, the list %v", sup, list)
			}
			m.card("0000:0b:00.0", "0x1002", "0x744c", "amdgpu", 140)
			h = m.drm("a", nil)
			for _, x := range ready(t, h).Steps { // another card works: this one is a warning
				if want := map[bool]string{true: "warn", false: "ok"}[x.Id == "gpu-"+bus]; x.State != want {
					t.Errorf("beside a good card, %s is %s: %s", x.Id, x.State, x.Message)
				}
			}
			m.take(h, "k")
		})
	}
	t.Run("asleep", func(t *testing.T) { // nobody wakes it up only to look
		m := server(t)
		m.card(bus, "0x1002", "0x744c", "amdgpu", 128, "power/runtime_status", "suspended", "config", "\xff\xff\xff\xff")
		ready(t, m.drm("a", nil))
	})
	t.Run("a part for a virtual machine", func(t *testing.T) {
		m := server(t)
		m.card(bus, "0x8086", "0x56c0", "i915", 128, "physfn/vendor", "0x8086")
		if why := m.drm("a", nil).Look(t.Context()).Why(); !strings.Contains(why, "no GPU of NVIDIA, AMD or Intel that Linux can see") || !strings.Contains(why, "lspci -nn") {
			t.Errorf("without a card of its own the machine says %q", why)
		}
	})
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

// A small system has no sudo, and whoever works on it is root.
func TestWithoutSudo(t *testing.T) {
	m := server(t)
	m.card("0000:03:00.0", "0x8086", "0x56a0", "", 0)
	m.write("proc/cmdline", "ro nomodeset\n")
	says := func() string {
		s := m.drm("a", nil).Look(t.Context())
		return s.Steps[0].Fix + s.Steps[0].Command + s.Why()
	}
	if got := says(); strings.Count(got, "sudo reboot") != 2 {
		t.Errorf("with sudo it says %s", got)
	}
	t.Setenv("PATH", m.at("no")) // only what Kild itself runs is looked for there, and that is nothing here
	if got := says(); strings.Contains(got, "sudo") || strings.Count(got, " && reboot") != 2 {
		t.Errorf("without sudo it says %s", got)
	}
}

// Before Linux 6.10 AMD's driver leaves memory to the next service. The card
// can be had, and its line on the checklist says so.
func TestMemoryIsLeft(t *testing.T) {
	const bus, own, newer = "0000:03:00.0", "sys/module/amdgpu/version", "Update the kernel"
	ras := map[string]string{pciDir + "/" + bus + "/ras/features": "feature mask: 0x5\n"}
	for name, c := range map[string]struct {
		kernel string
		files  map[string]string
		helps  string // "": nothing is left
	}{
		"Debian 12":                          {"6.1.0-42-amd64", nil, newer},
		"Ubuntu 24.04":                       {"6.8.0-163-generic", nil, newer},
		"Debian 13":                          {kernel, nil, ""},
		"with error correction":              {"6.8.0-163-generic", ras, ""},
		"with error correction, before 5.18": {"5.15.0-217-generic", ras, newer},
		"Red Hat":                            {"5.14.0-611.el9.x86_64", map[string]string{"proc/kallsyms": "0000000000000000 T amdgpu_ttm_clear_buffer\t[amdgpu]\n"}, ""},
		"an older Red Hat":                   {"5.14.0-284.el9.x86_64", map[string]string{"proc/kallsyms": "0000000000000000 T amdgpu_ttm_init\t[amdgpu]\n"}, newer},
		"AMD's older package":                {kernel, map[string]string{own: "6.8.5\n", "proc/kallsyms": "0000000000000000 T amdgpu_ttm_init\t[amdgpu]\n"}, "remove amdgpu-dkms"},
		"AMD's newer package":                {"5.15.0-217-generic", map[string]string{own: "6.12.12\n", "proc/kallsyms": "0000000000000000 T amdgpu_ttm_clear_buffer\t[amdgpu]\n"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := server(t)
			m.write("proc/sys/kernel/osrelease", c.kernel+"\n")
			m.card(bus, "0x1002", "0x744c", "amdgpu", 128, "revision", "0xc8")
			for name, text := range c.files {
				m.write(name, text)
			}
			h := m.drm("a", nil)
			step := ready(t, h).Steps[0]
			says := "It is /dev/dri/renderD128, run by the driver amdgpu " + cmp.Or(strings.TrimSpace(c.files[own]), c.kernel)
			if c.helps == "" && (step.State != "ok" || step.Message != says) || c.helps != "" && (step.State != "warn" || !step.Ok ||
				!strings.HasPrefix(step.Message, says+". Its driver is from ") || !strings.Contains(step.Message, "to the next service that gets the card") || !strings.Contains(step.Fix+step.Command, c.helps)) {
				t.Errorf("its line is %v", step)
			}
			m.take(h, "k-1")
		})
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

// NVIDIA's card has no driver, AMD's works, and both are tried at once.
func TestTwoMakersOnOneMachine(t *testing.T) {
	m := newMachine(t)
	m.write("proc/sys/kernel/osrelease", kernel)
	m.card("0000:03:00.0", "0x1002", "0x744c", "amdgpu", 128)
	m.card("0000:09:00.0", "0x8086", "0x56a0", "xe", 129)
	h := m.drm("a", nil)
	h.Settings.GPUExclude = []string{"0000:09:00.0"}
	states := func(steps ...string) {
		t.Helper()
		var mu sync.Mutex
		var tried []string
		res := (&Trial{}).Test(t.Context(), h, func(_ context.Context, v Vendor, model string) (string, func(), error) {
			mu.Lock()
			defer mu.Unlock()
			tried = append(tried, v.Name)
			return "", func() {}, h.Ran(v, map[string]int{"amd": 2}[v.Name], "sh: can't open /dev/dri/renderD128: Operation not permitted")
		})
		var got []string
		for _, x := range res.Steps {
			got = append(got, x.Id+" "+x.State)
		}
		if !slices.Equal(got, steps) || res.Ok || !strings.Contains(res.Message, "the test container could not open the card (code 2): sh: can't open") {
			t.Errorf("tried with %q, the checklist is %q, want %q: %s", tried, got, steps, res.Message)
		}
	}
	if s := ready(t, h); s.Steps[3].Name != "AMD GPU 744c [0000:03:00.0]" || !strings.Contains(s.Steps[3].Message, "libdrm-common and pci.ids know what it is called") {
		t.Errorf("a card without a name is %v", s.Steps[3])
	}
	states("gpu-driver ok", "gpu-toolkit ok", "gpu-file ok", "gpu-0000:03:00.0 ok", "gpu-0000:09:00.0 skipped", "gpu-test-nvidia ok", "gpu-test-amd error")

	m.program("nvidia-smi", "Failed to initialize NVML: Driver/library version mismatch", 18)
	h = m.drm("a", nil)
	h.Settings.GPUExclude = []string{"0000:09:00.0"}
	states("gpu-driver warn", "gpu-toolkit ok", "gpu-file skipped", "gpu-0000:03:00.0 ok", "gpu-0000:09:00.0 skipped", "gpu-test-amd error")
	if sup := h.Support(t.Context()); !sup.Ready || !slices.Equal(sup.Vendors, []string{"amd"}) {
		t.Errorf("support is %v", sup)
	}
	for _, x := range h.List(t.Context()) {
		want := map[string]string{"0000:01:00.0": "was updated and this machine was not restarted", "0000:0a:00.0": "was updated", "0000:09:00.0": "an admin took it out of use"}[x.Uuid]
		if x.Healthy != (want == "") || !strings.Contains(x.Reason, want) {
			t.Errorf("the list says %v", x)
		}
	}
	m.take(h, "k-1")

	h = m.drm("a", nil)
	h.Settings.GPUExclude = []string{"0000:09:00.0", "0000:03:00.0", "0000:01:00.0", "0000:0a:00.0"}
	m.program("nvidia-smi", twoCards, 0)
	if why := h.Look(t.Context()).Why(); !strings.Contains(why, "no GPU of this machine can be given to a service: an admin took it out of use") {
		t.Errorf("with every card taken out of use it says %q", why)
	}
}
