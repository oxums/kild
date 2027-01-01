package monitors

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// memRecords is an in-memory Records.
type memRecords struct {
	mu sync.Mutex
	m  map[string]*store.Record
}

func (r *memRecords) PutRecord(_ context.Context, rec *store.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]*store.Record{}
	}
	if rec.ID == "" {
		rec.ID = domain.NewID("x")
	}
	cp := *rec
	cp.CreatedAt = time.Now()
	r.m[rec.Kind+"/"+rec.ID] = &cp
	return nil
}
func (r *memRecords) GetRecord(_ context.Context, kind, id string) (*store.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if x := r.m[kind+"/"+id]; x != nil {
		return x, nil
	}
	return nil, store.ErrNotFound
}
func (r *memRecords) ListRecords(_ context.Context, f store.RecordFilter, _ store.Page) (store.List[*store.Record], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*store.Record
	for _, x := range r.m {
		if x.Kind != f.Kind || (f.Scope != "" && x.Scope != f.Scope) {
			continue
		}
		if len(f.ScopeIDs) > 0 && !strings.Contains(","+strings.Join(f.ScopeIDs, ",")+",", ","+x.ScopeID+",") {
			continue
		}
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return (out[i].ID < out[j].ID) != f.Newest })
	return store.List[*store.Record]{Items: out}, nil
}
func (r *memRecords) DeleteRecord(_ context.Context, kind, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m[kind+"/"+id] == nil {
		return store.ErrNotFound
	}
	delete(r.m, kind+"/"+id)
	return nil
}
func (r *memRecords) PruneRecords(context.Context, string, time.Time) (int, error) { return 0, nil }

type fakeTelemetry struct {
	mu     sync.Mutex
	value  float64
	none   bool
	lastQ  string
	series int
}

func (f *fakeTelemetry) QueryMetrics(_ context.Context, q string, start, end time.Time, _ time.Duration) ([]*telemetryv1.Series, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastQ = q
	if f.none {
		return nil, nil
	}
	out := []*telemetryv1.Series{{Name: "cpu", Labels: map[string]string{"service": "r1", "replica": "0"}, Points: []*telemetryv1.Point{{TimeMs: end.UnixMilli(), Value: f.value}}}}
	if f.series > 1 {
		out = append(out, &telemetryv1.Series{Name: "cpu", Labels: map[string]string{"service": "r1", "replica": "1"}, Points: []*telemetryv1.Point{{TimeMs: end.UnixMilli(), Value: f.value / 2}}})
	}
	return out, nil
}
func (f *fakeTelemetry) Query(_ context.Context, m *Monitor, _, end time.Time) ([]*telemetryv1.Series, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastQ = m.Query
	if f.none {
		return nil, "", nil
	}
	return []*telemetryv1.Series{{Labels: map[string]string{"service": "r1"}, Points: []*telemetryv1.Point{{TimeMs: end.UnixMilli(), Value: f.value}}}}, "ms", nil
}
func (f *fakeTelemetry) CountLogs(_ context.Context, q string, _, _ time.Time) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastQ = q
	return uint64(f.value), nil
}

type notes struct {
	mu sync.Mutex
	ns []Notification
}

func (n *notes) Notify(_ context.Context, x Notification) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ns = append(n.ns, x)
}
func (n *notes) events() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for _, x := range n.ns {
		if x.Deliver { // undelivered ones only reach the activity feed
			out = append(out, x.Event)
		}
	}
	return strings.Join(out, ",")
}

func (n *notes) recorded() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.ns)
}

func newService(file map[string]any) (*Service, *fakeTelemetry, *notes) {
	t, n := &fakeTelemetry{}, &notes{}
	return &Service{Records: &memRecords{}, Config: config.NewResolver(nil, file), Telemetry: t, Notifier: n}, t, n
}

