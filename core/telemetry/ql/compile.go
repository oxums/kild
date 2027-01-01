package ql

import (
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/telemetry/query"
)

// typ is what an expression yields, known before it runs.
type typ struct {
	kind      string
	unit      Unit
	labels    []string // nil with known false: not known (metrics)
	known     bool
	extracted bool
}

// cnode is a compiled expression.
type cnode interface{ typ() typ }

// leaf is one source read: rows, an event rollup or a metric.
type leaf struct {
	t        typ
	pl       *Pipeline
	src      *Source // nil: a metric
	metric   Metric
	filter   []query.Term // lowered, without the scope
	fn       string       // rollup function ("" rows)
	field    string       // Kild name of the rolled-up field
	fieldRef *FieldRef
	by       []string // RailQL names
	byKild   []string // Kild names
	overMs   int64    // 0: the step
	offsetMs int64
	overTime string // metrics: the store's over_time function
	ready    *Ready // it has a name of its own
}

type stagedNode struct {
	t      typ
	x      cnode
	stages []*Stage
	types  []typ // the input type of each stage
}

type binNode struct {
	t    typ
	op   byte
	l, r cnode
	pos  int
	end  int
}

type numNode struct {
	t typ
	v float64
}

func (l *leaf) typ() typ       { return l.t }
func (s *stagedNode) typ() typ { return s.t }
func (b *binNode) typ() typ    { return b.t }
func (n *numNode) typ() typ    { return n.t }

// compiler checks a parsed query and lowers it to store calls.
type compiler struct {
	q       string
	o       *Options
	warns   []Diagnostic
	sources int
}

func (c *compiler) warn(d Diagnostic) { c.warns = append(c.warns, d) }

func (c *compiler) node(n Node) (cnode, error) {
	switch n := n.(type) {
	case *Pipeline:
		return c.pipeline(n)
	case *Number:
		u := Unit{Dim: "ratio", F: 1, Name: ""}
		if n.Unit != "" {
			u, _ = lookupUnit(n.Unit)
		}
		return &numNode{t: typ{kind: "number", unit: u, known: true}, v: n.V}, nil
	case *Staged:
		return c.staged(n)
	case *Binary:
		return c.binary(n)
	}
	return nil, errf("E_SYNTAX", 0, len(c.q), "", "unexpected expression")
}

