package gpu

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// fields are what nvidia-smi is asked about each card, in this order
// (nvidia-smi --help-query-gpu).
const fields = "uuid,name,memory.total,driver_version,mig.mode.current,pci.bus_id"

// smi asks nvidia-smi. It is part of every driver package, and it finds out
// more than /proc does: whether the driver's two halves fit and which cards
// answer. root is "/", another folder in tests.
func smi(ctx context.Context, root string) (Listing, error) {
	fail := func(err error) (Listing, error) { // what is wrong is wrong with all of them
		l := Listing{Devices: plugged(root, "0x10de", "0x03")}
		if _, runs := os.Stat(filepath.Join(root, "proc/driver/nvidia/version")); len(l.Devices) == 0 && runs != nil && ctx.Err() == nil {
			err = errNoCard // at most programs that came with the system
		}
		return l, err
	}
	if _, err := os.Stat(filepath.Join(root, "dev/dxg")); err == nil {
		return Listing{}, errors.New("this is Linux inside of Windows (WSL). There all cards of the machine are behind one device, so Kild could not give a service one card and keep it away from the others. GPUs need a machine that runs Linux itself")
	}
	exe, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return fail(noDriver(root))
	}
	ask := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // the driver's own program, with fixed arguments
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		return await(ctx, cmd)
	}
	out, err := ask("--query-gpu="+fields, "--format=csv,noheader,nounits")
	driver, cards := parseCards(out)
	if len(cards) == 0 {
		return fail(explainSMI(out, err, root))
	}
	l := Listing{Driver: driver}
	if err != nil {
		l.Trouble = trouble(out)
	}
	split := map[string]card{} // the cards that are split into parts, by their UUIDs
	for _, c := range cards {
		c.number = cardNumber(root, c.bus)
		if c.split {
			split[c.UUID] = c
			continue
		}
		if c.number == "" {
			c.Reason = notItsOwn
		} else {
			c.Nodes = append([]string{"/dev/nvidia" + c.number}, drawNodes(root, c.bus)...)
		}
		l.Devices = append(l.Devices, c.Device)
	}
	if len(split) > 0 {
		names, err := ask("-L")
		if err != nil {
			return l, explainSMI(names, err, root)
		}
		ids, err := ask("-q", "-x")
		if err != nil {
			return l, explainSMI(ids, err, root)
		}
		rights, _ := os.ReadFile(filepath.Join(root, "proc/driver/nvidia-caps/mig-minors")) // without it no part has its nodes, and says so
		l.Devices = append(l.Devices, parseParts(names, ids, string(rights), split)...)
		if len(l.Devices) == 0 {
			return l, &Problem{What: "every card here is set to be split into parts (MIG), and none has a part yet, so there is nothing to give away",
				Fix: "Make parts (sudo nvidia-smi mig -cgi <profile> -C) and write the device file again, or use the cards as a whole", Command: "sudo nvidia-smi -mig 0"}
		}
	}
	return l, nil
}

// stuck has the programs that do not end although they were killed, because they
// wait in the kernel for a card that failed.
var stuck sync.Map

// await runs a program and gives up on it a moment after its time is over.
// os/exec would wait for one that hangs in the kernel as long as that hangs. As
// long as it does, no second one is started beside it.
func await(ctx context.Context, cmd *exec.Cmd) (string, error) {
	cmd.WaitDelay = time.Second // for what holds its output open
	return awaitFunc(ctx, cmd.Path, 2*cmd.WaitDelay, cmd.CombinedOutput)
}

func awaitFunc(ctx context.Context, name string, more time.Duration, program func() ([]byte, error)) (string, error) {
	if _, hangs := stuck.Load(name); hangs {
		return "", context.DeadlineExceeded
	}
	var out []byte
	var err error
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		out, err = program()
	}()
	select {
	case <-ended:
	case <-ctx.Done(): // it is killed now, and mostly that ends it
		select {
		case <-ended:
		case <-time.After(more):
			stuck.Store(name, true)
			go func() { <-ended; stuck.Delete(name) }()
			return "", ctx.Err()
		}
	}
	return string(out), cmp.Or(ctx.Err(), err)
}

const notItsOwn = "the driver does not say which device belongs to this card, so Kild could not keep it apart from others. That is so on Jetson boards, which Kild does not support"

type card struct {
	Device
	split  bool
	number string // N in /dev/nvidiaN
}

