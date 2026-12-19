package telemetry

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

// HostCounters is one reading of the machine the server runs on (Linux
// /proc; the same counters node_exporter and top read).
type HostCounters struct {
	Time                   time.Time
	CPUBusy, CPUAll        uint64 // jiffies since boot over every core; idle and iowait are not busy
	Cores                  int
	MemTotal, MemAvailable uint64 // bytes
	Net                    cgroup.NetCounters
}

// ReadHost reads /proc/stat, /proc/meminfo and the physical interfaces' counters.
func ReadHost() (HostCounters, error) {
	st, err := os.ReadFile("/proc/stat")
	if err != nil {
		return HostCounters{}, fmt.Errorf("host CPU needs Linux /proc/stat: %w", err)
	}
	mi, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return HostCounters{}, fmt.Errorf("host memory needs Linux /proc/meminfo: %w", err)
	}
	h := parseHost(string(st), string(mi))
	h.Time = time.Now()
	h.Net, _ = cgroup.HostNetDev() // none readable: zero network rates
	return h, nil
}

// parseHost reads the "cpu" and "cpuN" lines of /proc/stat (user nice system
// idle iowait irq softirq steal guest guest_nice; guest time is already in
// user and nice) and MemTotal and MemAvailable (kB) of /proc/meminfo.
func parseHost(stat, meminfo string) HostCounters {
	var h HostCounters
	for line := range strings.SplitSeq(stat, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			h.Cores++
			continue
		}
		for i, x := range f[1:min(len(f), 9)] {
			n, _ := strconv.ParseUint(x, 10, 64)
			h.CPUAll += n
			if i != 3 && i != 4 {
				h.CPUBusy += n
			}
		}
	}
	for line := range strings.SplitSeq(meminfo, "\n") {
		k, v, _ := strings.Cut(line, ":")
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, _ := strconv.ParseUint(f[0], 10, 64)
		switch k {
		case "MemTotal":
			h.MemTotal = n * 1024
		case "MemAvailable":
			h.MemAvailable = n * 1024
		}
	}
	return h
}

// HostRates is what two readings say: cores in use and network bytes per second.
type HostRates struct {
	CPU          float64
	NetRx, NetTx float64
}

// Rates are the host's rates between prev and cur; ok is false when there is
// no earlier reading or the counters went backwards (a reboot).
func (cur HostCounters) Rates(prev HostCounters) (HostRates, bool) {
	dt := cur.Time.Sub(prev.Time).Seconds()
	if prev.Time.IsZero() || dt <= 0 || cur.CPUAll <= prev.CPUAll || cur.CPUBusy < prev.CPUBusy {
		return HostRates{}, false
	}
	r := HostRates{CPU: float64(cur.CPUBusy-prev.CPUBusy) / float64(cur.CPUAll-prev.CPUAll) * float64(cur.Cores)}
	if cur.Net.RxBytes >= prev.Net.RxBytes && cur.Net.TxBytes >= prev.Net.TxBytes {
		r.NetRx, r.NetTx = float64(cur.Net.RxBytes-prev.Net.RxBytes)/dt, float64(cur.Net.TxBytes-prev.Net.TxBytes)/dt
	}
	return r, true
}
