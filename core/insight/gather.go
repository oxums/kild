package insight

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Metrics is the telemetry store (kild.telemetry.v1 QueryMetrics).
type Metrics interface {
	QueryMetrics(ctx context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error)
}

// MetricRequests is core/telemetry.MetricRequests (not imported: that package pulls the collector in).
const MetricRequests = "kild_http_requests"

// Gather reads one environment's usage in a fixed number of queries, grouped
// by service in the store, never one per service (D214): the per-step memory
// peak with what is in swap (D419), CPU per replica, out-of-memory kill counters and, when request
// metrics are on, requests over the idle period.
func Gather(ctx context.Context, m Metrics, p Params, env string) (map[string]*Usage, error) {
	start, end := p.Now.Add(-p.Window), p.Now
	step := p.Step.Milliseconds()
	base := fmt.Sprintf("environment=%s kind=service", env)
	q := func(query, over, agg string, by []string, from time.Time, stepMs int64) ([]*telemetryv1.Series, error) {
		res, err := m.QueryMetrics(ctx, &telemetryv1.QueryMetricsRequest{Query: query, StartMs: from.UnixMilli(), EndMs: end.UnixMilli(), StepMs: stepMs,
			OverTime: over, WindowMs: stepMs, Aggregate: agg, By: by})
		if err != nil {
			return nil, err
		}
		return res.GetSeries(), nil
	}
	out := map[string]*Usage{}
	get := func(svc string) *Usage {
		u := out[svc]
		if u == nil {
			u = &Usage{CPU: map[string][]Point{}}
			out[svc] = u
		}
		return u
	}
	// What the kernel moved to disk is memory the service needs: without it a
	// swapping service would look smaller than it is, and get a lower limit.
	// The least of a step is what stayed there beside the most in memory: what
	// moved meanwhile (a pause) was in one of them at a time. And it is that of
	// the same replica, since each has a limit of its own.
	type replica struct{ service, n string }
	least := map[replica]map[int64]float64{}
	each := []string{"service", "replica"}
	swap, err := q("memory_swap "+base, "min", "min", each, start, step)
	if err != nil {
		return nil, fmt.Errorf("reading swap: %w", err)
	}
	for _, s := range swap {
		at := map[int64]float64{}
		for _, pt := range s.GetPoints() {
			at[pt.GetTimeMs()] = pt.GetValue()
		}
		least[replica{s.GetLabels()["service"], s.GetLabels()["replica"]}] = at
	}
	mem, err := q("memory "+base, "max", "max", each, start, step)
	if err != nil {
		return nil, fmt.Errorf("reading memory: %w", err)
	}
	peaks := map[string]map[int64]float64{}
	for _, s := range mem {
		svc := s.GetLabels()["service"]
		if svc == "" {
			continue
		}
		if peaks[svc] == nil {
			peaks[svc] = map[int64]float64{}
		}
		u := get(svc)
		for _, pt := range s.GetPoints() {
			in := least[replica{svc, s.GetLabels()["replica"]}][pt.GetTimeMs()]
			if math.IsNaN(in) {
				in = 0
			}
			if v := pt.GetValue() + in; !math.IsNaN(v) {
				peaks[svc][pt.GetTimeMs()] = max(peaks[svc][pt.GetTimeMs()], v)
				u.Swap = max(u.Swap, in)
			}
		}
	}
	for svc, at := range peaks {
		for _, t := range slices.Sorted(maps.Keys(at)) {
			get(svc).Memory = append(get(svc).Memory, Point{T: t, V: at[t]})
		}
	}
	cpu, err := q("cpu "+base, "avg", "max", []string{"service", "replica"}, start, step)
	if err != nil {
		return nil, fmt.Errorf("reading CPU: %w", err)
	}
	for _, s := range cpu {
		lb := s.GetLabels()
		if svc := lb["service"]; svc != "" {
			get(svc).CPU[lb["replica"]] = points(s)
		}
	}
	oom, err := q("oom_kills "+base, "max", "", nil, start, step)
	if err != nil {
		return nil, fmt.Errorf("reading out-of-memory kills: %w", err)
	}
	for _, s := range oom {
		if svc := s.GetLabels()["service"]; svc != "" {
			u := get(svc)
			u.OOMs = append(u.OOMs, OOMTimes(points(s), start.UnixMilli(), step)...)
		}
	}
	if p.RequestMetrics {
		idle := time.Duration(p.IdleDays) * day
		reqs, err := q(fmt.Sprintf("%s environment=%s", MetricRequests, env), "sum", "sum", []string{"service"}, end.Add(-idle), day.Milliseconds())
		if err != nil {
			return nil, fmt.Errorf("reading requests: %w", err)
		}
		seen := map[string]float64{}
		for _, s := range reqs {
			if svc := s.GetLabels()["service"]; svc != "" {
				for _, pt := range s.GetPoints() {
					seen[svc] += pt.GetValue()
				}
			}
		}
		for svc, u := range out { // a service with no series had no requests
			n := seen[svc]
			u.Requests = &n
		}
	}
	return out, nil
}

