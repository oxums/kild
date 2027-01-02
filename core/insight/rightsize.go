package insight

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
)

// Point is one sample: time in ms and value.
type Point struct {
	T int64   `json:"t"`
	V float64 `json:"v"`
}

// Service is what a suggestion needs to know about a resource's spec.
type Service struct {
	ID, Name      string
	Kind          string  // domain.ResourceKind: service, database, cron, function…
	MemoryLimit   float64 // bytes; 0: none
	CPULimit      float64 // vCPU; 0: none
	Replicas      int
	SleepWhenIdle bool
	Web           bool   // has an HTTP domain
	SelfSizing    string // why the runtime sizes itself to the limit ("" when it does not)
	MemoryRange   Range  // what the memoryLimit and cpuLimit fields accept
	CPURange      Range
}

// Range is what a config field accepts, from its schema (zero: anything).
type Range struct{ Min, Max, Step float64 }

// fit makes a rounding step and a floor from the settings ones whose
// multiples the field accepts too.
func (r Range) fit(step, floor float64) (float64, float64) {
	step = math.Max(r.Step, roundUp(step, r.Step))
	return step, roundUp(math.Max(floor, r.Min), step)
}

// cap is v, or the field's maximum.
func (r Range) cap(v float64) float64 {
	if r.Max > 0 {
		return math.Min(v, r.Max)
	}
	return v
}

// Usage is one service's metrics over the window.
type Usage struct {
	Memory   []Point            // per step: the peak of any replica, with what it has in swap
	Swap     float64            // the most of it that was in swap
	CPU      map[string][]Point // replica → per step: average cores
	OOMs     []int64            // times (ms) of out-of-memory kills in the window
	Requests *float64           // requests over the idle period; nil: unknown
}

// Suggestion dimensions and directions.
const (
	DimMemory   = "memory"
	DimCPU      = "cpu"
	DimReplicas = "replicas"
	DimSleep    = "sleep"

	Lower  = "lower"
	Raise  = "raise"
	New    = "new"    // no limit today
	Enable = "enable" // sleep when idle

	High   = "high"
	Medium = "medium"
	Low    = "low"
)

// Evidence is what a suggestion was computed from.
type Evidence struct {
	Peak       float64   `json:"peak" doc:"The highest value in the window (bytes or vCPU)."`
	Percentile float64   `json:"percentile" doc:"The percentile value (insight.memory.percentile or insight.cpu.percentile)."`
	PctOf      float64   `json:"pctOf" doc:"Which percentile."`
	Coverage   float64   `json:"coverage" doc:"Share of the window with metrics, 0..1."`
	Days       float64   `json:"days" doc:"Days of metrics."`
	OOMKills   int       `json:"oomKills,omitempty"`
	LastOOM    int64     `json:"lastOom,omitempty" doc:"Time (ms) of the last out-of-memory kill."`
	Runs       int       `json:"runs,omitempty" doc:"Cron jobs: runs seen in the window."`
	Replicas   []float64 `json:"replicas,omitempty" doc:"Replicas: each one's CPU percentile."`
	Chart      []Point   `json:"chart,omitempty" doc:"Usage over the window, the peak of each bucket."`
}

// Staged says a suggestion was staged into a draft (left alone afterwards).
type Staged struct {
	ChangesetID string  `json:"changesetId"`
	Value       float64 `json:"value"`
	At          int64   `json:"at"`
	By          string  `json:"by,omitempty"`
}

