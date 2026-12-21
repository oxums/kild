package queries

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/ql"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// clock is a settable now.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

type sink struct {
	mu  sync.Mutex
	pts []*telemetryv1.MetricPoint
}

func (s *sink) emit(p ...*telemetryv1.MetricPoint) {
	s.mu.Lock()
	s.pts = append(s.pts, p...)
	s.mu.Unlock()
}

// sum adds the points of a metric whose labels include want.
func (s *sink) sum(name string, want map[string]string) (total float64, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pts {
		if p.Name != name {
			continue
		}
		ok := true
		for k, v := range want {
			ok = ok && p.Labels[k] == v
		}
		if ok {
			total += p.Value
			n++
		}
	}
	return
}

var t0 = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

func metric(t *testing.T, id, name, q, field string, labels []string, created time.Time) Compiled {
	t.Helper()
	line, err := ql.CompileLine(q, field, labels, ql.Options{})
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return Compiled{Metric: &LogMetric{ID: id, ProjectID: "prj_a", Name: name, CreatedAt: created}, Line: line, MaxSeries: 100, LabelMax: 128}
}

func line(at time.Time, level, body string, attrs map[string]string) *telemetryv1.LogRecord {
	return &telemetryv1.LogRecord{TimeMs: at.UnixMilli(), Level: level, Body: body, Attributes: attrs,
		Labels: map[string]string{"project": "prj_a", "environment": "env_1", "service": "svc_api", "stream": "stdout"}}
}

func newEngine(c *clock, s *sink, ms ...Compiled) *Engine {
	e := NewEngine(time.Minute, c.now, s.emit)
	e.Set(time.Minute, ms, nil)
	return e
}

func TestMetricNameReserved(t *testing.T) {
	for _, n := range []string{"cpu", "memory", "kild_http_requests", "kild_anything", "http_invocations_total", "Bad", "1x", "a-b", ""} {
		if CheckMetricName(n) == nil {
			t.Errorf("%q accepted", n)
		}
	}
	for _, n := range []string{"checkout_errors", "app_cpu", "x"} {
		if err := CheckMetricName(n); err != nil {
			t.Errorf("%q refused: %v", n, err)
		}
	}
	var p *Problem
	if err := CheckMetricName("cpu"); err == nil || !strings.Contains(err.Error(), "built-in") || !asProblem(err, &p) || p.Fix == "" {
		t.Fatalf("no what/why/fix: %v", err)
	}
}

func asProblem(err error, p **Problem) bool {
	x, ok := err.(*Problem)
	*p = x
	return ok
}

// Counting from a field: a line without it, or with text, is skipped and
// counted as invalid (edge case 3).
func TestFieldValue(t *testing.T) {
	c := &clock{t: t0.Add(10 * time.Second)}
	s := &sink{}
	e := newEngine(c, s, metric(t, "m1", "bytes", "logs{level=info}", "@bytes", nil, t0))
	for _, v := range []map[string]string{{"bytes": "10"}, {"bytes": " 2.5 "}, {}, {"bytes": "ten"}, {"bytes": "NaN"}, {"bytes": "+Inf"}} {
		e.Offer(line(c.now(), "info", "sent", v))
	}
	e.Offer(line(c.now(), "error", "ignored", map[string]string{"bytes": "1000"})) // no match: neither counted nor invalid
	c.set(t0.Add(time.Minute))
	e.Flush()
	if sum, _ := s.sum("kild_log_bytes", nil); sum != 12.5 {
		t.Fatalf("sum %g, want 12.5", sum)
	}
	st, _ := e.Status("m1")
	if st.Invalid != 4 || st.Lines != 2 {
		t.Fatalf("status %+v, want 4 invalid and 2 lines", st)
	}
}

