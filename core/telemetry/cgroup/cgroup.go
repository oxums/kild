// Package cgroup reads a workload's resource usage from its cgroup v2
// directory and its network counters from its namespace (docs/09).
//
// Read and NetDev work on Linux only; elsewhere they return ErrUnsupported.
// The parsers are portable so they are tested everywhere.
//
// Memory is the working set (memory.current minus inactive_file), the number
// cAdvisor, the kubelet and `docker stats` report, because page cache the
// kernel can drop on demand is not memory the workload needs.
// Sources: Linux Documentation/admin-guide/cgroup-v2.rst (cpu.stat, memory.*,
// io.stat, pids.current), cAdvisor's working-set definition, proc(5) net/dev.
package cgroup

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrUnsupported is returned off Linux.
var ErrUnsupported = errors.New("cgroup v2 metrics need a Linux host with cgroup v2 mounted at /sys/fs/cgroup; this OS has no cgroups (use the fake container backend for development)")

// Sample is one reading of cumulative counters and current gauges.
type Sample struct {
	Time             time.Time
	CPUUsageUsec     uint64 // cumulative
	CPUThrottledUsec uint64 // cumulative
	MemoryBytes      uint64 // working set
	MemoryLimitBytes uint64 // 0: no limit
	IOReadBytes      uint64 // cumulative, all devices
	IOWriteBytes     uint64 // cumulative, all devices
	Pids             uint64
	OOMKills         uint64  // cumulative, also when the whole machine had no memory left
	OOMs             uint64  // cumulative times the cgroup was at its own limit and nothing could be freed
	MemoryHighBytes  uint64  // memory.high in force; 0: none ("max")
	MemoryHighEvents uint64  // cumulative times over memory.high (memory.events high)
	MemoryPressure   float64 // memory PSI some avg10, percent
	SwapBytes        uint64  // what of it is in swap
	AnonBytes        uint64  // its own and shared memory that is not in swap: what comes free when it stops (D418)
	FileBytes        uint64  // files it read or wrote, which the kernel takes back by itself
	RefaultBytes     uint64  // cumulative: taken back and needed again
}

// Rate is the per-second view of two samples.
type Rate struct {
	CPU            float64 // cores in use
	IOReadBps      uint64
	IOWriteBps     uint64
	ThrottledUsecs uint64 // throttled time in the interval
}

// Rates computes per-second rates between two samples of the same cgroup.
// Counters that went backwards (the cgroup was recreated) count as zero.
func Rates(prev, cur Sample) Rate {
	dt := cur.Time.Sub(prev.Time).Seconds()
	if dt <= 0 {
		return Rate{}
	}
	d := func(a, b uint64) float64 {
		if b < a {
			return 0
		}
		return float64(b - a)
	}
	return Rate{
		CPU:            d(prev.CPUUsageUsec, cur.CPUUsageUsec) / 1e6 / dt,
		IOReadBps:      uint64(d(prev.IOReadBytes, cur.IOReadBytes) / dt),
		IOWriteBps:     uint64(d(prev.IOWriteBytes, cur.IOWriteBytes) / dt),
		ThrottledUsecs: uint64(d(prev.CPUThrottledUsec, cur.CPUThrottledUsec)),
	}
}

// keyed parses "key value" lines (cpu.stat, memory.stat, memory.events).
func keyed(s string) map[string]uint64 {
	out := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if !ok {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			out[k] = n
		}
	}
	return out
}

// single parses a one-number file; "max" is 0 (no limit).
func single(s string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return n
}

// Stuck is how much memory of the programs in and below the cgroup at root may
// not go to swap: that of a cgroup which may use none, or not as much as it holds.
// Without memory.swap.max the kernel limits nobody.
func Stuck(root string) uint64 {
	var below uint64
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() {
			below += stuck(filepath.Join(root, e.Name()))
		}
	}
	return below
}

func stuck(dir string) (own uint64) {
	file := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.TrimSpace(string(b))
	}
	switch most := file("memory.swap.max"); most {
	case "": // gone, or the kernel counts no memory here, and then not below it either
		return 0
	case "max":
	default:
		mem := keyed(file("memory.stat"))
		held, free := mem["active_anon"]+mem["inactive_anon"], single(most) // as /proc/meminfo has it for all: not what is locked in memory
		if free -= min(free, single(file("memory.swap.current"))); free == 0 {
			return held
		}
		own = held - min(held, free)
	}
	return max(own, Stuck(dir))
}