func (c *compiler) pipeline(pl *Pipeline) (cnode, error) {
	c.sources++
	if max := c.o.MaxSources; max > 0 && c.sources > max {
		return nil, errf("E_TOO_MANY_SOURCES", pl.Pos, pl.End, "Split the query, or raise telemetry.query.max_sources.", "more than %d sources in one query", max)
	}
	l := &leaf{pl: pl}
	if pl.Source == "metric" {
		return c.metricLeaf(l)
	}
	r := pl.Rollup
	rd := readyByName(pl.Source)
	if r != nil && r.Without {
		return nil, &Error{Diags: []Diagnostic{diag("E_WITHOUT_ON_ROLLUP", r.WithoutAt, r.End, "a rollup keeps the labels named with by; without is for stages", "Group with by, then drop labels in a stage: | sum without replica.")}}
	}
	if rd != nil && rd.what != "" {
		return c.activeLeaf(l, rd)
	}
	src := sourceByName(pl.Source)
	if rd != nil {
		var err error
		if r, err = rd.rollupOf(pl); err != nil {
			return nil, err
		}
		l.ready, src = rd, rd.src
	}
	if src.Missing != "" {
		return nil, errf("E_NOT_SUPPORTED", pl.Pos, pl.Pos+len(pl.Source), "Query http, logs, build_logs, traces, spans or metric <name>.", "%s: %s", pl.Source, src.Missing)
	}
	l.src = src
	ts, filter, err := c.sourceFilter(pl.Filter, src, l)
	if err != nil {
		return nil, err
	}
	l.filter = ts
	if filter != nil && c.onlySearch(filter) {
		c.warn(diag("W_EXPENSIVE_FILTER", pl.FilterPos, pl.FilterEnd, "a message search alone reads every line in the range", "Add a label such as service=api."))
	}
	if r == nil {
		kind := KindRows
		if src.rowsOnly != "" {
			kind = src.rowsOnly
		}
		l.t = typ{kind: kind, known: true}
		return l, nil
	}
	if src.rowsOnly != "" {
		return nil, errf("E_NOT_SUPPORTED", r.Pos, r.End, "List them without a rollup, or chart durations on the Traces page.", "Kild cannot roll up %s yet", src.Name)
	}
	l.fn, l.overMs, l.offsetMs = r.Fn, r.OverMs, r.OffsetMs
	if r.OverMs > 0 && r.Fn == "count_distinct" {
		return nil, errf("E_STAGE_TYPE", r.OverPos-4, r.End, "Drop over: count_distinct counts per step.", "count_distinct takes no window")
	}
	fnEnd := r.FnPos + len(r.Fn)
	switch r.Fn {
	case "count":
		if r.Field != nil {
			return nil, &Error{Diags: []Diagnostic{diag("E_SYNTAX", r.FnPos, r.Field.End+1, "count counts events and takes no field", "Write count; to count values use count_distinct("+r.Field.String()+").",
				Fix{"Count events", replace(c.q, fnEnd, r.Field.End+1, "")})}}
		}
		l.t = typ{kind: KindCounter, unit: countUnit(src.Count)}
	case "sum", "avg", "min", "max", "first", "last", "count_distinct", "histogram":
		if r.Field == nil {
			d := diag("E_FIELD_REQUIRED", r.FnPos, fnEnd, r.Fn+" needs a field to read", "Name it: "+r.Fn+"(field).")
			if src.Name == "http" {
				d.Fixes = []Fix{{"Use total_duration", replace(c.q, fnEnd, fnEnd, "(total_duration)")}}
			}
			return nil, &Error{Diags: []Diagnostic{d}}
		}
		kild, f, err := c.fieldOf(*r.Field, src, false)
		if err != nil {
			return nil, err
		}
		if r.Fn != "count_distinct" && f != nil && !f.Numeric {
			return nil, errf("E_FIELD_NOT_NUMERIC", r.Field.Pos, r.Field.End, "Use count, or count_distinct("+r.Field.String()+") for text.", "%s is not a number, so %s cannot read it", r.Field, r.Fn)
		}
		l.field, l.fieldRef = kild, r.Field
		u := Unit{}
		if f != nil && f.Unit != "" {
			u, _ = lookupUnit(f.Unit)
		}
		switch r.Fn {
		case "histogram":
			l.t = typ{kind: KindHistogram, unit: u}
		case "sum":
			l.t = typ{kind: KindCounter, unit: u}
		case "count_distinct":
			l.t = typ{kind: KindGauge, unit: countUnit("distinct " + r.Field.String())}
		default:
			l.t = typ{kind: KindGauge, unit: u}
		}
	default:
		d := diag("E_SYNTAX", r.FnPos, fnEnd, strconv.Quote(r.Fn)+" is not a rollup function", "Use count, sum(F), avg(F), min(F), max(F), first(F), last(F), count_distinct(F) or histogram(F).")
		if best := closest(r.Fn, rollupFns); best != "" {
			d.Fixes = []Fix{{"Use " + best, replace(c.q, r.FnPos, fnEnd, best)}}
		}
		return nil, &Error{Diags: []Diagnostic{d}}
	}
	for _, b := range r.By {
		kild, f, err := c.fieldOf(b, src, true)
		if err != nil {
			return nil, err
		}
		if f != nil && !f.Label {
			return nil, errf("E_UNKNOWN_LABEL", b.Pos, b.End, "Group by a label such as service, method or http_status_class.", "%s is a measurement, not a label: it cannot group", b)
		}
		l.by, l.byKild = append(l.by, b.String()), append(l.byKild, kild)
	}
	l.t.labels, l.t.known = append([]string{}, l.by...), true
	return l, nil
}