// Ten thousand values of a label: at most max_series series, the rest under
// (other), the metric marked capped, every line still counted (edge case 4).
func TestSeriesCap(t *testing.T) {
	c := &clock{t: t0.Add(time.Second)}
	s := &sink{}
	m := metric(t, "m1", "by_user", "logs", "", []string{"@user"}, t0)
	m.MaxSeries = 50
	e := newEngine(c, s, m)
	for i := range 10_000 {
		e.Offer(line(c.now(), "info", "hi", map[string]string{"user": fmt.Sprint(i)}))
	}
	c.set(t0.Add(time.Minute))
	e.Flush()
	st, _ := e.Status("m1")
	if !st.Capped || st.Series != 50 {
		t.Fatalf("status %+v, want capped at 50", st)
	}
	total, n := s.sum("kild_log_by_user", nil)
	other, _ := s.sum("kild_log_by_user", map[string]string{"user": Other})
	if total != 10_000 || n != 51 || other != 10_000-50 {
		t.Fatalf("total %g in %d series, other %g", total, n, other)
	}
	if len(e.windows) != 0 {
		t.Fatal("a sent window is still held")
	}
}

// A label value is cut to label_max_bytes without breaking UTF-8.
func TestLabelValueCut(t *testing.T) {
	c := &clock{t: t0.Add(time.Second)}
	s := &sink{}
	m := metric(t, "m1", "tier", "logs", "", []string{"@tier"}, t0)
	m.LabelMax = 4
	e := newEngine(c, s, m)
	e.Offer(line(c.now(), "info", "x", map[string]string{"tier": "abcé€long"}))
	c.set(t0.Add(time.Minute))
	e.Flush()
	if got, _ := s.sum("kild_log_tier", map[string]string{"tier": "abc"}); got != 1 {
		t.Fatalf("points %+v", s.pts)
	}
}

// An edited metric keeps its name, so its series continue; its counters
// stay, and its series reset only when its labels change (edge case 5).
// The API records the change for charts (Diff).
func TestMetricEdit(t *testing.T) {
	c := &clock{t: t0.Add(time.Second)}
	s := &sink{}
	m := metric(t, "m1", "errors", "logs{level=error}", "", []string{"service"}, t0)
	e := newEngine(c, s, m)
	e.Offer(line(c.now(), "error", "boom", nil))
	m2 := metric(t, "m1", "errors", "logs{level>=warn}", "", []string{"service"}, t0)
	e.Set(time.Minute, []Compiled{m2}, nil)
	e.Offer(line(c.now(), "warn", "careful", nil))
	c.set(t0.Add(time.Minute))
	e.Flush()
	if sum, n := s.sum("kild_log_errors", map[string]string{"service": "svc_api"}); sum != 2 || n != 1 {
		t.Fatalf("sum %g in %d points, want both lines in one series", sum, n)
	}
	if st, _ := e.Status("m1"); st.Lines != 2 || st.Series != 1 {
		t.Fatalf("status %+v", st)
	}
	m3 := metric(t, "m1", "errors", "logs{level>=warn}", "", []string{"level"}, t0)
	e.Set(time.Minute, []Compiled{m3}, nil)
	if st, _ := e.Status("m1"); st.Series != 0 || st.Lines != 2 {
		t.Fatalf("labels changed: %+v", st)
	}
	old := &LogMetric{Query: "logs{level=error}", Labels: []string{"service"}}
	now := &LogMetric{Query: "logs{level>=warn}", Field: "@ms", Labels: []string{"level"}}
	if d := Diff(old, now); d != "filter changed; now sums @ms; labels: level" {
		t.Fatalf("diff %q", d)
	}
	if Diff(old, old) != "" {
		t.Fatal("no change, yet a diff")
	}
	// A metric that stops compiling keeps counting with its last definition.
	e.Set(time.Minute, nil, map[string]string{"m1": "no service matches"})
	e.Offer(line(c.now(), "warn", "still", nil))
	if st, _ := e.Status("m1"); st.Lines != 3 || st.Error == "" {
		t.Fatalf("broken: %+v", st)
	}
	// One that never compiled counts nothing, even a line with no project.
	e.Set(time.Minute, nil, map[string]string{"m9": "bad"})
	r := line(c.now(), "warn", "x", nil)
	delete(r.Labels, "project")
	e.Offer(r)
	if st, ok := e.Status("m9"); !ok || st.Lines != 0 || st.Error != "bad" {
		t.Fatalf("never compiled: %+v", st)
	}
}

