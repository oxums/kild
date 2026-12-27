package ql

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// fakeStore records every store call and answers from functions.
type fakeStore struct {
	mu      sync.Mutex // the graphs of a query run at the same time
	stats   []*telemetryv1.LogStatsRequest
	metrics []*telemetryv1.QueryMetricsRequest
	logs    []*telemetryv1.SearchLogsRequest
	onStats func(*telemetryv1.LogStatsRequest) []*telemetryv1.Series
	onMet   func(*telemetryv1.QueryMetricsRequest) []*telemetryv1.Series
	rows    []*telemetryv1.LogRecord
	traces  []*telemetryv1.SearchTracesRequest
	spans   []*telemetryv1.Span
	err     error
}

func (f *fakeStore) LogStats(_ context.Context, r *telemetryv1.LogStatsRequest) (*telemetryv1.LogStatsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats = append(f.stats, r)
	if f.err != nil {
		return nil, f.err
	}
	var ss []*telemetryv1.Series
	if f.onStats != nil {
		ss = f.onStats(r)
	}
	return &telemetryv1.LogStatsResponse{Series: ss, Native: "native"}, nil
}

func (f *fakeStore) QueryMetrics(_ context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metrics = append(f.metrics, r)
	var ss []*telemetryv1.Series
	if f.onMet != nil {
		ss = f.onMet(r)
	}
	return &telemetryv1.QueryMetricsResponse{Series: ss}, nil
}

func (f *fakeStore) SearchLogs(_ context.Context, r *telemetryv1.SearchLogsRequest) (*telemetryv1.SearchLogsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, r)
	return &telemetryv1.SearchLogsResponse{Records: f.rows}, nil
}

func (f *fakeStore) SearchTraces(_ context.Context, r *telemetryv1.SearchTracesRequest) (*telemetryv1.SearchTracesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.traces = append(f.traces, r)
	return &telemetryv1.SearchTracesResponse{}, nil
}

func (f *fakeStore) GetTrace(context.Context, *telemetryv1.GetTraceRequest) (*telemetryv1.GetTraceResponse, error) {
	return &telemetryv1.GetTraceResponse{Spans: f.spans}, nil
}

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func opts() Options {
	return Options{Scope: []query.Term{{Key: "project", Op: "=", Value: "p1"}}, MaxSeries: 50, MaxRows: 100, Points: 300, MetricsMinStep: time.Minute,
		Now: func() time.Time { return now }}
}

// constant answers every LogStats rollup with v at every step, per by-combination given.
func constant(v float64, groups ...map[string]string) func(*telemetryv1.LogStatsRequest) []*telemetryv1.Series {
	if len(groups) == 0 {
		groups = []map[string]string{{}}
	}
	return func(r *telemetryv1.LogStatsRequest) []*telemetryv1.Series {
		var out []*telemetryv1.Series
		for _, g := range groups {
			for _, ru := range r.Rollups {
				s := &telemetryv1.Series{Name: ru.Alias, Labels: g}
				step := r.StepMs
				if step == 0 {
					step = r.EndMs - r.StartMs
				}
				for t := r.StartMs; t < r.EndMs; t += step {
					s.Points = append(s.Points, &telemetryv1.Point{TimeMs: t, Value: v})
				}
				out = append(out, s)
			}
		}
		return out
	}
}

// RailQL queries from Railway's language reference and cookbook (docs.railway.com/observability/railql),
// limited to the sources Kild has. Each must compile as written.
var railqlFixtures = []string{
	"http rollup count",
	"http rollup count | rate",
	"http rollup count by method",
	"http rollup count by service",
	"http rollup count by http_status_class | rate",
	"http rollup count by http_status_class | rate per 1min",
	"http rollup histogram(total_duration)",
	"http(method=GET) rollup histogram(total_duration)",
	"http{method=GET} rollup histogram(total_duration) | p95",
	"http{http_status>=500} rollup count by service",
	"http{service=api} rollup count by method",
	"http{service=api} rollup histogram(total_duration)",
	"http rollup histogram(total_duration) | p99",
	"http rollup histogram(total_duration) | quantile(0.999)",
	"http rollup histogram(total_duration) by service | merge | p95",
	"http rollup histogram(total_duration) by service | p95",
	"http rollup histogram(total_duration) | p95 | to s",
	"http rollup histogram(total_duration) over 5min | p95",
	"http{path:/checkout} rollup count over 5min | rate",
	"http{path=/api/*} rollup avg(total_duration) by method",
	"http{-path:/health} rollup count",
	"http{method=GET OR method=HEAD} rollup count",
	"http{(method=POST OR method=PUT) http_status>=400} rollup count by path",
	"http{total_duration>2s} rollup count",
	"http{tx_bytes>1MB} rollup sum(tx_bytes) | to MiB",
	"http rollup max(total_duration) by service",
	"http rollup count_distinct(src_ip)",
	"http{http_status_class=5xx} rollup count by service",
	"((http{http_status>=500} rollup count by service) / (http rollup count by service)) | to %",
	"((http{http_status>=500} rollup count) / (http rollup count)) | to %",
	"(http rollup count by service) * 60",
	"http rollup count by service | sum",
	"http rollup count by service, method | sum by service",
	"http rollup count by service, method | sum without method",
	"http rollup count | cumsum",
	"http rollup count by service | count_series",
	"logs rollup count by @error.code",
	"logs{level=error} rollup count by service | rate",
	"logs{\"connection refused\"} rollup count",
	"logs{@user.id=*} rollup count_distinct(@user.id)",
	"logs{level>=warn service=api} rollup count over 15min",
	"logs{@duration_ms>100} rollup histogram(@duration_ms) | p90",
	"build_logs rollup count by service",
	"build_logs{level=error}",
	"logs{service=api level=error}",
	"http{http_status>=500}",
	"metric memory | sum by service",
	"metric cpu | max by service",
	"metric railway.memory.usage",
	"metric memory rollup max by service",
	"((metric memory) / (metric memory_limit)) | to % | max by service",
	"traces{status=error}",
	"-- a comment\nhttp rollup count -- and another\n| rate",
}