// Suggestion is one change for one service.
type Suggestion struct {
	ID            string   `json:"id" doc:"Stable: environment~resource~dimension."`
	EnvironmentID string   `json:"environmentId"`
	ResourceID    string   `json:"resourceId"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	Dimension     string   `json:"dimension" enum:"memory,cpu,replicas,sleep"`
	Direction     string   `json:"direction" enum:"lower,raise,new,enable"`
	Current       float64  `json:"current" doc:"Bytes, vCPU or replicas; 0 when there is no limit."`
	Suggested     float64  `json:"suggested"`
	Config        string   `json:"config" doc:"The service config key the change sets: memoryLimit, cpuLimit, replicas or sleepWhenIdle."`
	Confidence    string   `json:"confidence" enum:"high,medium,low"`
	Summary       string   `json:"summary" doc:"One line: what changes and the evidence."`
	Why           []string `json:"why" doc:"The reasoning, step by step."`
	Warnings      []string `json:"warnings,omitempty"`
	OOM           bool     `json:"oom,omitempty" doc:"Raised after an out-of-memory kill: shown even when dismissed for good."`
	Quota         string   `json:"quota,omitempty" doc:"The raise would exceed this quota (named, with its numbers)."`
	Evidence      Evidence `json:"evidence"`
	Staged        *Staged  `json:"staged,omitempty"`
}

// Note says why a service has no suggestion when that is worth saying.
type Note struct {
	ResourceID string `json:"resourceId"`
	Name       string `json:"name"`
	Text       string `json:"text"`
}

// ID is a suggestion's stable id.
func ID(env, res, dim string) string { return env + "~" + res + "~" + dim }

// SplitID reads an id back.
func SplitID(id string) (env, res, dim string, ok bool) {
	p := strings.Split(id, "~")
	if len(p) != 3 || p[0] == "" || p[1] == "" || p[2] == "" {
		return "", "", "", false
	}
	return p[0], p[1], p[2], true
}

// Suggest is every suggestion for one service, or a note saying why there is none.
func Suggest(p Params, env string, s Service, u Usage) ([]Suggestion, *Note) {
	// The settings say how suggestions round; the field has the last word.
	p.MemStep, p.MemMin = s.MemoryRange.fit(p.MemStep, p.MemMin)
	p.CPUStep, p.CPUMin = s.CPURange.fit(p.CPUStep, p.CPUMin)
	cron := s.Kind == "cron"
	steps := max(1, int(p.Window/p.Step))
	cov, days := coverage(p, u.Memory, steps)
	runs := bursts(u.Memory, p.Step)
	enough := cov >= p.CoverageMin
	if cron {
		enough = runs >= p.CronMinRuns
	}
	var out []Suggestion
	mk := func(dim, dir, key string, cur, next float64) Suggestion {
		return Suggestion{ID: ID(env, s.ID, dim), EnvironmentID: env, ResourceID: s.ID, Name: s.Name, Kind: s.Kind, Dimension: dim, Direction: dir,
			Current: cur, Suggested: next, Config: key, Confidence: confidence(cov, cron, s.SelfSizing), Evidence: Evidence{Coverage: cov, Days: days, Runs: runs}}
	}
	memVals := values(u.Memory)
	peak := maxOf(memVals)
	pct := percentile(memVals, p.MemPercentile)
	chart := downsample(u.Memory, p.ChartPoints)
	oomN, lastOOM := len(u.OOMs), int64(0)
	if oomN > 0 {
		lastOOM = slices.Max(u.OOMs)
	}

	// Memory. An out-of-memory kill raises whatever the coverage (D214).
	switch {
	case oomN > 0 && s.MemoryLimit > 0:
		bump := math.Max(p.OOMMinRaise, s.MemoryLimit*p.OOMRaise)
		next := s.MemoryRange.cap(roundUp(math.Max(s.MemoryLimit+bump, peak*(1+p.MemMargin)), p.MemStep))
		if next <= s.MemoryLimit { // already the most the field takes
			break
		}
		sg := mk(DimMemory, Raise, "memoryLimit", s.MemoryLimit, next)
		sg.OOM, sg.Confidence = true, High
		sg.Why = []string{
			fmt.Sprintf("Killed for running out of memory %s in the window (last %s).", times(oomN), time.UnixMilli(lastOOM).UTC().Format("Jan 2 15:04 MST")),
			fmt.Sprintf("Raised by %s (insight.oom.raise %.0f%%, at least insight.oom.min_raise %s), rounded up to %s.", bytes(bump), p.OOMRaise*100, bytes(p.OOMMinRaise), bytes(p.MemStep)),
		}
		sg.Summary = fmt.Sprintf("%s: memory limit %s to %s, killed for memory %s in %s", s.Name, bytes(s.MemoryLimit), bytes(next), times(oomN), daysText(p.Window))
		out = append(out, memEvidence(sg, peak, pct, p, chart, oomN, lastOOM))
	case !enough:
	case s.MemoryLimit <= 0:
		next := s.MemoryRange.cap(math.Max(p.MemMin, roundUp(peak*(1+p.MemMargin), p.MemStep)))
		if next < peak {
			break
		}
		sg := mk(DimMemory, New, "memoryLimit", 0, next)
		sg.Why = append(memWhy(p, peak, pct, u.Swap), "It has no memory limit today, so one runaway process can take the whole node's memory. This would be its first limit.")
		sg.Summary = fmt.Sprintf("%s: set a memory limit of %s (new), peak %s in %s", s.Name, bytes(next), bytes(peak), daysText(p.Window))
		out = append(out, memEvidence(sg, peak, pct, p, chart, 0, 0))
	default:
		target := s.MemoryRange.cap(math.Max(p.MemMin, roundUp(math.Max(peak, pct)*(1+p.MemMargin), p.MemStep)))
		switch {
		case peak >= s.MemoryLimit*p.Pressure:
			next := s.MemoryRange.cap(math.Max(target, roundUp(s.MemoryLimit+p.MemStep, p.MemStep)))
			if next <= s.MemoryLimit {
				break
			}
			sg := mk(DimMemory, Raise, "memoryLimit", s.MemoryLimit, next)
			sg.Why = append(memWhy(p, peak, pct, u.Swap), fmt.Sprintf("The peak reached %.0f%% of the limit (insight.pressure %.0f%%): little room before an out-of-memory kill.", peak/s.MemoryLimit*100, p.Pressure*100))
			sg.Summary = fmt.Sprintf("%s: memory limit %s to %s, peak %s in %s", s.Name, bytes(s.MemoryLimit), bytes(next), bytes(peak), daysText(p.Window))
			out = append(out, memEvidence(sg, peak, pct, p, chart, 0, 0))
		case target >= peak && target <= s.MemoryLimit*(1-p.Hysteresis):
			sg := mk(DimMemory, Lower, "memoryLimit", s.MemoryLimit, target)
			sg.Why = append(memWhy(p, peak, pct, u.Swap), fmt.Sprintf("That is %.0f%% below the limit, more than the change threshold (insight.hysteresis %.0f%%).", (1-target/s.MemoryLimit)*100, p.Hysteresis*100))
			if s.Kind == "database" {
				sg.Warnings = append(sg.Warnings, "Databases use spare memory as a cache: a lower limit can make queries slower even with no out-of-memory kill. Watch query times after the change.")
			}
			sg.Summary = fmt.Sprintf("%s: memory limit %s to %s, peak %s in %s", s.Name, bytes(s.MemoryLimit), bytes(target), bytes(peak), daysText(p.Window))
			out = append(out, memEvidence(sg, peak, pct, p, chart, 0, 0))
		}
	}
	for i := range out {
		if s.SelfSizing != "" && out[i].Dimension == DimMemory && !out[i].OOM {
			out[i].Warnings = append(out[i].Warnings, "Its runtime sizes itself to the limit ("+s.SelfSizing+"), so memory use follows the limit more than the load. Lower confidence: change it in small steps.")
		}
		if cron && out[i].Dimension == DimMemory {
			out[i].Why = append(out[i].Why, fmt.Sprintf("A cron job: computed from the peaks of its %d runs, never their average.", runs))
		}
	}

	if !enough {
		if len(out) > 0 { // only an out-of-memory raise
			return out, nil
		}
		if cron {
			return nil, &Note{ResourceID: s.ID, Name: s.Name, Text: fmt.Sprintf("Not enough data: %d of the %d runs needed in %s (insight.cron.min_runs).", runs, p.CronMinRuns, daysText(p.Window))}
		}
		return nil, &Note{ResourceID: s.ID, Name: s.Name, Text: fmt.Sprintf("Not enough data: metrics cover %.0f%% of the last %s, %.0f%% needed (insight.coverage.min). New services and gaps in metrics wait.", cov*100, daysText(p.Window), p.CoverageMin*100)}
	}
	if cron { // a job's CPU is its throughput, and it has no replicas or idle time to save
		return out, nil
	}

	// CPU: the percentile of the busiest replica per step, plus the margin, never under the peak.
	cpuSteps := busiest(u.CPU)
	cv := values(cpuSteps)
	if s.CPULimit > 0 && len(cv) > 0 {
		cpeak, cp := maxOf(cv), percentile(cv, p.CPUPercentile)
		target := s.CPURange.cap(math.Max(p.CPUMin, roundUp(math.Max(cp*(1+p.CPUMargin), cpeak), p.CPUStep)))
		why := fmt.Sprintf("p%.0f of the busiest replica is %s, the peak %s; plus %.0f%% margin (insight.cpu.margin) and never under the peak, rounded to %s vCPU.", p.CPUPercentile, cores(cp), cores(cpeak), p.CPUMargin*100, trim(p.CPUStep))
		var sg *Suggestion
		switch {
		case cp >= s.CPULimit*p.Pressure:
			next := s.CPURange.cap(math.Max(target, roundUp(s.CPULimit+p.CPUStep, p.CPUStep)))
			if next <= s.CPULimit {
				break
			}
			x := mk(DimCPU, Raise, "cpuLimit", s.CPULimit, next)
			x.Why = []string{why, fmt.Sprintf("p%.0f reached %.0f%% of the limit (insight.pressure %.0f%%): it is being throttled.", p.CPUPercentile, cp/s.CPULimit*100, p.Pressure*100)}
			x.Summary = fmt.Sprintf("%s: CPU limit %s to %s, p%.0f %s in %s", s.Name, cores(s.CPULimit), cores(next), p.CPUPercentile, cores(cp), daysText(p.Window))
			sg = &x
		case target >= cpeak && target <= s.CPULimit*(1-p.Hysteresis):
			x := mk(DimCPU, Lower, "cpuLimit", s.CPULimit, target)
			x.Why = []string{why, fmt.Sprintf("That is %.0f%% below the limit (insight.hysteresis %.0f%%).", (1-target/s.CPULimit)*100, p.Hysteresis*100)}
			x.Summary = fmt.Sprintf("%s: CPU limit %s to %s, p%.0f %s in %s", s.Name, cores(s.CPULimit), cores(target), p.CPUPercentile, cores(cp), daysText(p.Window))
			sg = &x
		}
		if sg != nil {
			sg.Evidence.Peak, sg.Evidence.Percentile, sg.Evidence.PctOf, sg.Evidence.Chart = cpeak, cp, p.CPUPercentile, downsample(cpuSteps, p.ChartPoints)
			out = append(out, *sg)
		}
	}

	// Replicas: one fewer, only when every replica is idle. Databases keep theirs.
	if s.Kind != "database" && s.Replicas > 1 && len(u.CPU) >= s.Replicas {
		ids := make([]string, 0, len(u.CPU))
		for r := range u.CPU {
			ids = append(ids, r)
		}
		sort.Strings(ids)
		var each []float64
		idle := true
		for _, r := range ids {
			v := percentile(values(u.CPU[r]), p.CPUPercentile)
			each = append(each, v)
			idle = idle && v < p.IdleCPU
		}
		if idle {
			sg := mk(DimReplicas, Lower, "replicas", float64(s.Replicas), float64(s.Replicas-1))
			sg.Why = []string{fmt.Sprintf("Every one of its %d replicas stayed under %s vCPU at p%.0f (insight.idle.cpu).", s.Replicas, trim(p.IdleCPU), p.CPUPercentile),
				"One fewer at a time, so the next computation sees how the rest carry the load."}
			sg.Warnings = []string{"Fewer replicas means less redundancy: a crash or a deploy leaves fewer copies serving."}
			sg.Summary = fmt.Sprintf("%s: %d replicas to %d, every replica idle in %s", s.Name, s.Replicas, s.Replicas-1, daysText(p.Window))
			sg.Evidence.Replicas = each
			out = append(out, sg)
		}
	}

	// Sleep when idle: web services with no requests for the idle period; never databases.
	idleFor := time.Duration(p.IdleDays) * day
	if s.Kind == "service" && s.Web && !s.SleepWhenIdle && u.Requests != nil && *u.Requests == 0 && idleFor <= p.Window && days*float64(day)+float64(p.Step) >= float64(idleFor) { // the first and last point are a step short of the span
		sg := mk(DimSleep, Enable, "sleepWhenIdle", 0, 1)
		sg.Why = []string{fmt.Sprintf("No requests reached it for %d days (insight.idle.days).", p.IdleDays),
			"Sleeping stops it after a quiet while and starts it again on the next request; that first request waits for the start."}
		sg.Summary = fmt.Sprintf("%s: sleep when idle, no requests in %d days", s.Name, p.IdleDays)
		out = append(out, sg)
	}
	return out, nil
}

func memWhy(p Params, peak, pct, swap float64) []string {
	why := []string{fmt.Sprintf("Peak %s, p%.0f %s over the window. The limit is the higher of the two plus %.0f%% margin (insight.memory.margin), rounded up to %s: never under the peak.",
		bytes(peak), p.MemPercentile, bytes(pct), p.MemMargin*100, bytes(p.MemStep))}
	if swap > 0 {
		why = append(why, fmt.Sprintf("Up to %s of it was in swap, which counts as memory it needs.", bytes(swap)))
	}
	return why
}

func memEvidence(sg Suggestion, peak, pct float64, p Params, chart []Point, oom int, last int64) Suggestion {
	sg.Evidence.Peak, sg.Evidence.Percentile, sg.Evidence.PctOf, sg.Evidence.Chart, sg.Evidence.OOMKills, sg.Evidence.LastOOM = peak, pct, p.MemPercentile, chart, oom, last
	return sg
}

// confidence: coverage, cron jobs (few runs) and self-sizing runtimes lower it.
func confidence(cov float64, cron bool, selfSizing string) string {
	switch {
	case selfSizing != "":
		return Low
	case cron || cov < 0.95:
		return Medium
	}
	return High
}

// coverage is the share of the window's steps with a sample, and the days between the first sample and now.
func coverage(p Params, pts []Point, steps int) (float64, float64) {
	if len(pts) == 0 {
		return 0, 0
	}
	start := p.Now.Add(-p.Window).UnixMilli()
	seen := map[int64]bool{}
	first := int64(math.MaxInt64)
	for _, pt := range pts {
		if pt.T < start || pt.T > p.Now.UnixMilli() {
			continue
		}
		seen[(pt.T-start)/p.Step.Milliseconds()] = true
		first = min(first, pt.T)
	}
	if len(seen) == 0 {
		return 0, 0
	}
	return math.Min(1, float64(len(seen))/float64(steps)), float64(p.Now.UnixMilli()-first) / float64(day.Milliseconds())
}

// bursts counts runs of consecutive samples (a cron job's runs).
func bursts(pts []Point, step time.Duration) int {
	n := 0
	var last int64
	for i, pt := range pts {
		if i == 0 || pt.T-last > 2*step.Milliseconds() {
			n++
		}
		last = pt.T
	}
	return n
}

// busiest is, per step, the highest value of any replica.
func busiest(by map[string][]Point) []Point {
	m := map[int64]float64{}
	for _, pts := range by {
		for _, pt := range pts {
			if v, ok := m[pt.T]; !ok || pt.V > v {
				m[pt.T] = pt.V
			}
		}
	}
	out := make([]Point, 0, len(m))
	for t, v := range m {
		out = append(out, Point{T: t, V: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T < out[j].T })
	return out
}

func values(pts []Point) []float64 {
	v := make([]float64, 0, len(pts))
	for _, p := range pts {
		if !math.IsNaN(p.V) && !math.IsInf(p.V, 0) {
			v = append(v, p.V)
		}
	}
	return v
}

func maxOf(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	return slices.Max(v)
}

// percentile is the nearest-rank percentile (0..100) of v.
func percentile(v []float64, q float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	i := int(math.Ceil(q/100*float64(len(s)))) - 1
	return s[min(max(i, 0), len(s)-1)]
}

func roundUp(v, step float64) float64 {
	if step <= 0 {
		return v
	}
	return math.Ceil(v/step-1e-9) * step
}

// downsample keeps the peak of each of n buckets, so a spike survives the chart.
func downsample(pts []Point, n int) []Point {
	if n <= 0 || len(pts) <= n {
		return slices.Clone(pts)
	}
	out := make([]Point, 0, n)
	size := float64(len(pts)) / float64(n)
	for b := 0; b < n; b++ {
		lo, hi := int(float64(b)*size), int(float64(b+1)*size)
		best := pts[lo]
		for _, p := range pts[lo:min(hi, len(pts))] {
			if p.V > best.V {
				best = p
			}
		}
		out = append(out, best)
	}
	return out
}

func bytes(v float64) string { return humanize.IBytes(uint64(math.Max(0, v))) }
func cores(v float64) string { return trim(v) + " vCPU" }
func trim(v float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}

func times(n int) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", n)
}

func daysText(d time.Duration) string {
	n := int(math.Round(d.Hours() / 24))
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}
