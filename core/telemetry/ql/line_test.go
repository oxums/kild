package ql

import (
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/telemetry/query"
)

// A log-based metric takes the part of a query one line decides: a rollup,
// a stage or arithmetic is refused naming the part, with a one-click query
// that keeps the filter (edge case 2, D213).
func TestMetricFilterSubset(t *testing.T) {
	refused := map[string]string{
		`logs{level=error} rollup count by service`: "rollup count",
		`logs{level=error} | sum`:                   "| sum",
		`(logs rollup count) / (http rollup count)`: "arithmetic",
		`metric cpu`: "not a log source",
		`traces`:     "not a log source",
		`logs{level=error} rollup count by service | top 5`: "| top",
		`42`: "bare number",
	}
	for q, part := range refused {
		_, err := CompileLine(q, "", nil, Options{})
		var e *Error
		if !errors.As(err, &e) || len(e.Diags) == 0 || !strings.Contains(e.Error(), part) || e.Diags[0].Fix == "" {
			t.Errorf("%s: %v, want it refused naming %q", q, err, part)
		}
	}
	_, err := CompileLine(`logs{level=error} rollup count by service`, "", nil, Options{})
	if e := err.(*Error); len(e.Diags[0].Fixes) != 1 || e.Diags[0].Fixes[0].Query != `logs{level=error}` {
		t.Fatalf("fix %+v", e.Diags[0].Fixes)
	}

	l, err := CompileLine(`http{http_status>=500 method=POST} `, "total_duration", []string{"service", "path"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if l.Source != "http" || l.Field != "@duration_ms" || strings.Join(l.Labels, ",") != "service,@path" {
		t.Fatalf("%+v", l)
	}
	rec := func(stream string, attrs map[string]string) query.Record {
		return query.Record{Level: true, Get: func(attr bool, k string) string {
			if attr {
				return attrs[k]
			}
			return map[string]string{"stream": stream}[k]
		}}
	}
	f := query.Filter{Terms: l.Terms}
	if !f.Match(rec("http", map[string]string{"status": "503", "method": "POST"})) || f.Match(rec("http", map[string]string{"status": "200", "method": "POST"})) ||
		f.Match(rec("stdout", map[string]string{"status": "503", "method": "POST"})) {
		t.Fatal("the http filter or its stream does not hold")
	}
	if f.Match(rec("http", map[string]string{"status": "503", "method": "POST", "preview": "true"})) {
		t.Fatal("a log-based metric on http counted a preview request (D310)")
	}
	l, err = CompileLine(`http{include_previews}`, "", nil, Options{})
	if err != nil || !(&query.Filter{Terms: l.Terms}).Match(rec("http", map[string]string{"preview": "true"})) {
		t.Fatalf("include_previews: %v %+v", err, l)
	}

	for _, c := range []struct{ q, field string }{{`logs`, "message"}, {`http`, "path"}, {`http`, "nope"}} {
		if _, err := CompileLine(c.q, c.field, nil, Options{}); err == nil {
			t.Errorf("field %s of %s accepted", c.field, c.q)
		}
	}
	if _, err := CompileLine(`http`, "", []string{"total_duration"}, Options{}); err == nil {
		t.Error("a measurement accepted as a label")
	}
	_, err = CompileLine(`logs`, "", []string{"servce"}, Options{})
	var e *Error
	if !errors.As(err, &e) || e.Diags[0].Start != 0 || len(e.Diags[0].Fixes) != 0 || !strings.HasPrefix(e.Diags[0].Message, "the label") {
		t.Fatalf("a label's diagnostic points into the query: %+v", err)
	}
	if _, err := CompileLine(`logs{"timeout" level>=warn}`, "@ms", []string{"@user.tier"}, Options{}); err != nil {
		t.Fatal(err)
	}
	if LabelName("@user.tier") != "user_tier" || LabelName("service") != "service" || LabelName("@9a") != "_a" {
		t.Fatal(LabelName("@user.tier"), LabelName("@9a"))
	}
	if !Builtin("cpu") || !Builtin(PreaggBuckets) || Builtin("kild_log_x") || Builtin("my_app_metric") {
		t.Fatal("Builtin")
	}
	if m, known := metricByName("kild_log_x"); !known || !m.delta || m.Kind != KindCounter {
		t.Fatalf("kild_log_x reads as %+v", m)
	}
}