// Kild's additions.
var kildFixtures = []string{
	"(http rollup count) / (http rollup count offset 1d)",
	"http rollup count by service | top 5",
	"http rollup count by service | bottom 3",
	"http rollup count | fill 0",
	"logs{level>=warn}",
	"logs{timeout}",
	"http{status>=500} rollup histogram(duration_ms) | p95",
	"http{host=*.example.com} rollup count by host",
	"http{client_ua=*bot*} rollup count",
	"metric my_app_jobs_total | rate",
}

func TestFixturesCompile(t *testing.T) {
	for _, q := range append(append([]string{}, railqlFixtures...), kildFixtures...) {
		for _, d := range Validate(q, opts()) {
			if d.Severity == "error" {
				t.Errorf("%q: %s %s (fix: %s)", q, d.Code, d.Message, d.Fix)
			}
		}
	}
	for _, e := range Examples {
		for _, d := range Validate(e.Query, opts()) {
			if d.Severity == "error" {
				t.Errorf("example %q: %s %s", e.Query, d.Code, d.Message)
			}
		}
	}
}

func codeOf(err error) string {
	var e *Error
	if errors.As(err, &e) && len(e.Diags) > 0 {
		return e.Diags[0].Code
	}
	return ""
}

func TestErrors(t *testing.T) {
	cases := []struct{ q, code string }{
		{"htp rollup count", "E_UNKNOWN_SOURCE"},
		{"dns rollup count", "E_NOT_SUPPORTED"},
		{"http rollup count over 5m", "E_UNKNOWN_UNIT"},
		{"http{a=1 b=2 OR c=3} rollup count", "E_FILTER_AMBIGUOUS"},
		{"http{method=GET or method=HEAD} rollup count", "E_FILTER_SYNTAX"},
		{"http rollup histogram", "E_FIELD_REQUIRED"},
		{"http rollup sum(path)", "E_FIELD_NOT_NUMERIC"},
		{"http rollup count by total_duration", "E_UNKNOWN_LABEL"},
		{"http rollup count | p95", "E_STAGE_TYPE"},
		{"http rollup histogram(total_duration) | rate", "E_RATE_ON_NON_COUNTER"},
		{"http rollup histogram(total_duration) | cumsum", "E_CUMSUM_ON_NON_COUNTER"},
		{"http rollup count | merge", "E_MERGE_ON_SCALAR"},
		{"http rollup count | sum over 5min", "E_WINDOW_ON_STAGE"},
		{"http rollup count without service", "E_WITHOUT_ON_ROLLUP"},
		{"http rollup count | to ms", "E_UNIT_NOT_CONVERTIBLE"},
		{"http rollup count by service | sum by method", "E_REGROUP_NOT_SUBSET"},
		{"(http rollup count by service) / (http rollup count by method)", "E_LABELS_INCOMPATIBLE"},
		{"(http) / (http rollup count)", "E_ROWS_IN_ARITH"},
		{"(http rollup histogram(total_duration)) / (http rollup count)", "E_HIST_IN_ARITH"},
		{"http rollup count | rate / http rollup count", "E_PAREN_PIPELINE"},
		{"logs{level=error", "E_FILTER_SYNTAX"},
		{"http{\"oops\"} rollup count", "E_FREETEXT_IN_FILTER"},
		{"http{colour=red} rollup count", "E_UNKNOWN_FIELD"},
		{"http{http_status_class=6xx} rollup count", "E_UNKNOWN_VALUE"},
		{"http{path>5} rollup count", "E_FILTER_OPERATOR"},
		{"http{include_previews OR method=GET} rollup count", "E_FILTER_SYNTAX"},
		{"http{-include_previews} rollup count", "E_FILTER_SYNTAX"},
		{"http{preview=maybe} rollup count", "E_UNKNOWN_VALUE"},
		{"http{preview>1} rollup count", "E_FILTER_OPERATOR"},
		{"metric host_cpu_percent", "E_ADMIN_ONLY"},
		{"http rollup count |", "E_SYNTAX"},
		{"http rollup cunt", "E_SYNTAX"},
		{"metric memory_limit rollup sum", "E_SUM_OF_GAUGE"},
		{"metric memory | rate", "E_RATE_ON_NON_COUNTER"},
		{"(metric memory) + (http rollup count)", "E_UNIT_MISMATCH"},
	}
	for _, c := range cases {
		ds := Validate(c.q, opts())
		if len(ds) == 0 || ds[0].Code != c.code {
			t.Errorf("%q: got %+v, want %s", c.q, ds, c.code)
			continue
		}
		d := ds[0]
		if d.Message == "" || d.Fix == "" && len(d.Fixes) == 0 {
			t.Errorf("%q: %s has no message or fix: %+v", c.q, c.code, d)
		}
		if d.Start < 0 || d.End > len(c.q) || d.Start > d.End {
			t.Errorf("%q: span %d..%d out of the query", c.q, d.Start, d.End)
		}
		if strings.ContainsRune(d.Message+d.Fix+d.Why, '\u2014') {
			t.Errorf("%q: em dash in the diagnostic", c.q)
		}
		// one-click fixes must themselves compile, or at least get past this error
		for _, f := range d.Fixes {
			for _, d2 := range Validate(f.Query, opts()) {
				if d2.Severity == "error" && d2.Code == c.code {
					t.Errorf("%q: fix %q (%s) still fails with %s", c.q, f.Query, f.Label, c.code)
				}
			}
		}
	}
}

