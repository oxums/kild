package ql

import (
	"context"
	"strconv"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Pre-aggregated request metrics (D155): core/telemetry (requests.go) writes, per
// interval, the request count by service, status class and method, and the
// duration histogram by service and status class (a "vmrange" label holding
// "lo...hi" like VictoriaMetrics' own buckets), into the metrics store,
// which keeps them for its own (longer) retention. http rollups that only use
// those labels can read them instead of raw log records. Requests to
// deployment previews carry preview="true" (D310); series without the label,
// old ones included, are live traffic, which is what preview!="true" keeps.

type preaggSpec struct {
	metric string
	terms  []query.Term // label filters on the metric
	by     []string     // metric labels, in l.by order
}

var preaggLabel = map[string]string{"service": "service", "environment": "environment", "http_status_class": "status_class", "method": "method", "preview": "preview"}

// preaggPlan says whether an http rollup can (and should) read request metrics, and why.
func (rn *runner) preaggPlan(l *leaf) (*preaggSpec, string) {
	if l.src.Name != "http" || !rn.o.Preaggregated || rn.req.Source == "raw" {
		return nil, ""
	}
	sp := &preaggSpec{metric: PreaggRequests}
	switch {
	case l.fn == "count":
	case l.fn == KindHistogram && l.field == "@duration_ms":
		sp.metric = PreaggBuckets
	default:
		return nil, ""
	}
	for _, b := range l.by {
		m, ok := preaggLabel[b]
		if !ok || b == "method" && sp.metric == PreaggBuckets {
			return nil, ""
		}
		sp.by = append(sp.by, m)
	}
	for _, t := range l.filter {
		ts, ok := preaggTerm(t, sp.metric == PreaggRequests)
		if !ok {
			return nil, ""
		}
		sp.terms = append(sp.terms, ts...)
	}
	now := rn.o.now().UnixMilli()
	span := time.Duration(rn.g.t(rn.g.n)-rn.g.start) * time.Millisecond
	switch {
	case rn.req.Source == "preaggregated":
		return sp, "the request asked for them (source preaggregated)"
	case rn.o.LogsRetention > 0 && rn.g.start-l.offsetMs < now-rn.o.LogsRetention.Milliseconds():
		return sp, "the range reaches past log retention (" + fmtDur(rn.o.LogsRetention) + ")"
	case rn.o.PreaggAfter > 0 && span > rn.o.PreaggAfter:
		return sp, "the range is longer than " + fmtDur(rn.o.PreaggAfter) + " (telemetry.query.preaggregated_after)"
	}
	return nil, ""
}

// preaggTerm maps a lowered http filter term to request-metric labels.
func preaggTerm(t query.Term, withMethod bool) ([]query.Term, bool) {
	switch {
	case !t.Attr && (t.Key == "service" || t.Key == "environment") && (t.Op == "=" || t.Op == "!="):
		return []query.Term{t}, true
	case t.Attr && t.Key == "preview" && t.Op == "=" && t.Value == "true": // the only form compile writes
		op := "="
		if t.Not {
			op = "!="
		}
		return []query.Term{{Key: "preview", Op: op, Value: "true"}}, true
	case t.Attr && t.Key == "method" && withMethod && (t.Op == "=" || t.Op == "!=") && !t.Not:
		return []query.Term{{Key: "method", Op: t.Op, Value: t.Value}}, true
	case t.Op == "and" && !t.Not || t.Attr && t.Key == "status" && query.Numeric(t.Op):
		// status ranges on whole hundreds: a set of classes, written as the classes left out
		in := classesOf(t)
		if in == nil {
			return nil, false
		}
		out := []query.Term{{Key: "status_class", Op: "!=", Value: "other"}} // no status: a range never matches it
		for c := 1; c <= 5; c++ {
			if !in[c] {
				out = append(out, query.Term{Key: "status_class", Op: "!=", Value: strconv.Itoa(c) + "xx"})
			}
		}
		return out, true
	case t.Op == "and" && t.Not:
		in := classesOf(query.Term{Op: "and", Any: t.Any})
		if in == nil {
			return nil, false
		}
		var out []query.Term
		for c := 1; c <= 5; c++ {
			if in[c] {
				out = append(out, query.Term{Key: "status_class", Op: "!=", Value: strconv.Itoa(c) + "xx"})
			}
		}
		return out, true
	}
	return nil, false
}

// classesOf is the set of status classes a status condition keeps, or nil when it splits a class.
func classesOf(t query.Term) map[int]bool {
	in := map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true}
	terms := []query.Term{t}
	if t.Op == "and" {
		terms = t.Any[0].Terms
	}
	for _, x := range terms {
		if !x.Attr || x.Key != "status" || !query.Numeric(x.Op) || x.Not {
			return nil
		}
		n, err := strconv.Atoi(x.Value)
		if err != nil {
			return nil
		}
		for c := 1; c <= 5; c++ {
			lo, hi := c*100, c*100+99
			var all, none bool
			switch x.Op {
			case ">=":
				all, none = lo >= n, hi < n
			case ">":
				all, none = lo > n, hi <= n
			case "<":
				all, none = hi < n, lo >= n
			case "<=":
				all, none = hi <= n, lo > n
			}
			if !all && !none {
				return nil // splits the class: needs raw records
			}
			if none {
				in[c] = false
			}
		}
	}
	return in
}

