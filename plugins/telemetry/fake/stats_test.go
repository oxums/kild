package fake

import (
	"context"
	"encoding/json"
	"testing"

	"connectrpc.com/connect"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestLogStats(t *testing.T) {
	s := &store{}
	if _, err := s.cfg.Set(json.RawMessage(`{"maxPointsPerSeries": 11000}`)); err != nil {
		t.Fatal(err)
	}
	for i, d := range []string{"10", "20", "30", "40", "1000"} {
		s.logs = append(s.logs, &telemetryv1.LogRecord{TimeMs: int64(1000 + i), Labels: map[string]string{"stream": "http", "service": []string{"a", "b"}[i%2]},
			Attributes: map[string]string{"duration_ms": d, "status": "200"}})
	}
	res, err := s.LogStats(context.Background(), connect.NewRequest(&telemetryv1.LogStatsRequest{Query: "stream=http", StartMs: 0, EndMs: 2000, By: []string{"service"},
		Rollups: []*telemetryv1.Rollup{{Function: "count", Alias: "n"}, {Function: "max", Field: "@duration_ms", Alias: "max"}, {Function: "quantile", Field: "@duration_ms", Quantile: 0.5, Alias: "p50"}}}))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, sr := range res.Msg.Series {
		if len(sr.Points) != 1 {
			t.Fatalf("%s %v: %d points", sr.Name, sr.Labels, len(sr.Points))
		}
		got[sr.Labels["service"]+" "+sr.Name] = sr.Points[0].Value
	}
	for k, v := range map[string]float64{"a n": 3, "b n": 2, "a max": 1000, "b max": 40, "a p50": 30} {
		if got[k] != v {
			t.Errorf("%s = %v, want %v (all %v)", k, got[k], v, got)
		}
	}
	res, err = s.LogStats(context.Background(), connect.NewRequest(&telemetryv1.LogStatsRequest{Query: "stream=http", EndMs: 2000,
		Rollups: []*telemetryv1.Rollup{{Function: "histogram", Field: "@duration_ms", Alias: "h"}}}))
	if err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, sr := range res.Msg.Series {
		if sr.Labels["__bucket"] == "" {
			t.Errorf("bucket without a name: %v", sr.Labels)
		}
		for _, p := range sr.Points {
			total += p.Value
		}
	}
	if total != 5 {
		t.Errorf("histogram holds %v events, want 5", total)
	}
	if _, err := s.LogStats(context.Background(), connect.NewRequest(&telemetryv1.LogStatsRequest{Rollups: []*telemetryv1.Rollup{{Function: "median", Field: "x"}}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("median: %v", err)
	}
}

func TestReduceIncrease(t *testing.T) {
	if v, _ := reduceAll("increase", []float64{5, 7, 2, 4}); v != 6 { // +2, restart to 2, +2
		t.Errorf("increase %v", v)
	}
}