// parseCards reads one line per card.
func parseCards(out string) (driver string, cards []card) {
	for line := range strings.Lines(out) {
		r := csv.NewReader(strings.NewReader(line))
		r.TrimLeadingSpace, r.LazyQuotes = true, true
		f, err := r.Read()
		if err != nil || len(f) != 6 || !strings.HasPrefix(f[0], "GPU-") {
			continue // a warning, or a card that does not answer
		}
		mib, _ := strconv.ParseUint(f[2], 10, 64)
		driver = f[3]
		cards = append(cards, card{Device: Device{UUID: f[0], Model: strings.TrimPrefix(f[1], "NVIDIA "), Memory: mib << 20, bus: address(f[5])}, split: f[4] == "Enabled"})
	}
	return driver, cards
}

// address is a PCI address as the kernel writes it: nvidia-smi fills the
// domain up to eight digits, the kernel to four.
func address(bus string) string {
	domain, rest, _ := strings.Cut(strings.ToLower(bus), ":")
	for len(domain) > 4 && domain[0] == '0' {
		domain = domain[1:]
	}
	return domain + ":" + rest
}

var numberLine = regexp.MustCompile(`(?m)^Device Minor:\s*(\d+)\s*$`)

// cardNumber is N in /dev/nvidiaN, "" when the driver does not say. Cards are
// numbered anew at every start of the machine.
func cardNumber(root, bus string) string {
	data, _ := os.ReadFile(filepath.Join(root, "proc/driver/nvidia/gpus", bus, "information"))
	if m := numberLine.FindSubmatch(data); m != nil {
		return string(m[1])
	}
	return ""
}

func drawNodes(root, bus string) []string {
	list, _ := filepath.Glob(filepath.Join(root, pciDir, bus, "drm/renderD*"))
	for i, name := range list {
		list[i] = "/dev/dri/" + filepath.Base(name)
	}
	return list
}

var (
	cardLine = regexp.MustCompile(`^GPU \d+: (.+) \(UUID: (GPU-[^)]+)\)`)
	partLine = regexp.MustCompile(`^\s+MIG (\S+)\s+Device\s+(\d+): \(UUID: (MIG-[^)]+)\)`)
	partSize = regexp.MustCompile(`(\d+)gb`)
)

// parseParts reads the parts of split cards (MIG). names is nvidia-smi -L:
//
//	GPU 0: NVIDIA A100-SXM4-40GB (UUID: GPU-…)
//	  MIG 1g.5gb      Device  0: (UUID: MIG-…)
//
// ids is nvidia-smi -q -x, which says where on the card "Device 0" is, and
// rights the driver's list of the nodes that open each place. split are the
// cards.
func parseParts(names, ids, rights string, split map[string]card) []Device {
	var log struct {
		Cards []struct {
			UUID  string `xml:"uuid"`
			Parts []struct {
				Index   string `xml:"index"`
				Memory  string `xml:"gpu_instance_id"`
				Compute string `xml:"compute_instance_id"`
			} `xml:"mig_devices>mig_device"`
		} `xml:"gpu"`
	}
	_ = xml.Unmarshal([]byte(ids), &log)
	node := map[string]string{}
	for line := range strings.Lines(rights) { // "gpu0/gi1/ci0/access 13"
		if place, minor, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			node[place] = "/dev/nvidia-caps/nvidia-cap" + minor
		}
	}
	nodes := map[string][]string{}
	for _, c := range log.Cards {
		for _, p := range c.Parts {
			place := "gpu" + split[c.UUID].number + "/gi" + p.Memory
			if a, b := node[place+"/access"], node[place+"/ci"+p.Compute+"/access"]; a != "" && b != "" {
				nodes[c.UUID+" "+p.Index] = []string{"/dev/nvidia" + split[c.UUID].number, a, b}
			}
		}
	}
	var list []Device
	var model, uuid string
	for line := range strings.Lines(names) {
		if m := cardLine.FindStringSubmatch(line); m != nil {
			model, uuid = strings.TrimPrefix(m[1], "NVIDIA "), m[2]
		} else if m := partLine.FindStringSubmatch(line); m != nil {
			d := Device{UUID: m[3], Model: model + " MIG " + m[1], Nodes: nodes[uuid+" "+m[2]], card: uuid, bus: split[uuid].bus}
			if s := partSize.FindStringSubmatch(m[1]); s != nil {
				gib, _ := strconv.ParseUint(s[1], 10, 64)
				d.Memory = gib << 30
			}
			if d.Nodes == nil {
				d.Reason = "the driver does not say which devices open this part of the card, so Kild could not keep it apart from the others. Restart the machine if parts were made or removed just now"
			}
			list = append(list, d)
		}
	}
	return list
}

