//go:build linux

package microvm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

// cgroupDir is the VM's cgroup on the host: its monitor and its Firecracker,
// from their first instruction on. It is also how both are found again: by
// membership and never by a number that another process may have by now.
type cgroupDir string

func cgroupOf(path string) cgroupDir { return cgroupDir(filepath.Join(cgroup.Root, path)) }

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
	set := []cgroup.Limit{
		{File: "memory.max", Value: strconv.FormatInt(int64(v.MemoryMiB+v.HostMiB)<<20, 10), Must: true},
		{File: "memory.swap.max", Value: "0"}, // no file: no swap
		{File: "memory.low", Value: strconv.FormatUint(v.MemoryLow, 10), Must: v.MemoryLow > 0},
		{File: "cpu.max", Value: cgroup.CPUMax(uint32(v.CPUMillis)), Must: true}, //nolint:gosec // bounded by its config
		{File: "pids.max", Value: strconv.Itoa(v.HostPids), Must: true},
	}
	if v.IOWeight != 0 {
		set = append(set, cgroup.Limit{File: "io.weight", Value: "default " + strconv.Itoa(int(v.IOWeight))}) // only with a scheduler that knows weights
	}
	err := cgroup.Make(string(c), set)
	if errors.Is(err, cgroup.ErrNotUnified) {
		return fmt.Errorf("%w, or use c/container: c/microvm limits its VMs with them", err)
	}
	if err != nil {
		return fmt.Errorf("limit the VM: %w", err)
	}
	return nil
}

// end kills everything in the cgroup and removes it. Nothing there is not an error.
func (c cgroupDir) end(limit time.Duration) error {
	if err := cgroup.End(string(c), limit); err != nil {
		return fmt.Errorf("end the VM: %w", err)
	}
	return nil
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
