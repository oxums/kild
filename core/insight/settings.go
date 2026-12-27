// Package insight is right-sizing and the capacity planner (D214, D267 to
// D270): suggestions per service from the last days of metrics, "will it
// fit" for a node, and a disk forecast. Everything here is pure or reads the
// metrics store through a fixed number of queries; nothing applies a change.
// The API stages a suggestion as an ordinary draft edit.
package insight

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

// Flag turns right-sizing and the capacity planner on or off (flags.insight).
var Flag = flags.Define("insight", true, flags.Beta, "Right-sizing and capacity",
	"Suggestions to lower or raise memory and CPU limits, change replicas or sleep when idle, from the last days of metrics; the Capacity page with will-it-fit and a disk forecast.")

const group = "Right-sizing and capacity"

var scoped = config.In(config.ScopeInstance, config.ScopeProject)

const day = 24 * time.Hour

// Settings (docs/30-p3b-build.md, insight). Percentages are 0..100.
var (
	SetWindow = config.NewDuration("insight.window", 7*day, scoped, config.GroupOf(group), config.UnitOf("ms"), config.Range(float64(day/time.Millisecond), float64(90*day/time.Millisecond)),
		config.Desc("Look-back window", "How much metrics history a suggestion is computed from. Longer windows see weekly peaks; shorter ones react faster."))
	SetResolution = config.NewDuration("insight.resolution", 5*time.Minute, scoped, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, 3_600_000), config.IsAdvanced(),
		config.Desc("Sample step", "The step metrics are read at for suggestions: each step keeps its peak, so short spikes still count. Finer steps cost more points per query."))
	SetCoverageMin = config.NewInt("insight.coverage.min", 80, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(10, 100),
		config.Desc("Minimum data", "A service gets a suggestion only when its metrics cover at least this share of the window (a new service, or one with gaps, says not enough data)."))
	SetMemPercentile = config.NewInt("insight.memory.percentile", 99, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(50, 100), config.IsAdvanced(),
		config.Desc("Memory percentile", "The usage percentile shown next to the peak. The suggestion never goes below the peak plus the margin."))
	SetMemMargin = config.NewInt("insight.memory.margin", 15, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(0, 200),
		config.Desc("Memory margin", "Headroom added over the observed peak before rounding."))
	SetMemStep = config.NewInt("insight.memory.step", 128<<20, scoped, config.GroupOf(group), config.UnitOf("B"), config.Range(1<<20, 1<<34), config.IsAdvanced(),
		config.Desc("Memory rounding", "Suggested memory limits are rounded up to a multiple of this, within what the memory limit accepts."))
	SetMemMin = config.NewInt("insight.memory.min", 32<<20, scoped, config.GroupOf(group), config.UnitOf("B"), config.Range(1<<20, 1<<34), config.IsAdvanced(),
		config.Desc("Smallest memory limit", "No suggestion goes below this memory limit, nor below the smallest one the service accepts (64 MiB)."))
	SetHysteresis = config.NewInt("insight.hysteresis", 20, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(1, 90),
		config.Desc("Change threshold", "A lower limit is suggested only when it is at least this much below the current one, so suggestions do not flap."))
	SetPressure = config.NewInt("insight.pressure", 90, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(50, 100), config.IsAdvanced(),
		config.Desc("Raise from", "A raise is suggested when the peak (memory) or the percentile (CPU) reaches this share of the limit."))
	SetOOMRaise = config.NewInt("insight.oom.raise", 25, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(1, 400),
		config.Desc("Raise after an out-of-memory kill", "After an out-of-memory kill the memory limit is raised by this share of the line it was killed at."))
	SetOOMMinRaise = config.NewInt("insight.oom.min_raise", 100<<20, scoped, config.GroupOf(group), config.UnitOf("B"), config.Range(0, 1<<34), config.IsAdvanced(),
		config.Desc("Smallest raise after a kill", "The raise after an out-of-memory kill is at least this much (the Vertical Pod Autoscaler's oom-min-bump-up-bytes)."))
	SetCPUPercentile = config.NewInt("insight.cpu.percentile", 95, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(50, 100), config.IsAdvanced(),
		config.Desc("CPU percentile", "CPU suggestions follow this percentile of use, plus the margin, and never go below the observed peak."))
	SetCPUMargin = config.NewInt("insight.cpu.margin", 15, scoped, config.GroupOf(group), config.UnitOf("%"), config.Range(0, 200), config.IsAdvanced(),
		config.Desc("CPU margin", "Headroom added over the CPU percentile before rounding."))
	SetCPUStep = config.NewFloat("insight.cpu.step", 0.25, scoped, config.GroupOf(group), config.UnitOf("vCPU"), config.Range(0.01, 4), config.IsAdvanced(),
		config.Desc("CPU rounding", "Suggested CPU limits are rounded up to a multiple of this, and to a step the CPU limit accepts (0.25)."))
	SetCPUMin = config.NewFloat("insight.cpu.min", 0.25, scoped, config.GroupOf(group), config.UnitOf("vCPU"), config.Range(0.01, 64), config.IsAdvanced(),
		config.Desc("Smallest CPU limit", "No suggestion goes below this CPU limit, nor below the smallest one the service accepts (0.25)."))
	SetIdleDays = config.NewInt("insight.idle.days", 7, scoped, config.GroupOf(group), config.UnitOf("days"), config.Range(1, 90),
		config.Desc("Idle for", "A web service with no requests for this many days gets a sleep-when-idle suggestion (never a database)."))
	SetIdleCPU = config.NewFloat("insight.idle.cpu", 0.02, scoped, config.GroupOf(group), config.UnitOf("vCPU"), config.Range(0, 4), config.IsAdvanced(),
		config.Desc("Idle replica", "A replica whose CPU percentile stays under this is idle. Fewer replicas are suggested only when every replica is idle."))
	SetCronMinRuns = config.NewInt("insight.cron.min_runs", 3, scoped, config.GroupOf(group), config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Cron runs needed", "A cron job gets a memory suggestion after this many runs in the window (its metrics only exist while it runs)."))
	SetDismissDays = config.NewInt("insight.dismiss.days", 30, scoped, config.GroupOf(group), config.UnitOf("days"), config.Range(1, 365),
		config.Desc("Dismiss for", "How long Dismiss hides a suggestion. Dismiss for good hides it until an out-of-memory kill."))
	SetMaxAge = config.NewDuration("insight.cache.max_age", time.Hour, scoped, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, float64(7*day/time.Millisecond)), config.IsAdvanced(),
		config.Desc("Suggestions kept for", "Suggestions older than this are computed again when someone opens them; the daily job refreshes every environment anyway."))
	SetTick = config.NewDuration("insight.interval", day, config.GroupOf(group), config.UnitOf("ms"), config.Range(3_600_000, float64(7*day/time.Millisecond)), config.IsAdvanced(),
		config.Desc("Refresh every", "How often every environment's suggestions are computed in the background."))
	SetChartPoints = config.NewInt("insight.chart.points", 168, config.GroupOf(group), config.Range(24, 2000), config.IsAdvanced(),
		config.Desc("Chart points", "How many points the small chart of a suggestion keeps (the peak of each bucket)."))

	SetForecastWindow = config.NewDuration("insight.forecast.window", 14*day, config.GroupOf(group), config.UnitOf("ms"), config.Range(float64(day/time.Millisecond), float64(365*day/time.Millisecond)),
		config.Desc("Forecast history", "How many days of disk usage the forecast line is fitted to."))
	SetForecastMinDays = config.NewInt("insight.forecast.min_days", 3, config.GroupOf(group), config.UnitOf("days"), config.Range(1, 90),
		config.Desc("Forecast needs", "Days of usage needed after the last cleanup before a date is forecast."))
	SetForecastStep = config.NewDuration("insight.forecast.step", time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, float64(day/time.Millisecond)), config.IsAdvanced(),
		config.Desc("Forecast step", "The step disk usage is read at for the forecast."))
	SetForecastDrop = config.NewInt("insight.forecast.drop", 20, config.GroupOf(group), config.UnitOf("%"), config.Range(1, 90), config.IsAdvanced(),
		config.Desc("Cleanup size", "A fall in usage of at least this share counts as a cleanup: the line is fitted after the last one."))
	SetForecastFlat = config.NewInt("insight.forecast.flat_bytes_per_day", 1<<20, config.GroupOf(group), config.UnitOf("B"), config.Range(0, 1<<40), config.IsAdvanced(),
		config.Desc("Not growing below", "Growth slower than this per day counts as not growing, with no date."))
	SetMeasureEvery = config.NewDuration("insight.disk.measure_interval", time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, float64(day/time.Millisecond)), config.IsAdvanced(),
		config.Desc("Measure folders every", "How often the registry and telemetry folders are walked for their share of the disk. Walking a large folder takes a while."))
	SetMaxPoints = config.NewInt("insight.query.max_points", 10_000, config.GroupOf(group), config.Range(100, 1_000_000), config.IsAdvanced(),
		config.Desc("Most points per query", "A long window at a fine resolution is read at a coarser step so one series stays under this. Keep it under the metrics store's maxPointsPerSeries (11000 by default)."))
)