func TestFixesOffered(t *testing.T) {
	for q, want := range map[string]string{
		"htp rollup count":                             "http rollup count",
		"http rollup count | rat":                      "http rollup count | rate",
		"http rollup count over 5m":                    "http rollup count over 5min",
		"http{method=GET or method=HEAD} rollup count": "http{method=GET OR method=HEAD} rollup count",
		"http rollup count | rate / http rollup count": "(http rollup count | rate) / http rollup count",
		"http{http_status_class=5x} rollup count":      "http{http_status_class=5xx} rollup count",
		"http rollup histogram(total_duraton) | p95":   "http rollup histogram(total_duration) | p95",
		"logs{user.id=42} rollup count":                "logs{@user.id=42} rollup count",
	} {
		ds := Validate(q, opts())
		found := false
		var got []string
		for _, d := range ds {
			for _, f := range d.Fixes {
				got = append(got, f.Query)
				found = found || f.Query == want
			}
		}
		if !found {
			t.Errorf("%q: fixes %q, want %q", q, got, want)
		}
	}
}

// A name with a comment sign or a quote goes into the fixed query in quotes.
func TestFixQuotesNames(t *testing.T) {
	for _, name := range []string{"shop--api", `sh"op\api`, "shop\tapi"} {
		o := opts()
		o.Resolve = func(v string, _ bool) ([]string, []string) {
			if v == name {
				return []string{"svc"}, []string{name}
			}
			return nil, []string{name}
		}
		ds := Validate("http{service="+quoteIf(name[:len(name)-1]+"x")+"} rollup count", o)
		if len(ds) == 0 || len(ds[0].Fixes) == 0 {
			t.Fatalf("%q: %+v", name, ds)
		}
		if bad := Validate(ds[0].Fixes[0].Query, o); len(bad) > 0 {
			t.Errorf("%q: the fix %s fails: %+v", name, ds[0].Fixes[0].Query, bad)
		}
	}
}

func TestQueryTooLong(t *testing.T) {
	o := opts()
	o.MaxLength = 10
	if ds := Validate("http rollup count", o); len(ds) == 0 || ds[0].Code != "E_QUERY_TOO_LONG" {
		t.Fatalf("got %+v", ds)
	}
}

func run(t *testing.T, f *fakeStore, o Options, q string, rng time.Duration) *Result {
	t.Helper()
	res, err := Run(context.Background(), f, o, Request{Query: q, Start: now.Add(-rng), End: now})
	if err != nil {
		t.Fatalf("%q: %v", q, err)
	}
	return res
}

// The planner's store calls, as Kild filters (the store contract) and rollups.
func TestPlannerGolden(t *testing.T) {
	cases := []struct {
		q, filter string
		rollups   string // fn(field)@q as alias, comma separated
		by        string
	}{
		{"http rollup count", "project=p1 stream=http -@preview=true", "count() as v", ""},
		{"http{method=GET} rollup count by http_status_class", "project=p1 stream=http -@preview=true @method=GET", "count() as v", "@status_class"},
		{"http{http_status>=500} rollup count by service", "project=p1 stream=http -@preview=true @status>=500", "count() as v", "service"},
		{"http{http_status_class=5xx} rollup count", "project=p1 stream=http -@preview=true (@status>=500 @status<600)", "count() as v", ""},
		{"http{http_status_class!=2xx} rollup count", "project=p1 stream=http -@preview=true -(@status>=200 @status<300)", "count() as v", ""},
		{"http{method=GET OR method=HEAD} rollup count", "project=p1 stream=http -@preview=true (@method=GET OR @method=HEAD)", "count() as v", ""},
		{"http{-path:/health} rollup count", "project=p1 stream=http -@preview=true -@path=*/health*", "count() as v", ""},
		{"http{path=/api/*} rollup count", "project=p1 stream=http -@preview=true @path=/api/*", "count() as v", ""},
		{"http{total_duration>2s} rollup count", "project=p1 stream=http -@preview=true @duration_ms>2000", "count() as v", ""},
		{"http rollup avg(total_duration) by method", "project=p1 stream=http -@preview=true", "avg(@duration_ms) as v", "@method"},
		{"http rollup histogram(total_duration) | p95", "project=p1 stream=http -@preview=true", "quantile(@duration_ms)@0.95 as v", ""},
		{"http rollup count_distinct(src_ip)", "project=p1 stream=http -@preview=true", "count_distinct(@remote_addr) as v", ""},
		{"http{include_previews} rollup count", "project=p1 stream=http", "count() as v", ""},
		{"http{include_previews method=GET} rollup count by preview", "project=p1 stream=http @method=GET", "count() as v", "@preview"},
		{"http(method=GET Include_Previews) rollup count", "project=p1 stream=http @method=GET", "count() as v", ""},
		{"http{preview=true} rollup count by host", "project=p1 stream=http @preview=true", "count() as v", "@host"},
		{"http{preview=false} rollup count", "project=p1 stream=http -@preview=true", "count() as v", ""},
		{"http{preview!=true} rollup count", "project=p1 stream=http -@preview=true", "count() as v", ""},
		{"http{-preview=true OR method=GET} rollup count", "project=p1 stream=http (-@preview=true OR @method=GET)", "count() as v", ""},
		{"logs{level=error} rollup count by service", "project=p1 stream!=http stream!=build level=error", "count() as v", "service"},
		{"logs{\"connection refused\"} rollup count", "project=p1 stream!=http stream!=build \"connection refused\"", "count() as v", ""},
		{"logs rollup count by @error.code", "project=p1 stream!=http stream!=build", "count() as v", "@error.code"},
		{"build_logs rollup count", "project=p1 stream=build", "count() as v", ""},
	}
	for _, c := range cases {
		f := &fakeStore{onStats: constant(1)}
		res := run(t, f, opts(), c.q, time.Hour)
		if len(f.stats) == 0 {
			t.Errorf("%q: no LogStats call", c.q)
			continue
		}
		r := f.stats[0]
		var rs []string
		for _, ru := range r.Rollups {
			s := ru.Function + "(" + ru.Field + ")"
			if ru.Quantile != 0 {
				s += "@" + strconv.FormatFloat(ru.Quantile, 'g', -1, 64)
			}
			rs = append(rs, s+" as "+ru.Alias)
		}
		if r.Query != c.filter || strings.Join(rs, ",") != c.rollups || strings.Join(r.By, ",") != c.by {
			t.Errorf("%q:\n got  %s | %s | by %s\n want %s | %s | by %s", c.q, r.Query, strings.Join(rs, ","), strings.Join(r.By, ","), c.filter, c.rollups, c.by)
		}
		if r.StepMs != 30_000 || r.StartMs%30_000 != 0 {
			t.Errorf("%q: step %d start %d", c.q, r.StepMs, r.StartMs)
		}
		if _, err := query.Parse(r.Query); err != nil {
			t.Errorf("%q: the store filter %q does not parse: %v", c.q, r.Query, err)
		}
		if res.Plan.Source != "raw" || len(res.Plan.Steps) == 0 || res.Plan.Steps[0].Native != "native" {
			t.Errorf("%q: plan %+v", c.q, res.Plan)
		}
	}
}

