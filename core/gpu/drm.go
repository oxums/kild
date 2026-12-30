package gpu

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// AMD's and Intel's cards. Their drivers are part of Linux, and what programs
// need beside them (ROCm, Level Zero, Mesa) comes with the image. So a container
// gets device nodes and nothing else: no file of the machine and no program that
// runs as root on it, which is why Kild uses neither maker's container toolkit.
//
//   - The card's own render node, /dev/dri/renderD<number>. It calculates, draws
//     and encodes. The card's other node (/dev/dri/card<number>) also drives the
//     screens, and nobody gets it.
//   - AMD's /dev/kfd, which ROCm needs and all of AMD's cards share. Through it a
//     process only uses a card whose render node it has open, and only if the
//     device rules of its container allow that node (amdkfd in Linux:
//     kfd_ioctl_acquire_vm, kfd_devcgroup_check_permission).
//
// Intel's drivers clear the memory of a card before another program gets it.
// AMD's does so for all of it only since Linux 6.10 (clears).
//
// Everything here is read from /sys. No card is opened, so one that sleeps goes
// on sleeping, and one that hangs holds nothing up.

// drm is how a maker's cards are found, and what helps when one does not run.
type drm struct {
	vendor, title string
	pci           string   // the maker's number
	classes       []string // of its cards, among everything it makes
	inside        string   // the place of graphics that are part of a processor
	modules       []string // its drivers
	install       require.Requirement
	newer         string // what helps a card that is newer than the kernel
}

var amdDRM = drm{
	vendor: "amd", title: "AMD", pci: "0x1002", classes: []string{"0x03", "0x12"}, inside: "0000:00:01.0",
	modules: []string{"amdgpu"}, install: hostreq.AMDDriver, newer: "A card that is newer than this kernel needs a newer one",
}

var intelDRM = drm{ // class 0x12 is what its processors have for AI, and no GPU
	vendor: "intel", title: "Intel", pci: "0x8086", classes: []string{"0x03"}, inside: "0000:00:02.0",
	modules: []string{"i915", "xe"}, install: hostreq.IntelDriver, newer: "An Arc A card needs Linux 6.2 or newer, an Arc B card 6.12",
}

// AMD and Intel need nothing but the driver in Linux.
var AMD, Intel = amdDRM.maker("/"), intelDRM.maker("/")

// opens fails unless each device of the container's card can be opened. That
// wakes the card up, and its driver sets up memory on it.
const opens = `set -- /dev/dri/renderD*; [ ! -e /dev/kfd ] || set -- "$@" /dev/kfd; for n; do exec 3<>"$n" || exit; done`

// maker is what the rest of the package needs to know. root is "/", another
// folder in tests, as in all of this file.
func (k drm) maker(root string) Vendor {
	return Vendor{
		Name: k.vendor, Title: k.title, Kind: k.vendor + ".com/gpu",
		List: func(context.Context) (Listing, error) { return k.list(root) },
		Own:  func(d Device) ([]Node, error) { return k.own(root, d) },
		Try:  []string{"sh", "-c", opens}, Tried: "a program in it opened the card",
	}
}

const pciDir = "sys/bus/pci/devices"

// line is what a file says, such as one in /sys; "" when it cannot be read.
func line(at ...string) string {
	data, _ := os.ReadFile(filepath.Join(at...))
	return strings.TrimSpace(string(data))
}

// plugged are a maker's cards by their places, whether a driver runs them or
// not.
func plugged(root, pci string, classes ...string) []Device {
	var out []Device
	list, _ := filepath.Glob(filepath.Join(root, pciDir, "*"))
	for _, dir := range list {
		class := line(dir, "class")
		if line(dir, "vendor") != pci || !slices.ContainsFunc(classes, func(c string) bool { return strings.HasPrefix(class, c) }) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, "physfn")); err == nil {
			continue // a part of a card that was made for a virtual machine (SR-IOV)
		}
		bus := filepath.Base(dir)
		out = append(out, Device{UUID: bus, bus: bus, Model: model(root, dir, pci)})
	}
	return out
}

