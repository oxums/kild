package deploy

import (
	"bufio"
	"strconv"
	"strings"
)

// HostMemory is the host's memory state (Linux: /proc/meminfo and PSI).
type HostMemory struct {
	TotalBytes     uint64  `json:"totalBytes"`
	AvailableBytes uint64  `json:"availableBytes"`
	PressureSome   float64 `json:"pressureSome" doc:"Memory PSI some avg10: percent of the last 10 s some task waited on memory."`
	PressureFull   float64 `json:"pressureFull" doc:"Memory PSI full avg10: percent of the last 10 s every task waited on memory."`
	PSI            bool    `json:"psi" doc:"False when the kernel has no pressure stall information (CONFIG_PSI off, or not Linux)."`
}

// parseMeminfo reads MemTotal and MemAvailable (kB) from /proc/meminfo.
func parseMeminfo(s string, h *HostMemory) {
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "MemTotal":
			h.TotalBytes = n * 1024
		case "MemAvailable":
			h.AvailableBytes = n * 1024
		}
	}
}

// parsePSI reads avg10 of the "some" and "full" lines of /proc/pressure/memory:
// "some avg10=1.23 avg60=… avg300=… total=…".
func parsePSI(s string, h *HostMemory) {
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		for _, kv := range f[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k != "avg10" {
				continue
			}
			x, err := strconv.ParseFloat(v, 64)
			if err != nil {
				continue
			}
			switch f[0] {
			case "some":
				h.PressureSome, h.PSI = x, true
			case "full":
				h.PressureFull, h.PSI = x, true
			}
		}
	}
}