// sourceFilter lowers a source's filter: what the source leaves out unless an
// option is on (D310), then the filter's own terms. It also returns the
// filter without its options.
func (c *compiler) sourceFilter(f FNode, src *Source, l *leaf) ([]query.Term, FNode, error) {
	f, on := c.options(f, src)
	var ts []query.Term
	for _, o := range src.Options {
		if !on[o.Name] {
			ts = append(ts, o.exclude)
		}
	}
	if f != nil {
		own, err := c.lower(f, src, l)
		if err != nil {
			return nil, nil, err
		}
		ts = append(ts, own...)
	}
	return ts, f, nil
}

// options takes the source's options (bare words like include_previews) out
// of the filter's top level, and reports which are on: written, or implied by
// a comparison on their field anywhere in the filter (http{preview=true}).
// An option nested in OR, NOT or parentheses stays, and lower refuses it.
func (c *compiler) options(f FNode, src *Source) (FNode, map[string]bool) {
	on := map[string]bool{}
	if f == nil || len(src.Options) == 0 {
		return f, on
	}
	take := func(n FNode) bool {
		if s, ok := n.(*FSearch); ok && s.Bare {
			if o := src.option(s.Text); o != nil {
				on[o.Name] = true
				return true
			}
		}
		return false
	}
	switch n := f.(type) {
	case *FSearch:
		if take(n) {
			f = nil
		}
	case *FAnd:
		var keep []FNode
		for _, x := range n.Items {
			if !take(x) {
				keep = append(keep, x)
			}
		}
		switch len(keep) {
		case 0:
			f = nil
		case 1:
			f = keep[0]
		default:
			f = &FAnd{Pos: n.Pos, End: n.End, Items: keep}
		}
	}
	for _, o := range src.Options {
		if !on[o.Name] && compares(f, o.field) {
			on[o.Name] = true
		}
	}
	return f, on
}

// compares reports whether the filter compares field anywhere.
func compares(n FNode, field string) bool {
	switch n := n.(type) {
	case *FCmp:
		return !n.Field.Custom && n.Field.Name == field
	case *FNot:
		return compares(n.X, field)
	case *FAnd:
		for _, x := range n.Items {
			if compares(x, field) {
				return true
			}
		}
	case *FOr:
		for _, x := range n.Items {
			if compares(x, field) {
				return true
			}
		}
	}
	return false
}

func (c *compiler) onlySearch(n FNode) bool {
	switch n := n.(type) {
	case *FSearch:
		return true
	case *FAnd:
		for _, x := range n.Items {
			if !c.onlySearch(x) {
				return false
			}
		}
		return true
	}
	return false
}