// OOMTimes turns a cumulative out-of-memory kill counter (one container) into
// kill times: each increase is a kill, a fall is a new container counting
// from zero, and a counter already above zero counts only when the container
// started inside the window (its kills before the window are not ours).
func OOMTimes(pts []Point, windowStart, step int64) []int64 {
	var out []int64
	add := func(t int64, n float64) {
		for i := 0; i < int(n+0.5) && i < 1000; i++ {
			out = append(out, t)
		}
	}
	for i, pt := range pts {
		switch {
		case i == 0:
			if pt.V > 0 && pt.T > windowStart+2*step {
				add(pt.T, pt.V)
			}
		case pt.V > pts[i-1].V:
			add(pt.T, pt.V-pts[i-1].V)
		case pt.V < pts[i-1].V:
			add(pt.T, pt.V)
		}
	}
	return out
}

func points(s *telemetryv1.Series) []Point {
	out := make([]Point, 0, len(s.GetPoints()))
	for _, p := range s.GetPoints() {
		out = append(out, Point{T: p.GetTimeMs(), V: p.GetValue()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T < out[j].T })
	return out
}

// Dismissal hides a suggestion until a time (zero: for good).
type Dismissal struct {
	Until int64  `json:"until,omitempty" doc:"Time (ms) it shows again; absent: dismissed for good."`
	At    int64  `json:"at"`
	By    string `json:"by,omitempty"`
}

// Hidden says whether a dismissal hides a suggestion now. An out-of-memory
// raise whose last kill came after the dismissal shows anyway (D214).
func Hidden(sg Suggestion, d *Dismissal, now time.Time) bool {
	if d == nil {
		return false
	}
	if sg.OOM && sg.Evidence.LastOOM > d.At {
		return false
	}
	return d.Until == 0 || now.UnixMilli() < d.Until
}

// Rules is raised when Suggest's values change meaning: kept suggestions of
// other rules are not shown again. 2: values fit the config field. 3: swap counts.
const Rules = 3

// Result is one environment's computation, kept in an insight.suggestion record.
type Result struct {
	EnvironmentID string             `json:"environmentId"`
	Rules         int                `json:"rules"` // the Rules it was computed with
	ComputedAt    int64              `json:"computedAt"`
	Suggestions   []Suggestion       `json:"suggestions"`
	Notes         []Note             `json:"notes"`
	Staged        map[string]*Staged `json:"staged,omitempty" doc:"Suggestion id → what was staged, kept while the suggestion lasts."`
	Error         string             `json:"error,omitempty"`
}

// Compute is Suggest for every service of an environment, with the staged
// marks of the previous result carried over (a staged change is never touched).
func Compute(p Params, env string, services []Service, usage map[string]*Usage, prev *Result) *Result {
	r := &Result{EnvironmentID: env, Rules: Rules, ComputedAt: p.Now.UnixMilli(), Suggestions: []Suggestion{}, Notes: []Note{}, Staged: map[string]*Staged{}}
	sort.Slice(services, func(i, j int) bool { return services[i].Name < services[j].Name })
	for _, s := range services {
		u := usage[s.ID]
		if u == nil {
			u = &Usage{}
		}
		sg, note := Suggest(p, env, s, *u)
		r.Suggestions = append(r.Suggestions, sg...)
		if note != nil {
			r.Notes = append(r.Notes, *note)
		}
	}
	if prev != nil {
		for i := range r.Suggestions {
			if st := prev.Staged[r.Suggestions[i].ID]; st != nil {
				r.Suggestions[i].Staged, r.Staged[r.Suggestions[i].ID] = st, st
			}
		}
	}
	return r
}
