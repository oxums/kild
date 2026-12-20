package insight

import (
	"fmt"
	"math"
	"time"
)

// Workload is one running replica as the metrics store last saw it.
type Workload struct {
	Backend     string
	Service     string
	Environment string
	Memory      float64 // bytes in use
	MemoryLimit float64 // bytes: the kill line (memory.max); 0 or the host's size: none
	CPU         float64 // cores in use
	CPULimit    float64 // vCPU; 0: none
	Reserved    float64 // bytes kept from reclaim (memory.low)
}

// Dim is one resource of a node: capacity, the limits on it, what is
// reserved and what is in use. Percentages are of capacity and are not
// clamped: limits over capacity read over 100 (overcommit, D214).
type Dim struct {
	Capacity     float64 `json:"capacity"`
	Limits       float64 `json:"limits" doc:"Sum of the limits of the workloads that have one (memory: their kill lines)."`
	Reserved     float64 `json:"reserved" doc:"Memory: kept from reclaim (memory.low). CPU has no reservations in Kild."`
	Used         float64 `json:"used"`
	Unlimited    int     `json:"unlimited" doc:"Workloads with no limit: they can use up to the capacity."`
	Committed    float64 `json:"committed" doc:"Limits plus the use of workloads without one: what is promised."`
	Free         float64 `json:"free" doc:"Capacity minus the higher of committed and used; negative when overcommitted."`
	LimitsPct    float64 `json:"limitsPct"`
	ReservedPct  float64 `json:"reservedPct"`
	UsedPct      float64 `json:"usedPct"`
	CommittedPct float64 `json:"committedPct"`
	Known        bool    `json:"known" doc:"False when the node did not say its capacity."`
}

// Node is one container backend's host.
type Node struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Remote    bool     `json:"remote" doc:"An agent node (D169: no host metrics, so no disk)."`
	CPU       Dim      `json:"cpu"`
	Memory    Dim      `json:"memory"`
	Disk      *Dim     `json:"disk,omitempty" doc:"The server's data directory filesystem; agent nodes report none."`
	Workloads int      `json:"workloads"`
	Notes     []string `json:"notes,omitempty"`
}

// BuildNode sums a node's workloads against its capacity.
func BuildNode(id, name string, remote bool, cores, memory float64, ws []Workload) Node {
	n := Node{ID: id, Name: name, Remote: remote, CPU: Dim{Capacity: cores, Known: cores > 0}, Memory: Dim{Capacity: memory, Known: memory > 0}}
	for _, w := range ws {
		n.Workloads++
		n.Memory.Used += w.Memory
		n.Memory.Reserved += w.Reserved
		if w.MemoryLimit > 0 && (memory <= 0 || w.MemoryLimit < memory) {
			n.Memory.Limits += w.MemoryLimit
			n.Memory.Committed += w.MemoryLimit
		} else {
			n.Memory.Unlimited++
			n.Memory.Committed += w.Memory
		}
		n.CPU.Used += w.CPU
		if w.CPULimit > 0 {
			n.CPU.Limits += w.CPULimit
			n.CPU.Committed += w.CPULimit
		} else {
			n.CPU.Unlimited++
			n.CPU.Committed += w.CPU
		}
	}
	finish(&n.CPU)
	finish(&n.Memory)
	if !n.Memory.Known {
		n.Notes = append(n.Notes, "The backend did not report the host's size (Fingerprint), so percentages are missing.")
	}
	return n
}

// DiskDim is the server's filesystem.
func DiskDim(size, used, provisioned float64) *Dim {
	d := &Dim{Capacity: size, Used: used, Limits: provisioned, Committed: math.Max(provisioned, used), Known: size > 0}
	finish(d)
	return d
}

func finish(d *Dim) {
	d.Free = d.Capacity - math.Max(d.Committed, d.Used)
	if d.Capacity > 0 {
		d.LimitsPct, d.ReservedPct, d.UsedPct, d.CommittedPct = d.Limits/d.Capacity*100, d.Reserved/d.Capacity*100, d.Used/d.Capacity*100, d.Committed/d.Capacity*100
	}
}

