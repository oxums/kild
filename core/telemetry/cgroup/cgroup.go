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
	if inactive := keyed(files["memory.stat"])["inactive_file"]; inactive < s.MemoryBytes {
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
