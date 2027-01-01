// Package ql is kQL, Kild's query language: a superset of RailQL
// (docs.railway.com/observability/railql) for the sources Kild has
// (docs/09-observability.md "Queries", D155, D392). One query may hold several
// graphs (graphs.go splits, checks and runs them). Run checks a query, lowers each source to the telemetry store contract
// (kild.telemetry.v1: LogStats, QueryMetrics, SearchLogs, SearchTraces,
// GetTrace with Kild filters) and runs the stages here. Errors and warnings
// are Diagnostics: what, why, how to fix, and one-click fixed queries.
package ql

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Backend is the telemetry store.
type Backend interface {
	LogStats(ctx context.Context, r *telemetryv1.LogStatsRequest) (*telemetryv1.LogStatsResponse, error)
	QueryMetrics(ctx context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error)
	SearchLogs(ctx context.Context, r *telemetryv1.SearchLogsRequest) (*telemetryv1.SearchLogsResponse, error)
	SearchTraces(ctx context.Context, r *telemetryv1.SearchTracesRequest) (*telemetryv1.SearchTracesResponse, error)
	GetTrace(ctx context.Context, r *telemetryv1.GetTraceRequest) (*telemetryv1.GetTraceResponse, error)
}

// Options are the limits and context of one caller.
type Options struct {
	Scope []query.Term // project and environment (and service) terms added to every store filter
	// Resolve maps a service name or wildcard to ids (and lists every name, for suggestions). Nil keeps values.
	Resolve func(value string, fold bool) (ids, all []string)
	// Names maps ids to names for warnings; may be nil.
	MaxSeries, MaxRows, MaxSources, MaxLength int
	MaxGraphs, Parallel                       int           // graphs in one query; store reads at the same time (0: one)
	Points                                    int           // points per series to aim for
	MinStep, MetricsMinStep                   time.Duration // shortest steps
	LogsRetention, MetricsRetention           time.Duration // 0: unknown
	Preaggregated                             bool          // request metrics are being written
	PreaggAfter                               time.Duration // ranges longer than this read request metrics
	CountEvery                                time.Duration // how often what is in progress is written (workflows.metrics.interval)
	Now                                       func() time.Time
	Admin                                     bool // an instance admin: may read the instance's own metrics (host_*, build_cache_bytes)
}

// Request is one run.
type Request struct {
	Query      string
	Start, End time.Time
	Step       time.Duration // 0: chosen from the range
	Whole      bool          // one point for the whole range (Number and Histogram views)
	Source     string        // auto (default), raw or preaggregated: where http rollups read from
	Rows       int           // rows to list; 0: MaxRows
}

func (o *Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// niceSteps are the steps a range rounds to, as RailQL's.
var niceSteps = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 4 * time.Hour, 6 * time.Hour, 8 * time.Hour, 12 * time.Hour, 24 * time.Hour}

// ChooseStep picks a round step giving about points points over the range.
func ChooseStep(rng time.Duration, points int, minStep time.Duration) time.Duration {
	if points <= 0 {
		points = 300
	}
	raw := rng / time.Duration(points)
	for _, s := range niceSteps {
		if s >= raw && s >= minStep {
			return s
		}
	}
	d := 24 * time.Hour
	return max(d*((raw+d-1)/d), minStep)
}

type runner struct {
	o      *Options
	b      Backend
	req    Request
	g      grid
	q      string
	plan   Plan
	warns  []Diagnostic
	sawRaw bool
	sawPre bool
	sawMet bool
}

// frame is the time of an answer: one grid for every graph of a query.
type frame struct {
	start, end  time.Time
	g           grid
	pos, endPos int // the text an error is about
}

// newFrame picks the range and the step; metrics says some part reads metrics.
func newFrame(o *Options, r *Request, metrics bool) frame {
	end := r.End
	if end.IsZero() {
		end = o.now()
	}
	start := r.Start
	if start.IsZero() || !start.Before(end) {
		start = end.Add(-time.Hour)
	}
	minStep := o.MinStep
	if metrics && o.MetricsMinStep > minStep {
		minStep = o.MetricsMinStep
	}
	if minStep <= 0 {
		minStep = 30 * time.Second
	}
	step := r.Step
	if step <= 0 {
		step = ChooseStep(end.Sub(start), o.Points, minStep)
	}
	step = max(step, time.Second)
	s := start.UnixMilli()
	if r.Whole {
		return frame{start: start, end: end, g: grid{start: s, step: end.UnixMilli() - s, n: 1}, endPos: len(r.Query)}
	}
	st := step.Milliseconds()
	s = s / st * st
	return frame{start: start, end: end, g: grid{start: s, step: st, n: int((end.UnixMilli() - s + st - 1) / st)}, endPos: len(r.Query)}
}