func (c *compiler) metricLeaf(l *leaf) (cnode, error) {
	pl := l.pl
	m, known := metricByName(pl.Metric)
	l.metric = m
	if m.scope == scopeAdmin && !c.o.Admin {
		return nil, errf("E_ADMIN_ONLY", pl.MetricPos, pl.MetricPos+len(pl.Metric), "Ask an instance owner or admin to run it, or to make you an admin in Settings › Users.", "%s describes the machine Kild runs on, which only instance admins see", pl.Metric)
	}
	if rd := readyByName(pl.Metric); !known && rd != nil { // it stays the app's own metric, whatever that says
		c.warn(diag("W_UNKNOWN_METRIC", pl.MetricPos, pl.MetricPos+len(pl.Metric), "metric "+pl.Metric+" is what a service sends over OTLP by this name, not Kild's count of workflows",
			"Write "+rd.Name+" without metric for Kild's.", Fix{"Use " + rd.Name, replace(c.q, pl.Pos, pl.MetricPos, "")}))
	} else if !known && !strings.Contains(pl.Metric, ".") {
		// A typo of a built-in name gets a one-click fix; other names may be OTLP metrics.
		var names []string
		for _, x := range metrics {
			names = append(names, x.Name)
		}
		if best := closest(pl.Metric, names); best != "" {
			c.warn(diag("W_UNKNOWN_METRIC", pl.MetricPos, pl.MetricPos+len(pl.Metric), strconv.Quote(pl.Metric)+" is not a built-in metric; it only has data if a service sends it over OTLP",
				"Did you mean "+best+"?", Fix{"Use " + best, replace(c.q, pl.MetricPos, pl.MetricPos+len(pl.Metric), best)}))
		}
	}
	if pl.Filter != nil {
		ts, err := c.lower(pl.Filter, nil, l)
		if err != nil {
			return nil, err
		}
		l.filter = ts
	}
	u := metricUnit(m.Unit)
	kind := m.Kind
	fn := ""
	if r := pl.Rollup; r != nil {
		if r.Field != nil {
			return nil, errf("E_SYNTAX", r.Pos, r.End, "A metric rollup is one of sum, avg, min, max, last with optional by and over: rollup max by service.", "a metric rollup takes no field")
		}
		for _, b := range r.By {
			l.by = append(l.by, b.String())
		}
		fn, l.overMs, l.offsetMs = r.Fn, r.OverMs, r.OffsetMs
		allowed := map[string][]string{KindCounter: {"sum"}, KindUpDown: {"avg", "min", "max", "last"}, KindGauge: {"last", "avg", "min", "max"}}[kind]
		ok := false
		for _, a := range allowed {
			ok = ok || a == fn
		}
		if !ok {
			code := "E_STAGE_TYPE"
			if kind == KindCounter {
				code = "E_ROLLUP_ON_COUNTER"
			} else if fn == "sum" {
				code = "E_SUM_OF_GAUGE"
			}
			return nil, errf(code, r.FnPos, r.FnPos+len(fn), "Use "+strings.Join(allowed, ", ")+".", "%s is a %s: rollup %s does not fit it", pl.Metric, kindName(kind), fn)
		}
	} else {
		fn = map[string]string{KindCounter: "sum", KindUpDown: "avg", KindGauge: "last"}[kind]
	}
	switch {
	case m.perSecond:
		l.overTime = "avg" // a per-second level, × window seconds below
		if fn != "sum" {
			l.overTime = fn
		}
		u = Unit{Dim: u.Dim, F: u.F, Name: u.Name}
	case m.cumulative:
		l.overTime = "increase"
	case m.delta:
		l.overTime = "sum"
	default:
		l.overTime = fn
	}
	l.t = typ{kind: kind, unit: u}
	if len(l.by) > 0 {
		l.t.labels, l.t.known = append([]string{}, l.by...), true
	}
	return l, nil
}

// metricUnit reads a catalog unit: "B", "B/s", "cores", "requests".
func metricUnit(s string) Unit {
	base, per, rate := strings.Cut(s, "/")
	u, ok := lookupUnit(base)
	if !ok {
		if base == "" {
			return Unit{}
		}
		u = countUnit(base)
		if base == "cores" {
			u = Unit{Dim: "cores", F: 1, Name: "cores"}
		}
	}
	if rate && per == "s" {
		u = rateUnit(u, 1, "s")
	}
	return u
}

func kindName(k string) string {
	return map[string]string{KindCounter: "counter", KindUpDown: "up-down counter", KindGauge: "gauge", KindHistogram: "histogram", KindRows: "list of rows"}[k]
}