func TestTransition(t *testing.T) {
	for _, c := range []struct {
		state            string
		breach           bool
		held, forD, keep time.Duration
		want, wantNotify string
	}{
		{StateOK, false, 0, 0, 0, StateOK, ""},
		{StateOK, true, 0, 0, 0, StateFiring, "alert.firing"},
		{StateOK, true, 0, time.Minute, 0, StatePending, ""},
		{StatePending, true, 30 * time.Second, time.Minute, 0, StatePending, ""},
		{StatePending, true, time.Minute, time.Minute, 0, StateFiring, "alert.firing"},
		{StatePending, false, time.Minute, time.Minute, 0, StateOK, ""},
		{StateFiring, true, time.Hour, 0, 0, StateFiring, ""},
		{StateFiring, false, 0, 0, 0, StateOK, "alert.resolved"},
		{StateFiring, false, 0, 0, time.Minute, StateResolving, ""},
		{StateResolving, false, 30 * time.Second, 0, time.Minute, StateResolving, ""},
		{StateResolving, false, time.Minute, 0, time.Minute, StateOK, "alert.resolved"},
		{StateResolving, true, 0, 0, time.Minute, StateFiring, ""},
	} {
		got, n := transition(c.state, c.breach, c.held, c.forD, c.keep)
		if got != c.want || n != c.wantNotify {
			t.Errorf("%s breach=%v held=%s for=%s keep=%s → %s %q, want %s %q", c.state, c.breach, c.held, c.forD, c.keep, got, n, c.want, c.wantNotify)
		}
	}
}