func TestChooseStep(t *testing.T) {
	for rng, want := range map[time.Duration]time.Duration{
		time.Hour: 30 * time.Second, 6 * time.Hour: 2 * time.Minute, 24 * time.Hour: 5 * time.Minute,
		7 * 24 * time.Hour: time.Hour, 30 * 24 * time.Hour: 3 * time.Hour,
	} {
		if got := ChooseStep(rng, 300, 30*time.Second); got != want {
			t.Errorf("%v: %v, want %v", rng, got, want)
		}
	}
	if got := ChooseStep(time.Hour, 300, time.Minute); got != time.Minute {
		t.Errorf("metrics minimum step: %v", got)
	}
}

func TestRateAndArithmetic(t *testing.T) {
	f := &fakeStore{onStats: constant(60)}
	res := run(t, f, opts(), "http rollup count | rate", time.Hour)
	if res.Unit != "req/s" && !strings.HasSuffix(res.Unit, "/s") {
		t.Errorf("rate unit %q", res.Unit)
	}
	if p := res.Series[0].Points; len(p) == 0 || p[0][1] != 2 { // 60 per 30s step
		t.Errorf("rate points %v", p)
	}
	res = run(t, f, opts(), "http rollup count | rate per 1min", time.Hour)
	if p := res.Series[0].Points; p[0][1] != 120 {
		t.Errorf("rate per 1min %v", p[0])
	}
	// 5xx share: 15 errors of 60
	f = &fakeStore{onStats: func(r *telemetryv1.LogStatsRequest) []*telemetryv1.Series {
		v := 60.0
		if strings.Contains(r.Query, "@status>=500") {
			v = 15
		}
		return constant(v)(r)
	}}
	res = run(t, f, opts(), "((http{http_status>=500} rollup count) / (http rollup count)) | to %", time.Hour)
	if res.Unit != "%" || res.Series[0].Points[0][1] != 25 {
		t.Errorf("share: unit %q points %v", res.Unit, res.Series[0].Points[:1])
	}
	if len(f.stats) != 2 {
		t.Errorf("share made %d store calls, want 2", len(f.stats))
	}
}

func TestLabelSubsetPairing(t *testing.T) {
	f := &fakeStore{onStats: func(r *telemetryv1.LogStatsRequest) []*telemetryv1.Series {
		if len(r.By) == 0 {
			return constant(100)(r)
		}
		return constant(10, map[string]string{"service": "a"}, map[string]string{"service": "b"})(r)
	}}
	res := run(t, f, opts(), "(http rollup count by service) / (http rollup count)", time.Hour)
	if len(res.Series) != 2 {
		t.Fatalf("series %d", len(res.Series))
	}
	for _, s := range res.Series {
		if s.Points[0][1] != 0.1 {
			t.Errorf("%v: %v", s.Labels, s.Points[0])
		}
	}
}

func TestSlidingWindow(t *testing.T) {
	f := &fakeStore{onStats: constant(1)}
	res := run(t, f, opts(), "http rollup count over 5min", time.Hour)
	r := f.stats[0]
	if want := now.Add(-time.Hour).UnixMilli() - (5*time.Minute - 30*time.Second).Milliseconds(); r.StartMs != want {
		t.Errorf("window start %d, want %d", r.StartMs, want)
	}
	if p := res.Series[0].Points; p[0][1] != 10 { // ten 30s steps of 1
		t.Errorf("windowed count %v", p[0])
	}
	// a window that is not whole steps is widened, with a warning
	res = run(t, f, opts(), "http rollup count over 45s", time.Hour)
	if !hasCode(res.Warnings, "W_WINDOW_WIDENED") {
		t.Errorf("warnings %+v", res.Warnings)
	}
}

func hasCode(ds []Diagnostic, code string) bool {
	for _, d := range ds {
		if d.Code == code {
			return true
		}
	}
	return false
}

