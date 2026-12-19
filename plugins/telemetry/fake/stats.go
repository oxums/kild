package fake

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// statValue reads a LogStats field from a record: "@x" an attribute, else a label (or the level).
func statValue(r *telemetryv1.LogRecord, field string) string {
	if a, ok := strings.CutPrefix(field, "@"); ok {
		return r.Attributes[a]
	}
	if field == "level" {
		return r.Level
	}
	return r.Labels[field]
}

type statAcc struct {
	n, sum, min, max float64
	nums             []float64
	distinct         map[string]bool
	firstT, lastT    int64
	first, last      float64
	hist             map[string]float64
}

// LogStats computes the rollups in memory, the same way o/victoria's LogsQL stats pipe does.
func (s *store) LogStats(_ context.Context, req *connect.Request[telemetryv1.LogStatsRequest]) (*connect.Response[telemetryv1.LogStatsResponse], error) {
	m := req.Msg
	f, err := parseFilter(m.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	if len(m.Rollups) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("give at least one rollup, like count"))
	}
	for _, r := range m.Rollups {
		switch r.Function {
		case "count", "sum", "avg", "min", "max", "quantile", "count_distinct", "first", "last", "histogram":
		default:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("rollup %q: use count, sum, avg, min, max, quantile, count_distinct, first, last or histogram", r.Function))
		}
		if r.Function != "count" && r.Field == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("rollup %s needs a field", r.Function))
		}
	}
	start, end, step := m.StartMs, m.EndMs, m.StepMs
	if end == 0 {
		end = time.Now().UnixMilli() + 1
	}
	if end <= start {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("end must be after start"))
	}
	whole := step <= 0
	if whole {
		step = end - start
	}
	if n := (end - start) / step; n > int64(s.cfg.Get().MaxPointsPerSeries) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d buckets; raise step so there are at most %d (setting maxPointsPerSeries)", n, s.cfg.Get().MaxPointsPerSeries))
	}
	type key struct {
		group string
		t     int64
	}
	accs := map[key][]*statAcc{}
	groupLabels := map[string]map[string]string{}
	s.mu.Lock()
	for _, r := range s.logs {
		if r.TimeMs < start || r.TimeMs >= end || !f.MatchLog(r) {
			continue
		}
		lb := map[string]string{}
		gk := ""
		for _, b := range m.By {
			v := statValue(r, b)
			lb[b] = v
			gk += v + "\x00"
		}
		if groupLabels[gk] == nil {
			groupLabels[gk] = lb
			if m.MaxGroups > 0 && uint32(len(groupLabels)) > m.MaxGroups {
				s.mu.Unlock()
				return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("more than %d groups", m.MaxGroups))
			}
		}
		k := key{gk, start + (r.TimeMs-start)/step*step}
		as := accs[k]
		if as == nil {
			as = make([]*statAcc, len(m.Rollups))
			for i := range as {
				as[i] = &statAcc{min: math.Inf(1), max: math.Inf(-1), distinct: map[string]bool{}, hist: map[string]float64{}, firstT: math.MaxInt64, lastT: math.MinInt64}
			}
			accs[k] = as
		}
		for i, ro := range m.Rollups {
			a := as[i]
			if ro.Function == "count" {
				a.n++
				continue
			}
			raw := statValue(r, ro.Field)
			if ro.Function == "count_distinct" {
				if raw != "" {
					a.distinct[raw] = true
				}
				continue
			}
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				continue // not a number: skipped, like VictoriaLogs
			}
			a.n++
			a.sum += v
			a.min, a.max = min(a.min, v), max(a.max, v)
			a.nums = append(a.nums, v)
			a.hist[query.VMRange(v)]++
			if r.TimeMs < a.firstT {
				a.firstT, a.first = r.TimeMs, v
			}
			if r.TimeMs >= a.lastT {
				a.lastT, a.last = r.TimeMs, v
			}
		}
	}
	s.mu.Unlock()

	native := "fake: " + f.String()
	out := &telemetryv1.LogStatsResponse{Native: native}
	series := map[string]*telemetryv1.Series{}
	add := func(name, gk string, lb map[string]string, bucket string, t int64, v float64) {
		sk := name + "\x01" + gk + "\x01" + bucket
		sr := series[sk]
		if sr == nil {
			l := map[string]string{}
			for k, x := range lb {
				l[k] = x
			}
			if bucket != "" {
				l["__bucket"] = bucket
			}
			sr = &telemetryv1.Series{Name: name, Labels: l}
			series[sk] = sr
		}
		sr.Points = append(sr.Points, &telemetryv1.Point{TimeMs: t, Value: v})
	}
	for k, as := range accs {
		for i, ro := range m.Rollups {
			a := as[i]
			lb := groupLabels[k.group]
			switch ro.Function {
			case "count":
				add(ro.Alias, k.group, lb, "", k.t, a.n)
			case "count_distinct":
				add(ro.Alias, k.group, lb, "", k.t, float64(len(a.distinct)))
			case "histogram":
				for b, n := range a.hist {
					add(ro.Alias, k.group, lb, b, k.t, n)
				}
			default:
				if a.n == 0 {
					continue
				}
				var v float64
				switch ro.Function {
				case "sum":
					v = a.sum
				case "avg":
					v = a.sum / a.n
				case "min":
					v = a.min
				case "max":
					v = a.max
				case "first":
					v = a.first
				case "last":
					v = a.last
				case "quantile":
					sort.Float64s(a.nums)
					i := int(math.Ceil(ro.Quantile*float64(len(a.nums)))) - 1 // nearest rank
					v = a.nums[max(0, min(len(a.nums)-1, i))]
				}
				add(ro.Alias, k.group, lb, "", k.t, v)
			}
		}
	}
	keys := make([]string, 0, len(series))
	for k := range series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sr := series[k]
		sort.Slice(sr.Points, func(i, j int) bool { return sr.Points[i].TimeMs < sr.Points[j].TimeMs })
		out.Series = append(out.Series, sr)
	}
	return connect.NewResponse(out), nil
}

