package deploy

import (
	"os"
	"runtime"
	"strconv"

	"github.com/lu2000luk/kild/core/hostmem"
)

// HostMemory is one reading of this host's memory (core/hostmem).
type HostMemory = hostmem.HostMemory

// ReadHostMemory reads this host's memory and memory pressure (Linux only).
func ReadHostMemory() (HostMemory, error) { return hostmem.Read("/proc") }

// protectSelf sets this process's oom_score_adj (lowering it needs CAP_SYS_RESOURCE).
func protectSelf(adj int) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	return os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(adj)), 0o644) //nolint:gosec // the file is the kernel's
}