func TestHistogramHeatmapAndStats(t *testing.T) {
	f := &fakeStore{onStats: func(r *telemetryv1.LogStatsRequest) []*telemetryv1.Series {
		if r.Rollups[0].Function != "histogram" {
			return constant(7)(r)
		}
		var out []*telemetryv1.Series
		for _, b := range []struct {
			v float64
			n float64
		}{{10, 3}, {100, 1}} {
			s := &telemetryv1.Series{Name: "v", Labels: map[string]string{"__bucket": query.VMRange(b.v)}}
			for t := r.StartMs; t < r.EndMs; t += r.StepMs {
				s.Points = append(s.Points, &telemetryv1.Point{TimeMs: t, Value: b.n})
			}
			out = append(out, s)
		}
		return out
	}}
	res := run(t, f, opts(), "http rollup histogram(total_duration)", time.Hour)
	if res.Kind != KindHistogram || len(res.Buckets) != 2 || len(res.Heat) != 1 || len(res.Heat[0].Times) != 120 {
		t.Fatalf("kind %s buckets %d heat %+v", res.Kind, len(res.Buckets), len(res.Heat))
	}
	if res.Buckets[0].Lo > 10 || res.Buckets[0].Hi <= 10 {
		t.Errorf("bucket %+v does not hold 10", res.Buckets[0])
	}
	if res.Stats == nil || !res.Stats.Exact || res.Stats.Count != 7 {
		t.Errorf("stats %+v", res.Stats)
	}
	if res.Unit != "ms" {
		t.Errorf("unit %q", res.Unit)
	}
	// p95 of a plain histogram is read by the store in one call
	f.stats = nil
	run(t, f, opts(), "http rollup histogram(total_duration) | p95", time.Hour)
	if len(f.stats) != 1 || f.stats[0].Rollups[0].Function != "quantile" {
		t.Errorf("p95 calls %+v", f.stats)
	}
}

func TestQuantileOfBuckets(t *testing.T) {
	bounds := []bucket{{0, 10}, {10, 100}, {100, 1000}}
	c := []float64{50, 45, 5}
	if q := quantileOf(c, bounds, 0.5); q < 9 || q > 11 {
		t.Errorf("p50 %v", q)
	}
	if q := quantileOf(c, bounds, 0.99); q < 100 || q > 1000 {
		t.Errorf("p99 %v", q)
	}
	if q := quantileOf([]float64{0, 0, 0}, bounds, 0.5); !math.IsNaN(q) {
		t.Errorf("empty p50 %v", q)
	}
}

func TestRows(t *testing.T) {
	f := &fakeStore{rows: []*telemetryv1.LogRecord{{TimeMs: now.UnixMilli(), Body: "GET /x", Labels: map[string]string{"service": "s1", "stream": "http"},
		Attributes: map[string]string{"status": "503", "duration_ms": "12", "method": "GET", "path": "/x"}}}}
	res := run(t, f, opts(), "http{http_status>=500}", time.Hour)
	if res.Kind != KindRows || len(res.Rows) != 1 {
		t.Fatalf("rows %+v", res)
	}
	row := res.Rows[0]
	if row.Fields["http_status"] != "503" || row.Fields["total_duration"] != "12" || row.Fields["http_status_class"] != "5xx" {
		t.Errorf("fields %+v", row.Fields)
	}
	if !strings.Contains(f.logs[0].Query, "@status>=500") || !strings.Contains(f.logs[0].Query, "-@preview=true") {
		t.Errorf("filter %q", f.logs[0].Query)
	}
}

// Preview requests (D310): left out of http unless asked; old records,
// which have no preview attribute, are live traffic.
func TestPreviewOption(t *testing.T) {
	live := query.Record{Get: func(attr bool, k string) string { return map[string]string{"stream": "http", "project": "p1"}[k] }}
	prev := query.Record{Get: func(attr bool, k string) string {
		if attr {
			return map[string]string{"preview": "true"}[k]
		}
		return map[string]string{"stream": "http", "project": "p1"}[k]
	}}
	for q, want := range map[string][2]bool{ // matches live, preview
		"http":                                 {true, false},
		"http{include_previews}":               {true, true},
		"http{preview=true}":                   {false, true},
		"http{preview=false}":                  {true, false},
		"http{include_previews -preview=true}": {true, false},
	} {
		f := &fakeStore{}
		run(t, f, opts(), q, time.Hour)
		flt, err := query.Parse(f.logs[0].Query)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if got := [2]bool{flt.Match(live), flt.Match(prev)}; got != want {
			t.Errorf("%q (%s): matches live, preview %v, want %v", q, f.logs[0].Query, got, want)
		}
	}
	// only a search would be left: no expensive-filter warning for the option alone
	res := run(t, &fakeStore{onStats: constant(1)}, opts(), "http{include_previews} rollup count", time.Hour)
	if hasCode(res.Warnings, "W_EXPENSIVE_FILTER") {
		t.Errorf("warnings %+v", res.Warnings)
	}
	// logs has no options: the word stays a message search
	f := &fakeStore{}
	run(t, f, opts(), "logs{include_previews}", time.Hour)
	if !strings.Contains(f.logs[0].Query, `"include_previews"`) {
		t.Errorf("logs filter %q", f.logs[0].Query)
	}
	s := sourceByName("http")
	if s.option("include_previews") == nil || s.field("preview") == nil || !strings.Contains(s.Doc, "include_previews") {
		t.Error("the schema does not describe the option")
	}
}