// Spec is what has to fit: per replica, times replicas.
type Spec struct {
	Name     string  `json:"name,omitempty"`
	CPU      float64 `json:"cpu,omitempty" doc:"vCPU per replica (0: no limit; CPU only warns)."`
	Memory   float64 `json:"memory" doc:"Bytes per replica: the kill line when the OOM kill threshold is on, else the memory limit."`
	Replicas int     `json:"replicas,omitempty" minimum:"0"`
	Disk     float64 `json:"disk,omitempty" doc:"Bytes of new volumes."`
}

// Fit is the answer for one node.
type Fit struct {
	NodeID         string   `json:"nodeId"`
	Name           string   `json:"name"`
	Fits           bool     `json:"fits"`
	Blocking       []string `json:"blocking,omitempty" doc:"What does not fit, with the numbers."`
	Warnings       []string `json:"warnings,omitempty" doc:"Fits, but: CPU is shared, so a CPU shortfall slows things down instead of refusing them."`
	MemoryAfterPct float64  `json:"memoryAfterPct"`
	CPUAfterPct    float64  `json:"cpuAfterPct"`
	DiskAfterPct   float64  `json:"diskAfterPct,omitempty"`
}

// FitOn says whether specs fit on a node's free capacity. Memory and disk
// block (the kill line counts: a workload may grow to it); CPU only warns,
// because it is shared and throttled rather than killed.
func FitOn(n Node, specs []Spec) Fit {
	f := Fit{NodeID: n.ID, Name: n.Name, Fits: true}
	var mem, cpu, disk float64
	for _, s := range specs {
		r := float64(max(1, s.Replicas))
		mem += s.Memory * r
		cpu += s.CPU * r
		disk += s.Disk
	}
	if !n.Memory.Known {
		f.Fits = false
		f.Blocking = append(f.Blocking, "Its memory size is unknown: the backend did not report it.")
	} else if mem > n.Memory.Free {
		f.Fits = false
		f.Blocking = append(f.Blocking, fmt.Sprintf("Memory: needs %s, %s free (%s promised to running workloads of %s).", bytes(mem), bytes(math.Max(0, n.Memory.Free)), bytes(n.Memory.Committed), bytes(n.Memory.Capacity)))
	}
	if n.CPU.Known && cpu > n.CPU.Free {
		f.Warnings = append(f.Warnings, fmt.Sprintf("CPU: needs %s, %s unpromised of %s. CPU is shared, so it runs, more slowly under load.", cores(cpu), cores(math.Max(0, n.CPU.Free)), cores(n.CPU.Capacity)))
	}
	if disk > 0 && n.Disk != nil && n.Disk.Known && disk > n.Disk.Free {
		f.Fits = false
		f.Blocking = append(f.Blocking, fmt.Sprintf("Disk: needs %s, %s free.", bytes(disk), bytes(math.Max(0, n.Disk.Free))))
	}
	if n.Memory.Capacity > 0 {
		f.MemoryAfterPct = (n.Memory.Committed + mem) / n.Memory.Capacity * 100
	}
	if n.CPU.Capacity > 0 {
		f.CPUAfterPct = (n.CPU.Committed + cpu) / n.CPU.Capacity * 100
	}
	if n.Disk != nil && n.Disk.Capacity > 0 {
		f.DiskAfterPct = (n.Disk.Committed + disk) / n.Disk.Capacity * 100
	}
	return f
}

// ForecastParams are the forecast settings.
type ForecastParams struct {
	Now     time.Time
	MinDays float64
	Drop    float64 // fraction: a fall this large is a cleanup
	Flat    float64 // bytes per day: slower is not growing
}

// Forecast is the disk's line.
type Forecast struct {
	Size        float64 `json:"size"`
	Used        float64 `json:"used"`
	BytesPerDay float64 `json:"bytesPerDay"`
	Growing     bool    `json:"growing"`
	Enough      bool    `json:"enough" doc:"False under insight.forecast.min_days of data after the last cleanup."`
	DaysLeft    float64 `json:"daysLeft,omitempty" doc:"Days until full at the fitted rate (only when growing)."`
	FullAt      int64   `json:"fullAt,omitempty" doc:"Time (ms) the line reaches the size."`
	FittedFrom  int64   `json:"fittedFrom,omitempty" doc:"Time (ms) the line starts: after the last cleanup."`
	Days        float64 `json:"days" doc:"Days of data the line is fitted to."`
	Text        string  `json:"text"`
	Line        []Point `json:"line,omitempty" doc:"The usage the line was fitted to."`
}

