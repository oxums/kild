package victoria

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// statsField is the VictoriaLogs field of a LogStats field or group name.
func statsField(name string) string {
	if a, ok := strings.CutPrefix(name, "@"); ok {
		return strconv.Quote(attrPrefix + a)
	}
	return strconv.Quote(name)
}

// statsPipe is the LogsQL stats pipe of a LogStats request (docs.victoriametrics.com/victorialogs/logsql/#stats-pipe).
func statsPipe(m *telemetryv1.LogStatsRequest, start int64) (string, error) {
	if len(m.Rollups) == 0 {
		return "", errors.New("give at least one rollup, like count")
	}
	var by []string
	if m.StepMs > 0 {
		// Buckets start at start, not at the epoch: offset by start mod step.
		by = append(by, fmt.Sprintf("_time:%dms offset %dms", m.StepMs, ((start%m.StepMs)+m.StepMs)%m.StepMs))
	}
	for _, b := range m.By {
		by = append(by, statsField(b))
	}
	var fns []string
	for i, r := range m.Rollups {
		f := statsField(r.Field)
		var fn string
		switch r.Function {
		case "count":
			fn = "count()"
		case "sum", "avg", "min", "max", "histogram":
			fn = r.Function + "(" + f + ")"
		case "count_distinct":
			fn = "count_uniq(" + f + ")"
		case "quantile":
			if r.Quantile < 0 || r.Quantile > 1 {
				return "", fmt.Errorf("quantile %g: give a number from 0 to 1", r.Quantile)
			}
			fn = "quantile(" + strconv.FormatFloat(r.Quantile, 'g', -1, 64) + ", " + f + ")"
		case "first":
			fn = "row_min(_time, " + f + ")"
		case "last":
			fn = "row_max(_time, " + f + ")"
		default:
			return "", fmt.Errorf("rollup %q: use count, sum, avg, min, max, quantile, count_distinct, first, last or histogram", r.Function)
		}
		if r.Function != "count" && r.Field == "" {
			return "", fmt.Errorf("rollup %s needs a field", r.Function)
		}
		fns = append(fns, fn+" as "+strconv.Quote("r"+strconv.Itoa(i)))
	}
	pipe := " | stats "
	if len(by) > 0 {
		pipe += "by (" + strings.Join(by, ", ") + ") "
	}
	return pipe + strings.Join(fns, ", "), nil
}

func (s *store) LogStats(ctx context.Context, req *connect.Request[telemetryv1.LogStatsRequest]) (*connect.Response[telemetryv1.LogStatsResponse], error) {
	m := req.Msg
	f, err := query.Parse(m.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	start, end, step := m.StartMs, m.EndMs, m.StepMs
	if end == 0 {
		end = time.Now().Add(time.Second).UnixMilli()
	}
	if end <= start {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("end must be after start"))
	}
	if step > 0 && (end-start)/step > int64(s.cfg.Get().MaxPointsPerSeries) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d buckets; raise step so there are at most %d (setting maxPointsPerSeries)", (end-start)/step, s.cfg.Get().MaxPointsPerSeries))
	}
	pipe, err := statsPipe(m, start)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	if err := s.flush(ctx, s.logs, &s.dirtyLogs); err != nil {
		return nil, err
	}
	native := logsQL(f) + pipe
	form := url.Values{"query": {native}, "start": {rfc(start * 1e6)}, "end": {rfc(end*1e6 - 1)}}
	res, err := s.do(ctx, http.MethodPost, s.logs.addr, "/select/logsql/query", form, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read side
	out := &telemetryv1.LogStatsResponse{Native: native}
	series := map[string]*telemetryv1.Series{}
	groups := map[string]bool{}
	dec := json.NewDecoder(res.Body)
	for {
		var row map[string]string
		if err := dec.Decode(&row); err != nil {
			break
		}
		t := start
		if step > 0 {
			ts, err := time.Parse(time.RFC3339Nano, row["_time"])
			if err != nil {
				continue
			}
			t = ts.UnixMilli()
		}
		labels := map[string]string{}
		gk := ""
		for _, b := range m.By {
			v := row[strings.Trim(statsField(b), `"`)]
			labels[b] = v
			gk += v + "\x00"
		}
		if !groups[gk] {
			groups[gk] = true
			if m.MaxGroups > 0 && uint32(len(groups)) > m.MaxGroups {
				return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("more than %d groups", m.MaxGroups))
			}
		}
		add := func(name string, lb map[string]string, v float64) {
			k := name + "\x01" + gk + "\x01" + lb["__bucket"]
			sr := series[k]
			if sr == nil {
				sr = &telemetryv1.Series{Name: name, Labels: lb}
				series[k] = sr
				out.Series = append(out.Series, sr)
			}
			sr.Points = append(sr.Points, &telemetryv1.Point{TimeMs: t, Value: v})
		}
		for i, r := range m.Rollups {
			raw := row["r"+strconv.Itoa(i)]
			switch r.Function {
			case "histogram":
				var buckets []struct {
					VMRange string  `json:"vmrange"`
					Hits    float64 `json:"hits"`
				}
				if json.Unmarshal([]byte(raw), &buckets) != nil {
					continue
				}
				for _, b := range buckets {
					lb := map[string]string{"__bucket": b.VMRange}
					for k, v := range labels {
						lb[k] = v
					}
					add(r.Alias, lb, b.Hits)
				}
			case "first", "last":
				var obj map[string]string
				if json.Unmarshal([]byte(raw), &obj) != nil {
					continue
				}
				if v, err := strconv.ParseFloat(obj[strings.Trim(statsField(r.Field), `"`)], 64); err == nil {
					add(r.Alias, labels, v)
				}
			default:
				v, err := strconv.ParseFloat(raw, 64)
				if err != nil || (r.Function == "count" && v == 0) {
					continue
				}
				add(r.Alias, labels, v)
			}
		}
	}
	for _, sr := range out.Series {
		sort.Slice(sr.Points, func(i, j int) bool { return sr.Points[i].TimeMs < sr.Points[j].TimeMs })
	}
	return connect.NewResponse(out), nil
}

var overTime = map[string]string{"sum": "sum_over_time", "avg": "avg_over_time", "min": "min_over_time", "max": "max_over_time", "last": "last_over_time", "count": "count_over_time", "increase": "increase"}

// metricsExpr wraps a series selector in the request's rollups:
// agg by (by) (fn_over_time(sel[window])).
func metricsExpr(sel string, m *telemetryv1.QueryMetricsRequest, step int64) (string, error) {
	expr := sel
	if m.OverTime != "" {
		fn, ok := overTime[m.OverTime]
		if !ok {
			return "", fmt.Errorf("over_time %q: use sum, avg, min, max, last, count or increase", m.OverTime)
		}
		w := m.WindowMs
		if w <= 0 {
			w = step
		}
		expr = fn + "(" + sel + "[" + strconv.FormatInt(w, 10) + "ms])"
	}
	if m.Aggregate != "" {
		switch m.Aggregate {
		case "sum", "avg", "min", "max", "count":
		default:
			return "", fmt.Errorf("aggregate %q: use sum, avg, min, max or count", m.Aggregate)
		}
		by := make([]string, 0, len(m.By))
		for _, b := range m.By {
			by = append(by, labelName(b))
		}
		expr = m.Aggregate + " by (" + strings.Join(by, ", ") + ") (" + expr + ")"
	}
	return expr, nil
}
