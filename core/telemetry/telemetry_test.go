package telemetry

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

type fakeStore struct {
	telemetryv1connect.TelemetryServiceClient
	fail bool
	got  []*telemetryv1.LogRecord
	pts  int
}

func (f *fakeStore) Ingest(_ context.Context, r *connect.Request[telemetryv1.IngestRequest]) (*connect.Response[telemetryv1.IngestResponse], error) {
	if f.fail {
		return nil, errors.New("down")
	}
	f.got = append(f.got, r.Msg.Logs...)
	f.pts += len(r.Msg.Metrics)
	return connect.NewResponse(&telemetryv1.IngestResponse{Accepted: uint64(len(r.Msg.Logs) + len(r.Msg.Metrics))}), nil
}

func rec(svc string) *telemetryv1.LogRecord {
	return &telemetryv1.LogRecord{Body: "x", Labels: map[string]string{KeyService: svc, KeyReplica: "0"}}
}

func TestPipelineRateLimitAndBuffer(t *testing.T) {
	cfg := config.NewResolver(nil, map[string]any{"telemetry.logs.rate_limit": 10.0, "telemetry.logs.burst": 3, "telemetry.pipeline.buffer_max": 100})
	st := &fakeStore{fail: true}
	p := NewPipeline(cfg, nil, func() (telemetryv1connect.TelemetryServiceClient, bool) { return st, true })
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	for range 5 {
		p.Log(rec("a"))
	}
	if !p.Log(rec("b")) {
		t.Fatal("another replica must have its own bucket")
	}
	p.Metrics(&telemetryv1.MetricPoint{Name: "cpu"})
	p.Flush(context.Background()) // store down: everything stays
	if s := p.Stats(); s.RateLimited != 2 || s.Buffered != 5 || s.Failures != 1 {
		t.Fatalf("stats %+v", s)
	}
	st.fail = false
	now = now.Add(time.Second) // 10 tokens back
	p.Log(rec("a"))
	p.Flush(context.Background())
	if len(st.got) != 6 || st.pts != 1 {
		t.Fatalf("sent %d logs %d points", len(st.got), st.pts)
	}
	if notice := st.got[4]; notice.Labels[KeyStream] != "system" || notice.Level != "warn" {
		t.Fatalf("want a drop notice before the next line, got %+v", notice)
	}
	if s := p.Stats(); s.Buffered != 0 || s.Sent != 7 {
		t.Fatalf("after flush %+v", s)
	}
}

func TestPipelineBufferCap(t *testing.T) {
	cfg := config.NewResolver(nil, map[string]any{"telemetry.logs.rate_limit": 0.0, "telemetry.pipeline.buffer_max": 100})
	p := NewPipeline(cfg, nil, func() (telemetryv1connect.TelemetryServiceClient, bool) { return nil, false })
	for range 150 {
		p.Log(rec("a"))
	}
	if s := p.Stats(); s.Buffered != 100 || s.Dropped != 50 {
		t.Fatalf("%+v", s)
	}
}

func TestMarkDedupe(t *testing.T) {
	m := &mark{ms: -1}
	seen := 0
	var kept []int64
	for _, ms := range []int64{1, 2, 2, 3} {
		if m.keep(ms, &seen) {
			kept = append(kept, ms)
		}
	}
	// Reconnect: the backend replays from ms 2 (since_ms), plus one new line at 3 and one at 4.
	seen = 0
	for _, ms := range []int64{2, 2, 3, 3, 4} {
		if m.keep(ms, &seen) {
			kept = append(kept, ms)
		}
	}
	want := []int64{1, 2, 2, 3, 3, 4}
	if len(kept) != len(want) {
		t.Fatalf("kept %v want %v", kept, want)
	}
	for i := range want {
		if kept[i] != want[i] {
			t.Fatalf("kept %v want %v", kept, want)
		}
	}
}

func TestLiveSumsFreshReplicas(t *testing.T) {
	l := NewLive()
	now := time.Now()
	l.Record("r", "0", Stats{Time: now, CPU: 0.5, MemoryBytes: 10})
	l.Record("r", "1", Stats{Time: now.Add(-time.Minute), CPU: 9})
	s, ok, seen := l.Resource("r", 10*time.Second, now)
	if !ok || !seen || s.CPU != 0.5 || s.MemoryBytes != 10 {
		t.Fatalf("%+v %v %v", s, ok, seen)
	}
	if _, ok, seen := l.Resource("x", time.Second, now); ok || seen {
		t.Fatal("unknown resource")
	}
}