// runOne runs one checked expression over f. back is how much earlier every
// leaf already reads (compare), 0 otherwise.
func runOne(ctx context.Context, b Backend, o *Options, r Request, f frame, cn cnode, back int64, warns []Diagnostic) (*Result, error) {
	began := time.Now()
	start, end := f.start, f.end
	rn := &runner{o: o, b: b, req: r, q: r.Query, g: f.g, warns: warns}
	// retention: clamp the start to the oldest data, or refuse a range wholly before it
	if ret := o.LogsRetention; ret > 0 && rn.readsLogs(cn) {
		oldest := o.now().Add(-ret).UnixMilli() + back
		if end.UnixMilli() <= oldest {
			return nil, errf("E_RANGE_BEFORE_RETENTION", f.pos, f.endPos, "Pick a more recent range, or keep logs longer (o/victoria: logsRetentionDays).", "the range ends before the oldest log kept (%s ago)", fmtDur(ret))
		}
		if rn.g.start < oldest && !r.Whole && back > 0 {
			rn.warns = append(rn.warns, diag("W_RANGE_CLAMPED", 0, 0, "the line from "+fmtMs(back)+" earlier starts before the oldest log kept ("+fmtDur(ret)+" ago), so its first points are missing", "Keep logs longer in the store's settings, or compare with a time nearer to now."))
		} else if rn.g.start < oldest && !r.Whole {
			rn.warns = append(rn.warns, diag("W_RANGE_CLAMPED", 0, 0, "the range starts before the oldest log kept ("+fmtDur(ret)+" ago); earlier points are empty", "Keep logs longer in the store's settings, or pick a shorter range."))
		}
	}
	if ret := o.MetricsRetention; ret > 0 && back > 0 && !rn.readsLogs(cn) && end.UnixMilli() <= o.now().Add(-ret).UnixMilli()+back {
		return nil, errf("E_RANGE_BEFORE_RETENTION", f.pos, f.endPos, "Compare with a time nearer to now.", "the range ends before the oldest metric kept (%s ago)", fmtDur(ret))
	}
	v, err := rn.eval(ctx, cn)
	if err != nil {
		return nil, err
	}
	res := rn.result(v, cn.typ())
	res.StartMs, res.EndMs = start.UnixMilli(), end.UnixMilli()
	if !r.Whole && o.now().Sub(end) < time.Duration(rn.g.step)*time.Millisecond {
		res.IncompleteFromMs = o.now().UnixMilli() / rn.g.step * rn.g.step
	}
	res.Plan.TookMs = time.Since(began).Milliseconds()
	return res, nil
}

func fmtDur(d time.Duration) string {
	switch {
	case d >= 24*time.Hour && d%(24*time.Hour) == 0:
		return itoa(int64(d/(24*time.Hour))) + "d"
	case d >= time.Hour:
		return itoa(int64(d/time.Hour)) + "h"
	}
	return d.String()
}

func itoa(n int64) string { return strconvItoa(n) }

func walk(n cnode, f func(*leaf)) {
	switch n := n.(type) {
	case *leaf:
		f(n)
	case *stagedNode:
		walk(n.x, f)
	case *binNode:
		walk(n.l, f)
		walk(n.r, f)
	}
}

func hasMetric(n cnode) (yes bool) {
	walk(n, func(l *leaf) { yes = yes || l.src == nil })
	return
}

// readsLogs says whether some leaf reads log records (not request metrics).
func (rn *runner) readsLogs(n cnode) (yes bool) {
	walk(n, func(l *leaf) {
		if l.src != nil && l.src.rowsOnly == "" {
			p, _ := rn.preaggPlan(l)
			yes = yes || p == nil
		}
	})
	return
}

