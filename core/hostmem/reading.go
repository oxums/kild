// Package hostmem reads how much memory a machine has left and how much its
// programs wait for it, decides whether it is short (D417, decide.go), and what
// to do about it, gentlest first (D418, ladder.go). It changes nothing itself.
//
// Everything but Read, ReadSwap and Programs is a pure function over numbers, so it is
// tested with series recorded on real machines (testdata, record_linux_test.go).
package hostmem

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

// HostMemory is one reading of a machine's memory (Linux: /proc/meminfo, PSI
// and, with ZFS, its arcstats).
type HostMemory struct {
	At             time.Time `json:"at" doc:"When it was read."`
	TotalBytes     uint64    `json:"totalBytes"`
	AvailableBytes uint64    `json:"availableBytes" doc:"What programs can still get without swapping, as the kernel estimates it (MemAvailable). ZFS' cache is not in it."`
	ARCBytes       uint64    `json:"arcBytes,omitempty" doc:"The size of ZFS' cache (ARC)."`
	ARCMinBytes    uint64    `json:"arcMinBytes,omitempty" doc:"The least ZFS keeps of it. The rest is given back when programs need it."`
	SwapTotalBytes uint64    `json:"swapTotalBytes" doc:"0: no swap."`
	SwapFreeBytes  uint64    `json:"swapFreeBytes"`
	AnonBytes      uint64    `json:"anonBytes" doc:"Programs' own and shared memory that is not in swap. Only this can be moved there."`
	UselessBytes   uint64    `json:"-"` // free swap that nobody may use (Useless); Read leaves it 0
	PressureSome   float64   `json:"pressureSome" doc:"Memory PSI some avg10: percent of the last 10 s some task waited on memory."`
	PressureFull   float64   `json:"pressureFull" doc:"Memory PSI full avg10: percent of the last 10 s every task waited on memory."`
	PSI            bool      `json:"psi" doc:"False when the kernel has no pressure stall information (CONFIG_PSI off, or not Linux)."`
	Waits          Waits     `json:"-"`
}

// Waits are counters that only grow until the machine starts again: how long requests to the disk that
// swap is on took, all together, and how long some program waited for a processor (Quiet, D467).
// The share of time a disk has something to do (io_ticks) would say less: modern ones do many things
// at once, and since Linux 5.0 a short request counts as a whole tick (iostat(1), on %util).
type Waits struct {
	Disk, CPU time.Duration
	KnowsDisk bool // false: swap is on no disk, or nobody knows on which
	KnowsCPU  bool
}

// Read reads this machine's memory. proc is /proc, or a copy of it in tests.
func Read(proc string) (HostMemory, error) {
	h := HostMemory{At: time.Now()}
	if runtime.GOOS != "linux" && proc == "/proc" {
		return h, errors.New("host memory pressure is read from /proc on Linux only; on this OS the memory pressure policy is off")
	}
	b, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return h, errors.New("cannot read /proc/meminfo (" + err.Error() + "); the memory pressure policy is off until it can")
	}
	h.meminfo(string(b))
	file := func(name string) string { b, _ := os.ReadFile(filepath.Join(proc, name)); return string(b) } // one that is missing leaves its fields 0
	h.psi(file("pressure/memory"))
	h.Waits.CPU, h.Waits.KnowsCPU = psiTotal(file("pressure/cpu"))
	if proc == "/proc" && h.SwapTotalBytes > 0 {
		h.Waits.Disk, h.Waits.KnowsDisk = diskTime(file("diskstats"), swapOn.disks(file("swaps")))
	}
	h.arcstats(file("spl/kstat/zfs/arcstats"))
	if strings.Contains(file("1/environ"), "container=lxc") { // meminfo can show the host's swap, of which this container may have less, or none
		h.swapLimit(file("../sys/fs/cgroup/memory.swap.max"), file("../sys/fs/cgroup/memory.swap.current"))
		h.Waits.KnowsDisk = false // the host's, of which it is not told much
	}
	return h, nil
}

// swapLimit is for a machine that is a cgroup of another one.
func (h *HostMemory) swapLimit(most, used string) {
	limit, err := strconv.ParseUint(strings.TrimSpace(most), 10, 64)
	if err != nil {
		return // max, or this kernel limits none
	}
	n, _ := strconv.ParseUint(strings.TrimSpace(used), 10, 64)
	h.SwapTotalBytes = min(h.SwapTotalBytes, limit)
	h.SwapFreeBytes = min(h.SwapFreeBytes, limit-min(n, limit))
}

// Ask is what to look at beside a reading. Each takes longer than the reading itself.
type Ask struct {
	Swap     bool // what the swap is made of
	Stuck    bool // how much memory may not go there
	Programs int  // the programs with the most memory
}

// Answer is a reading, and what was asked for.
type Answer struct {
	HostMemory
	Swap     *Swap
	Stuck    uint64
	Programs []Process
}

// Look answers for this machine.
func Look(a Ask) (Answer, error) {
	h, err := Read("/proc")
	out := Answer{HostMemory: h}
	if err != nil {
		return out, err
	}
	if a.Swap {
		s := ReadSwap(os.DirFS("/"))
		if h.SwapTotalBytes == 0 {
			s.Areas = []SwapArea{} // they are the host's
		}
		out.Swap = &s
	}
	if a.Stuck {
		out.Stuck = cgroup.Stuck(cgroup.Root)
	}
	if a.Programs > 0 {
		out.Programs = Programs("/proc", a.Programs)
	}
	return out, nil
}

