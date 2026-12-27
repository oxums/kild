package cgroup

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Limit is one file of a cgroup and what it is set to. Must: it is an error
// when this machine does not have it.
type Limit struct {
	File, Value string
	Must        bool
}

// ErrNotUnified: Make found no cgroup v2.
var ErrNotUnified = errors.New("this machine has no unified cgroups (cgroup v2) at /sys/fs/cgroup. Start its kernel with systemd.unified_cgroup_hierarchy=1")

// CPUMax is cpu.max for thousandths of a processor, in periods of 100 ms as
// the kernel's default. 0: no limit.
func CPUMax(millis uint32) string {
	if millis == 0 {
		return "max 100000"
	}
	return fmt.Sprintf("%d 100000", int64(millis)*100)
}

// abs is a cgroup's directory: dir may start at the root of the hierarchy.
func abs(dir string) string {
	if strings.HasPrefix(dir, Root+"/") {
		return dir
	}
	return filepath.Join(Root, dir)
}
