package ql

import (
	"slices"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// inProgress answers as the metric store does, from points that the engine would have written: the point at T covers (T-window, T].
func inProgress(t *testing.T, pts []*telemetryv1.MetricPoint) func(*telemetryv1.QueryMetricsRequest) []*telemetryv1.Series {
	return func(r *telemetryv1.QueryMetricsRequest) (out []*telemetryv1.Series) {
		f, err := query.Parse(r.Query)
		if err != nil || r.Aggregate != "sum" {
			t.Errorf("%s: %v, aggregate %q", r.Query, err, r.Aggregate)
			return nil
		}
		name, terms := f.Metric()
		sums := map[string]map[int64]float64{}
		raw := map[string][]*telemetryv1.MetricPoint{} // the series as they are stored
		for _, p := range pts {
			if p.Name == name && query.MatchLabels(terms, p.Labels) {
				k := p.Labels["workflow"] + "/" + p.Labels["step"]
				raw[k] = append(raw[k], p)
			}
		}
		for _, l := range raw {
			by := ""
			if slices.Contains(r.By, "workflow") {
				by = l[0].Labels["workflow"]
			}
			for at := r.StartMs; at <= r.EndMs; at += r.StepMs {
				v, any := 0.0, false
				for _, p := range l {
					if p.TimeMs <= at-r.WindowMs || p.TimeMs > at {
						continue
					}
					switch any = true; r.OverTime {
					case "max":
						v = max(v, p.Value)
					case "sum":
						v += p.Value
					case "last":
						v = p.Value
					}
				}
				if any {
					if sums[by] == nil {
						sums[by] = map[int64]float64{}
					}
					sums[by][at] += v
				}
			}
		}
		for by, s := range sums {
			sr := &telemetryv1.Series{Labels: map[string]string{}}
			if by != "" {
				sr.Labels["workflow"] = by
			}
			for at := r.StartMs; at <= r.EndMs; at += r.StepMs {
				if v, ok := s[at]; ok {
					sr.Points = append(sr.Points, &telemetryv1.Point{TimeMs: at, Value: v})
				}
			}
			out = append(out, sr)
		}
		return out
	}
}

// Two workflows that were busy one after the other were never busy together. What ended is over for an alert too: the
// last number that was written is not the one of now, and a time without any is none, not unknown.
func TestInProgressIsNoSumAndEnds(t *testing.T) {
	var pts []*telemetryv1.MetricPoint
	at := now.Add(-30 * time.Minute)
	write := func(most, seconds float64, workflow string) {
		lb := map[string]string{"project": "p1", "service": "s", "what": "runs"}
		lb["level"] = LevelService
		if workflow != "" {
			lb["workflow"], lb["level"] = workflow, LevelWorkflow
			pts = append(pts, &telemetryv1.MetricPoint{Name: WorkflowBusy, TimeMs: at.UnixMilli(), Value: seconds, Labels: map[string]string{"project": "p1", "service": "s", "what": "runs", "workflow": workflow}})
		}
		pts = append(pts, &telemetryv1.MetricPoint{Name: WorkflowActive, TimeMs: at.UnixMilli(), Value: most, Labels: lb})
	}
	// Ten minutes in intervals of 15 seconds: first two runs of a for 5 s each, then three of b.
	for range 40 {
		at = at.Add(15 * time.Second)
		write(2, 10, "a")
		write(3, 15, "b")
		write(3, 0, "")
	}
	o := opts()
	o.CountEvery = 15 * time.Second
	ask := func(q string) map[string][]float64 {
		t.Helper()
		res, err := Run(t.Context(), &fakeStore{onMet: inProgress(t, pts)}, o, Request{Query: q, Start: now.Add(-30 * time.Minute), End: now, Step: 5 * time.Minute})
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		out := map[string][]float64{}
		for _, s := range res.Series {
			for _, p := range s.Points {
				out[s.Labels["workflow"]] = append(out[s.Labels["workflow"]], p[1])
			}
		}
		return out
	}
	for q, want := range map[string]map[string][]float64{
		"running_workflows":             {"": {3, 3, 0, 0, 0, 0}},
		"running_workflows by workflow": {"a": {2, 2, 0, 0, 0, 0}, "b": {3, 3, 0, 0, 0, 0}},
		"running_workflows rollup avg":  {"": {25. / 15, 25. / 15, 0, 0, 0, 0}},
		"running_workflows rollup last": {"": {3, 3, 0, 0, 0, 0}},
	} {
		got := ask(q)
		for k, w := range want {
			if !slices.Equal(got[k], w) {
				t.Errorf("%s %s: %v, want %v", q, k, got[k], w)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: %v, want %v", q, got, want)
		}
	}
}
