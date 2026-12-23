package microvm

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/volume/image"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Whether this machine can run VMs. Everything is asked before the component
// takes a workload, and every answer says what is missing, why that matters
// and what to do. Requirements: Firecracker's docs/getting-started.md and
// docs/prod-host-setup.md.

// host is what the checks ask of the machine; tests replace it.
type host struct {
	os, arch string
	read     func(path string) string // "": not there
	exists   func(path string) bool
	missing  func(require.Requirement) bool
	kvm      func() error // makes an empty VM; *kvmError
}

// kvmError is the step at which KVM failed.
type kvmError struct {
	step string // open | version | create
	err  error
}

func (e *kvmError) Error() string { return e.step + ": " + e.err.Error() }
func (e *kvmError) Unwrap() error { return e.err }

const instead = "c/gvisor isolates untrusted code, and c/container runs everything else as before"

// tools are the programs of the host this component runs.
var tools = []require.Requirement{
	because(image.E2fsprogs, "Makes each VM's writable disk."),
	because(hostreq.IPRoute, "Hands a service's network to its VM."),
	because(hostreq.NFTables, "Connects each VM to its network, and lets it send from its own address only."),
}

// because is r with this component's reason for it, in place of the one of the component that r was written for.
func because(r require.Requirement, why string) require.Requirement {
	r.Why = why
	return r
}

// check says why this machine cannot run VMs; nil when it can.
func (h host) check() error {
	if h.os != "linux" {
		return fmt.Errorf("microVMs need Linux with KVM, and this machine runs %s. Use c/container here", h.os)
	}
	if h.arch != "amd64" && h.arch != "arm64" {
		return fmt.Errorf("Firecracker runs on amd64 and arm64 machines only, and this one is %s. Use c/container here", h.arch) //nolint:staticcheck // a name
	}
	if err := h.checkKVM(); err != nil {
		return err
	}
	if v := h.read("/proc/sys/kernel/osrelease"); v != "" && olderThan(v, 5, 10) {
		return fmt.Errorf("Firecracker needs Linux 5.10 or newer, and this machine runs %s. Update the system's kernel and restart the machine", v) //nolint:staticcheck // a name
	}
	if !h.exists("/sys/fs/cgroup/cgroup.controllers") {
		return errors.New("this machine has no unified cgroups (cgroup v2), which limit what a VM may use. Add systemd.unified_cgroup_hierarchy=1 to its kernel's command line and restart it")
	}
	if !h.exists("/dev/net/tun") {
		return errors.New("/dev/net/tun is missing, and a VM's network needs it. Load the kernel's module now and at every start: sudo modprobe tun && echo tun | sudo tee /etc/modules-load.d/tun.conf")
	}
	for _, r := range tools {
		if h.missing(r) {
			return fmt.Errorf("%s is missing on this machine, and every microVM needs it. %s", r.Name, r.Fix())
		}
	}
	return nil
}

func (h host) checkKVM() error {
	err := h.kvm()
	if err == nil {
		return nil
	}
	var e *kvmError
	if !errors.As(err, &e) {
		e = &kvmError{"open", err}
	}
	cpu := " " + strings.Join(strings.Fields(h.read("/proc/cpuinfo")), " ") + " "
	flag := func(name string) bool { return strings.Contains(cpu, " "+name+" ") }
	module := ""
	switch {
	case flag("vmx"):
		module = "kvm_intel"
	case flag("svm"):
		module = "kvm_amd"
	}
	if e.step == "open" && errors.Is(e.err, fs.ErrNotExist) {
		switch {
		case strings.Contains(strings.ToLower(h.read("/proc/sys/kernel/osrelease")), "microsoft"):
			return errors.New("this WSL has no /dev/kvm. In Windows, put nestedVirtualization=true under [wsl2] in %UserProfile%\\.wslconfig, run `wsl --shutdown` and open WSL again. It needs Windows 11. Without it: " + instead)
		case h.exists("/.dockerenv") || h.exists("/run/.containerenv"):
			return errors.New("Kild's agent runs in a container that was not given /dev/kvm. Start that container with --device /dev/kvm, or run the agent on the machine itself. Without it: " + instead) //nolint:staticcheck // a name
		case h.arch == "arm64":
			return errors.New("this machine's kernel offers no KVM (/dev/kvm is missing). Virtual servers with an arm64 processor rarely can run VMs of their own: it takes a dedicated machine. Without it: " + instead)
		case module != "":
			return fmt.Errorf("the processor can run VMs, but the kernel's module for it is not loaded (/dev/kvm is missing). Load it now and at every start: sudo modprobe %s && echo %s | sudo tee /etc/modules-load.d/kvm.conf. "+
				"If that fails, virtualization is off in the machine's firmware: `sudo dmesg | grep -i kvm` says so", module, module)
		case flag("hypervisor"):
			return errors.New("this machine is a virtual one, and its host does not let it run VMs of its own (nested virtualization). Turn that on where the machine is managed. Proxmox: CPU type host. libvirt: <cpu mode='host-passthrough'/>. " +
				"Hyper-V: Set-VMProcessor -VMName <name> -ExposeVirtualizationExtensions $true. Many small cloud servers cannot do it: there it takes another server type or a dedicated machine. Without it: " + instead)
		}
		return errors.New("the processor does not offer virtualization (no vmx or svm in /proc/cpuinfo). Turn on Intel VT-x or AMD-V (also called SVM) in the machine's firmware setup and restart it. Without it: " + instead)
	}
	switch {
	case errors.Is(e.err, syscall.EACCES) || errors.Is(e.err, syscall.EPERM):
		return fmt.Errorf("Kild's agent may not use /dev/kvm (%w). It has to run as root, as its service does (systemctl cat kild-agent). In a container or under a systemd DevicePolicy, allow the device: --device /dev/kvm, or DeviceAllow=/dev/kvm rw", e.err) //nolint:staticcheck // a name
	case errors.Is(e.err, syscall.EBUSY):
		return fmt.Errorf("another program holds the processor's virtualization (%w): VirtualBox and VMware do while one of their VMs runs. Stop it, or its module: sudo modprobe -r vboxnetadp vboxnetflt vboxdrv", e.err)
	}
	return fmt.Errorf("/dev/kvm is there, but making a VM with it failed (%w). `sudo dmesg | grep -i kvm` says more. Usual causes: virtualization is off in the firmware, or this is a virtual machine whose host passes it on only halfway. Without it: %s", e, instead)
}