// numbers gives each line's name and first number: "name: 12 kB" and "name 12".
func numbers(s string, f func(name string, n uint64)) {
	for sc := bufio.NewScanner(strings.NewReader(s)); sc.Scan(); {
		w := strings.Fields(sc.Text())
		if len(w) < 2 {
			continue
		}
		if n, err := strconv.ParseUint(w[1], 10, 64); err == nil {
			f(strings.TrimSuffix(w[0], ":"), n)
		}
	}
}

func (h *HostMemory) meminfo(s string) {
	numbers(s, func(k string, n uint64) {
		switch k {
		case "MemTotal":
			h.TotalBytes = n * 1024
		case "MemAvailable":
			h.AvailableBytes = n * 1024
		case "SwapTotal":
			h.SwapTotalBytes = n * 1024
		case "SwapFree":
			h.SwapFreeBytes = n * 1024
		case "Active(anon)", "Inactive(anon)": // shared memory is in them, and what programs locked is not
			h.AnonBytes += n * 1024
		}
	})
}

// arcstats reads "size 4 123": name, type, value.
func (h *HostMemory) arcstats(s string) {
	for line := range strings.SplitSeq(s, "\n") {
		w := strings.Fields(line)
		if len(w) != 3 {
			continue
		}
		n, _ := strconv.ParseUint(w[2], 10, 64)
		switch w[0] {
		case "size":
			h.ARCBytes = n
		case "c_min":
			h.ARCMinBytes = n
		}
	}
}

// psi reads avg10 of "some avg10=1.23 avg60=… avg300=… total=…" and of the "full" line.
func (h *HostMemory) psi(s string) {
	for line := range strings.SplitSeq(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, ok := strings.CutPrefix(f[1], "avg10=")
		x, err := strconv.ParseFloat(v, 64)
		if !ok || err != nil {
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

// psiTotal reads how long some task waited since the machine started: "some avg10=… total=<µs>".
func psiTotal(s string) (time.Duration, bool) {
	line, _, _ := strings.Cut(s, "\n")
	_, v, ok := strings.Cut(line, " total=")
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return time.Duration(n) * time.Microsecond, ok && err == nil && strings.HasPrefix(line, "some ")
}

// diskTime adds up how long the requests to these disks took (the 11th number behind a name in
// /proc/diskstats: docs.kernel.org/admin-guide/iostats.html). false: there is none, or one is not listed.
func diskTime(stats string, disks []string) (all time.Duration, ok bool) {
	found := 0
	for line := range strings.Lines(stats) {
		if w := strings.Fields(line); len(w) >= 14 && slices.Contains(disks, w[2]) {
			ms, _ := strconv.ParseInt(w[13], 10, 64)
			all += time.Duration(ms) * time.Millisecond
			found++
		}
	}
	return all, found > 0 && found == len(disks)
}

// swapOn remembers which disks swap is on: that takes many small files to find out, and hardly ever changes.
var swapOn swapDisks

type swapDisks struct {
	mu    sync.Mutex
	areas string
	on    []string
}

// disks are the disks the swap in /proc/swaps is on, nil when one of its areas is on something else.
func (d *swapDisks) disks(swaps string) []string {
	var areas string // without how much of each is used
	for line := range strings.Lines(swaps) {
		if w := strings.Fields(line); len(w) > 0 {
			areas += w[0] + " "
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.areas != areas {
		d.areas, d.on = areas, SwapDisks(os.DirFS("/"))
	}
	return d.on
}

// Process is a program and the memory that is its alone.
type Process struct {
	PID    int
	Name   string
	Bytes  uint64
	Cgroup string
}

// Programs are the n programs with the most memory of their own, the biggest first.
func Programs(proc string, n int) []Process {
	dirs, _ := filepath.Glob(filepath.Join(proc, "[0-9]*", "status"))
	var out []Process
	for _, f := range dirs {
		b, err := os.ReadFile(f)
		if err != nil {
			continue // it ended
		}
		name, _, _ := strings.Cut(string(b), "\n")
		p := Process{Name: strings.TrimSpace(strings.TrimPrefix(name, "Name:"))}
		p.PID, _ = strconv.Atoi(filepath.Base(filepath.Dir(f)))
		numbers(string(b), func(k string, n uint64) {
			if k == "RssAnon" || k == "RssShmem" {
				p.Bytes += n * 1024
			}
		})
		if p.Bytes > 0 { // the kernel's own have none
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b Process) int { return cmp.Compare(b.Bytes, a.Bytes) })
	out = out[:min(n, len(out))]
	for i := range out {
		b, _ := os.ReadFile(filepath.Join(proc, strconv.Itoa(out[i].PID), "cgroup"))
		_, out[i].Cgroup, _ = strings.Cut(strings.TrimSpace(string(b)), "::")
	}
	return out
}

// Size is a number of bytes as people read it.
func Size(b uint64) string {
	switch {
	case b >= 1<<30:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", float64(b)/(1<<30)), "0"), ".") + " GiB"
	case b >= 1<<20:
		return strconv.FormatUint(b>>20, 10) + " MiB"
	}
	return strconv.FormatUint(b, 10) + " bytes"
}