// trouble is what nvidia-smi said beside the cards it listed.
func trouble(out string) string {
	var said []string
	for line := range strings.Lines(out) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "GPU-") {
			said = append(said, line)
		}
	}
	return strings.Join(said, " ")
}

// kernelLog shows what the drivers of all makers said last.
const kernelLog = `sudo dmesg | grep -iE 'nvrm|nvidia|nouveau|xid|amdgpu|radeon|i915|\bxe\b|drm|firmware' | tail -n 20`

// explainSMI turns nvidia-smi's words into what happened, why and what helps.
func explainSMI(out string, err error, root string) error {
	said := firstLine(out)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &Problem{What: "nvidia-smi does not answer. A card that failed can hang the driver",
			Fix: "Look for Xid messages in the kernel's log, then restart the machine", Command: kernelLog}
	case strings.Contains(out, "Driver/library version mismatch"):
		return &Problem{What: "the NVIDIA driver was updated and this machine was not restarted since: the running kernel still has the old one (" + said + ")",
			Fix: "Restart the machine", Command: "sudo reboot"}
	case strings.Contains(out, "couldn't communicate with the NVIDIA driver") || strings.Contains(out, "could not communicate with the NVIDIA driver"):
		return notLoaded(root)
	case strings.Contains(out, "No devices were found"):
		return &Problem{What: "the NVIDIA driver runs and has no card. The card may be too old for this driver (Maxwell, Pascal and Volta need branch 580), belong to a virtual machine (vfio-pci), not have started, or have dropped out from heat or too little power",
			Fix: "The kernel's log says which. A card that dropped out comes back with a restart of the machine", Command: kernelLog}
	case err != nil && said == "":
		said = err.Error()
	}
	return &Problem{What: "nvidia-smi failed: " + said, Fix: "The kernel's log usually says why", Command: kernelLog}
}

// noDriver explains a machine without nvidia-smi. root is "/", another folder in tests.
func noDriver(root string) error {
	at := func(p string) bool { _, err := os.Stat(filepath.Join(root, p)); return err == nil }
	if at("proc/driver/nvidia/version") { // the kernel's half is there: Ubuntu's packages for servers come in two parts
		return &Problem{What: "the NVIDIA driver runs, but nvidia-smi is not installed. Kild reads the list of cards from it",
			Fix: "Install the driver's programs of the same version. On Ubuntu", Command: `sudo apt-get install -y "nvidia-utils-$(grep -oE '[0-9]+\.[0-9]+(\.[0-9]+)?' /proc/driver/nvidia/version | head -n 1 | cut -d. -f1)-server"`}
	}
	return Install(hostreq.NVIDIADriver, "this machine has no driver for its NVIDIA cards", "Install it, then restart the machine")
}

// notLoaded explains a driver that is installed and not in the kernel.
func notLoaded(root string) error {
	if _, err := os.Stat(filepath.Join(root, "sys/module/nouveau")); err == nil {
		return &Problem{What: "the driver nouveau, which comes with Linux and cannot calculate, has the card, so NVIDIA's cannot start",
			Fix: "Turn nouveau off and restart the machine", Command: "printf 'blacklist nouveau\\noptions nouveau modeset=0\\n' | sudo tee /etc/modprobe.d/disable-nouveau.conf && " + newBoot + " && sudo reboot"}
	}
	return &Problem{What: "the NVIDIA driver is installed and does not run in the kernel",
		Fix: "Load it to see why. \"Key was rejected\": Secure Boot wants a signed driver, so enrol its key (mokutil --import) or turn Secure Boot off. " +
			"\"not found\": it was not built for this kernel, so restart the machine if the kernel was updated, otherwise install the kernel's headers and the driver again", Command: "sudo modprobe nvidia"}
}

// Install is a problem that a package solves: the command for this machine's distribution.
func Install(r require.Requirement, what, fix string) *Problem {
	facts := require.LocalFacts()
	choices, chosen := require.Choose(r.Recipes, facts)
	if chosen == "" {
		if fix += ". Kild knows no command for this system"; facts.OSID == "alpine" {
			fix += ", since NVIDIA's programs need glibc and do not run on Alpine"
		}
		return &Problem{What: what, Fix: fix + ". The maker's guide: " + r.DocsURL}
	}
	return &Problem{What: what, Fix: fix + " (" + choices[0].Label + "; other systems: " + r.DocsURL + ")", Command: choices[0].Command}
}

func upgrade(what string) *Problem {
	return Install(hostreq.NVIDIAToolkit, what, "Install the newest one, which also writes the device file again")
}
