package ql

import (
	"cmp"
	"context"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Rows are listed events.
type Rows struct {
	rows      []RowOut
	traces    []TraceOut
	spans     []SpanOut
	truncated bool
}

func strconvItoa(n int64) string { return strconv.FormatInt(n, 10) }

// leaf reads one source. next is the stage after it; when the store can
// answer it directly (a percentile of a histogram) the value says consumed.
func (rn *runner) leaf(ctx context.Context, l *leaf, next *Stage) (*value, error) {
	if l.src == nil {
		return rn.metric(ctx, l, next)
	}
	switch l.t.kind {
	case KindRows:
		return rn.rows(ctx, l)
	case "traces":
		return rn.traces(ctx, l)
	case "spans":
		return rn.spans(ctx, l)
	}
	if p, why := rn.preaggPlan(l); p != nil {
		return rn.preagg(ctx, l, p, why)
	}
	return rn.events(ctx, l, next)
}

// window is the rollup window rounded up to whole steps (k steps).
func (rn *runner) window(l *leaf) (int64, int) {
	step := rn.g.step
	w := l.overMs
	if w <= 0 || rn.req.Whole {
		return step, 1
	}
	k := int((w + step - 1) / step)
	if w < step || w%step != 0 {
		r := l.pl.Rollup
		rn.warns = append(rn.warns, diag("W_WINDOW_WIDENED", r.OverPos, r.End, "over "+fmtMs(w)+" was widened to "+fmtMs(int64(k)*step)+", whole steps of "+fmtMs(step), "Use a window that is a multiple of the step, or a shorter range."))
	}
	return int64(k) * step, max(k, 1)
}

// zeroFill makes a count 0 where nothing was counted, as RailQL does
// (docs.railway.com/observability/railql/errors-and-limits): in the missing
// steps of a series, and as the whole line of an ungrouped count without any
// event. Steps before the oldest data kept and after now stay empty.
func (rn *runner) zeroFill(l *leaf, v *value) {
	progress := l.ready != nil && l.src == nil
	if v.kind != KindCounter && !progress {
		return
	}
	kept := rn.o.MetricsRetention
	if l.src != nil {
		if p, _ := rn.preaggPlan(l); p == nil {
			kept = rn.o.LogsRetention
		}
	}
	if l.src != nil || progress {
		if len(v.s) == 0 && len(l.by) == 0 {
			v.s = []*series{newSeries(map[string]string{}, rn.g.n)}
		}
	}
	now := rn.o.now().UnixMilli()
	for _, s := range v.s {
		for i, x := range s.v {
			t := rn.g.t(i) - l.offsetMs
			if math.IsNaN(x) && t <= now && (kept <= 0 || t+rn.g.step > now-kept.Milliseconds()) {
				s.v[i] = 0
			}
		}
	}
}

func fmtMs(ms int64) string {
	switch {
	case ms%86_400_000 == 0:
		return itoa(ms/86_400_000) + "d"
	case ms%3_600_000 == 0:
		return itoa(ms/3_600_000) + "h"
	case ms%60_000 == 0:
		return itoa(ms/60_000) + "min"
	case ms%1000 == 0:
		return itoa(ms/1000) + "s"
	}
	return itoa(ms) + "ms"
}

// extractable maps a stage that reads one number out of a histogram to the store's rollup.
func extractable(st *Stage) (string, float64, bool) {
	if st == nil || len(st.By) > 0 || len(st.Without) > 0 {
		return "", 0, false
	}
	switch st.Name {
	case "quantile":
		return "quantile", st.Q, true
	case "avg", "min", "max", "sum":
		return st.Name, 0, true
	case "count":
		return "count", 0, true
	}
	return "", 0, false
}

// events rolls log records up through LogStats.
func (rn *runner) events(ctx context.Context, l *leaf, next *Stage) (*value, error) {
	rn.sawRaw = true
	w, k := rn.window(l)
	g := rn.g
	fn, q := l.fn, 0.0
	consumed := false
	if l.fn == KindHistogram && k == 1 {
		if f, qq, ok := extractable(next); ok {
			fn, q, consumed = f, qq, true
		}
	}
	rollups := []*telemetryv1.Rollup{{Function: fn, Field: l.field, Quantile: q, Alias: "v"}}
	if fn == "avg" && k > 1 {
		rollups = []*telemetryv1.Rollup{{Function: "sum", Field: l.field, Alias: "sum"}, {Function: "count", Alias: "n"}}
	}
	if fn == "count" && l.field != "" {
		rollups[0].Field = "" // count of a histogram: events
	}
	extra := w - g.step // earlier steps the first window needs
	start := g.start - extra - l.offsetMs
	end := g.t(g.n) - l.offsetMs
	filter := rn.filterOf(l)
	req := &telemetryv1.LogStatsRequest{Query: filter, StartMs: start, EndMs: end, StepMs: g.step, Rollups: rollups, By: l.byKild, MaxGroups: uint32(rn.o.MaxSeries)}
	began := time.Now()
	res, err := rn.b.LogStats(ctx, req)
	if err != nil {
		return nil, rn.storeErr(err, l)
	}
	rn.step(rn.what(l), "LogStats", res.Native, filter, len(res.Series), began)

	v := &value{kind: l.t.kind, unit: l.t.unit, labels: l.t.labels, windowMs: w, consumed: consumed}
	if consumed {
		v.kind = KindGauge
		if fn == "count" || fn == "sum" {
			v.kind = KindCounter
		}
	}
	n := g.n + k - 1 // steps fetched, the first k-1 only feed windows
	idx := func(t int64) int {
		if t < start {
			return -1
		}
		if i := int((t - start) / g.step); i < n {
			return i
		}
		return -1
	}
	relabel := func(lb map[string]string) map[string]string {
		out := make(map[string]string, len(lb))
		for i, kn := range l.byKild {
			out[l.by[i]] = lb[kn]
		}
		return out
	}
	if l.fn == KindHistogram && !consumed {
		bounds, pos := bucketsOf(res.Series)
		v.bounds = bounds
		hs := map[string]*hseries{}
		var order []string
		for _, sr := range res.Series {
			lb := relabel(sr.Labels)
			key := labelKey(lb, l.by)
			h := hs[key]
			if h == nil {
				h = &hseries{labels: lb, c: zeros(n, len(bounds))}
				hs[key] = h
				order = append(order, key)
			}
			b := pos[sr.Labels["__bucket"]]
			for _, p := range sr.Points {
				if i := idx(p.TimeMs); i >= 0 {
					h.c[i][b] += p.Value
				}
			}
		}
		for _, key := range order {
			h := hs[key]
			if k > 1 { // a window of k steps: add the k buckets before each point
				c := zeros(g.n, len(bounds))
				for i := range c {
					for j := i; j < i+k; j++ {
						for b := range c[i] {
							c[i][b] += h.c[j][b]
						}
					}
				}
				h.c = c
			}
			v.h = append(v.h, h)
		}
		// The summary row (count, avg, p50, p90, p99, max), exact from every event.
		v.stats = rn.exactStats(ctx, l, filter)
		return v, nil
	}
	byKey := map[string]map[string]*series{}
	var order []string
	for _, sr := range res.Series {
		lb := relabel(sr.Labels)
		key := labelKey(lb, l.by)
		if byKey[key] == nil {
			byKey[key] = map[string]*series{}
			order = append(order, key)
		}
		s := newSeries(lb, n)
		for _, p := range sr.Points {
			if i := idx(p.TimeMs); i >= 0 {
				s.v[i] = p.Value
			}
		}
		byKey[key][sr.Name] = s
	}
	for _, key := range order {
		parts := byKey[key]
		var s *series
		switch {
		case parts["v"] != nil:
			s = parts["v"]
			slideFn := l.fn
			if consumed {
				slideFn = fn
			}
			s.v = slide(s.v, k, slideFn)
		case parts["sum"] != nil:
			sum, cnt := parts["sum"], parts["n"]
			s = newSeries(sum.labels, g.n)
			ss, cs := slide(sum.v, k, "sum"), slide(cnt.v, k, "sum")
			for i := range s.v {
				if cs[i] > 0 {
					s.v[i] = ss[i] / cs[i]
				}
			}
		default:
			continue
		}
		v.s = append(v.s, s)
	}
	sortSeries(v.s)
	return v, nil
}

// exactStats asks the store for the whole range's summary of a histogram rollup.
func (rn *runner) exactStats(ctx context.Context, l *leaf, filter string) *Stats {
	g := rn.g
	rs := []*telemetryv1.Rollup{{Function: "count", Alias: "count"}, {Function: "avg", Field: l.field, Alias: "avg"}, {Function: "quantile", Field: l.field, Quantile: 0.5, Alias: "p50"},
		{Function: "quantile", Field: l.field, Quantile: 0.9, Alias: "p90"}, {Function: "quantile", Field: l.field, Quantile: 0.99, Alias: "p99"}, {Function: "max", Field: l.field, Alias: "max"}}
	began := time.Now()
	res, err := rn.b.LogStats(ctx, &telemetryv1.LogStatsRequest{Query: filter, StartMs: g.start - l.offsetMs, EndMs: g.t(g.n) - l.offsetMs, Rollups: rs})
	if err != nil {
		return nil // the buckets' estimate is used
	}
	rn.step("summary of "+rn.what(l), "LogStats", res.Native, filter, len(res.Series), began)
	st := &Stats{Exact: true}
	for _, sr := range res.Series {
		if len(sr.Points) == 0 {
			continue
		}
		x := sr.Points[0].Value
		switch sr.Name {
		case "count":
			st.Count = x
		case "avg":
			st.Avg = ptr(x)
		case "p50":
			st.P50 = ptr(x)
		case "p90":
			st.P90 = ptr(x)
		case "p99":
			st.P99 = ptr(x)
		case "max":
			st.Max = ptr(x)
		}
	}
	return st
}

// bucketsOf orders the vmrange buckets of a histogram answer.
func bucketsOf(ss []*telemetryv1.Series) ([]bucket, map[string]int) {
	seen := map[string]bucket{}
	for _, s := range ss {
		name := s.Labels["__bucket"]
		if _, ok := seen[name]; ok {
			continue
		}
		if lo, hi, ok := query.ParseVMRange(name); ok {
			seen[name] = bucket{lo, hi}
		} else if le, err := strconv.ParseFloat(name, 64); err == nil || name == "+Inf" {
			if name == "+Inf" {
				le = math.Inf(1)
			}
			seen[name] = bucket{hi: le}
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return seen[names[i]].hi < seen[names[j]].hi })
	out := make([]bucket, len(names))
	pos := make(map[string]int, len(names))
	for i, n := range names {
		out[i] = seen[n]
		pos[n] = i
	}
	// "le" buckets (pre-aggregated) only know their upper bound: the lower is the previous one's
	for i := range out {
		if out[i].lo == 0 && i > 0 && out[i-1].hi < out[i].hi {
			out[i].lo = out[i-1].hi
		}
	}
	return out, pos
}

func (rn *runner) what(l *leaf) string {
	s, e := l.pl.span()
	return strings.TrimSpace(rn.q[s:e])
}

// rows lists events newest first.
func (rn *runner) rows(ctx context.Context, l *leaf) (*value, error) {
	rn.sawRaw = true
	limit := rn.req.Rows
	if limit <= 0 || limit > rn.o.MaxRows && rn.o.MaxRows > 0 {
		limit = rn.o.MaxRows
	}
	if limit <= 0 {
		limit = 500
	}
	filter := rn.filterOf(l)
	began := time.Now()
	res, err := rn.b.SearchLogs(ctx, &telemetryv1.SearchLogsRequest{Query: filter, StartMs: rn.g.start, EndMs: rn.g.t(rn.g.n), Limit: uint32(limit + 1)})
	if err != nil {
		return nil, rn.storeErr(err, l)
	}
	rn.step(rn.what(l), "SearchLogs", "", filter, len(res.Records), began)
	out := &Rows{}
	recs := res.Records
	if len(recs) > limit {
		recs, out.truncated = recs[:limit], true
	}
	rev := map[string]string{} // Kild attribute → RailQL name
	for _, f := range l.src.Fields {
		if a, ok := strings.CutPrefix(f.Kild, "@"); ok && f.Alias == "" {
			rev[a] = f.Name
		}
	}
	for _, r := range recs {
		row := RowOut{TimeMs: r.TimeMs, Level: r.Level, Message: r.Body, TraceID: r.TraceId, Labels: r.Labels, Fields: map[string]string{}}
		for k, v := range r.Attributes {
			if strings.HasPrefix(k, "kild.") {
				continue
			}
			if n, ok := rev[k]; ok && !l.src.Custom {
				row.Fields[n] = v
			} else {
				row.Fields["@"+k] = v
			}
		}
		if l.src.Name == "http" {
			if st, err := strconv.Atoi(r.Attributes["status"]); err == nil {
				row.Fields["http_status_class"] = strconv.Itoa(st/100) + "xx"
			}
		}
		out.rows = append(out.rows, row)
	}
	return &value{kind: KindRows, rows: out}, nil
}

// traces lists traces through SearchTraces: service, status=error and duration>… map to its fields.
func (rn *runner) traces(ctx context.Context, l *leaf) (*value, error) {
	req := &telemetryv1.SearchTracesRequest{StartMs: rn.g.start, EndMs: rn.g.t(rn.g.n), Limit: uint32(max(rn.o.MaxRows, 1))}
	var rest []query.Term
	okOnly := false // status=ok or status!=error: the store has no such switch, so failed traces are dropped here
	for _, t := range l.filter {
		isErr := strings.EqualFold(t.Value, "error")
		neg := (t.Op == "!=") != t.Not
		switch {
		case !t.Attr && t.Key == "status" && (t.Op == "=" || t.Op == "!=") && isErr != neg:
			req.ErrorsOnly = true
		case !t.Attr && t.Key == "duration" && (t.Op == ">=" || t.Op == ">") && !t.Not:
			ms, _ := strconv.ParseFloat(t.Value, 64)
			req.MinDurationUs = int64(ms * 1000)
		case !t.Attr && t.Key == "status" && (t.Op == "=" || t.Op == "!="):
			okOnly = true
		default:
			rest = append(rest, t)
		}
	}
	req.Query = (&query.Filter{Terms: append(append([]query.Term{}, rn.o.Scope...), rest...)}).String()
	began := time.Now()
	res, err := rn.b.SearchTraces(ctx, req)
	if err != nil {
		return nil, rn.storeErr(err, l)
	}
	rn.step(rn.what(l), "SearchTraces", "", req.Query, len(res.Traces), began)
	out := &Rows{}
	for _, t := range res.Traces {
		run := t.Labels[query.LabelRun] != ""
		if okOnly && t.Error || req.ErrorsOnly && run && !t.Error { // a run has failed when it has, not when a step failed once
			continue
		}
		out.traces = append(out.traces, TraceOut{TraceID: t.TraceId, RootName: t.RootName, Service: t.Service, ResourceID: t.Labels["service"], StartMs: t.StartMs,
			DurationUs: t.DurationUs, Spans: int(t.Spans), Error: t.Error, Services: append([]string{}, t.Services...), Workflow: t.Labels[query.LabelWorkflow], Running: t.Labels[query.LabelPending] != ""})
	}
	return &value{kind: "traces", rows: out}, nil
}

// spans draws one trace: spans{trace_id=…}.
func (rn *runner) spans(ctx context.Context, l *leaf) (*value, error) {
	id := query.LabelValue(l.filter, "trace_id")
	if id == "" {
		s, e := l.pl.span()
		return nil, errf("E_NOT_SUPPORTED", s, e, "Name the trace: spans{trace_id=4bf92f3577b34da6a3ce929d0e0e4736}, or list traces with traces{…}.", "Kild lists spans of one trace at a time")
	}
	began := time.Now()
	res, err := rn.b.GetTrace(ctx, &telemetryv1.GetTraceRequest{TraceId: strings.ToLower(id)})
	if err != nil {
		return nil, rn.storeErr(err, l)
	}
	rn.step(rn.what(l), "GetTrace", "", "trace_id="+id, len(res.Spans), began)
	out := &Rows{}
	// Without another project's or environment's spans of the same trace, before one with the same id can stand in for one of these.
	for _, sp := range query.Merge(slices.DeleteFunc(slices.Clone(res.Spans), func(sp *telemetryv1.Span) bool { return !query.MatchLabels(rn.o.Scope, sp.Labels) })) {
		out.spans = append(out.spans, SpanOut{TraceID: sp.TraceId, SpanID: sp.SpanId, ParentSpanID: sp.ParentSpanId, Name: sp.Name, Service: sp.Service,
			StartUs: query.StartUs(sp), DurationUs: sp.DurationUs, Error: sp.Error, Running: query.Pending(sp)})
	}
	return &value{kind: "spans", rows: out}, nil
}

// metric reads a metric with its rollup pushed into the store.
func (rn *runner) metric(ctx context.Context, l *leaf, next *Stage) (*value, error) {
	rn.sawMet = true
	g := rn.g
	w, _ := rn.window(l)
	read := w
	if l.ready != nil {
		every := max(rn.o.CountEvery.Milliseconds(), 1000)
		switch l.overTime {
		case "last": // nothing is written while there is none, and an older number is not the last one
			read = 2 * every
		case "max":
			read = max(w, 2*every)
		default:
			read = max(w, every)
		}
	}
	sel := []query.Term{{Value: l.metric.stored}}
	if l.metric.scope == "" {
		sel = append(sel, rn.o.Scope...)
	} else { // the instance's own metrics have no project, unlike what an app may send by the same name (admins only for scopeAdmin, checked when compiling)
		sel = append(sel, query.Term{Key: "project", Op: "!=*"})
	}
	sel = append(sel, l.filter...)
	filter := (&query.Filter{Terms: sel}).String()
	// The store's point at T covers (T-w, T]; ours at t covers [t, t+step): ask one step later and shift back.
	req := &telemetryv1.QueryMetricsRequest{Query: filter, StartMs: g.start + g.step - l.offsetMs, EndMs: g.t(g.n) - l.offsetMs, StepMs: g.step, OverTime: l.overTime, WindowMs: read}
	// Grouping runs in the store, so services × replicas never meet the series limit:
	// rollup … by labels (levels and counts add up across replicas; limits take the largest),
	// or a first stage | sum/avg/min/max [by labels].
	consumed := false
	switch {
	case len(l.by) > 0 || l.ready != nil:
		req.Aggregate, req.By = map[string]string{KindCounter: "sum", KindUpDown: "sum", KindGauge: "max"}[l.t.kind], l.by
	case next != nil && len(next.Without) == 0 && (next.Name == "sum" || next.Name == "avg" || next.Name == "min" || next.Name == "max"):
		req.Aggregate, consumed = next.Name, true
		for _, b := range next.By {
			req.By = append(req.By, b.String())
		}
	}
	began := time.Now()
	res, err := rn.b.QueryMetrics(ctx, req)
	if err != nil {
		return nil, rn.storeErr(err, l)
	}
	rn.step(rn.what(l), "QueryMetrics", res.Native, filter, len(res.Series), began)
	if max := rn.o.MaxSeries; max > 0 && len(res.Series) > max {
		s, e := l.pl.span()
		return nil, errf("E_SERIES_LIMIT", s, e, "Narrow the filter (service=…), or combine them: | sum by service.", "%s has %d series; the limit is %d (telemetry.query.max_series)", cmp.Or(l.pl.Metric, l.pl.Source), len(res.Series), max)
	}
	v := &value{kind: l.t.kind, unit: l.t.unit, windowMs: w, consumed: consumed}
	for _, sr := range res.Series {
		lb := map[string]string{}
		for k, x := range sr.Labels {
			if !scoped(rn.o.Scope, k) {
				lb[k] = x
			}
		}
		s := newSeries(lb, g.n)
		for _, p := range sr.Points {
			if i := g.index(p.TimeMs - g.step + l.offsetMs); i >= 0 {
				x := p.Value
				if l.metric.perSecond {
					x *= float64(w) / 1000 // a per-second level as a count per window
				}
				if l.metric.overWindow {
					x /= float64(read) / 1000
				}
				s.v[i] = x
			}
		}
		if l.ready != nil && lb[LevelStep] == OtherSteps {
			rn.warns = append(rn.warns, diag(stepsTogether, l.pl.Pos, l.pl.End, "a workflow has more step names than are counted one by one; the rest are the line "+OtherSteps, "Give steps a fixed name in the code and put what differs into their data, or raise workflows.metrics.max_steps."))
		}
		v.s = append(v.s, s)
	}
	sortSeries(v.s)
	return v, nil
}

// scoped reports whether a label is fixed by the scope (project, environment).
func scoped(scope []query.Term, key string) bool {
	if key == "project" {
		return true
	}
	for _, t := range scope {
		if t.Key == key && t.Op == "=" {
			return true
		}
	}
	return false
}
