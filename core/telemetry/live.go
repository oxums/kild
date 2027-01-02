package telemetry

import (
	"sync"
	"time"
)

// Stats is one workload's reading, as container backends report it.
type Stats struct {
	Time             time.Time
	CPU              float64 // cores
	MemoryBytes      uint64
	MemoryLimitBytes uint64
	SwapBytes        uint64 // memory the kernel moved to disk, beside MemoryBytes (D419)
	NetRxBps         uint64
	NetTxBps         uint64
	Pids             uint32
	IOReadBps        uint64
	IOWriteBps       uint64
	OOMKills         uint64  // cumulative
	CPUThrottledUs   uint64  // in the interval
	MemoryHighBytes  uint64  // P2b: the soft limit in force (memory.high); 0: none
	MemoryHighEvents uint64  // P2b: cumulative times over the soft limit
	MemoryPressure   float64 // P2b: memory PSI some avg10, percent
	CPULimit         float64 // cores the spec allows; 0: no limit
	HostCPUCores     uint32  // cores of the backend's host (Fingerprint); 0: unknown
	HostMemoryBytes  uint64  // memory of the backend's host (Fingerprint); 0: unknown
	Backend          string  // the container backend instance that reported it
	GPUs             []GPU   // the cards it has (D381)
}

// GPU is how busy a card of a workload is.
type GPU struct {
	ID               string  // its backend's (Gpu.id)
	Percent          float64 // below 0: not known
	MemoryBytes      uint64
	MemoryTotalBytes uint64  // 0: not known
	Temperature      float64 // degrees Celsius; 0: not known
}

// Live keeps the newest Stats per resource replica, for the canvas.
type Live struct {
	mu   sync.Mutex
	res  map[string]map[string]Stats // resource → replica → latest
	seen map[string]bool             // resources that ever had real stats
}

// NewLive builds an empty Live.
func NewLive() *Live { return &Live{res: map[string]map[string]Stats{}, seen: map[string]bool{}} }

// Record stores a replica's reading.
func (l *Live) Record(resource, replica string, s Stats) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.res[resource]
	if m == nil {
		m = map[string]Stats{}
		l.res[resource] = m
	}
	m[replica] = s
	l.seen[resource] = true
}

// Resource sums the replicas' readings newer than maxAge (limits add up too).
// ok is false when no replica reported within maxAge; seen says whether the
// resource ever had real stats (so callers know not to show fake ones).
func (l *Live) Resource(resource string, maxAge time.Duration, now time.Time) (sum Stats, ok, seen bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for rep, s := range l.res[resource] {
		if now.Sub(s.Time) > maxAge {
			delete(l.res[resource], rep) // stale replicas are gone, not idle
			continue
		}
		ok = true
		sum.CPU += s.CPU
		sum.MemoryBytes += s.MemoryBytes
		sum.MemoryLimitBytes += s.MemoryLimitBytes
		sum.SwapBytes += s.SwapBytes
		sum.NetRxBps += s.NetRxBps
		sum.NetTxBps += s.NetTxBps
		sum.Pids += s.Pids
		sum.IOReadBps += s.IOReadBps
		sum.IOWriteBps += s.IOWriteBps
		sum.OOMKills += s.OOMKills
		sum.CPUThrottledUs += s.CPUThrottledUs
		sum.CPULimit += s.CPULimit
		sum.GPUs = append(sum.GPUs, s.GPUs...)
		sum.Backend = s.Backend
		if s.Time.After(sum.Time) {
			sum.Time = s.Time
		}
	}
	return sum, ok, l.seen[resource]
}