// ForecastDisk fits a least-squares line to usage after its last large drop
// (D214). Non-positive samples and single-sample dips that recover (a counter
// or sampler reset) are ignored.
func ForecastDisk(pts []Point, size float64, p ForecastParams) Forecast {
	clean := make([]Point, 0, len(pts))
	for _, pt := range pts {
		if pt.V > 0 && !math.IsNaN(pt.V) {
			clean = append(clean, pt)
		}
	}
	// A dip that comes straight back is a reset, not a cleanup.
	kept := clean[:0:0]
	for i, pt := range clean {
		if i > 0 && i+1 < len(clean) && pt.V < clean[i-1].V*(1-p.Drop) && clean[i+1].V >= clean[i-1].V*(1-p.Drop) {
			continue
		}
		kept = append(kept, pt)
	}
	from := 0
	for i := 1; i < len(kept); i++ {
		if kept[i].V < kept[i-1].V*(1-p.Drop) {
			from = i
		}
	}
	fit := kept[from:]
	f := Forecast{Size: size}
	if len(kept) > 0 {
		f.Used = kept[len(kept)-1].V
	}
	if len(fit) > 0 {
		f.FittedFrom = fit[0].T
		f.Days = float64(fit[len(fit)-1].T-fit[0].T) / float64(day.Milliseconds())
		f.Line = fit
	}
	if len(fit) < 2 || f.Days < p.MinDays {
		f.Text = fmt.Sprintf("Not enough data for a forecast: %.1f days since the last cleanup, %.0f needed (insight.forecast.min_days).", f.Days, p.MinDays)
		return f
	}
	f.Enough = true
	slope, icept := leastSquares(fit)
	f.BytesPerDay = slope * float64(day.Milliseconds())
	if f.BytesPerDay <= p.Flat {
		f.Text = "Not growing: usage is flat or shrinking."
		return f
	}
	f.Growing = true
	nowMs := float64(p.Now.UnixMilli())
	at := (size - icept) / slope // ms where the line meets the size
	f.DaysLeft = math.Max(0, (at-nowMs)/float64(day.Milliseconds()))
	f.FullAt = int64(math.Max(at, nowMs))
	f.Text = fmt.Sprintf("Full in about %.0f days at %s a day.", f.DaysLeft, bytes(f.BytesPerDay))
	return f
}

// leastSquares fits v = a*t + b, with t relative to the first point for precision.
func leastSquares(pts []Point) (a, b float64) {
	t0 := float64(pts[0].T)
	var sx, sy, sxx, sxy float64
	n := float64(len(pts))
	for _, p := range pts {
		x := float64(p.T) - t0
		sx, sy, sxx, sxy = sx+x, sy+p.V, sxx+x*x, sxy+x*p.V
	}
	den := n*sxx - sx*sx
	if den == 0 {
		return 0, sy / n
	}
	a = (n*sxy - sx*sy) / den
	b = (sy - a*sx) / n
	return a, b - a*t0
}

// Share is one category's part of the disk.
type Share struct {
	Category string  `json:"category" enum:"volumes,registry,build_cache,telemetry,other"`
	Bytes    float64 `json:"bytes"`
	Pct      float64 `json:"pct" doc:"Of the used bytes."`
	Measured bool    `json:"measured" doc:"False when it could not be measured (the reason is in note)."`
	Note     string  `json:"note,omitempty"`
}

// Shares splits a filesystem's use between categories that live on it; what
// is left is "other". One filesystem, one date: categories get no line of their own.
func Shares(used float64, cats []Share) []Share {
	out := make([]Share, 0, len(cats)+1)
	var sum float64
	for _, c := range cats {
		if c.Measured {
			sum += c.Bytes
		}
		out = append(out, c)
	}
	out = append(out, Share{Category: "other", Bytes: math.Max(0, used-sum), Measured: true, Note: "The system, other files and anything Kild does not measure."})
	for i := range out {
		if used > 0 {
			out[i].Pct = out[i].Bytes / used * 100
		}
	}
	return out
}