// A restart loses at most the interval in progress and never counts a line
// twice: the collector resends recent lines, and the new engine drops the
// ones older than the interval it started in (edge case 6, D281).
func TestIntervalLoss(t *testing.T) {
	c := &clock{t: t0.Add(5 * time.Second)}
	s := &sink{}
	m := metric(t, "m1", "lines", "logs", "", nil, t0)
	a := newEngine(c, s, m)
	var sent []*telemetryv1.LogRecord
	offer := func(e *Engine, at time.Time) {
		r := line(at, "info", "x", nil)
		sent = append(sent, r)
		e.Offer(r)
	}
	for i := range 10 { // interval 1: 10:00
		offer(a, t0.Add(time.Duration(i)*time.Second))
	}
	c.set(t0.Add(70 * time.Second))
	for i := range 4 { // interval 2: 10:01, in progress at the restart
		offer(a, t0.Add(61*time.Second+time.Duration(i)*time.Second))
	}
	a.Flush() // interval 1 sent
	if sum, _ := s.sum("kild_log_lines", nil); sum != 10 {
		t.Fatalf("interval 1: %g", sum)
	}
	a.Flush() // shutdown: interval 2 is in progress, nothing more is sent

	c.set(t0.Add(75 * time.Second)) // restart inside interval 2
	b := newEngine(c, s, m)
	for _, r := range sent { // the collector resends everything since its mark
		b.Offer(r)
	}
	offer(b, t0.Add(80*time.Second))
	c.set(t0.Add(2 * time.Minute))
	b.Flush()
	if sum, _ := s.sum("kild_log_lines", nil); sum != 15 {
		t.Fatalf("after the restart %g, want 15: interval 1 once, interval 2 from the resent lines", sum)
	}
	if st, _ := b.Status("m1"); st.Late != 10 {
		t.Fatalf("late %d, want the 10 lines of interval 1 not counted again", st.Late)
	}
	// Without a resend, the interval in progress is what a restart loses: at most one.
	s2 := &sink{}
	c.set(t0.Add(75 * time.Second))
	b2 := newEngine(c, s2, m)
	offer(b2, t0.Add(80*time.Second))
	c.set(t0.Add(2 * time.Minute))
	b2.Flush()
	if sum, _ := s2.sum("kild_log_lines", nil); sum != 1 {
		t.Fatalf("lost more than the interval in progress: %g", sum)
	}
}

// Lines from before a metric existed are not counted (nothing is
// backfilled), late lines of a sent interval count in the current one, and a
// clock ahead counts now. Lines of other projects never reach a metric.
func TestTimes(t *testing.T) {
	c := &clock{t: t0.Add(3 * time.Minute)}
	s := &sink{}
	e := NewEngine(time.Minute, c.now, s.emit)
	e.started, e.emitted = 0, 0 // a long-running engine
	e.Set(time.Minute, []Compiled{metric(t, "m1", "lines", "logs", "", nil, t0.Add(time.Minute))}, nil)
	e.Offer(line(t0.Add(30*time.Second), "info", "before", nil)) // before the metric: late
	e.Offer(line(t0.Add(3*time.Minute), "info", "now", nil))
	e.Offer(line(t0.Add(time.Hour), "info", "ahead", nil))
	r := line(t0.Add(3*time.Minute), "info", "other project", nil)
	r.Labels["project"] = "prj_b"
	e.Offer(r)
	c.set(t0.Add(4 * time.Minute))
	e.Flush()
	e.Offer(line(t0.Add(3*time.Minute+10*time.Second), "info", "late", nil))
	c.set(t0.Add(5 * time.Minute))
	e.Flush()
	if sum, _ := s.sum("kild_log_lines", nil); sum != 3 {
		t.Fatalf("sum %g, want now + ahead + late", sum)
	}
	if st, _ := e.Status("m1"); st.Late != 1 {
		t.Fatalf("late %d", st.Late)
	}
	for _, p := range s.pts {
		if p.TimeMs%60_000 != 0 || p.Labels["project"] != "prj_a" || p.Labels["environment"] != "env_1" {
			t.Fatalf("point %+v", p)
		}
	}
}

