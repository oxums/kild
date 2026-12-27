package ql

import (
	"strings"

	"github.com/lu2000luk/kild/core/telemetry/query"
)

// Line is a logs or http query reduced to what one log line decides (D213):
// log-based metrics are counted as lines arrive, so only a filter can be
// judged; the count, the summed field and the labels are chosen beside it.
type Line struct {
	Query  string       // the query itself, without a name, comments after it or a ; at the end
	Source string       // logs or http
	Terms  []query.Term // the source's own terms and the filter, lowered (no project scope)
	Field  string       // the summed field's Kild name ("@x" or a label); "" counts lines
	Labels []string     // the labels' Kild names, in order
}

// LogMetricPrefix starts every log-based metric's stored name.
const LogMetricPrefix = "kild_log_"

// Builtin reports whether name is one of the language's own metric names
// (or the RailQL name of one), so a log-based metric cannot shadow it.
func Builtin(name string) bool {
	_, known := metricByName(name)
	return known && !strings.HasPrefix(name, LogMetricPrefix) || name == PreaggBuckets
}

// CompileLine checks a logs or http query for a log-based metric: a source
// and a filter, nothing that needs more than one line (a rollup, a stage,
// arithmetic) and fields that exist. field ("" counts lines) and labels are
// field names of the source, @key for the app's own.
func CompileLine(q, field string, labels []string, o Options) (*Line, error) {
	if o.MaxLength > 0 && len(q) > o.MaxLength {
		return nil, errf("E_QUERY_TOO_LONG", o.MaxLength, len(q), "Shorten it, or raise telemetry.query.max_length.", "the query is %d characters; the limit is %d", len(q), o.MaxLength)
	}
	parts, _, err := split(q)
	if err != nil {
		return nil, err
	}
	if parts[0].err != nil {
		return nil, parts[0].err
	}
	if err := One(q, "a log-based metric counts", "Make a metric for each."); err != nil {
		return nil, err
	}
	c, n := &compiler{q: q, o: &o}, parts[0].x
	pl, ok := n.(*Pipeline)
	if !ok {
		start, end := n.span()
		what := "arithmetic between queries"
		if _, isNum := n.(*Number); isNum {
			what = "a bare number"
		}
		fix := "Keep one source and its filter, like logs{level=error}."
		if st, isStaged := n.(*Staged); isStaged && len(st.Stages) > 0 {
			start, what = st.Stages[0].Pos, "the stage | "+st.Stages[0].Name
			fix = "Drop the stages: a log-based metric is counted line by line, then charted with stages like any metric."
			if inner, single := st.X.(*Pipeline); single && !st.Paren {
				return nil, &Error{Diags: []Diagnostic{diag("E_NOT_SUPPORTED", start, end, what+" needs more than one line, so a log-based metric cannot use it", fix,
					Fix{"Keep the filter", strings.TrimSpace(q[inner.Pos:inner.End])})}}
			}
		}
		return nil, errf("E_NOT_SUPPORTED", start, end, fix, "%s needs more than one line, so a log-based metric cannot use it", what)
	}
	if pl.Source != "logs" && pl.Source != "http" {
		return nil, errf("E_NOT_SUPPORTED", pl.Pos, pl.Pos+len(pl.Source), "Start with logs{…} or http{…}.", "a log-based metric counts log lines; %s is not a log source", pl.Source)
	}
	if r := pl.Rollup; r != nil {
		fix := "Drop the rollup and choose count or a field, and the labels, beside the query."
		head := q[pl.Pos:r.Pos] // r.Pos is the function, after the rollup keyword
		if i := strings.LastIndex(head, "rollup"); i >= 0 {
			head = head[:i]
		}
		return nil, &Error{Diags: []Diagnostic{diag("E_NOT_SUPPORTED", r.Pos, r.End, "rollup "+r.Fn+" aggregates many lines, so a log-based metric cannot use it", fix,
			Fix{"Keep the filter", strings.TrimSpace(head)})}}
	}
	src := sourceByName(pl.Source)
	l := &leaf{pl: pl, src: src}
	out := &Line{Query: q[pl.Pos:max(pl.Pos+len(pl.Source), pl.FilterEnd)], Source: src.Name, Terms: append([]query.Term{}, src.base...)}
	ts, _, err := c.sourceFilter(pl.Filter, src, l) // http leaves previews out unless asked (D310)
	if err != nil {
		return nil, err
	}
	out.Terms = append(out.Terms, ts...)
	if field != "" {
		kild, f, err := c.fieldOf(fieldRef(field), src, false)
		if err != nil {
			return nil, beside(err, "field")
		}
		if f != nil && !f.Numeric {
			return nil, errf("E_FIELD_NOT_NUMERIC", 0, 0, "Pick a number such as total_duration, or count lines.", "%s is not a number, so it cannot be summed", field)
		}
		if kild == "_msg" {
			return nil, errf("E_FIELD_NOT_NUMERIC", 0, 0, "Pick a number, or count lines.", "message is text")
		}
		out.Field = kild
	}
	for _, lb := range labels {
		kild, f, err := c.fieldOf(fieldRef(lb), src, true)
		if err != nil {
			return nil, beside(err, "label")
		}
		if f != nil && !f.Label || kild == "_msg" {
			return nil, errf("E_UNKNOWN_LABEL", 0, 0, "Group by a label such as service, level or an @key of your app.", "%s is a measurement, not a label", lb)
		}
		out.Labels = append(out.Labels, kild)
	}
	return out, nil
}

func fieldRef(s string) FieldRef {
	s = strings.TrimSpace(s)
	if name, ok := strings.CutPrefix(s, "@"); ok {
		return FieldRef{Name: name, Custom: true}
	}
	return FieldRef{Name: s}
}

// beside marks diagnostics about a field typed beside the query: their
// offsets and corrected queries are about the query, so they are dropped.
func beside(err error, what string) error {
	e, ok := err.(*Error)
	if !ok {
		return err
	}
	for i := range e.Diags {
		d := &e.Diags[i]
		d.Message = "the " + what + ": " + d.Message
		d.Start, d.End, d.Fixes = 0, 0, nil
	}
	return e
}

// LabelName is the stored label name for a field: @user.tier is user_tier.
func LabelName(kild string) string {
	s := strings.TrimPrefix(kild, "@")
	b := []byte(s)
	for i, ch := range b {
		ok := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch == '_' || i > 0 && ch >= '0' && ch <= '9'
		if !ok {
			b[i] = '_'
		}
	}
	if len(b) == 0 {
		return "_"
	}
	return string(b)
}