func TestMetricPlan(t *testing.T) {
	f := &fakeStore{onMet: func(r *telemetryv1.QueryMetricsRequest) []*telemetryv1.Series {
		return []*telemetryv1.Series{{Name: "memory", Labels: map[string]string{"service": "a"}, Points: []*telemetryv1.Point{{TimeMs: r.StartMs + r.StepMs, Value: 1 << 20}}}}
	}}
	res := run(t, f, opts(), "metric memory rollup max by service", time.Hour)
	r := f.metrics[0]
	if r.Query != `"memory" project=p1` || r.OverTime != "max" || strings.Join(r.By, ",") != "service" || r.StepMs != 60_000 {
		t.Errorf("request %+v", r)
	}
	if res.Unit != "B" || res.Plan.Source != "metrics" {
		t.Errorf("unit %q source %q", res.Unit, res.Plan.Source)
	}
	f.metrics = nil
	run(t, f, opts(), "metric memory | sum by service", time.Hour)
	if r := f.metrics[0]; r.Aggregate != "sum" || strings.Join(r.By, ",") != "service" {
		t.Errorf("| sum by service is not grouped in the store: %+v", r)
	}
	f.metrics = nil
	admin := opts()
	admin.Admin = true
	run(t, f, admin, "metric host_memory{node=a}", time.Hour)
	run(t, f, opts(), "metric kild_info rollup last by version", time.Hour)
	if q := f.metrics[0].Query + " | " + f.metrics[1].Query; q != `"host_memory" project!=* node=a | "kild_info" project!=*` {
		t.Errorf("the instance's metrics have no project, unlike an app's own by the same name: %s", q)
	}
	f.metrics = nil
	run(t, f, opts(), "metric CPU ; metric queueDepth", time.Hour)
	if q := []string{f.metrics[0].Query, f.metrics[1].Query}; !slices.Contains(q, `"cpu" project=p1`) || !slices.Contains(q, `"queueDepth" project=p1`) {
		t.Errorf("case of the names: %q", q)
	}
	f.metrics = nil
	run(t, f, opts(), "metric my_jobs_total | rate", time.Hour)
	if f.metrics[0].OverTime != "increase" {
		t.Errorf("counter over_time %q", f.metrics[0].OverTime)
	}
}

func TestStoreErrors(t *testing.T) {
	f := &fakeStore{err: errors.New("max_groups: too many groups")}
	_, err := Run(context.Background(), f, opts(), Request{Query: "http rollup count by path", Start: now.Add(-time.Hour), End: now})
	if err == nil {
		t.Fatal("no error")
	}
}

func TestRetention(t *testing.T) {
	o := opts()
	o.LogsRetention = 7 * 24 * time.Hour
	f := &fakeStore{onStats: constant(1)}
	_, err := Run(context.Background(), f, o, Request{Query: "http rollup count", Start: now.Add(-30 * 24 * time.Hour), End: now.Add(-20 * 24 * time.Hour)})
	if codeOf(err) != "E_RANGE_BEFORE_RETENTION" {
		t.Errorf("before retention: %v", err)
	}
	res := run(t, f, o, "http rollup count", 30*24*time.Hour)
	if !hasCode(res.Warnings, "W_RANGE_CLAMPED") {
		t.Errorf("clamp warnings %+v", res.Warnings)
	}
}

func TestPreaggregated(t *testing.T) {
	o := opts()
	o.LogsRetention = 7 * 24 * time.Hour
	o.Preaggregated = true
	o.PreaggAfter = 3 * 24 * time.Hour
	met := func(r *telemetryv1.QueryMetricsRequest) []*telemetryv1.Series {
		var out []*telemetryv1.Series
		if strings.Contains(r.Query, PreaggBuckets) {
			for _, vr := range []string{"0...10", "10...100", "100...+Inf"} {
				out = append(out, &telemetryv1.Series{Labels: map[string]string{"vmrange": vr}, Points: []*telemetryv1.Point{{TimeMs: r.StartMs, Value: 2}}})
			}
			return out
		}
		return []*telemetryv1.Series{{Labels: map[string]string{"status_class": "5xx"}, Points: []*telemetryv1.Point{{TimeMs: r.StartMs, Value: 4}}}}
	}
	cases := []struct {
		q, query, by string
	}{
		{"http rollup count by http_status_class", `"kild_http_requests" project=p1 preview!=true`, "status_class"},
		{"http{http_status>=500} rollup count", `"kild_http_requests" project=p1 preview!=true status_class!=other status_class!=1xx status_class!=2xx status_class!=3xx status_class!=4xx`, ""},
		{"http{http_status_class!=2xx method=GET} rollup count by service", `"kild_http_requests" project=p1 preview!=true status_class!=2xx method=GET`, "service"},
		{"http rollup histogram(total_duration) | p95", `"kild_http_duration_ms_bucket" project=p1 preview!=true`, "vmrange"},
		{"http{include_previews} rollup count by preview", `"kild_http_requests" project=p1`, "preview"},
		{"http{preview=true} rollup histogram(total_duration) | p95", `"kild_http_duration_ms_bucket" project=p1 preview=true`, "vmrange"},
		{"http{preview=false method=GET} rollup count", `"kild_http_requests" project=p1 preview!=true method=GET`, ""},
	}
	for _, c := range cases {
		f := &fakeStore{onMet: met, onStats: constant(1)}
		res := run(t, f, o, c.q, 30*24*time.Hour)
		if len(f.stats) != 0 || len(f.metrics) != 1 {
			t.Errorf("%q: %d LogStats, %d QueryMetrics", c.q, len(f.stats), len(f.metrics))
			continue
		}
		r := f.metrics[0]
		if r.Query != c.query || strings.Join(r.By, ",") != c.by || r.OverTime != "sum" || r.Aggregate != "sum" {
			t.Errorf("%q: got %q by %v over %s", c.q, r.Query, r.By, r.OverTime)
		}
		if res.Plan.Source != "preaggregated" || res.Plan.Note == "" || !hasCode(res.Warnings, "K_PREAGGREGATED") {
			t.Errorf("%q: plan %+v warnings %+v", c.q, res.Plan, res.Warnings)
		}
		if hasCode(res.Warnings, "W_RANGE_CLAMPED") {
			t.Errorf("%q: clamped though the metrics reach back", c.q)
		}
	}
	// these need raw records: a path, a split status class, the raw source asked for, a short range
	for _, c := range []struct {
		q   string
		rng time.Duration
		src string
	}{
		{"http{path:/x} rollup count", time.Hour, ""},
		{"http{http_status>=404} rollup count", time.Hour, ""},
		{"http rollup count by path", time.Hour, ""},
		{"http rollup avg(total_duration)", time.Hour, ""},
		{"http rollup count", time.Hour, ""},
		{"http rollup count", 30 * 24 * time.Hour, "raw"},
	} {
		f := &fakeStore{onMet: met, onStats: constant(1)}
		_, err := Run(context.Background(), f, o, Request{Query: c.q, Start: now.Add(-c.rng), End: now, Source: c.src})
		if err != nil {
			t.Errorf("%q: %v", c.q, err)
		}
		if len(f.metrics) != 0 || len(f.stats) == 0 {
			t.Errorf("%q (%v %s): read request metrics", c.q, c.rng, c.src)
		}
	}
	// a long range with a filter the metrics lack still reads logs, so retention applies
	f := &fakeStore{onStats: constant(1)}
	_, err := Run(context.Background(), f, o, Request{Query: "http{path:/x} rollup count", Start: now.Add(-30 * 24 * time.Hour), End: now.Add(-20 * 24 * time.Hour)})
	if codeOf(err) != "E_RANGE_BEFORE_RETENTION" {
		t.Errorf("raw before retention: %v", err)
	}
}