// ioStat sums rbytes and wbytes over every device line of io.stat:
// "8:0 rbytes=1 wbytes=2 rios=3 wios=4 dbytes=0 dios=0".
func ioStat(s string) (read, write uint64) {
	for _, line := range strings.Split(s, "\n") {
		for _, f := range strings.Fields(line) {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				continue
			}
			n, _ := strconv.ParseUint(v, 10, 64)
			switch k {
			case "rbytes":
				read += n
			case "wbytes":
				write += n
			}
		}
	}
	return read, write
}

// parse builds a Sample from file contents keyed by file name. A missing file
// (its controller is not enabled) leaves its fields zero.
func parse(files map[string]string, t time.Time) Sample {
	s := Sample{Time: t}
	cpu := keyed(files["cpu.stat"])
	s.CPUUsageUsec, s.CPUThrottledUsec = cpu["usage_usec"], cpu["throttled_usec"]
	s.MemoryBytes = single(files["memory.current"])
	mem := keyed(files["memory.stat"])
	s.SwapBytes = single(files["memory.swap.current"])
	s.SwapBytes -= min(s.SwapBytes, mem["swapcached"])                                                            // read back into memory, with its place in swap kept
	s.AnonBytes, s.FileBytes = mem["anon"]+mem["shmem"], mem["file"]-min(mem["shmem"], mem["file"])               // the kernel counts shared memory as files
	s.RefaultBytes = (mem["workingset_refault_anon"] + mem["workingset_refault_file"]) * uint64(os.Getpagesize()) //nolint:gosec // a page size
	if inactive := mem["inactive_file"]; inactive < s.MemoryBytes {
		s.MemoryBytes -= inactive
	}
	s.MemoryLimitBytes = single(files["memory.max"])
	s.IOReadBytes, s.IOWriteBytes = ioStat(files["io.stat"])
	s.Pids = single(files["pids.current"])
	s.OOMKills, s.OOMs = keyed(files["memory.events"])["oom_kill"], keyed(files["memory.events"])["oom"]
	s.MemoryHighBytes = single(files["memory.high"])
	s.MemoryHighEvents = keyed(files["memory.events"])["high"]
	s.MemoryPressure = psiSome(files["memory.pressure"])
	return s
}

// NetCounters are cumulative bytes over every interface but loopback.
type NetCounters struct {
	RxBytes, TxBytes uint64
}

// parseNetDev reads /proc/<pid>/net/dev: two header lines, then
// "iface: rx_bytes rx_packets … (8 rx fields) tx_bytes …". keep, when set,
// picks the interfaces to count; lo never counts.
func parseNetDev(s string, keep func(iface string) bool) NetCounters {
	var c NetCounters
	for _, line := range strings.Split(s, "\n") {
		name, rest, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "lo" || keep != nil && !keep(name) {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(f[0], 10, 64)
		tx, err2 := strconv.ParseUint(f[8], 10, 64)
		if err1 == nil && err2 == nil {
			c.RxBytes += rx
			c.TxBytes += tx
		}
	}
	return c
}

// NetDevOf are the counters of one network card in the text of /proc/net/dev; false when it is not there.
func NetDevOf(s, card string) (NetCounters, bool) {
	found := false
	c := parseNetDev(s, func(iface string) bool {
		found = found || iface == card
		return iface == card
	})
	return c, found
}

// psiSome reads avg10 of the "some" line of a PSI file:
// "some avg10=1.23 avg60=0.50 avg300=0.10 total=12345".
func psiSome(s string) float64 {
	for _, line := range strings.Split(s, "\n") {
		rest, ok := strings.CutPrefix(line, "some ")
		if !ok {
			continue
		}
		for _, f := range strings.Fields(rest) {
			if v, ok := strings.CutPrefix(f, "avg10="); ok {
				x, _ := strconv.ParseFloat(v, 64)
				return x
			}
		}
	}
	return 0
}
