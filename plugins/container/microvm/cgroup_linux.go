//go:build linux

package microvm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const cgroupRoot = "/sys/fs/cgroup"

// cgroupDir is the VM's cgroup on the host: its monitor and its Firecracker,
// from their first instruction on. It is also how both are found again: by
// membership and never by a number that another process may have by now.
type cgroupDir string

func cgroupOf(path string) cgroupDir { return cgroupDir(filepath.Join(cgroupRoot, path)) }

func (c cgroupDir) file(name string) string { return filepath.Join(string(c), name) }

func (c cgroupDir) read(name string) string {
	b, _ := os.ReadFile(c.file(name))
	return strings.TrimSpace(string(b))
}

// count reads a key of a flat keyed file (cgroup.events, memory.events).
func (c cgroupDir) count(file, key string) uint64 {
	for _, l := range strings.Split(c.read(file), "\n") {
		if k, v, ok := strings.Cut(l, " "); ok && k == key {
			n, _ := strconv.ParseUint(v, 10, 64)
			return n
		}
	}
	return 0
}

// make creates the cgroup with the VM's limits. A guest cannot use more than
// they allow whatever it does: its memory and its processors are Firecracker's.
func (c cgroupDir) make(v *vmFile) error {
	var st unix.Statfs_t
	if err := unix.Statfs(cgroupRoot, &st); err != nil || st.Type != unix.CGROUP2_SUPER_MAGIC {
		return errors.New("this machine has no unified cgroups (cgroup v2) at /sys/fs/cgroup, which c/microvm limits its VMs with. Start its kernel with systemd.unified_cgroup_hierarchy=1, or use c/container")
	}
	p := cgroupRoot
	for _, part := range strings.Split(strings.Trim(strings.TrimPrefix(string(c), cgroupRoot), "/"), "/") {
		for _, ctl := range []string{"cpu", "memory", "pids", "io"} { // one at a time: one this kernel lacks fails alone
			_ = os.WriteFile(filepath.Join(p, "cgroup.subtree_control"), []byte("+"+ctl), 0)
		}
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, os.ErrExist) { //nolint:gosec // as every cgroup
			return fmt.Errorf("make the VM's cgroup: %w", err)
		}
	}
	mem := int64(v.MemoryMiB+v.HostMiB) << 20
	cpu := "max 100000"
	if v.CPUMillis > 0 {
		cpu = fmt.Sprintf("%d 100000", int64(v.CPUMillis)*100)
	}
	set := []struct {
		file, value string
		must        bool
	}{
		{"memory.max", strconv.FormatInt(mem, 10), true},
		{"memory.swap.max", "0", false}, // no file: no swap
		{"memory.low", strconv.FormatUint(v.MemoryLow, 10), v.MemoryLow > 0},
		{"cpu.max", cpu, true},
		{"pids.max", strconv.Itoa(v.HostPids), true},
		{"io.weight", "default " + strconv.Itoa(int(v.IOWeight)), false}, // only with a scheduler that knows weights
	}
	for _, s := range set {
		if s.file == "io.weight" && v.IOWeight == 0 {
			continue
		}
		if err := os.WriteFile(c.file(s.file), []byte(s.value), 0); err != nil && s.must {
			return fmt.Errorf("limit the VM (%s = %s): %w. Is the %s controller on? cat /sys/fs/cgroup/cgroup.controllers must list it",
				s.file, s.value, err, s.file[:strings.IndexByte(s.file, '.')])
		}
	}
	return nil
}

// end kills everything in the cgroup and removes it. Nothing there is not an error.
func (c cgroupDir) end(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		if _, err := os.Stat(string(c)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err := os.WriteFile(c.file("cgroup.kill"), []byte("1"), 0); err != nil {
			c.killEach() // before Linux 5.14
		}
		err := os.Remove(string(c))
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the VM's processes did not end within %s (%s: %w). One that waits for a disk cannot be killed: look at `dmesg` and at the disk", limit, c, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// killEach kills the members one by one. A pidfd names one process for good;
// whether it still is a member is asked again after it was opened, so a number
// that went to another process in between is left alone.
func (c cgroupDir) killEach() {
	for _, l := range strings.Fields(c.read("cgroup.procs")) {
		pid, err := strconv.Atoi(l)
		if err != nil || pid <= 0 {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		if slices.Contains(strings.Fields(c.read("cgroup.procs")), l) {
			_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
		}
		_ = unix.Close(fd)
	}
}

// startTime is when a process started, in clock ticks since boot (proc(5),
// field 22 of stat): together with its number it names one process.
func startTime(pid int) uint64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	i := strings.LastIndexByte(string(b), ')') // the name before it may hold anything
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
		return 0
	}
	n, _ := strconv.ParseUint(f[19], 10, 64)
	return n
}