func TestEvaluateLifecycle(t *testing.T) {
	s, tel, n := newService(nil)
	ctx := store.WithActor(context.Background(), "u1")
	rec := 0.8
	m := &Monitor{ProjectID: "p1", EnvironmentID: "e1", Name: "High CPU", Kind: "metric", Query: "cpu", Aggregate: "max", Threshold: 0.9, Recover: &rec,
		Enabled: true, Notify: true, RepeatSeconds: -1}
	if err := s.Create(ctx, m); err != nil {
		t.Fatal(err)
	}
	eval := func(v float64) string {
		tel.value = v
		got, _ := s.Get(ctx, m.ID)
		s.Evaluate(ctx, got)
		got, _ = s.Get(ctx, m.ID)
		return got.State.State
	}
	if st := eval(0.5); st != StateOK {
		t.Fatalf("0.5 → %s", st)
	}
	if !strings.Contains(tel.lastQ, "project=p1") || !strings.Contains(tel.lastQ, "environment=e1") {
		t.Fatalf("query not scoped: %q", tel.lastQ)
	}
	if st := eval(0.95); st != StateFiring {
		t.Fatalf("0.95 → %s", st)
	}
	if st := eval(0.85); st != StateFiring { // hysteresis: above the 0.8 recovery threshold
		t.Fatalf("0.85 while firing → %s, want still firing", st)
	}
	if st := eval(0.7); st != StateOK {
		t.Fatalf("0.7 → %s", st)
	}
	if got := n.events(); got != "alert.firing,alert.resolved" {
		t.Fatalf("notifications %q", got)
	}
	hist, _, _ := s.History(ctx, []string{m.ID}, "", 50)
	if len(hist) != 2 || hist[0].To != StateOK || hist[1].To != StateFiring {
		t.Fatalf("history %+v", hist)
	}
	// Silence: still fires (state), but no notification.
	if _, err := s.Silence(ctx, m, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if st := eval(1); st != StateFiring {
		t.Fatalf("silenced 1 → %s", st)
	}
	if got := n.events(); got != "alert.firing,alert.resolved" {
		t.Fatalf("a silenced alert notified: %q", got)
	}
	if n.recorded() != 3 {
		t.Fatalf("a silenced firing must still reach the activity feed: %d records", n.recorded())
	}
	got, _ := s.Get(ctx, m.ID)
	if st, err := s.Ack(ctx, got, true); err != nil || st.AckBy != "u1" {
		t.Fatalf("ack: %v %+v", err, st)
	}
	if st := eval(0.1); st != StateOK {
		t.Fatalf("0.1 → %s", st)
	}
	got, _ = s.Get(ctx, m.ID)
	if got.State.AckBy != "" {
		t.Fatal("ack should clear on resolve")
	}
	if _, err := s.Ack(ctx, got, true); err == nil {
		t.Fatal("acking an ok alert should fail")
	}
}

func TestPendingRepeatAndAcross(t *testing.T) {
	s, tel, n := newService(nil)
	ctx := context.Background()
	m := &Monitor{ProjectID: "p1", Name: "x", Kind: "metric", Query: "cpu", Threshold: 1, ForSeconds: 3600, Enabled: true, Notify: true}
	if err := s.Create(ctx, m); err != nil {
		t.Fatal(err)
	}
	tel.value = 2
	got, _ := s.Get(ctx, m.ID)
	s.Evaluate(ctx, got)
	if got, _ = s.Get(ctx, m.ID); got.State.State != StatePending || n.events() != "" {
		t.Fatalf("for 1h: %s %q", got.State.State, n.events())
	}
	// across: sum of two replicas (2 + 1) vs each (worst = 2).
	tel.series = 2
	r := s.Check(ctx, &Monitor{ProjectID: "p", Kind: "metric", Query: "cpu", Aggregate: "avg", Across: "sum", Op: ">", Threshold: 2.5}, false)
	if !r.Breach || r.Value != 3 {
		t.Fatalf("across sum: %+v", r)
	}
	r = s.Check(ctx, &Monitor{ProjectID: "p", Kind: "metric", Query: "cpu", Aggregate: "avg", Across: "each", Op: "<", Threshold: 1.5}, false)
	if !r.Breach || r.Value != 1 || !strings.Contains(r.Message, "replica=1") {
		t.Fatalf("each with <: %+v", r)
	}
	tel.none = true
	if r := s.Check(ctx, &Monitor{ProjectID: "p", Kind: "absence", Signal: "metrics", Query: "cpu"}, false); !r.Breach {
		t.Fatalf("absence with no data: %+v", r)
	}
}

func TestUptime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			w.WriteHeader(503)
		}
		_, _ = w.Write([]byte("hello kild"))
	}))
	defer srv.Close()
	s, _, _ := newService(map[string]any{"monitors.uptime.allow_local": true})
	var pts []*telemetryv1.MetricPoint
	s.Points = func(p ...*telemetryv1.MetricPoint) { pts = append(pts, p...) }
	ctx := context.Background()
	for path, want := range map[string]bool{"/": false, "/down": true} {
		m := &Monitor{ProjectID: "p", Name: "u", Kind: "uptime", URL: srv.URL + path}
		if err := s.Normalize(m); err != nil {
			t.Fatal(err)
		}
		if r := s.Check(ctx, m, false); r.Breach != want || r.Error != "" {
			t.Errorf("%s: %+v", path, r)
		}
	}
	m := &Monitor{ProjectID: "p", Name: "u", Kind: "uptime", URL: srv.URL, Keyword: "missing"}
	_ = s.Normalize(m)
	if r := s.Check(ctx, m, false); !r.Breach || !strings.Contains(r.Message, "missing") {
		t.Errorf("keyword: %+v", r)
	}
	if len(pts) != 6 || pts[0].Name != "uptime_up" {
		t.Errorf("uptime points %v", pts)
	}
	// Local addresses are refused by default.
	s2, _, _ := newService(nil)
	m2 := &Monitor{ProjectID: "p", Name: "u", Kind: "uptime", URL: srv.URL}
	_ = s2.Normalize(m2)
	if r := s2.Check(ctx, m2, false); !r.Breach || !strings.Contains(r.Message, "allow_local") {
		t.Errorf("local check should be refused: %+v", r)
	}
}

