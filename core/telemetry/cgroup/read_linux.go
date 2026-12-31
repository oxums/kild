//go:build linux

package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Root is where cgroup v2 is mounted.
const Root = "/sys/fs/cgroup"

// files are the cgroup files Read looks at.
var files = []string{"cpu.stat", "memory.current", "memory.stat", "memory.max", "io.stat", "pids.current", "memory.events", "memory.high", "memory.pressure", "memory.swap.current"}

// Read samples the cgroup at dir: an absolute path, or one relative to Root
// (as /proc/<pid>/cgroup and containerd report it, e.g. "/kild/abc").
func Read(dir string) (Sample, error) {
	if !filepath.IsAbs(dir) || !strings.HasPrefix(dir, Root) {
		dir = filepath.Join(Root, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "cgroup.procs")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, err := os.Stat(filepath.Join(Root, "cgroup.controllers")); err != nil {
				return Sample{}, fmt.Errorf("no cgroup v2 at %s: this host uses cgroup v1 or has none; boot with systemd.unified_cgroup_hierarchy=1 (in WSL: kernelCommandLine = cgroup_no_v1=all in .wslconfig)", Root)
			}
			return Sample{}, fmt.Errorf("cgroup %s is gone: the workload stopped or was never started", dir)
		}
		return Sample{}, fmt.Errorf("cgroup %s: %w", dir, err)
	}
	t := time.Now()
	got := make(map[string]string, len(files))
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue // controller not enabled for this cgroup
		}
		got[f] = string(b)
	}
	return parse(got, t), nil
}

// NetDev reads the network counters of pid's network namespace.
func NetDev(pid int, skip ...string) (NetCounters, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/net/dev")
	if err != nil {
		return NetCounters{}, fmt.Errorf("network counters of pid %d: %w (the process exited, or the server lacks permission to read it)", pid, err)
	}
	return parseNetDev(string(b), func(iface string) bool { return !slices.Contains(skip, iface) }), nil
}

// HostNetDev reads the counters of the server's own network namespace,
// physical interfaces only (those with a device in /sys/class/net), so
// traffic through container bridges and veths is not counted twice.
func HostNetDev() (NetCounters, error) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return NetCounters{}, fmt.Errorf("host network counters: %w", err)
	}
	return parseNetDev(string(b), func(iface string) bool {
		_, err := os.Stat("/sys/class/net/" + iface + "/device")
		return err == nil
	}), nil
}

// FirstPID returns a process in the cgroup (for NetDev), or 0 when it is empty.
func FirstPID(dir string) (int, error) {
	if !filepath.IsAbs(dir) || !strings.HasPrefix(dir, Root) {
		dir = filepath.Join(Root, dir)
	}
	b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return 0, fmt.Errorf("processes of cgroup %s: %w", dir, err)
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, nil
	}
	return strconv.Atoi(f[0])
}
