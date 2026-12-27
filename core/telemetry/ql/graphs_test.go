package ql

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// shape writes a query's graphs as the parts they draw: "0 1|2".
func shape(t *testing.T, q string) string {
	t.Helper()
	o := opts()
	ck, err := check(q, &o)
	if err != nil {
		t.Fatalf("%q: %v", q, err)
	}
	var gs []string
	for _, g := range ck.graphs {
		var ps []string
		for _, i := range g {
			if ck.parts[i].err != nil {
				t.Fatalf("%q: part %d: %v", q, i, ck.parts[i].err)
			}
			ps = append(ps, ck.parts[i].text(q))
		}
		gs = append(gs, strings.Join(ps, " + "))
	}
	return strings.Join(gs, " | ")
}

func TestSplitGraphs(t *testing.T) {
	for _, c := range []struct{ q, want string }{
		{"metric cpu ; metric memory", "metric cpu | metric memory"},
		{"metric cpu;metric memory", "metric cpu | metric memory"},
		{"metric memory & metric memory_limit", "metric memory + metric memory_limit"},
		{"metric memory&metric memory_limit", "metric memory + metric memory_limit"},
		// & binds stronger than ;
		{"metric cpu ; metric memory & metric memory_limit ; http rollup count", "metric cpu | metric memory + metric memory_limit | http rollup count"},
		{"metric cpu\n;\nmetric memory\n", "metric cpu | metric memory"},
		{"metric cpu ;", "metric cpu"},
		{"metric cpu ; metric memory ; -- the end\n", "metric cpu | metric memory"},
		// not separators: quotes, comments, filter values
		{`logs{"a ; b & c"} rollup count ; metric cpu`, `logs{"a ; b & c"} rollup count | metric cpu`},
		{`logs{@msg="say \"hi\" ; & bye"} rollup count`, `logs{@msg="say \"hi\" ; & bye"} rollup count`},
		{"metric cpu -- not ; here & not here\n; metric memory", "metric cpu | metric memory"},
		{"http{path=/a;b} rollup count", "http{path=/a;b} rollup count"},
		{"http{query:a=1&b=2} rollup count & http rollup count", "http{query:a=1&b=2} rollup count + http rollup count"},
		{"logs{@k:~foo(bar} rollup count ; metric cpu", "logs{@k:~foo(bar} rollup count | metric cpu"},
		{"http(path=/a;b) rollup count ; metric cpu", "http(path=/a;b) rollup count | metric cpu"},
		{`metric cpu as "a ; b" ; metric memory as "c & d"`, `metric cpu as "a ; b" | metric memory as "c & d"`},
		// arithmetic and stages stay inside their part
		{"((metric memory) / (metric memory_limit)) | to % ; metric cpu | sum", "((metric memory) / (metric memory_limit)) | to % | metric cpu | sum"},
		// one kind of unit, written differently
		{"http rollup histogram(total_duration) | p95 | to s & http rollup avg(total_duration)", "http rollup histogram(total_duration) | p95 | to s + http rollup avg(total_duration)"},
		// & with different units: a graph each, the ones that fit together
		{"metric memory & metric cpu & metric memory_limit", "metric memory + metric memory_limit | metric cpu"},
		{"http rollup count & http", "http rollup count | http"},
		{"http rollup count & http rollup count | rate", "http rollup count | http rollup count | rate"},
	} {
		if got := shape(t, c.q); got != c.want {
			t.Errorf("%q\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

func TestNamesAndCompare(t *testing.T) {
	for _, c := range []struct {
		q, name string
		back    []int64
	}{
		{`metric memory as "Memory"`, "Memory", nil},
		{`metric memory AS "  Größe   der App "`, "Größe der App", nil},
		{"metric memory | compare 1d", "", []int64{86_400_000}},
		{"metric memory | compare 1h, 7d", "", []int64{3_600_000, 7 * 86_400_000}},
		{"metric memory | compare 1d, 24h", "", []int64{86_400_000}},
		{"metric memory | compare 1h | compare 1d", "", []int64{3_600_000, 86_400_000}},
		{`metric memory | sum by service | compare 1d as "M"`, "M", []int64{86_400_000}},
		{`metric memory as "M" | compare 1d`, "M", []int64{86_400_000}},
		// compare is about the whole part, so arithmetic needs no parentheses for it
		{"metric memory / metric memory_limit | compare 1d", "", []int64{86_400_000}},
	} {
		parts, plain, err := split(c.q)
		if err != nil || len(parts) != 1 || parts[0].err != nil {
			t.Errorf("%q: %v %+v", c.q, err, parts)
			continue
		}
		if p := parts[0]; plain || p.name != c.name || !slices.Equal(p.back, c.back) {
			t.Errorf("%q: plain %v, name %q, back %v", c.q, plain, p.name, p.back)
		}
	}
}

// Every mistake says what is wrong inside its own part, and its fixes are whole queries that work.
func TestGraphErrors(t *testing.T) {
	for _, c := range []struct{ q, code, at, fix string }{
		{"metric cpu ; ; metric memory", "E_SYNTAX", ";", "metric cpu ;  metric memory"},
		{"; metric cpu", "E_SYNTAX", ";", "metric cpu"},
		{"metric cpu &", "E_SYNTAX", "&", "metric cpu"},
		{"metric cpu ; metric memory | compare", "E_SYNTAX", "| compare", "metric cpu ; metric memory | compare 1h"},
		{"metric memory | compare 1d,", "E_SYNTAX", "| compare 1d,", ""},
		{"metric memory | compare 0d", "E_SYNTAX", "0d", ""},
		{"metric memory | compare 5m", "E_UNKNOWN_UNIT", "m", "metric memory | compare 5min"},
		{"metric memory | comapre 1d", "E_SYNTAX", "comapre", "metric memory | compare 1d"},
		{"metric memory | compare 1d | sum ; metric cpu", "E_SYNTAX", "| compare 1d ", "metric memory | sum | compare 1d ; metric cpu"},
		{`metric memory as "M" | sum ; metric cpu`, "E_SYNTAX", `as "M" `, `metric memory | sum as "M" ; metric cpu`},
		{"(metric memory | compare 1d) | sum ; metric cpu", "E_COMPARE", "| compare 1d", "(metric memory ) | sum | compare 1d ; metric cpu"},
		{"metric memory as Memory use ; metric cpu", "E_SYNTAX", "as Memory use", `metric memory as "Memory use" ; metric cpu`},
		{`metric memory as ""`, "E_SYNTAX", `as ""`, "metric memory"},
		{`metric memory as "a" as "b"`, "E_SYNTAX", "as", ""},
		{"(metric cpu ; metric memory)", "E_SYNTAX", ";", "metric cpu ; metric memory"},
		{`(metric cpu as "x") | sum`, "E_SYNTAX", "as", ""},
		{"(metric cpu ; metric memory", "E_SYNTAX", "(", "(metric cpu) ; metric memory"},
		{"http{path=/a ; metric cpu", "E_FILTER_SYNTAX", ";", "http{path=/a} ; metric cpu"},
		{"http{path=/a & method=GET} rollup count ; metric cpu", "E_FILTER_SYNTAX", "&", "http{path=/a method=GET} rollup count ; metric cpu"},
		{"http | compare 1d", "E_COMPARE", "| compare 1d", "http"},
		{"http rollup histogram(total_duration) | compare 1d", "E_COMPARE", "| compare 1d", "http rollup histogram(total_duration) | p95 | compare 1d"},
		{"metric cpu ; htp rollup count", "E_UNKNOWN_SOURCE", "htp", "metric cpu ; http rollup count"},
	} {
		ds := Validate(c.q, opts())
		if len(ds) == 0 || ds[0].Code != c.code {
			t.Errorf("%q: got %+v, want %s", c.q, ds, c.code)
			continue
		}
		d := ds[0]
		if got := c.q[d.Start:d.End]; got != c.at {
			t.Errorf("%q: points at %q, want %q", c.q, got, c.at)
		}
		if d.Fix == "" || strings.ContainsRune(d.Message+d.Fix+d.Why, '\u2014') {
			t.Errorf("%q: %+v", c.q, d)
		}
		if c.fix == "" {
			continue
		}
		if len(d.Fixes) == 0 || d.Fixes[0].Query != c.fix {
			t.Errorf("%q: fixes %+v, want %q", c.q, d.Fixes, c.fix)
			continue
		}
		for _, d := range Validate(c.fix, opts()) {
			if d.Severity == "error" {
				t.Errorf("%q: its fix %q: %s", c.q, c.fix, d.Message)
			}
		}
	}
	// two wrong parts are both told
	if ds := Validate("htp ; metric cpu ; lgs", opts()); len(ds) != 2 || ds[1].Start != 19 {
		t.Errorf("both errors: %+v", ds)
	}
}

func TestDifferentUnitsWarn(t *testing.T) {
	q := `metric cpu & metric memory ; http rollup count`
	ds := Validate(q, opts())
	if len(ds) != 1 || ds[0].Code != "W_DIFFERENT_UNITS" || ds[0].Severity != "warning" || ds[0].Fixes[0].Query != "metric cpu ; metric memory ; http rollup count" {
		t.Fatalf("%+v", ds)
	}
	if ds := Validate(ds[0].Fixes[0].Query, opts()); len(ds) != 0 {
		t.Fatalf("the fix: %+v", ds)
	}
}

// levels answers QueryMetrics with one series per value, at every step.
func levels(byMetric map[string][]float64) func(*telemetryv1.QueryMetricsRequest) []*telemetryv1.Series {
	return func(r *telemetryv1.QueryMetricsRequest) []*telemetryv1.Series {
		var out []*telemetryv1.Series
		name, _, _ := strings.Cut(strings.Trim(r.Query, `"`), `"`) // "cpu" project=p1
		for i, v := range byMetric[name] {
			s := &telemetryv1.Series{Labels: map[string]string{"service": string(rune('a' + i))}}
			for t := r.StartMs; t <= r.EndMs; t += r.StepMs {
				s.Points = append(s.Points, &telemetryv1.Point{TimeMs: t, Value: v})
			}
			out = append(out, s)
		}
		return out
	}
}

func runQ(t *testing.T, f *fakeStore, o Options, q string) *Result {
	t.Helper()
	r, err := Run(context.Background(), f, o, Request{Query: q, Start: now.Add(-time.Hour), End: now})
	if err != nil {
		t.Fatalf("%q: %v", q, err)
	}
	return r
}

// The owner's question: CPU and memory in one query.
func TestCPUAndMemory(t *testing.T) {
	f := &fakeStore{onMet: levels(map[string][]float64{"cpu": {0.5}, "memory": {1 << 20, 2 << 20}})}
	r := runQ(t, f, opts(), `metric cpu as "CPU" ; metric memory as "Memory"`)
	if len(r.Graphs) != 2 || r.Graphs[0].Name != "CPU" || r.Graphs[1].Name != "Memory" || len(r.Warnings) != 0 {
		t.Fatalf("%+v", r)
	}
	a, b := r.Graphs[0].Result, r.Graphs[1].Result
	if a.Unit != "cores" || b.Unit != "B" || len(a.Series) != 1 || len(b.Series) != 2 {
		t.Fatalf("units %q %q, series %d %d", a.Unit, b.Unit, len(a.Series), len(b.Series))
	}
	if a.StartMs != b.StartMs || a.StepMs != b.StepMs || a.Series[0].Points[0][0] != b.Series[0].Points[0][0] {
		t.Fatal("the graphs do not share one time axis")
	}
	// an old client reads the first graph
	if r.Unit != "cores" || len(r.Series) != 1 || r.Graphs[1].Query != `metric memory as "Memory"` || len(r.Plan.Steps) != 2 {
		t.Fatalf("top level: %q %d %+v", r.Unit, len(r.Series), r.Plan)
	}
}

func TestLinesInOneGraph(t *testing.T) {
	f := &fakeStore{onMet: levels(map[string][]float64{"memory": {1 << 30}, "memory_limit": {2 << 30}})}
	r := runQ(t, f, opts(), "metric memory | to GiB & metric memory_limit")
	g := r.Graphs[0].Result
	if len(r.Graphs) != 1 || g.Unit != "GiB" || len(g.Series) != 2 {
		t.Fatalf("%+v", r.Graphs)
	}
	if g.Series[1].Points[0][1] != 2 || g.Series[1].Name != "memory_limit" || g.Series[1].Part != 1 {
		t.Fatalf("the second line is not in the first one's unit: %+v", g.Series[1])
	}
	r = runQ(t, &fakeStore{onStats: constant(3)}, opts(), "http rollup count & logs rollup count")
	if len(r.Graphs) != 1 || r.Graphs[0].Result.Unit != "" {
		t.Fatalf("requests and lines: %+v", r.Graphs)
	}
}

func TestCompareRuns(t *testing.T) {
	f := &fakeStore{onStats: constant(3)}
	r := runQ(t, f, opts(), "http rollup count | compare 1d, 7d")
	g := r.Graphs[0].Result
	if len(g.Series) != 3 || g.Series[1].CompareMs != 86_400_000 || g.Series[2].CompareMs != 7*86_400_000 {
		t.Fatalf("%+v", g.Series)
	}
	if g.Series[0].Points[0] != g.Series[1].Points[0] {
		t.Fatalf("the past is not on this moment's time: %v %v", g.Series[0].Points[0], g.Series[1].Points[0])
	}
	var starts []int64
	for _, s := range f.stats {
		starts = append(starts, s.StartMs)
	}
	slices.Sort(starts)
	if starts[2]-starts[1] != 86_400_000 || starts[2]-starts[0] != 7*86_400_000 {
		t.Fatalf("store starts %v", starts)
	}
	// on top of an offset, and on both sides of a division
	f = &fakeStore{onStats: constant(3)}
	runQ(t, f, opts(), "(http rollup count) / (http rollup count offset 1d) | compare 1d")
	if len(f.stats) != 4 {
		t.Fatalf("%d store calls", len(f.stats))
	}
	// older than what is kept: the line is missing and says so, the graph stays
	o := opts()
	o.LogsRetention = 48 * time.Hour
	r = runQ(t, &fakeStore{onStats: constant(3)}, o, "logs rollup count | compare 7d")
	if len(r.Graphs[0].Result.Series) != 1 || len(r.Warnings) != 1 || r.Warnings[0].Code != "W_RANGE_CLAMPED" {
		t.Fatalf("%+v", r.Warnings)
	}
	o = opts()
	o.MetricsRetention = 48 * time.Hour
	r = runQ(t, &fakeStore{onMet: levels(map[string][]float64{"cpu": {1}})}, o, "metric cpu | compare 7d")
	if len(r.Graphs[0].Result.Series) != 1 || len(r.Warnings) != 1 {
		t.Fatalf("%+v", r.Warnings)
	}
}

// top 5 | compare draws the past of these five, not the past's own five.
func TestCompareKeepsTheRankedLines(t *testing.T) {
	day := int64(86_400_000)
	f := &fakeStore{onStats: func(r *telemetryv1.LogStatsRequest) []*telemetryv1.Series {
		big := "/new"
		if r.EndMs <= now.UnixMilli()-day+3_600_000 {
			big = "/old"
		}
		return []*telemetryv1.Series{{Name: "v", Labels: map[string]string{"@path": big}, Points: []*telemetryv1.Point{{TimeMs: r.StartMs, Value: 9}}},
			{Name: "v", Labels: map[string]string{"@path": "/both"}, Points: []*telemetryv1.Point{{TimeMs: r.StartMs, Value: 5}}}}
	}}
	for _, s := range runQ(t, f, opts(), "http rollup count by path | top 2 | compare 1d").Graphs[0].Result.Series {
		if s.CompareMs > 0 && s.Labels["path"] == "/old" {
			t.Fatalf("a line that is not in the graph today: %+v", s.Labels)
		}
	}

	// today's first was second yesterday: it still has its dashed line
	f = &fakeStore{onStats: func(r *telemetryv1.LogStatsRequest) []*telemetryv1.Series {
		a, b := 9.0, 5.0
		if r.EndMs <= now.UnixMilli()-day+3_600_000 {
			a, b = 5, 9
		}
		return []*telemetryv1.Series{{Name: "v", Labels: map[string]string{"@path": "/a"}, Points: []*telemetryv1.Point{{TimeMs: r.StartMs, Value: a}}},
			{Name: "v", Labels: map[string]string{"@path": "/b"}, Points: []*telemetryv1.Point{{TimeMs: r.StartMs, Value: b}}}}
	}}
	got := runQ(t, f, opts(), "http rollup count by path | top 1 | compare 1d").Graphs[0].Result.Series
	if len(got) != 2 || got[1].CompareMs != day || got[1].Labels["path"] != "/a" || got[1].Points[0][1] != 5 {
		t.Fatalf("%+v", got)
	}
	// the sum of the past's own first stays that: without top it would be the sum of all
	got = runQ(t, f, opts(), "http rollup count by path | top 1 | sum | compare 1d").Graphs[0].Result.Series
	if len(got) != 2 || got[1].Points[0][1] != 9 {
		t.Fatalf("%+v", got)
	}
}

// A text nobody should send is refused before it is read: deep nesting would end the server.
func TestHugeTexts(t *testing.T) {
	for q, code := range map[string]string{
		strings.Repeat("(", hardLength):            "E_SYNTAX",
		strings.Repeat("(", 1_000_000):             "E_QUERY_TOO_LONG",
		"http" + strings.Repeat("(", hardLength-4): "E_FILTER_SYNTAX",
		strings.Repeat(";", 4000):                  "E_TOO_MANY_GRAPHS",
		strings.Repeat("metric cpu & ", 300) + "5": "E_TOO_MANY_GRAPHS",
	} {
		if _, err := Kinds(q, Options{}); codeOf(err) != code {
			t.Errorf("%.20s…: %.200v, want %s", q, err, code)
		}
		err := One(q, "a monitor watches", "")
		if big := code != "E_SYNTAX" && code != "E_FILTER_SYNTAX"; (err != nil) != big {
			t.Errorf("One(%.20s…): %.200v", q, err)
		}
	}
	n := 0
	for _, d := range Validate(strings.Repeat("&", 200), Options{}) {
		n += len(d.Fixes)
	}
	if n != hardFixes {
		t.Errorf("%d fixes, each as long as the query", n)
	}
}

// failMetric answers like the store, but one metric cannot be read.
type failMetric struct {
	*fakeStore
	name string
	past bool // only what is not from the past
}

func (f failMetric) QueryMetrics(ctx context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	if strings.Contains(r.Query, f.name) && (!f.past || r.EndMs >= now.UnixMilli()-3_600_000) {
		return nil, errors.New("no")
	}
	return f.fakeStore.QueryMetrics(ctx, r)
}

func TestFirstLineFails(t *testing.T) {
	f := &fakeStore{onMet: levels(map[string][]float64{"memory": {1 << 30}, "memory_limit": {2 << 30}})}
	run := func(b Backend, q string) *Result {
		r, err := Run(context.Background(), b, opts(), Request{Query: q, Start: now.Add(-time.Hour), End: now})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// the values are in the first part's unit, and so is the name of the unit
	r := run(failMetric{f, `"memory"`, false}, "metric memory | to GiB & metric memory_limit")
	if g := r.Graphs[0].Result; g.Unit != "GiB" || r.Unit != "GiB" || g.Series[0].Points[0][1] != 2 {
		t.Fatalf("%q %v", g.Unit, g.Series)
	}
	// a line that failed leaves no dashed line behind, also beside another
	r = run(failMetric{f, `"memory_limit"`, true}, "metric memory & metric memory_limit | compare 1d")
	if s := r.Graphs[0].Result.Series; len(s) != 1 || s[0].Part != 0 || len(r.Graphs[0].Errors) != 1 {
		t.Fatalf("%+v %+v", s, r.Graphs[0].Errors)
	}
}

// A bare number is a line across the graph, in the graph's unit.
func TestNumberIsALine(t *testing.T) {
	f := &fakeStore{onMet: levels(map[string][]float64{"cpu_percent": {50}, "cpu": {1}})}
	for _, q := range []string{"metric cpu_percent & 80", "80 & metric cpu_percent", "metric cpu & 80"} {
		r := runQ(t, f, opts(), q)
		if len(r.Graphs) != 1 || len(r.Warnings) != 0 || r.Unit == "" {
			t.Fatalf("%q: %+v %+v", q, r.Graphs, r.Warnings)
		}
		i := slices.IndexFunc(r.Series, func(s SeriesOut) bool { return len(s.Points) > 0 && s.Points[0][1] == 80 })
		if i < 0 || len(r.Series[i].Points) < 60 || r.Series[i].Points[59][1] != 80 {
			t.Fatalf("%q: %+v", q, r.Series)
		}
	}
	if r := runQ(t, f, opts(), "5"); len(r.Series[0].Points) != 1 {
		t.Fatal("a number alone answers as before")
	}
	// arithmetic of numbers is a number too
	if r := runQ(t, f, opts(), "metric cpu_percent & 100 - 20"); len(r.Graphs) != 1 || len(r.Series) != 2 || r.Series[1].Points[59][1] != 80 {
		t.Fatalf("%+v", r.Graphs)
	}
	f.onMet = levels(map[string][]float64{"cpu_percent": {40}, "memory": {1 << 29}})
	for q, want := range map[string]struct {
		v    float64
		unit string
	}{
		"1GiB + 512MiB": {1.5, "GiB"}, "1h - 30min": {0.5, "h"}, "1GiB / 512MiB": {2, "1"},
		// a plain number is in the other side's unit, as in | - 20; one with a unit is converted
		"(metric cpu_percent) - 20": {20, "%"}, "100 - (metric cpu_percent)": {60, "%"}, "(metric cpu_percent) - 0.2": {39.8, "%"},
		"1GiB - (metric memory)": {0.5, "GiB"}, "(metric memory) + 1GiB": {3 << 29, "B"}, "(metric memory) % 1kB": {1 << 29 % 1000, "B"}, "(metric cpu_percent) / 2": {0.2, "1"},
	} {
		if r := runQ(t, f, opts(), q); r.Unit != want.unit || math.Abs(r.Series[0].Points[0][1]-want.v) > 1e-9 {
			t.Errorf("%s = %v %s, want %v %s", q, r.Series[0].Points[0][1], r.Unit, want.v, want.unit)
		}
	}
	if b, err := json.Marshal(runQ(t, f, opts(), "metric cpu ; 1/0 ; 0/0")); err != nil {
		t.Fatal(string(b), err)
	}
	if ds := Validate("5 + (metric cpu)", opts()); len(ds) != 0 {
		t.Fatalf("%+v", ds)
	}
	if ds := Validate("(metric memory) + 5s", opts()); len(ds) != 1 || ds[0].Code != "E_UNIT_MISMATCH" {
		t.Fatalf("%+v", ds)
	}
	// a point a second since 1970 would be 1.8 billion of them a line
	long := Request{Query: "1 & 2", Start: time.UnixMilli(1), End: now, Step: time.Second}
	if _, err := Run(context.Background(), f, opts(), long); codeOf(err) != "E_QUERY_TOO_LARGE" {
		t.Fatal(err)
	}
	long.Query = "metric nothing ; 80"
	if r, err := Run(context.Background(), f, opts(), long); err != nil || r.Graphs[0].Result == nil || r.Graphs[1].Errors[0].Code != "E_QUERY_TOO_LARGE" {
		t.Fatalf("%v %+v", err, r)
	}
}

func TestErrorsStayInTheirPart(t *testing.T) {
	o := opts()
	o.LogsRetention = 30 * time.Minute
	q := "metric cpu ; logs rollup count"
	r, err := Run(context.Background(), &fakeStore{onStats: constant(1), onMet: levels(map[string][]float64{"cpu": {1}})}, o, Request{Query: q, Start: now.Add(-3 * time.Hour), End: now.Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if d := r.Graphs[1].Errors[0]; q[d.Start:d.End] != "logs rollup count" {
		t.Fatalf("%+v", d)
	}
	for q, want := range map[string]string{
		"(metric cpu | sum foo ; metric memory": "(metric cpu | sum foo) ; metric memory",
		"(metric cpu ; metric memory":           "(metric cpu) ; metric memory",
		"metric cpu as 'CPU' ; metric memory":   `metric cpu as "CPU" ; metric memory`,
	} {
		if ds := Validate(q, opts()); len(ds) != 1 || len(ds[0].Fixes) == 0 || ds[0].Fixes[0].Query != want {
			t.Errorf("%q: %+v", q, ds)
		}
	}
	if d := Validate("(metric cpu | sum foo) ; metric memory", opts())[0]; !strings.Contains(d.Message, `unexpected "foo"`) {
		t.Errorf("the bracket is closed: %+v", d)
	}
	if d := Validate("metric größe{a=b}", opts())[0]; strings.Contains(d.Message, `\x`) {
		t.Errorf("half a character: %+v", d)
	}
}

func TestOneGraphFails(t *testing.T) {
	f := &fakeStore{err: errors.New("boom"), onMet: levels(map[string][]float64{"cpu": {1}})}
	r := runQ(t, f, opts(), "http rollup count ; metric cpu ; htp rollup count")
	if len(r.Graphs) != 3 || r.Graphs[0].Result != nil || r.Graphs[1].Result == nil || r.Graphs[2].Result != nil {
		t.Fatalf("%+v", r.Graphs)
	}
	if r.Graphs[0].Errors[0].Code != "E_GRAPH_FAILED" || strings.Contains(r.Graphs[0].Errors[0].Message, "boom") || r.Graphs[2].Errors[0].Code != "E_UNKNOWN_SOURCE" {
		t.Fatalf("%+v %+v", r.Graphs[0].Errors, r.Graphs[2].Errors)
	}
	if r.Unit != "cores" {
		t.Fatalf("the top level is the first graph that could be read, got unit %q", r.Unit)
	}
	// a line that fails leaves its graph's other lines
	r = runQ(t, f, opts(), "metric cpu & metric nope{ ; metric cpu")
	if len(r.Graphs) != 1 || r.Graphs[0].Result == nil || len(r.Graphs[0].Errors) != 1 {
		t.Fatalf("%+v", r.Graphs)
	}
	// all fail: the query fails, a store that is down with its own error
	if _, err := Run(context.Background(), f, opts(), Request{Query: "http rollup count ; logs rollup count"}); err == nil || err.Error() != "boom" {
		t.Fatalf("store error lost: %v", err)
	}
	if _, err := Run(context.Background(), f, opts(), Request{Query: "htp ; lgs"}); codeOf(err) != "E_UNKNOWN_SOURCE" {
		t.Fatalf("%v", err)
	}
	f.err = connect.NewError(connect.CodeUnavailable, errors.New("store starting"))
	if r = runQ(t, f, opts(), "http rollup count ; metric cpu"); !strings.Contains(r.Graphs[0].Errors[0].Message, "store starting") {
		t.Fatalf("%+v", r.Graphs[0].Errors)
	}
}

// panicky panics on logs: the graph fails, the server does not.
type panicky struct{ *fakeStore }

func (panicky) LogStats(context.Context, *telemetryv1.LogStatsRequest) (*telemetryv1.LogStatsResponse, error) {
	panic("oh no")
}

func TestPanicStaysInItsGraph(t *testing.T) {
	f := panicky{&fakeStore{onMet: levels(map[string][]float64{"cpu": {1}})}}
	r, err := Run(context.Background(), f, opts(), Request{Query: "http rollup count ; metric cpu"})
	if err != nil || r.Graphs[0].Errors == nil || r.Graphs[1].Result == nil {
		t.Fatalf("%v %+v", err, r)
	}
}

// slow counts how many reads run at once.
type slow struct {
	*fakeStore
	at, most, calls atomic.Int32
}

func (s *slow) QueryMetrics(ctx context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	s.calls.Add(1)
	n := s.at.Add(1)
	for m := s.most.Load(); n > m && !s.most.CompareAndSwap(m, n); m = s.most.Load() {
	}
	defer s.at.Add(-1)
	select {
	case <-time.After(10 * time.Millisecond):
		return s.fakeStore.QueryMetrics(ctx, r)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Thirty graphs cost one query's limits, not thirty.
func TestSharedLimits(t *testing.T) {
	many := strings.TrimSuffix(strings.Repeat("metric cpu ; ", 30), "; ")
	o := opts()
	o.MaxGraphs = 6
	if ds := Validate(many, o); ds[0].Code != "E_TOO_MANY_GRAPHS" || many[ds[0].Start:ds[0].Start+6] != "metric" {
		t.Fatalf("graphs: %+v", ds)
	}
	o = opts()
	o.MaxSources = 8
	if ds := Validate(many, o); ds[0].Code != "E_TOO_MANY_SOURCES" {
		t.Fatalf("sources: %+v", ds)
	}
	if ds := Validate("metric cpu | compare 1h, 2h, 3h, 4h, 5h, 6h, 7h, 8h", o); len(ds) == 0 || ds[0].Code != "E_TOO_MANY_SOURCES" {
		t.Fatalf("every compare is a source: %+v", ds)
	}

	o = opts()
	o.Parallel = 3
	s := &slow{fakeStore: &fakeStore{onMet: levels(map[string][]float64{"cpu": {1}})}}
	if _, err := Run(context.Background(), s, o, Request{Query: many}); err != nil {
		t.Fatal(err)
	}
	if s.most.Load() != 3 || s.calls.Load() != 30 {
		t.Fatalf("%d at once, %d calls", s.most.Load(), s.calls.Load())
	}

	// one deadline: what did not get its turn says so
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancel()
	o.Parallel = 1
	r, err := Run(ctx, s, o, Request{Query: many})
	if err != nil || r.Graphs[29].Errors[0].Code != "E_QUERY_TIMEOUT" {
		t.Fatalf("timeout: %v %+v", err, r)
	}

	// max_series counts the lines of all graphs; compared lines give way first
	o = opts()
	o.MaxSeries = 5
	f := &fakeStore{onMet: levels(map[string][]float64{"cpu": {1, 2}, "memory": {1, 2, 3}, "disk_used": {1}})}
	r = runQ(t, f, o, "metric cpu | compare 1d ; metric memory")
	if len(r.Graphs[0].Result.Series) != 2 || r.Graphs[0].Errors[0].Code != "E_SERIES_LIMIT" || len(r.Graphs[1].Result.Series) != 3 {
		t.Fatalf("series: %+v", r.Graphs)
	}

	// max_rows is shared by the lists
	o = opts()
	o.MaxRows = 100
	runQ(t, f, o, "logs ; http ; metric cpu")
	for _, l := range f.logs {
		if l.Limit != 51 { // one more than shown, to know there are more
			t.Fatalf("limit %d", l.Limit)
		}
	}
}

// A query without the new symbols gives the same answer as before kQL: none of the new fields.
func TestOldAnswersStay(t *testing.T) {
	for _, q := range append(append([]string{}, railqlFixtures...), kildFixtures...) {
		f := &fakeStore{onStats: constant(3, map[string]string{"__bucket": "1.000e+00...1.136e+00"}), onMet: levels(map[string][]float64{"memory": {1}, "cpu": {1}}), rows: []*telemetryv1.LogRecord{{TimeMs: 1, Body: "x"}}}
		r, err := Run(context.Background(), f, opts(), Request{Query: q, Start: now.Add(-time.Hour), End: now})
		if err != nil {
			t.Errorf("%q: %v", q, err)
			continue
		}
		b, _ := json.Marshal(r)
		for _, k := range []string{`"graphs"`, `"compareMs"`, `"part"`} {
			if strings.Contains(string(b), k) {
				t.Errorf("%q answers with %s", q, k)
			}
		}
	}
}

func TestOneNumberPlaces(t *testing.T) {
	for _, q := range []string{"metric cpu", `metric cpu as "CPU"`, "metric cpu ;", "metric (", "http{path=/a;b} rollup count"} {
		if err := One(q, "a monitor watches", ""); err != nil {
			t.Errorf("%q: %v", q, err)
		}
	}
	err := One("metric cpu | sum ; metric memory", "a monitor watches", "Make a monitor for each.")
	var e *Error
	if !errors.As(err, &e) || e.Diags[0].Code != "E_ONE_GRAPH" || !strings.Contains(e.Diags[0].Message, "a monitor watches one number, and this query has 2 parts") ||
		!strings.Contains(e.Diags[0].Fix, "Make a monitor for each.") || len(e.Diags[0].Fixes) != 2 || e.Diags[0].Fixes[1] != (Fix{"Keep only memory", "metric memory"}) {
		t.Fatalf("%+v", err)
	}
	err = One(`metric cpu | compare 1d as "C"`, "a monitor watches", "")
	if !errors.As(err, &e) || e.Diags[0].Fixes[0].Query != `metric cpu as "C"` {
		t.Fatalf("%+v", err)
	}
	if _, err := CompileLine("logs{level=error} ; logs", "", nil, opts()); codeOf(err) != "E_ONE_GRAPH" {
		t.Fatalf("log metric: %v", err)
	}
	l, err := CompileLine("logs{level=error} -- mine\n as \"Errors\" ;", "", nil, opts())
	if err != nil || l.Query != "logs{level=error}" {
		t.Fatalf("%v %+v", err, l)
	}
}

func TestKindsPerGraph(t *testing.T) {
	ks, err := Kinds("metric cpu ; http ; http rollup histogram(total_duration)", opts())
	if err != nil || !slices.Equal(ks, []string{KindUpDown, KindRows, KindHistogram}) {
		t.Fatalf("%v %v", ks, err)
	}
	if _, err := Kinds("metric cpu ; htp", opts()); codeOf(err) != "E_UNKNOWN_SOURCE" {
		t.Fatal(err)
	}
}

func FuzzSplit(f *testing.F) {
	for _, q := range []string{"metric cpu ; metric memory", `http{a="b;c"} & logs as "x`, "((;)&", "| compare", "a|compare 1d,", `as "`, "metric a & ; -- x"} {
		f.Add(q)
	}
	f.Fuzz(func(t *testing.T, q string) {
		for _, d := range Validate(q, opts()) {
			if d.Start < 0 || d.End > len(q) || d.Start > d.End {
				t.Fatalf("%q: %+v", q, d)
			}
		}
	})
}