// list finds a maker's cards and says about each whether a service can have it.
func (k drm) list(root string) (Listing, error) {
	l := Listing{Devices: plugged(root, k.pci, k.classes...)}
	if len(l.Devices) == 0 {
		return l, errNoCard
	}
	for i := range l.Devices {
		d := &l.Devices[i]
		dir := filepath.Join(root, pciDir, d.bus)
		driver, _ := os.Readlink(filepath.Join(dir, "driver"))
		if driver != "" {
			driver = filepath.Base(driver)
			d.Driver = driver + " " + version(root, driver)
		}
		if n, err := strconv.ParseUint(line(dir, "unique_id"), 16, 64); err == nil && n != 0 {
			id := fmt.Sprintf("GPU-%016x", n) // as AMD's own tools write it
			if !slices.ContainsFunc(l.Devices, func(x Device) bool { return x.UUID == id }) {
				d.UUID = id
			}
		}
		d.Nodes = drawNodes(root, d.bus)
		d.Builtin = d.bus == k.inside || besideProcessor(root, d.bus)
		if !d.Builtin { // there it is a piece of the machine's own memory
			d.Memory, _ = strconv.ParseUint(line(dir, "mem_info_vram_total"), 10, 64)
		}
		d.problem = k.trouble(root, *d, driver)
		if d.problem == nil && k.vendor == amdDRM.vendor && !clears(root, dir) {
			d.warning = leaves(root)
		}
	}
	return l, nil
}

// leaves is what an admin should know about a card whose memory is not cleared.
// Another kernel does not help where AMD's own package took the driver's place: it
// builds its own for each kernel.
func leaves(root string) *Problem {
	const what = " and leaves a part of what a service had in the card's memory to the next service that gets the card: " +
		"what it drew, or calculated with Vulkan or OpenCL. What ROCm had there is cleared"
	const or = ". Or give the card only to services that may see each other's data"
	if ownDriver(root) == "" {
		return Install(hostreq.AMDNewer, "Its driver is from before Linux 6.10"+what, "Update the kernel and restart the machine"+or)
	}
	return &Problem{What: "Its driver is from AMD's own package, from before ROCm 6.3," + what,
		Fix:     "Update that package (" + hostreq.AMDNewer.DocsURL + "), or remove it, so that the kernel's own driver takes over, and restart the machine" + or + ". This removes it",
		Command: "if command -v apt-get >/dev/null; then sudo apt-get autoremove amdgpu-dkms; else sudo dnf remove amdgpu-dkms; fi && sudo reboot"}
}

// ownDriver is the version of the driver in AMD's package. The kernel's own has no number.
func ownDriver(root string) string { return line(root, "sys/module/amdgpu/version") }

// clears reports whether amdgpu clears all that a program leaves in the memory
// of a card. For ROCm it always does. For everything else it does so from Linux
// 6.10 on (amdgpu_gem_object_create), and before that from 5.18 on for cards
// with error correction, which have the folder ras. The kernel's number does not
// say it where another driver took the place of its own: RHEL and AMD's package
// bring the newer one to older kernels, and AMD's from before ROCm 6.3 an older
// one to newer kernels. The newer driver has a function the older one has not.
func clears(root, dir string) bool {
	release := line(root, "proc/sys/kernel/osrelease")
	own := ownDriver(root)
	if own == "" && require.Compare(release, "6.10") >= 0 {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "ras")); err == nil && own == "" && require.Compare(release, "5.18") >= 0 {
		return true
	}
	build := release + own + line(root, "sys/module/amdgpu/srcversion")
	known, ok := newerDriver.Load(root + build)
	if !ok { // many megabytes
		known = strings.Contains(line(root, "proc/kallsyms"), " amdgpu_ttm_clear_buffer")
		newerDriver.Store(root+build, known)
	}
	return known.(bool)
}

var newerDriver sync.Map // by its build: whether it clears

// version is a driver's own, or the kernel's for one that comes with it.
func version(root, driver string) string {
	return cmp.Or(line(root, "sys/module", driver, "version"), line(root, "proc/sys/kernel/osrelease"))
}

// besideProcessor reports whether other parts of an AMD processor (0x1022: its
// security processor, its USB) share the place of a card. No real card has any.
func besideProcessor(root, bus string) bool {
	slot, _, _ := strings.Cut(bus, ".")
	list, _ := filepath.Glob(filepath.Join(root, pciDir, slot+".*"))
	return slices.ContainsFunc(list, func(dir string) bool { return line(dir, "vendor") == "0x1022" })
}