func (rn *runner) eval(ctx context.Context, n cnode) (*value, error) {
	switch n := n.(type) {
	case *numNode:
		x := n.v
		return &value{kind: "number", unit: n.t.unit, scalar: &x}, nil
	case *leaf:
		v, err := rn.leaf(ctx, n, nil)
		if err == nil {
			rn.zeroFill(n, v)
		}
		return v, err
	case *stagedNode:
		var v *value
		var err error
		stages, types := n.stages, n.types
		// count_series counts the series that have something at each step, so its counts keep their gaps
		fill := !slices.ContainsFunc(stages, func(st *Stage) bool { return st.Name == "count_series" })
		if l, ok := n.x.(*leaf); ok && len(stages) > 0 {
			// rollup histogram(F) | p95 reads the percentile from every event (exact) when it can
			v, err = rn.leaf(ctx, l, stages[0])
			if err == nil && fill {
				rn.zeroFill(l, v)
			}
			if err == nil && v.consumed {
				v.consumed = false
				stages, types = stages[1:], types[1:]
			}
		} else {
			v, err = rn.eval(ctx, n.x)
		}
		if err != nil {
			return nil, err
		}
		for i, st := range stages {
			out := n.t
			if i+1 < len(types) {
				out = types[i+1]
			}
			applyStage(v, st, out, rn.g)
			if fill && types[i].kind == KindHistogram && out.kind == KindCounter { // the events of a histogram, whose one leaf is below
				walk(n, func(l *leaf) { rn.zeroFill(l, v) })
			}
		}
		return v, nil
	case *binNode:
		l, err := rn.eval(ctx, n.l)
		if err != nil {
			return nil, err
		}
		r, err := rn.eval(ctx, n.r)
		if err != nil {
			return nil, err
		}
		return rn.binary(n, l, r)
	}
	return nil, errors.New("unknown node")
}

// binary pairs series by labels (one side's labels a subset of the other's) and applies op.
func (rn *runner) binary(n *binNode, l, r *value) (*value, error) {
	out := &value{kind: n.t.kind, unit: n.t.unit, labels: n.t.labels}
	conv := 1.0 // right side in the left side's unit; what is added to a plain number, or it to, has its own already
	if (n.op == '/' || n.op != '*' && !l.plain() && !r.plain()) && sameDim(l.unit, r.unit) && r.unit.F != 0 {
		conv = r.unit.F / l.unit.F
	}
	if l.scalar != nil && r.scalar != nil {
		x := arith(n.op, *l.scalar, *r.scalar*conv)
		out.scalar = &x
		return out, nil
	}
	if l.scalar != nil || r.scalar != nil {
		ss, k, left := r.s, *orZero(l.scalar), true
		if r.scalar != nil {
			ss, k, left = l.s, *r.scalar, false
		}
		for _, s := range ss {
			o := newSeries(s.labels, rn.g.n)
			for i, x := range s.v {
				if left {
					o.v[i] = arith(n.op, k, x*conv)
				} else {
					o.v[i] = arith(n.op, x, k*conv)
				}
			}
			out.s = append(out.s, o)
		}
		return out, nil
	}
	big, small, swapped := l.s, r.s, false
	if len(keysOf(r.s)) > len(keysOf(l.s)) {
		big, small, swapped = r.s, l.s, true
	}
	skeys := keysOf(small)
	if !subset(skeys, keysOf(big)) {
		s, e := n.pos, n.end
		return nil, errf("E_LABELS_INCOMPATIBLE", s, e, "Group both sides by the same labels.", "the sides cannot be paired: one has %s, the other %s", orNoneList(keysOf(l.s)), orNoneList(keysOf(r.s)))
	}
	index := map[string]*series{}
	for _, s := range small {
		index[labelKey(s.labels, skeys)] = s
	}
	for _, b := range big {
		m := index[labelKey(b.labels, skeys)]
		if m == nil {
			continue // unmatched series are dropped
		}
		o := newSeries(b.labels, rn.g.n)
		for i := range o.v {
			a, c := b.v[i], m.v[i]
			if swapped {
				a, c = c, a
			}
			o.v[i] = arith(n.op, a, c*conv)
		}
		out.s = append(out.s, o)
	}
	return out, nil
}

func orZero(p *float64) *float64 {
	if p == nil {
		z := 0.0
		return &z
	}
	return p
}