var release = regexp.MustCompile(`^(\d+)\.(\d+)`)

func olderThan(version string, major, minor int) bool {
	m := release.FindStringSubmatch(version)
	if m == nil {
		return false
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	return a < major || a == major && b < minor
}

// advice is what makes the isolation weaker or a VM slower on this machine,
// without stopping anything. serious: worth a warning and not only a remark.
func (h host) advice() (serious, remarks []string) {
	if h.read("/sys/kernel/mm/ksm/run") == "1" {
		serious = append(serious, "The kernel merges equal pages of memory across VMs (KSM), which lets one find out what another has in its memory. Turn it off: echo 2 | sudo tee /sys/kernel/mm/ksm/run, and disable the ksm or ksmtuned service")
	}
	for _, v := range []string{"l1tf", "mds", "mmio_stale_data", "retbleed", "spectre_v2", "srso", "tsx_async_abort", "gather_data_sampling", "reg_file_data_sampling", "its", "vmscape"} {
		if s := h.read("/sys/devices/system/cpu/vulnerabilities/" + v); strings.HasPrefix(s, "Vulnerable") {
			serious = append(serious, "The processor has the flaw "+v+" and nothing on this machine guards against it ("+s+"), so a hostile VM may read memory of others. Install updates for the kernel and the processor's microcode, and restart")
		}
	}
	if h.read("/sys/devices/system/cpu/smt/active") == "1" {
		remarks = append(remarks, "Two VMs can share one processor core at the same time (SMT). Where people who do not trust each other run code, turn it off: echo off | sudo tee /sys/devices/system/cpu/smt/control. It costs up to a third of the speed")
	}
	if strings.Contains(h.read("/proc/cpuinfo"), " hypervisor") {
		remarks = append(remarks, "This machine is a virtual one itself, so its VMs are slower than on a dedicated machine")
	}
	return serious, remarks
}

// selfTest is what the Doctor shows of this component (core/doctor SelfTest).
type selfTest struct {
	Status  string `json:"status"` // ok | warn | skip
	Value   string `json:"value"`
	Detail  string `json:"detail,omitempty"`
	Fix     string `json:"fix,omitempty"`
	Command string `json:"command,omitempty"`
}

const selfTestAttr = "kild.selftest"

// verdict puts the test VM's result and the advice together.
func (h host) verdict(took string, err error) selfTest {
	serious, remarks := h.advice()
	notes := strings.Join(append(serious, remarks...), ". ")
	if err != nil {
		return selfTest{Status: "warn", Value: "a test VM did not start", Detail: err.Error(), Fix: "Fix what it says. The test runs again when Kild's agent starts; running services go on meanwhile", Command: "sudo systemctl restart kild-agent"}
	}
	t := selfTest{Status: "ok", Value: "boots a VM in " + took, Detail: notes}
	if len(serious) > 0 {
		t.Status, t.Value = "warn", t.Value+", but VMs are not well apart"
		t.Detail, t.Fix = strings.Join(serious, ". "), "What to do is in each of them. VMs run meanwhile"
	}
	return t
}