// preagg reads an http rollup from the request metrics.
func (rn *runner) preagg(ctx context.Context, l *leaf, sp *preaggSpec, why string) (*value, error) {
	rn.sawPre = true
	if rn.plan.Note == "" {
		rn.plan.Note = "Request metrics, not raw logs: " + why + ". Per-request detail (paths, exact percentiles) needs a range within log retention."
		rn.warns = append(rn.warns, diag("K_PREAGGREGATED", 0, 0, "answered from request metrics because "+why, "Percentiles are estimated from buckets; for exact per-request detail, pick a range within log retention."))
	}
	g := rn.g
	w, _ := rn.window(l)
	sel := append([]query.Term{{Value: sp.metric}}, rn.o.Scope...)
	sel = append(sel, sp.terms...)
	filter := (&query.Filter{Terms: sel}).String()
	by := append([]string{}, sp.by...)
	if sp.metric == PreaggBuckets {
		by = append(by, "vmrange")
	}
	req := &telemetryv1.QueryMetricsRequest{Query: filter, StartMs: g.start + g.step - l.offsetMs, EndMs: g.t(g.n) - l.offsetMs, StepMs: g.step,
		OverTime: "sum", WindowMs: w, Aggregate: "sum", By: by}
	began := time.Now()
	res, err := rn.b.QueryMetrics(ctx, req)
	if err != nil {
		return nil, rn.storeErr(err, l)
	}
	rn.step(rn.what(l)+" (pre-aggregated)", "QueryMetrics", res.Native, filter, len(res.Series), began)
	relabel := func(lb map[string]string) map[string]string {
		out := map[string]string{}
		for i, b := range sp.by {
			out[l.by[i]] = lb[b]
		}
		return out
	}
	at := func(t int64) int { return g.index(t - g.step + l.offsetMs) }
	v := &value{kind: l.t.kind, unit: l.t.unit, labels: l.t.labels, windowMs: w}
	if sp.metric == PreaggRequests {
		for _, sr := range res.Series {
			s := newSeries(relabel(sr.Labels), g.n)
			for _, p := range sr.Points {
				if i := at(p.TimeMs); i >= 0 && p.Value > 0 {
					s.v[i] = p.Value
				}
			}
			v.s = append(v.s, s)
		}
		sortSeries(v.s)
		return v, nil
	}
	for _, sr := range res.Series {
		sr.Labels["__bucket"] = sr.Labels["vmrange"]
	}
	bounds, pos := bucketsOf(res.Series)
	v.bounds = bounds
	hs := map[string]*hseries{}
	var order []string
	for _, sr := range res.Series {
		lb := relabel(sr.Labels)
		key := labelKey(lb, l.by)
		b, ok := pos[sr.Labels["__bucket"]]
		if !ok { // not a bucket series (no vmrange label)
			continue
		}
		h := hs[key]
		if h == nil {
			h = &hseries{labels: lb, c: zeros(g.n, len(bounds))}
			hs[key] = h
			order = append(order, key)
		}
		for _, p := range sr.Points {
			if i := at(p.TimeMs); i >= 0 {
				h.c[i][b] += p.Value
			}
		}
	}
	for _, k := range order {
		v.h = append(v.h, hs[k])
	}
	return v, nil
}