func keysOf(ss []*series) []string {
	seen := map[string]bool{}
	for _, s := range ss {
		for k := range s.labels {
			seen[k] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// storeErr turns a store failure into a diagnostic where one fits.
func (rn *runner) storeErr(err error, l *leaf) error {
	s, e := l.pl.Pos, l.pl.End
	switch connect.CodeOf(err) {
	case connect.CodeResourceExhausted:
		d := diag("E_SERIES_LIMIT", s, e, "the grouping makes more than "+itoa(int64(rn.o.MaxSeries))+" series", "Group by fewer labels ("+strings.Join(l.by, ", ")+"), narrow the filter or the range, or raise telemetry.query.max_series.")
		if r := l.pl.Rollup; r != nil && len(r.By) > 0 {
			last := r.By[len(r.By)-1]
			from := r.ByPos - 2
			if len(r.By) > 1 {
				from = strings.LastIndexByte(rn.q[:last.Pos], ',')
			}
			d.Fixes = []Fix{{"Drop by " + last.String(), replace(rn.q, from, last.End, "")}}
		}
		return &Error{Diags: []Diagnostic{d}}
	case connect.CodeDeadlineExceeded:
		return errf("E_QUERY_TIMEOUT", s, e, "Narrow the range or the filter, or raise telemetry.query.timeout.", "the store did not answer in time")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errf("E_QUERY_TIMEOUT", s, e, "Narrow the range or the filter, or raise telemetry.query.timeout.", "the store did not answer in time")
	}
	return err
}

func (rn *runner) step(what, call, native, filter string, n int, began time.Time) {
	rn.plan.Steps = append(rn.plan.Steps, PlanStep{What: what, Call: call, Native: native, Filter: filter, StepMs: rn.g.step, Series: n, TookMs: time.Since(began).Milliseconds()})
}

// filterOf is a leaf's store filter: scope, source and the query's own terms.
func (rn *runner) filterOf(l *leaf) string {
	var ts []query.Term
	ts = append(ts, rn.o.Scope...)
	if l.src != nil {
		ts = append(ts, l.src.base...)
	}
	ts = append(ts, l.filter...)
	return (&query.Filter{Terms: ts}).String()
}

// result shapes the final value for the API.
func (rn *runner) result(v *value, t typ) *Result {
	res := &Result{Kind: t.kind, Unit: v.unit.String(), StepMs: rn.g.step, Warnings: rn.warns, Plan: rn.plan, Labels: v.labels, Series: []SeriesOut{}}
	if res.Warnings == nil {
		res.Warnings = []Diagnostic{}
	}
	if res.Labels == nil {
		res.Labels = keysOf(v.s)
	}
	switch {
	case rn.sawPre && (rn.sawRaw || rn.sawMet):
		res.Plan.Source = "mixed"
	case rn.sawPre:
		res.Plan.Source = "preaggregated"
	case rn.sawRaw:
		res.Plan.Source = "raw"
	case rn.sawMet:
		res.Plan.Source = "metrics"
	default:
		res.Plan.Source = "none"
	}
	if v.rows != nil {
		res.Rows, res.Traces, res.Spans, res.Truncated = v.rows.rows, v.rows.traces, v.rows.spans, v.rows.truncated
		return res
	}
	if v.scalar != nil {
		res.Kind = KindGauge
		if x := *v.scalar; !math.IsNaN(x) && !math.IsInf(x, 0) { // 1/0 is no number, and JSON has none for it
			res.Series = append(res.Series, SeriesOut{Labels: map[string]string{}, Points: [][2]float64{{float64(rn.g.start), x}}})
		}
		return res
	}
	for _, s := range v.s {
		so := SeriesOut{Labels: s.labels, Points: [][2]float64{}}
		for i, x := range s.v {
			if !math.IsNaN(x) && !math.IsInf(x, 0) {
				so.Points = append(so.Points, [2]float64{float64(rn.g.t(i)), x})
			}
		}
		res.Series = append(res.Series, so)
	}
	if len(v.h) > 0 || t.kind == KindHistogram {
		res.Kind = KindHistogram
		for _, b := range v.bounds {
			hi := b.hi
			if math.IsInf(hi, 1) {
				hi = 0
			}
			res.Buckets = append(res.Buckets, BucketOut{Lo: b.lo, Hi: hi})
		}
		merged := make([]float64, len(v.bounds))
		for _, h := range v.h {
			ho := HeatOut{Labels: h.labels}
			for i, row := range h.c {
				sum := 0.0
				for b, x := range row {
					sum += x
					merged[b] += x
				}
				if sum > 0 {
					ho.Times = append(ho.Times, rn.g.t(i))
					ho.Counts = append(ho.Counts, row)
				}
			}
			res.Heat = append(res.Heat, ho)
		}
		if v.stats != nil {
			res.Stats = v.stats
		} else {
			res.Stats = statsOf(merged, v.bounds)
		}
	}
	return res
}

func ptr(x float64) *float64 {
	if math.IsNaN(x) {
		return nil
	}
	return &x
}

// statsOf estimates the summary from merged buckets.
func statsOf(c []float64, bounds []bucket) *Stats {
	st := &Stats{Count: histStat(c, bounds, "count")}
	if st.Count == 0 {
		return st
	}
	st.Avg, st.Max = ptr(histStat(c, bounds, "avg")), ptr(histStat(c, bounds, "max"))
	st.P50, st.P90, st.P99 = ptr(quantileOf(c, bounds, 0.5)), ptr(quantileOf(c, bounds, 0.9)), ptr(quantileOf(c, bounds, 0.99))
	return st
}
