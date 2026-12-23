package microvm

import (
	"path/filepath"
	"strconv"
	"strings"
)

// Firecracker's API, over the unix socket in the jail. Paths in requests are
// the jail's. They are the same for every VM, which a snapshot needs: it is
// resumed with the paths it was made with.
const (
	jailKernel = "/kernel"
	jailInitrd = "/initrd"
	jailRoot   = "/root.img"
	jailDisk   = "/disk.img"
	jailRun    = "/run"
	jailSnap   = "/snap" // where a snapshot is written to
	jailMemory = "/memory"
	jailState  = "/state"
)

func jailVolume(i int) string { return "/vol" + strconv.Itoa(i) + ".img" }
func driveID(i int) string    { return "vol" + strconv.Itoa(i) }

type apiCall struct {
	path string
	body map[string]any
}

// logArgs are for Firecracker's own log. Without a file for it, it goes to
// Firecracker's standard output, so between the lines of the guest's console.
func (v *vmFile) logArgs() []string {
	if v.Verbose {
		return []string{"--level", "Debug", "--show-level"}
	}
	return []string{"--level", "Error"}
}

// bootArgs is the guest kernel's command line. The console is Firecracker's
// standard output, which the monitor reads; quiet leaves it to what is as
// serious as an error, and a panic turns the rest on by itself. panic=1
// and reboot=k end the VM (the i8042 reset on x86_64, PSCI on arm64). Nothing
// here is a secret: a guest's root reads /proc/cmdline.
//
// The kernel sets a "sysctl." one itself before it starts kild-init (Linux 5.8
// and newer, older ones ignore it), so it works with every kild-init: one that
// is older than this refuses a Configure.sysctls outside net.
func bootArgs(arch string, verbose bool, maxMapCount int) string {
	args := []string{"console=ttyS0", "reboot=k", "panic=1", "nomodule", "swiotlb=noforce", "random.trust_cpu=on", "rdinit=/init"}
	if arch == "amd64" { // no keyboard controller to look for: it costs boot time
		args = append(args, "i8042.noaux", "i8042.nomux", "i8042.dumbkbd")
	}
	if maxMapCount > 0 {
		args = append(args, "sysctl.vm.max_map_count="+strconv.Itoa(maxMapCount))
	}
	switch {
	case !verbose:
		args = append(args, "quiet")
	case arch == "amd64":
		args = append(args, "earlyprintk=ttyS0") // also what happens before the console is there
	}
	return strings.Join(args, " ")
}

// serial bounds the console at the source: a guest writing to it without end
// only loses output. The monitor keeps the last part of the rest.
func (v *vmFile) serial() apiCall {
	return apiCall{"/serial", map[string]any{"rate_limiter": map[string]any{"size": v.SerialBps, "one_time_burst": 4 * v.SerialBps, "refill_time": 1000}}}
}

// loadCalls make the VM from saved memory, up to where it stands still. The
// console's limit is not in a snapshot. Everything else is, with its paths.
func (v *vmFile) loadCalls() []apiCall {
	return []apiCall{v.serial(), {"/snapshot/load", map[string]any{
		"snapshot_path": jailState, "mem_backend": map[string]any{"backend_type": "File", "backend_path": jailMemory}, "resume_vm": false,
	}}}
}

// apiCalls are the requests that make the VM, in order, up to its start.
func (v *vmFile) apiCalls(arch string, n *guestNet) []apiCall {
	machine := map[string]any{"vcpu_count": v.VCPUs, "mem_size_mib": v.MemoryMiB, "smt": false}
	if v.CPUTemplate != "" {
		machine["cpu_template"] = v.CPUTemplate
	}
	drive := func(id, path string, readOnly bool, cache string) apiCall {
		b := map[string]any{"drive_id": id, "path_on_host": path, "is_root_device": false, "is_read_only": readOnly, "cache_type": cache}
		if !readOnly {
			b["discard"] = true // a deleted file's blocks go back to the host
		}
		return apiCall{"/drives/" + id, b}
	}
	calls := []apiCall{
		v.serial(),
		{"/machine-config", machine},
		{"/boot-source", map[string]any{"kernel_image_path": jailKernel, "initrd_path": jailInitrd, "boot_args": bootArgs(arch, v.Verbose, v.MaxMapCount)}},
		// The guest names its disks by this order: vda, vdb, then the volumes.
		drive("root", jailRoot, true, "Unsafe"),
		drive("disk", jailDisk, false, "Unsafe"), // gone with the VM: nothing to keep over a power cut
	}
	for i, d := range v.Volumes {
		// Writeback: a flush in the guest is an fsync here, so a database's commit is on the disk.
		calls = append(calls, drive(driveID(i), jailVolume(i), d.ReadOnly, "Writeback"))
	}
	if n != nil {
		calls = append(calls, apiCall{"/network-interfaces/eth0", map[string]any{"iface_id": "eth0", "host_dev_name": tapName, "guest_mac": n.MAC}})
	}
	calls = append(calls,
		// Every guest has the same address: each has a vsock of its own, that ends in its own jail.
		apiCall{"/vsock", map[string]any{"guest_cid": 3, "uds_path": filepath.ToSlash(filepath.Join(jailRun, vsockName))}},
		apiCall{"/entropy", map[string]any{}},
	)
	if v.Balloon {
		// Never inflated by the host: it only reports the guest's free pages, which the host takes back.
		calls = append(calls, apiCall{"/balloon", map[string]any{"amount_mib": 0, "deflate_on_oom": true, "free_page_reporting": true}})
	}
	return append(calls, apiCall{"/actions", map[string]any{"action_type": "InstanceStart"}})
}