// StepFor is step, coarsened so window holds at most insight.query.max_points points.
func StepFor(r *config.Resolver, window, step time.Duration) time.Duration {
	return max(step, window/time.Duration(SetMaxPoints.Get(r, config.Instance)))
}

// Params are the settings of one project, resolved once per computation.
type Params struct {
	Now            time.Time
	Window         time.Duration
	Step           time.Duration
	CoverageMin    float64 // 0..1
	MemPercentile  float64 // 0..100
	MemMargin      float64 // fraction
	MemStep        float64 // bytes
	MemMin         float64
	Hysteresis     float64 // fraction
	Pressure       float64 // fraction
	OOMRaise       float64 // fraction
	OOMMinRaise    float64 // bytes
	CPUPercentile  float64
	CPUMargin      float64
	CPUStep        float64
	CPUMin         float64
	IdleDays       int
	IdleCPU        float64
	CronMinRuns    int
	ChartPoints    int
	RequestMetrics bool // kild_http_requests is written (telemetry.requests.enabled)
}

// ParamsFor resolves the settings for a project.
func ParamsFor(r *config.Resolver, projectID string, now time.Time) Params {
	c := flags.Chain(projectID)
	pct := func(s config.IntSetting) float64 { return float64(s.Get(r, c)) / 100 }
	return Params{
		Now: now, Window: SetWindow.Get(r, c), Step: StepFor(r, SetWindow.Get(r, c), SetResolution.Get(r, c)),
		CoverageMin: pct(SetCoverageMin), MemPercentile: float64(SetMemPercentile.Get(r, c)), MemMargin: pct(SetMemMargin),
		MemStep: float64(SetMemStep.Get(r, c)), MemMin: float64(SetMemMin.Get(r, c)), Hysteresis: pct(SetHysteresis),
		Pressure: pct(SetPressure), OOMRaise: pct(SetOOMRaise), OOMMinRaise: float64(SetOOMMinRaise.Get(r, c)),
		CPUPercentile: float64(SetCPUPercentile.Get(r, c)), CPUMargin: pct(SetCPUMargin), CPUStep: SetCPUStep.Get(r, c), CPUMin: SetCPUMin.Get(r, c),
		IdleDays: SetIdleDays.Get(r, c), IdleCPU: SetIdleCPU.Get(r, c), CronMinRuns: SetCronMinRuns.Get(r, c),
		ChartPoints: SetChartPoints.Get(r, config.Instance),
	}
}

// DefaultParams are the settings' defaults (tests, and a server without a resolver).
func DefaultParams(now time.Time) Params { return ParamsFor(config.NewResolver(nil, nil), "", now) }