// fieldOf resolves a field name of a source to its Kild name ("@x" or a label).
func (c *compiler) fieldOf(f FieldRef, src *Source, grouping bool) (string, *Field, error) {
	if f.Custom {
		if src != nil && !src.Custom {
			return "", nil, errf("E_UNKNOWN_FIELD", f.Pos, f.End, "Use one of "+src.Name+"'s fields; @keys are for logs and build_logs.", "%s has no custom fields", src.Name)
		}
		if src == nil {
			return "", nil, &Error{Diags: []Diagnostic{diag("E_UNKNOWN_FIELD", f.Pos, f.End, "metrics have labels, not custom fields", "Write it without @.", Fix{"Drop the @", replace(c.q, f.Pos, f.Pos+1, "")})}}
		}
		if strings.Contains(f.Name, "*") {
			return "", nil, errf("E_NOT_SUPPORTED", f.Pos, f.End, `Name the key, like @user_id=42, or search the message: "42".`, "Kild cannot compare every key at once")
		}
		return "@" + f.Name, nil, nil
	}
	if src == nil { // metric labels: any name
		return f.Name, nil, nil
	}
	fd := src.field(f.Name)
	if fd == nil {
		d := diag("E_UNKNOWN_FIELD", f.Pos, f.End, src.Name+" has no field "+strconv.Quote(f.Name), "")
		var names []string
		for _, x := range src.Fields {
			if x.Missing == "" && (!grouping || !x.Numeric) {
				names = append(names, x.Name)
			}
		}
		if best := closest(f.Name, names); best != "" {
			d.Fix = "Did you mean " + best + "?"
			d.Fixes = append(d.Fixes, Fix{"Use " + best, replace(c.q, f.Pos, f.End, best)})
		}
		if src.Custom {
			d.Fix = strings.TrimSpace(d.Fix + " Your app's own keys take an @: @" + f.Name + ".")
			d.Fixes = append(d.Fixes, Fix{"Use @" + f.Name, replace(c.q, f.Pos, f.Pos, "@")})
		}
		if d.Fix == "" {
			d.Fix = "Fields of " + src.Name + ": " + strings.Join(names, ", ") + "."
		}
		return "", nil, &Error{Diags: []Diagnostic{d}}
	}
	if fd.Missing != "" {
		return "", nil, errf("E_NOT_SUPPORTED", f.Pos, f.End, "", "%s", fd.Missing)
	}
	return fd.Kild, fd, nil
}

// lower turns a RailQL filter into Kild filter terms for the store.
func (c *compiler) lower(n FNode, src *Source, l *leaf) ([]query.Term, error) {
	switch n := n.(type) {
	case *FAnd:
		var out []query.Term
		for _, x := range n.Items {
			ts, err := c.lower(x, src, l)
			if err != nil {
				return nil, err
			}
			out = append(out, ts...)
		}
		return out, nil
	case *FOr:
		or := query.Term{Op: "or"}
		for _, x := range n.Items {
			ts, err := c.lower(x, src, l)
			if err != nil {
				return nil, err
			}
			or.Any = append(or.Any, &query.Filter{Terms: ts})
		}
		if (src == nil || l.ready != nil && l.ready.what != "") && !or.OneLabel() {
			return nil, errf("E_NOT_SUPPORTED", n.Pos, n.End, "Split it into two queries.", "in a metric filter OR takes values of one label, like (service=api OR service=web)")
		}
		return []query.Term{or}, nil
	case *FNot:
		ts, err := c.lower(n.X, src, l)
		if err != nil {
			return nil, err
		}
		if len(ts) == 1 {
			ts[0].Not = !ts[0].Not
			return ts, nil
		}
		return []query.Term{{Op: "and", Any: []*query.Filter{{Terms: ts}}, Not: true}}, nil
	case *FSearch:
		if src != nil && n.Bare {
			if o := src.option(n.Text); o != nil {
				return nil, errf("E_FILTER_SYNTAX", n.Pos, n.End, "Write it beside the other terms, at the top of the filter: "+o.Example+".",
					"%s is an option of the whole source, so it cannot sit inside OR, - or parentheses", o.Name)
			}
		}
		if src == nil || !src.Message {
			what := "metrics"
			if src != nil {
				what = src.Name
			}
			return nil, errf("E_FREETEXT_IN_FILTER", n.Pos, n.End, "Compare a field instead, like path:/checkout.", "%s has no message text to search for %q", what, n.Text)
		}
		return []query.Term{{Value: strings.ToLower(strings.ReplaceAll(n.Text, `\*`, "*"))}}, nil
	case *FCmp:
		return c.cmp(n, src, l)
	}
	return nil, nil
}