func bench(n int) func(b *testing.B) {
	return func(b *testing.B) {
		c := &clock{t: t0.Add(time.Second)}
		e := NewEngine(time.Minute, c.now, func(...*telemetryv1.MetricPoint) {})
		var ms []Compiled
		for i := range n {
			q := []string{`logs{level=error}`, `logs{"timeout"}`, `logs{@status>=500 service=svc_api}`, `logs{(level=warn OR level=error) -"health"}`}[i%4]
			line, err := ql.CompileLine(q, "", []string{"service", "@route"}[:i%3%2+1], ql.Options{})
			if err != nil {
				b.Fatal(err)
			}
			ms = append(ms, Compiled{Metric: &LogMetric{ID: fmt.Sprint("m", i), ProjectID: "prj_a", Name: fmt.Sprint("m", i), CreatedAt: t0}, Line: line, MaxSeries: 100, LabelMax: 128})
		}
		e.Set(time.Minute, ms, nil)
		recs := make([]*telemetryv1.LogRecord, 64)
		for i := range recs {
			recs[i] = line(t0.Add(time.Second), []string{"info", "warn", "error"}[i%3], fmt.Sprintf("GET /api/orders/%d took 120ms: request timeout after retry", i),
				map[string]string{"status": fmt.Sprint(200 + i%4*100), "route": fmt.Sprint("/r", i%8)})
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			e.Offer(recs[i%len(recs)])
		}
	}
}

// BenchmarkLogMetrics: twenty metrics on a busy stream (edge case 11).
func BenchmarkLogMetrics(b *testing.B) { bench(20)(b) }

// The per-line cost of twenty metrics stays far under what a busy stream
// allows: the pipeline's default limit is 500 lines/s per replica, so even
// 100 replicas leave 20 µs a line; the bound is 50 µs to stay stable on CI.
func TestLogMetricsCost(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("timing: not under -short or the race detector")
	}
	r := testing.Benchmark(bench(20))
	if per := time.Duration(r.NsPerOp()); per > 50*time.Microsecond {
		t.Fatalf("%v a line for 20 metrics", per)
	}
}

func TestCheckSaved(t *testing.T) {
	q := &SavedQuery{Name: "  Errors ", Query: " logs{level=error} "}
	if err := CheckSaved(q, 100); err != nil || q.Name != "Errors" || q.Share != SharePrivate || q.Query != "logs{level=error}" {
		t.Fatalf("%+v %v", q, err)
	}
	for _, bad := range []*SavedQuery{{Name: "", Query: "logs"}, {Name: "x", Query: ""}, {Name: "x", Query: strings.Repeat("a", 101)}, {Name: "x", Query: "logs", Share: "team"}, {Name: strings.Repeat("é", 121), Query: "logs"}} {
		err := CheckSaved(bad, 100)
		var p *Problem
		if err == nil || !asProblem(err, &p) || p.What == "" || p.Why == "" || p.Fix == "" {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	for share, want := range map[string]string{SharePrivate: "user/u", ShareProject: "project/p", ShareWorkspace: "workspace/w"} {
		q := &SavedQuery{Share: share, OwnerID: "u", ProjectID: "p", WorkspaceID: "w"}
		if sc, id := q.RecordScope(); sc+"/"+id != want {
			t.Errorf("%s: %s/%s", share, sc, id)
		}
	}
}