// trouble is why nobody can have a card, nil when somebody can.
func (k drm) trouble(root string, d Device, driver string) error {
	dir := filepath.Join(root, pciDir, d.bus)
	mode := line(dir, "current_compute_partition")
	switch {
	case driver == "":
		return k.unbound(root)
	case driver == "radeon":
		return &Problem{What: "its driver is the old one (radeon), which leaves what was in the card's memory to the next program and can do neither ROCm nor Vulkan",
			Fix:     "Cards from 2012 on also work with the new one, amdgpu. Turn it on and restart the machine. Older ones cannot be given to services",
			Command: `printf 'options radeon si_support=0 cik_support=0\noptions amdgpu si_support=1 cik_support=1\n' | sudo tee /etc/modprobe.d/kild-amdgpu.conf && ` + newBoot + " && sudo reboot"}
	case !slices.Contains(k.modules, driver):
		return &Problem{What: "it is kept for virtual machines (the driver " + driver + " has it)",
			Fix:     "To give it to services, take its number " + strings.TrimPrefix(k.pci, "0x") + ":" + strings.TrimPrefix(line(dir, "device"), "0x") + " out of that driver's settings and restart the machine. This finds them",
			Command: "grep -rn '" + driver + "' /etc/modprobe.d /etc/modules-load.d /etc/initramfs-tools /etc/default/grub* 2>/dev/null"}
	case lost(dir):
		return &Problem{What: "it does not answer any more (\"fallen off the bus\"), mostly from heat or too little power", Fix: "Look at the kernel's log, then restart the machine", Command: kernelLog}
	case len(d.Nodes) == 0:
		return &Problem{What: "its driver (" + driver + ") runs and made no device for it (/dev/dri/renderD…), so the card did not start", Fix: "The kernel's log says why. " + k.newer, Command: kernelLog}
	case slices.Contains([]string{"DPX", "TPX", "QPX", "CPX"}, mode):
		return &Problem{What: "it is split into parts (" + mode + "), and Kild only gives AMD's cards as a whole", Fix: "Put it together while nothing runs on it", Command: "echo SPX | sudo tee /" + pciDir + "/" + d.bus + "/current_compute_partition"}
	}
	return nil
}

// lost reports whether a card is there in name only. One that sleeps is not
// asked, since that would wake it up.
func lost(dir string) bool {
	if line(dir, "power/runtime_status") != "active" {
		return false
	}
	data, _ := os.ReadFile(filepath.Join(dir, "config"))
	return len(data) > 1 && data[0] == 0xff && data[1] == 0xff
}

// newBoot writes the files again that the kernel loads its first drivers from. It
// looks for the program as root, since others may not find it.
const newBoot = "sudo sh -c 'has() { command -v $1 >/dev/null; }; if has update-initramfs; then update-initramfs -u; elif has dracut; then dracut --force --regenerate-all; elif has mkinitcpio; then mkinitcpio -P; else mkinitfs; fi'"

// unbound explains a card that no driver runs.
func (k drm) unbound(root string) error {
	var what, fix []string
	for _, w := range strings.Fields(line(root, "proc/cmdline")) {
		name, list, _ := strings.Cut(w, "=")
		off := strings.Split(list, ",")
		others := slices.DeleteFunc(slices.Clone(off), func(m string) bool { return slices.Contains(k.modules, m) })
		if w != "nomodeset" && (!strings.HasSuffix(name, "blacklist") || len(others) == len(off)) {
			continue
		}
		left, add := "", ""
		if w != "nomodeset" && len(others) > 0 { // drivers that are turned off for another reason stay off
			left = name + "=" + strings.Join(others, ",")
			add = " --args='" + left + "'"
		}
		what = append(what, "this machine starts with "+w+", which turns it off")
		fix = append(fix, "if command -v grubby >/dev/null; then sudo grubby --update-kernel=ALL --remove-args='"+w+"'"+add+"; else sudo sed -i 's/"+w+"/"+left+"/g' $(grep -rl '"+w+"' /etc/default/grub*) && sudo grub-mkconfig -o /boot/grub/grub.cfg; fi")
	}
	help := "Hosting providers set that up on servers without a screen. Take it back and restart the machine"
	if len(what) > 0 {
		help += ". If the command finds no file, another boot loader has these words: systemd-boot in /etc/kernel/cmdline, others in a file below /boot"
	}
	names := `[[:space:]]+(` + strings.Join(k.modules, "|") + `)([[:space:]]|$)`
	forbids := regexp.MustCompile(`(?m)^[[:space:]]*(blacklist|install)` + names)
	files, _ := filepath.Glob(filepath.Join(root, "etc/modprobe.d/*.conf"))
	for _, f := range files {
		if forbids.MatchString(line(f)) {
			what = append(what, f+" forbids it")
			fix = append(fix, "sudo sed -i -E 's/^[[:space:]]*(blacklist|install)"+names+"/#&/' "+f)
		}
	}
	if len(what) > 0 {
		return &Problem{What: "its driver does not run: " + strings.Join(what, ", and "), Fix: help, Command: strings.Join(fix, " && ") + " && sudo reboot"}
	}
	release := line(root, "proc/sys/kernel/osrelease")
	why := "it is part of this machine's kernel (" + release + "), so either its firmware is missing or the card is newer than the kernel"
	has := line(root, "lib/modules", release, "modules.dep") + line(root, "lib/modules", release, "modules.builtin")
	if has != "" && !slices.ContainsFunc(k.modules, func(m string) bool { return strings.Contains(has, "/"+m+".ko") }) {
		why = "this machine's kernel (" + release + ") came without it"
	}
	return Install(k.install, "its driver ("+strings.Join(k.modules, " or ")+") does not run: "+why,
		"Install the driver with its firmware and restart the machine. "+k.newer+". If it still does not run, the kernel's log says why ("+kernelLog+")")
}