func (c *compiler) cmp(n *FCmp, src *Source, l *leaf) ([]query.Term, error) {
	kild, fd, err := c.fieldOf(n.Field, src, false)
	if err != nil {
		return nil, err
	}
	op, v := n.Op, n.Value
	if op == ":" || op == ":~" {
		if strings.Contains(v, "*") && !strings.Contains(v, `\*`) {
			c.warn(diag("W_WILDCARD_IN_CONTAINS", n.Pos, n.End, "* in "+op+" is a literal star", "Use = for wildcards.", Fix{"Use =", replace(c.q, n.ValuePos-len(op), n.ValuePos, "=")}))
		}
		v = "*" + strings.ReplaceAll(v, "*", `\*`) + "*"
		op = map[string]string{":": "=", ":~": "=~"}[op]
	}
	if kild == "_msg" { // message:… is message search
		if op != "=" && op != "=~" {
			return nil, errf("E_FILTER_OPERATOR", n.Pos, n.End, `Search it: message:~"timeout" or "timeout".`, "message takes : or :~")
		}
		parts, _ := query.GlobParts(v)
		if parts = slices.DeleteFunc(parts, func(s string) bool { return s == "" }); len(parts) > 1 {
			return nil, errf("E_FILTER_OPERATOR", n.Pos, n.End, `Search for each piece: "`+strings.Join(parts, `" "`)+`".`, "a message search takes no * inside the text")
		}
		return []query.Term{{Value: strings.ToLower(strings.Join(parts, ""))}}, nil
	}
	t := query.Term{Key: kild, Op: op, Value: v}
	if a, ok := strings.CutPrefix(kild, "@"); ok {
		t.Attr, t.Key = true, a
	}
	name := n.Field.Name
	isLevel := !n.Field.Custom && name == "level"
	if query.Numeric(op) && !isLevel {
		numeric := n.Field.Custom || fd != nil && fd.Numeric
		if !numeric {
			return nil, errf("E_FILTER_OPERATOR", n.Pos, n.End, "Use = or : on text, or a numeric field.", "%s is text: %s compares numbers", n.Field, op)
		}
	}
	// numbers with units are converted to the field's unit
	if fd != nil && fd.Numeric && op != "=*" && op != "!=*" {
		num, unit, ok := splitNum(v)
		if !ok && query.Numeric(op) {
			return nil, errf("E_FILTER_OPERATOR", n.ValuePos, n.End, "Compare with a number, like "+name+op+"500.", "%q is not a number", v)
		}
		if ok && unit != "" {
			from, known := lookupUnit(unit)
			to, _ := lookupUnit(fd.Unit)
			switch {
			case !known:
				return nil, errf("E_UNKNOWN_UNIT", n.ValuePos, n.End, "Units are "+strings.Join(unitNames(), " ")+".", "%q is not a unit", unit)
			case fd.Unit == "" || !sameDim(from, to):
				return nil, errf("E_UNIT_MISMATCH", n.ValuePos, n.End, "Drop the unit or use one of "+fd.Unit+"'s kind.", "%s is in %s, not %s", name, orNone(fd.Unit), unit)
			}
			num = convert(num, from, to)
		}
		if ok {
			t.Value = strconv.FormatFloat(num, 'f', -1, 64)
		}
	}
	if n.Field.Custom && query.Numeric(op) {
		if _, err := strconv.ParseFloat(v, 64); err != nil {
			return nil, errf("E_FILTER_OPERATOR", n.ValuePos, n.End, "Compare with a number: @"+name+op+"10. Custom fields take no units.", "%q is not a number", v)
		}
	}
	switch {
	case isLevel:
		lv := strings.ToLower(strings.Trim(v, "*"))
		if _, ok := query.Levels[lv]; !ok && op != "=*" && op != "!=*" {
			return nil, &Error{Diags: []Diagnostic{diag("E_UNKNOWN_VALUE", n.ValuePos, n.End, "level takes debug, info, warn, error or fatal", "Pick one of them.",
				fixValue(c.q, n, lv, []string{"debug", "info", "warn", "error", "fatal"})...)}}
		}
		t.Value = lv
	case src != nil && src.Name == "http" && name == "preview" && op != "=*" && op != "!=*":
		// only previews carry the attribute ("true"), so false is written as its absence (D310)
		b, err := strconv.ParseBool(strings.ToLower(v))
		if err != nil {
			return nil, &Error{Diags: []Diagnostic{diag("E_UNKNOWN_VALUE", n.ValuePos, n.End, "preview takes true or false", "Pick one of them.",
				fixValue(c.q, n, strings.ToLower(v), []string{"true", "false"})...)}}
		}
		if op != "=" && op != "!=" && op != "=~" && op != "!~" {
			return nil, errf("E_FILTER_OPERATOR", n.Pos, n.End, "Write preview=true or preview=false.", "preview takes = and !=")
		}
		return []query.Term{{Attr: true, Key: "preview", Op: "=", Value: "true", Not: b == (op == "!=" || op == "!~")}}, nil
	case src != nil && src.Name == "http" && name == "http_status_class" && op != "=*" && op != "!=*":
		cls := strings.ToLower(v)
		if len(cls) != 3 || cls[1:] != "xx" || cls[0] < '1' || cls[0] > '5' {
			return nil, &Error{Diags: []Diagnostic{diag("E_UNKNOWN_VALUE", n.ValuePos, n.End, "http_status_class takes 1xx, 2xx, 3xx, 4xx or 5xx", "Pick one of them.",
				fixValue(c.q, n, cls, []string{"1xx", "2xx", "3xx", "4xx", "5xx"})...)}}
		}
		if op != "=" && op != "!=" && op != "=~" && op != "!~" {
			return nil, errf("E_FILTER_OPERATOR", n.Pos, n.End, "Use = or !=, or compare http_status: http_status>=500.", "http_status_class takes = and !=")
		}
		// a numeric range on the status works on every stored request, old ones included
		lo := int(cls[0]-'0') * 100
		g := query.Term{Op: "and", Any: []*query.Filter{{Terms: []query.Term{
			{Attr: true, Key: "status", Op: ">=", Value: strconv.Itoa(lo)}, {Attr: true, Key: "status", Op: "<", Value: strconv.Itoa(lo + 100)}}}}}
		g.Not = op == "!=" || op == "!~"
		return []query.Term{g}, nil
	case !n.Field.Custom && name == "service" && c.o.Resolve != nil && op != "=*" && op != "!=*":
		ids, all := c.o.Resolve(v, op == "=~" || op == "!~")
		if len(ids) == 0 {
			d := diag("E_UNKNOWN_VALUE", n.ValuePos, n.End, "no service matches "+strconv.Quote(v)+" here", "Pick a service by name or id.")
			if best := closest(v, all); best != "" {
				d.Fixes = []Fix{{"Use " + best, replace(c.q, n.ValuePos, n.End, quoteIf(best))}}
			}
			return nil, &Error{Diags: []Diagnostic{d}}
		}
		neg := op == "!=" || op == "!~"
		if len(ids) == 1 {
			return []query.Term{{Key: "service", Op: map[bool]string{true: "!=", false: "="}[neg], Value: ids[0]}}, nil
		}
		or := query.Term{Op: "or", Not: neg}
		for _, id := range ids {
			or.Any = append(or.Any, &query.Filter{Terms: []query.Term{{Key: "service", Op: "=", Value: id}}})
		}
		return []query.Term{or}, nil
	}
	return []query.Term{t}, nil
}

func orNone(u string) string {
	if u == "" {
		return "plain numbers"
	}
	return u
}

// quoteIf writes a value for a fix, in quotes when it would end early or start a comment without them.
func quoteIf(s string) string {
	if strings.ContainsAny(s, " \t(){}\"") || strings.Contains(s, "--") {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	return s
}

func fixValue(q string, n *FCmp, got string, allowed []string) []Fix {
	if best := closest(got, allowed); best != "" {
		return []Fix{{"Use " + best, replace(q, n.ValuePos, n.End, best)}}
	}
	return nil
}

// splitNum reads "2s", "2000", "1.5GiB" into a number and its unit.
func splitNum(s string) (float64, string, bool) {
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.' || i == 0 && s[i] == '-') {
		i++
	}
	if i == 0 {
		return 0, "", false
	}
	v, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, "", false
	}
	return v, s[i:], true
}