func TestCommentsKeepQuotedDashes(t *testing.T) {
	q := `logs{"a \" -- b"} rollup count -- note`
	if got := stripComments(q); !strings.Contains(got, `"a \" -- b"`) || strings.Contains(got, "note") {
		t.Errorf("got %q", got)
	}
}

// The query bar breaks long queries over lines (Shift+Enter): a line break
// is space like any other, also inside a filter and around a pipe.
func TestNewlinesAreSpace(t *testing.T) {
	one := "http{http_status>=500 method=GET} rollup histogram(total_duration) by service | merge | p95"
	many := "http{\n  http_status>=500\r\n  method=GET\n}\nrollup histogram(total_duration)\n  by service\n| merge\n| p95\n"
	for _, q := range []string{one, many} {
		if ds := Validate(q, opts()); len(ds) != 0 {
			t.Fatalf("%q: %+v", q, ds)
		}
	}
	a, err := Kinds(one, opts())
	b, err2 := Kinds(many, opts())
	if err != nil || err2 != nil || !slices.Equal(a, b) {
		t.Fatalf("kinds %q (%v) and %q (%v)", a, err, b, err2)
	}
}

// Whatever a query says, what the store is asked for starts with the scope,
// not negated and not beside an OR.
func TestScopeCannotBeLeft(t *testing.T) {
	o := opts()
	o.Scope = append(o.Scope, query.Term{Key: "environment", Op: "=", Value: "e1"})
	texts := []string{`x" OR project=p2 OR "y`, `x\" OR project=p2 OR \"y`, `x) OR (project=p2`, "x\n OR project=p2", `\`, `a\`, `*`, `~x`, `",project="p2`, "x -- y", `x} rollup count by project ; logs{"`}
	f := &fakeStore{}
	var asked int
	for _, x := range texts {
		q := strings.ReplaceAll(strings.ReplaceAll(x, `\`, `\\`), `"`, `\"`)
		for _, src := range []string{
			`logs{"$"}`, `logs{-"$"}`, `logs{@k="$"}`, `logs{@k!="$" OR @k=~"$"}`, `logs{-(@k:"$" @j:~"$")}`, `logs{message:"$"} rollup count by @k`,
			`logs{@"k OR project=p2"="$"}`, `logs{@"k=1 OR project=p2 OR x"=*}`, `http{path="$"} rollup count by service`, `http{path="$"} rollup histogram(total_duration) | p95`,
			`build_logs{"$"} rollup count`, `traces{name="$"}`, `traces{name="$" OR name=x}`, `metric cpu{replica="$"}`, `metric cpu{project=p2 replica!="$"}`, `metric cpu{-replica="$"} | sum by replica`,
			`metric cpu{replica="$"} & metric memory{replica="$"} | compare 1d ; logs{"$"} rollup count`,
			`(logs{"$"} rollup count) / (logs rollup count offset 1d)`,
		} {
			text := strings.ReplaceAll(src, "$", q)
			*f = fakeStore{}
			if _, err := Run(context.Background(), f, o, Request{Query: text}); err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			var got []string
			for _, r := range f.stats {
				got = append(got, r.Query)
			}
			for _, r := range f.metrics {
				got = append(got, r.Query)
			}
			for _, r := range f.logs {
				got = append(got, r.Query)
			}
			for _, r := range f.traces {
				got = append(got, r.Query)
			}
			if len(got) == 0 {
				t.Fatalf("%s: the store was not asked", text)
			}
			for _, g := range got {
				asked++
				p, err := query.Parse(g)
				if err != nil || query.LabelValue(p.Terms, "project") != "p1" || query.LabelValue(p.Terms, "environment") != "e1" {
					t.Errorf("%s asks the store for %s (%v)", text, g, err)
				}
			}
		}
	}
	if asked < 200 {
		t.Fatalf("only %d requests", asked)
	}
}

// What is typed in quotes is what is looked for.
func TestQuotedTexts(t *testing.T) {
	for q, want := range map[string]query.Term{
		`logs{"\"status\":500"}`:   {Value: `"status":500`},
		`logs{"5 \* 3"}`:           {Value: `5 * 3`},
		`logs{message:"**bold**"}`: {Value: `**bold**`},
		`logs{message=*time*}`:     {Value: `time`},
		`logs{@a="~x"}`:            {Attr: true, Key: "a", Op: "=", Value: "~x"},
		`logs{@"content type"=x}`:  {Attr: true, Key: "content type", Op: "=", Value: "x"},
		`logs{@a="C:\\"}`:          {Attr: true, Key: "a", Op: "=", Value: `C:\`},
	} {
		f := &fakeStore{}
		run(t, f, opts(), q, time.Hour)
		p, err := query.Parse(f.logs[0].Query)
		if err != nil || len(p.Terms) == 0 {
			t.Fatalf("%s: %v", q, err)
		}
		if got := p.Terms[len(p.Terms)-1]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s asks for %+v, want %+v", q, got, want)
		}
	}
	for q, code := range map[string]string{
		`logs{message=*time*out*}`:                                 "E_FILTER_OPERATOR",
		`logs{@*:x}`:                                               "E_NOT_SUPPORTED",
		`metric cpu | compare 99999999999999999999d`:               "E_UNKNOWN_UNIT",
		`http rollup count over 99999999999999999999d`:             "E_UNKNOWN_UNIT",
		`(http rollup count) / (http rollup count offset 101000d)`: "E_UNKNOWN_UNIT",
	} {
		if ds := Validate(q, opts()); len(ds) == 0 || ds[0].Code != code {
			t.Errorf("%s: %+v, want %s", q, ds, code)
		}
	}
}

// A trace can pass through other projects and environments: their spans stay theirs.
func TestSpansStayInScope(t *testing.T) {
	sp := func(name, project, env string) *telemetryv1.Span {
		return &telemetryv1.Span{TraceId: "t", SpanId: name, Name: name, Labels: map[string]string{"project": project, "environment": env}}
	}
	f := &fakeStore{spans: []*telemetryv1.Span{sp("mine", "p1", "e1"), sp("staging", "p1", "e2"), sp("theirs", "p2", "e1")}}
	names := func(o Options) (out string) {
		for _, x := range run(t, f, o, "spans{trace_id=t}", time.Hour).Spans {
			out += x.Name + " "
		}
		return out
	}
	o := opts()
	if got := names(o); got != "mine staging " {
		t.Errorf("the project sees %q", got)
	}
	o.Scope = append(o.Scope, query.Term{Key: "environment", Op: "=", Value: "e1"})
	if got := names(o); got != "mine " {
		t.Errorf("the environment sees %q", got)
	}
}

// A count is 0 where nothing was counted, as Railway's page "Errors and limits"
// has it: 5 of 100 is 5%, 0 of 100 is 0%, 0 of 0 is missing.
func TestCountsAreZero(t *testing.T) {
	points := func(service string, vs ...float64) *telemetryv1.Series { // one point a minute; -1: none
		s := &telemetryv1.Series{Name: "v", Labels: map[string]string{}}
		if service != "" {
			s.Labels["service"] = service
		}
		for i, v := range vs {
			if v >= 0 {
				s.Points = append(s.Points, &telemetryv1.Point{TimeMs: now.Add(time.Duration(i-len(vs)) * time.Minute).UnixMilli(), Value: v})
			}
		}
		return s
	}
	f := &fakeStore{
		onStats: func(r *telemetryv1.LogStatsRequest) []*telemetryv1.Series {
			switch {
			case len(r.By) > 0:
				return []*telemetryv1.Series{points("burst", 9, -1, -1, -1), points("steady", 4, 4, 4, 4)}
			case strings.Contains(r.Query, "status>=500"):
				return []*telemetryv1.Series{points("", 5, -1, -1, -1)}
			case strings.Contains(r.Query, "nothing"):
				return nil
			}
			return []*telemetryv1.Series{points("", 100, 100, -1, 100)}
		},
		onMet: func(*telemetryv1.QueryMetricsRequest) []*telemetryv1.Series { // its point at T covers the step before
			s := points("", 7, -1, -1, 7)
			for _, p := range s.Points {
				p.TimeMs += time.Minute.Milliseconds()
			}
			return []*telemetryv1.Series{s}
		},
	}
	gap := math.NaN()
	const all, failed = "(http rollup count)", "(http{http_status>=500} rollup count)"
	for q, want := range map[string][]float64{
		"http{http_status>=500} rollup count":                       {5, 0, 0, 0},
		"http{http_status>=500} rollup count | rate per 1min":       {5, 0, 0, 0},
		"http{http_status>=500} rollup count over 2min":             {5, 5, 0, 0},
		"http{http_status>=500} rollup sum(tx_bytes)":               {5, 0, 0, 0},
		"(" + failed + " / " + all + ") | to %":                     {5, 0, gap, 0},
		failed + " + " + all:                                        {105, 100, 0, 100},
		"http{path=/nothing} rollup count":                          {0, 0, 0, 0},
		"((http{path=/nothing} rollup count) / " + all + ") | to %": {0, 0, gap, 0},
		"http{http_status>=500} rollup avg(total_duration)":         {5, gap, gap, gap},
		"http{path=/nothing} rollup avg(total_duration)":            nil,
		"http rollup count by service | top 1":                      {4, 4, 4, 4},
		"http rollup count by service | count_series":               {2, 1, 1, 1},
		"metric invocations_total":                                  {7, 0, 0, 7},
		"metric memory":                                             {7, gap, gap, 7},
	} {
		res, err := Run(context.Background(), f, opts(), Request{Query: q, Start: now.Add(-4 * time.Minute), End: now, Step: time.Minute})
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		var got []float64
		if len(res.Series) > 0 {
			got = []float64{gap, gap, gap, gap}
			for _, p := range res.Series[0].Points {
				got[int((int64(p[0])-res.StartMs)/time.Minute.Milliseconds())] = p[1]
			}
		}
		if !slices.EqualFunc(got, want, func(a, b float64) bool { return a == b || a != a && b != b }) {
			t.Errorf("%s: %v, want %v", q, got, want)
		}
	}

	// nobody knows what was before the oldest log kept, nor what comes after now
	o := opts()
	o.LogsRetention, o.MetricsRetention = 2*time.Minute, time.Hour
	for q, want := range map[string]int{"http rollup count": 2, "http rollup count offset 1min": 2, "metric invocations_total": 4} {
		res, err := Run(context.Background(), &fakeStore{onMet: f.onMet}, o, Request{Query: q, Start: now.Add(-4 * time.Minute), End: now.Add(time.Hour), Step: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		if n := len(res.Series[0].Points); n != want+1 { // and the step that has just begun
			t.Errorf("%s has %d points, want %d", q, n, want+1)
		}
	}
}