// own are the devices of a card by their numbers now. Cards are numbered anew
// when a driver starts, also while others run.
func (k drm) own(root string, d Device) ([]Node, error) {
	files := make([]string, len(d.Nodes))
	for i, path := range d.Nodes {
		files[i] = filepath.Join(root, pciDir, d.bus, "drm", filepath.Base(path), "dev")
	}
	paths := d.Nodes
	if kfd := filepath.Join(root, "sys/class/kfd/kfd/dev"); k.vendor == amdDRM.vendor && line(kfd) != "" {
		paths, files = append(slices.Clip(paths), "/dev/kfd"), append(files, kfd)
	}
	out := make([]Node, len(paths))
	for i, path := range paths {
		out[i].Path = path
		if _, err := fmt.Sscanf(line(files[i]), "%d:%d", &out[i].Major, &out[i].Minor); err != nil {
			return nil, &Problem{What: fmt.Sprintf("%s does not have the device %s any more: its driver was started again a moment ago, or the card stopped answering", d, path),
				Fix: "Try again in a minute. If this stays, the kernel's log says why", Command: kernelLog}
		}
	}
	return out, nil
}

// noName begins the model of a card that no list knows.
const noName = "GPU "

// model is what a card is sold as, by the lists that libdrm and pciutils bring
// along. AMD's own list tells cards apart that share a number.
func model(root, dir, pci string) string {
	number, revision := strings.TrimPrefix(line(dir, "device"), "0x"), strings.TrimPrefix(line(dir, "revision"), "0x")
	name := ""
	if pci == amdDRM.pci {
		list := cmp.Or(line(root, "usr/share/libdrm/amdgpu.ids"), line(root, "opt/amdgpu/share/libdrm/amdgpu.ids"))
		for l := range strings.Lines(list) { // "744C,	C8,	AMD Radeon RX 7900 XTX"
			if f := strings.SplitN(l, ",", 3); len(f) == 3 && strings.EqualFold(f[0], number) && strings.EqualFold(strings.TrimSpace(f[1]), revision) {
				name = f[2]
			}
		}
	}
	if name == "" {
		mine := false
		for l := range strings.Lines(cmp.Or(line(root, "usr/share/misc/pci.ids"), line(root, "usr/share/hwdata/pci.ids"))) { // "8086  Intel Corporation", and below it "	56a0  DG2 [Arc A770]"
			if !strings.HasPrefix(l, "\t") && !strings.HasPrefix(l, "#") {
				mine = strings.HasPrefix(l, strings.TrimPrefix(pci, "0x"))
			} else if rest, ok := strings.CutPrefix(l, "\t"+number+"  "); ok && mine {
				name = strings.TrimSpace(rest)
				if i := strings.LastIndexByte(name, '['); i >= 0 && strings.HasSuffix(name, "]") {
					name = name[i+1 : len(name)-1]
				}
			}
		}
	}
	name = strings.Join(strings.Fields(strings.NewReplacer("(TM)", "", "(R)", "").Replace(name)), " ")
	for _, maker := range []string{"NVIDIA ", "AMD ", "Intel "} {
		name = strings.TrimPrefix(name, maker)
	}
	return cmp.Or(name, noName+number)
}