// rollupMetrics applies a QueryMetrics request's over_time and aggregate to raw samples.
func rollupMetrics(raw []*telemetryv1.MetricPoint, m *telemetryv1.QueryMetricsRequest, start, end, step int64) ([]*telemetryv1.Series, error) {
	w := m.WindowMs
	if w <= 0 {
		w = step
	}
	bySeries := map[string][]*telemetryv1.MetricPoint{}
	labels := map[string]map[string]string{}
	for _, p := range raw {
		k := labelKey(p.Labels)
		bySeries[k] = append(bySeries[k], p)
		labels[k] = p.Labels
	}
	keys := make([]string, 0, len(bySeries))
	for k := range bySeries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []*telemetryv1.Series
	for _, k := range keys {
		pts := bySeries[k]
		sort.Slice(pts, func(i, j int) bool { return pts[i].TimeMs < pts[j].TimeMs })
		sr := &telemetryv1.Series{Name: pts[0].Name, Labels: labels[k]}
		for t := start; t <= end; t += step {
			var vals []float64
			for _, p := range pts {
				if p.TimeMs > t-w && p.TimeMs <= t {
					vals = append(vals, p.Value)
				}
			}
			if len(vals) == 0 {
				continue
			}
			v, err := reduceAll(m.OverTime, vals)
			if err != nil {
				return nil, err
			}
			sr.Points = append(sr.Points, &telemetryv1.Point{TimeMs: t, Value: v})
		}
		if len(sr.Points) > 0 {
			out = append(out, sr)
		}
	}
	if m.Aggregate == "" {
		return out, nil
	}
	groups := map[string]*telemetryv1.Series{}
	vals := map[string]map[int64][]float64{}
	var order []string
	for _, sr := range out {
		lb := map[string]string{}
		for _, b := range m.By {
			if v, ok := sr.Labels[b]; ok {
				lb[b] = v
			}
		}
		gk := labelKey(lb)
		if groups[gk] == nil {
			groups[gk], vals[gk] = &telemetryv1.Series{Name: sr.Name, Labels: lb}, map[int64][]float64{}
			order = append(order, gk)
		}
		for _, p := range sr.Points {
			vals[gk][p.TimeMs] = append(vals[gk][p.TimeMs], p.Value)
		}
	}
	var agg []*telemetryv1.Series
	for _, gk := range order {
		g := groups[gk]
		for t, vs := range vals[gk] {
			v, err := reduceAll(m.Aggregate, vs)
			if err != nil {
				return nil, err
			}
			g.Points = append(g.Points, &telemetryv1.Point{TimeMs: t, Value: v})
		}
		sort.Slice(g.Points, func(i, j int) bool { return g.Points[i].TimeMs < g.Points[j].TimeMs })
		agg = append(agg, g)
	}
	return agg, nil
}

func reduceAll(fn string, vs []float64) (float64, error) {
	switch fn {
	case "", "last":
		return vs[len(vs)-1], nil
	case "count":
		return float64(len(vs)), nil
	case "sum", "avg":
		t := 0.0
		for _, v := range vs {
			t += v
		}
		if fn == "avg" {
			t /= float64(len(vs))
		}
		return t, nil
	case "min":
		m := vs[0]
		for _, v := range vs {
			m = min(m, v)
		}
		return m, nil
	case "max":
		m := vs[0]
		for _, v := range vs {
			m = max(m, v)
		}
		return m, nil
	case "increase": // a cumulative counter's growth; a drop is a restart from zero
		t := 0.0
		for i := 1; i < len(vs); i++ {
			if d := vs[i] - vs[i-1]; d >= 0 {
				t += d
			} else {
				t += vs[i]
			}
		}
		return t, nil
	}
	return 0, fmt.Errorf("%q: use sum, avg, min, max, last, count or increase", fn)
}
