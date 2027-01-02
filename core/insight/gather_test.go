package insight

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// metricStore answers as the real one does, from samples: one series per metric and replica.
type metricStore map[string]map[string][]Point

func (m metricStore) QueryMetrics(_ context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	name, _, _ := strings.Cut(r.Query, " ")
	groups := map[string]*telemetryv1.Series{}
	for replica, samples := range m[name] {
		labels := map[string]string{"service": "web", "replica": replica}
		if r.Aggregate != "" {
			all := labels
			labels = map[string]string{}
			for _, k := range r.By {
				labels[k] = all[k]
			}
		}
		key := labels["service"] + "/" + labels["replica"]
		first := groups[key] == nil
		if first {
			groups[key] = &telemetryv1.Series{Name: name, Labels: labels}
		}
		i := 0
		for at := r.StartMs + r.StepMs; at <= r.EndMs; at += r.StepMs {
			v := math.NaN()
			for _, s := range samples {
				if s.T <= at-r.StepMs || s.T > at {
					continue
				}
				if math.IsNaN(v) || r.OverTime == "max" && s.V > v || r.OverTime == "min" && s.V < v || r.OverTime == "last" {
					v = s.V
				}
			}
			if first {
				groups[key].Points = append(groups[key].Points, &telemetryv1.Point{TimeMs: at, Value: v})
			} else if p := groups[key].Points[i]; r.Aggregate == "max" {
				p.Value = max(p.Value, v)
			} else {
				p.Value = min(p.Value, v)
			}
			i++
		}
	}
	res := &telemetryv1.QueryMetricsResponse{}
	for _, s := range groups {
		res.Series = append(res.Series, s)
	}
	return res, nil
}

// TestMemoryThatMovedCountsOnce: a service needs what it has in swap too, and
// needs no more on the day it was paused and all of it went there, nor because
// one replica has it in memory and another in swap. Else the advice is to raise a limit that is right.
func TestMemoryThatMovedCountsOnce(t *testing.T) {
	const mib = float64(1 << 20)
	now := time.UnixMilli(10 * time.Hour.Milliseconds())
	p := Params{Now: now, Window: 10 * time.Hour, Step: time.Hour}
	m := metricStore{"memory": {}, "memory_swap": {}}
	for at := 10 * time.Minute; at <= p.Window; at += 10 * time.Minute {
		ms := at.Milliseconds()
		memory, swap := 400*mib, 0.0
		if at > 5*time.Hour+30*time.Minute { // it was paused in the middle of an hour
			memory, swap = 0, 400*mib
		}
		m["memory"]["0"] = append(m["memory"]["0"], Point{T: ms, V: memory})
		m["memory_swap"]["0"] = append(m["memory_swap"]["0"], Point{T: ms, V: swap})
		m["memory"]["1"] = append(m["memory"]["1"], Point{T: ms, V: 150 * mib}) // this one is slowly squeezed out all the time
		m["memory_swap"]["1"] = append(m["memory_swap"]["1"], Point{T: ms, V: 250 * mib})
	}
	use, err := Gather(t.Context(), m, p, "env_1")
	if err != nil || use["web"] == nil || len(use["web"].Memory) != 10 {
		t.Fatalf("%+v %v", use, err)
	}
	for _, x := range use["web"].Memory {
		if x.V < 399*mib || x.V > 401*mib {
			t.Errorf("after %s each replica has 400 MiB, and it counts as %.0f MiB", time.UnixMilli(x.T).Sub(now.Add(-p.Window)), x.V/mib)
		}
	}
}
