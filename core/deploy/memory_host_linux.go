//go:build linux

package deploy

import (
	"errors"
	"os"
	"strconv"
)

// ReadHostMemory reads this host's memory and memory pressure.
func ReadHostMemory() (HostMemory, error) {
	var h HostMemory
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return h, errors.New("cannot read /proc/meminfo (" + err.Error() + "); the memory pressure policy is off until it can")
	}
	parseMeminfo(string(b), &h)
	if p, err := os.ReadFile("/proc/pressure/memory"); err == nil {
		parsePSI(string(p), &h)
	}
	return h, nil
}

// protectSelf sets this process's oom_score_adj (lowering it needs CAP_SYS_RESOURCE).
func protectSelf(adj int) error {
	return os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(adj)), 0o644)
}