func TestNormalize(t *testing.T) {
	s, _, _ := newService(nil)
	r := 95.0
	for name, m := range map[string]*Monitor{
		"no name":        {Kind: "metric", Query: "cpu"},
		"bad kind":       {Name: "x", Kind: "cron"},
		"metric no name": {Name: "x", Kind: "metric", Query: "service=a"},
		"bad url":        {Name: "x", Kind: "uptime", URL: "ftp://x"},
		"bad status":     {Name: "x", Kind: "uptime", URL: "https://x", ExpectStatus: "abc"},
		"recover wrong":  {Name: "x", Kind: "metric", Query: "cpu", Threshold: 90, Recover: &r},
		"interval tiny":  {Name: "x", Kind: "metric", Query: "cpu", IntervalSeconds: 1},
	} {
		if err := s.Normalize(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	d := &Dashboard{Name: "d", Panels: []Panel{{Title: "p", Query: "cpu", X: 8, W: 6}}}
	if err := s.NormalizeDashboard(d); err == nil {
		t.Error("a panel past the grid was accepted")
	}
	d = BuiltinService("p", "r1", "web", true)
	if err := s.NormalizeDashboard(d); err != nil {
		t.Errorf("built-in service dashboard invalid: %v", err)
	}
	if err := s.NormalizeDashboard(BuiltinProject("p")); err != nil {
		t.Errorf("built-in project dashboard invalid: %v", err)
	}
}

func TestQueryMonitor(t *testing.T) {
	s, tel, _ := newService(nil)
	ctx := context.Background()
	for _, q := range []string{"http rollup count", "http rollup histogram(total_duration)", "http{http_status>=500}", "htp rollup count", "metric cpu | sum ; metric memory | sum", "metric cpu | sum | compare 1d"} {
		err := s.Normalize(&Monitor{Name: "x", Kind: "query", Query: q})
		if ok := q == "http rollup count"; (err == nil) != ok {
			t.Errorf("%q: %v", q, err)
		}
	}
	m := &Monitor{ProjectID: "p", Name: "p95", Kind: "query", Query: "http rollup histogram(total_duration) | p95", Op: ">", Threshold: 500}
	if err := s.Normalize(m); err != nil {
		t.Fatal(err)
	}
	tel.value = 800
	if r := s.Check(ctx, m, false); !r.Breach || r.Value != 800 || !strings.Contains(r.Message, "800 ms") {
		t.Fatalf("p95 over: %+v", r)
	}
	tel.value = 100
	if r := s.Check(ctx, m, false); r.Breach {
		t.Fatalf("p95 under: %+v", r)
	}
	tel.none = true
	if r := s.Check(ctx, m, false); r.Breach || r.HasValue {
		t.Fatalf("no data: %+v", r)
	}
}

func TestQueryPanels(t *testing.T) {
	s, _, _ := newService(nil)
	for _, c := range []struct {
		kind, q string
		ok      bool
	}{
		{"heatmap", "http rollup histogram(total_duration)", true},
		{"histogram", "http{method=GET} rollup histogram(total_duration)", true},
		{"line", "http rollup histogram(total_duration) | p95", true},
		{"stat", "http rollup histogram(total_duration)", true},
		{"line", "metric cpu ; metric memory", true},
		{"line", "metric cpu ; http rollup histogram(total_duration) ; http", true}, // each takes what fits
		{"line", "metric cpu | compare 1d", true},
		{"line", "metric host_cpu_percent | max by node", true}, // who may read it is checked when the panel is shown
		{"stat", "metric cpu | compare 1d", true},
		{"stat", "metric cpu ; metric memory", false},
		{"stat", "metric memory & metric memory_limit", false},
		{"line", "metric cpu ; htp", false},
		{"logs", "http{http_status>=500}", true},
		{"heatmap", "http rollup count", false},
		{"line", "http rollup histogram(total_duration)", false},
		{"line", "http{http_status>=500}", false},
		{"line", "htp rollup count", false},
	} {
		d := &Dashboard{Name: "d", Panels: []Panel{{Title: "p", Kind: c.kind, Signal: "query", Query: c.q}}}
		if err := s.NormalizeDashboard(d); (err == nil) != c.ok {
			t.Errorf("%s %q: %v", c.kind, c.q, err)
		}
	}
	d := &Dashboard{Name: "d", Panels: []Panel{{Title: "p", Kind: "heatmap", Query: "cpu"}}}
	if err := s.NormalizeDashboard(d); err == nil {
		t.Error("a heatmap of a metric filter was accepted")
	}
	// a number panel whose saved query gained a graph must not stop its dashboard from being saved
	d = &Dashboard{Name: "d", Panels: []Panel{{Title: "p", Kind: "stat", Signal: "query", SavedQuery: "qry_1", Query: "metric cpu ; metric memory"}}}
	if err := s.NormalizeDashboard(d); err != nil || strings.Join(d.Panels[0].Views, ",") != "stat,stat" {
		t.Errorf("%v %v", err, d.Panels[0].Views)
	}
}
