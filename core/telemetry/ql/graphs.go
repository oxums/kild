package ql

// Several graphs in one query (kQL, D392). A ; B puts graphs under each other
// on one time axis, A & B puts two lines in one graph, as "name" names a part
// and | compare 1d adds the same line from a day earlier. This is one layer
// above the single query: read the parts, check each, run them at the same
// time within the limits of one query, join the answer. A query without the
// new symbols never comes past runOne, so its answer stays as it was.
//
// No graph gets two scales: where two lines cross then means nothing
// (https://www.datawrapper.de/blog/dualaxis), so different units under & are
// drawn as two graphs, with a warning.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
)

// part is one query between the separators.
type part struct {
	pos, end int // its text, without the space around it
	stmt     int // parts joined by & share it
	x        Node
	name     string
	back     []int64 // compare: how much earlier, in ms
	backPos  int     // the | of the first compare
	backEnd  int
	err      *Error
}

func (pt *part) text(q string) string { return q[pt.pos:pt.end] }

// What no setting can raise. The parser calls itself for every open
// parenthesis, and Go ends the whole server when a stack is full, so a text
// is refused before it is read; the settings stop far earlier.
const (
	hardLength = 100_000 // the most telemetry.query.max_length can be
	hardParts  = 256
	hardFixes  = 8      // a fix holds the whole text, so only the first broken parts get theirs
	hardPoints = 11_000 // of a number's line, which no store bounds: what the stores allow a series by default
)

// split reads the parts of a query. plain says it uses none of kQL's symbols.
// Separators are found by the parser itself, so a ; or & in quotes, comments
// or an unquoted filter value (http{query:a=1&b=2}) never splits. After a
// part that does not parse, reading goes on at the next separator.
func split(q string) (parts []*part, plain bool, err error) {
	if len(q) > hardLength {
		return nil, false, errf("E_QUERY_TOO_LONG", hardLength, len(q), "Shorten it.", "the query is %d characters; no query may have more than %d", len(q), hardLength)
	}
	broken := 0
	p := &parser{q: q, src: stripComments(q)}
	p.ws()
	if p.i >= len(p.src) {
		return nil, false, errf("E_SYNTAX", 0, 0, "Start with a source: http, logs, build_logs, traces, spans or metric <name>, or with a name such as failed_workflows.", "the query is empty")
	}
	plain = true
	for stmt, sep := 0, -1; ; {
		p.ws()
		if p.i >= len(p.src) && sep >= 0 && p.src[sep] == ';' {
			return parts, false, nil // a ; at the end is harmless
		}
		if len(parts) == hardParts {
			return nil, false, errf("E_TOO_MANY_GRAPHS", p.i, len(q), "Remove some.", "the query has more than %d parts", hardParts)
		}
		pt := &part{pos: p.i, stmt: stmt}
		parts = append(parts, pt)
		if err := p.part(pt, sep); err != nil {
			if !errors.As(err, &pt.err) {
				return nil, false, err
			}
			pt.err.fixless(&broken)
			p.i = nextSep(p.src, pt.pos)
		}
		pt.end = pt.pos + len(strings.TrimRight(p.src[pt.pos:p.i], " \t\r\n"))
		if pt.name != "" || len(pt.back) > 0 {
			plain = false
		}
		if p.i >= len(p.src) {
			return parts, plain, nil
		}
		plain = false
		if sep = p.i; p.src[sep] == ';' {
			stmt++
		}
		p.i++
	}
}

func isSep(c byte) bool { return c == ';' || c == '&' }

// fixless counts broken parts, and takes the fixes from those past the first few.
func (e *Error) fixless(broken *int) {
	if *broken++; *broken > hardFixes {
		for i := range e.Diags {
			e.Diags[i].Fixes = nil
		}
	}
}

// part reads one part up to its separator. sep is the separator before it (-1: none).
func (p *parser) part(pt *part, sep int) error {
	p.start = p.i
	if p.i >= len(p.src) || isSep(p.src[p.i]) {
		at, where := p.i, "before"
		if at >= len(p.src) {
			at, where = sep, "after"
		}
		return &Error{Diags: []Diagnostic{diag("E_SYNTAX", at, at+1, "there is no query "+where+" this "+p.src[at:at+1], "Write a query there, or remove the "+p.src[at:at+1]+".",
			Fix{"Remove it", strings.TrimSpace(replace(p.q, at, at+1, ""))})}}
	}
	x, err := p.additive()
	if err != nil {
		return err
	}
	pt.x = x
	tail := -1 // where compare or as began: nothing but them may follow
	for {
		p.ws()
		if tail < 0 {
			tail = p.i
		}
		switch {
		case p.i >= len(p.src) || isSep(p.src[p.i]):
			return nil
		case p.atCompare():
			if len(pt.back) == 0 {
				pt.backPos = p.i
			}
			back, err := p.compare()
			if err != nil {
				return err
			}
			for _, ms := range back {
				if !slices.Contains(pt.back, ms) {
					pt.back = append(pt.back, ms)
				}
			}
			pt.backEnd = p.i
		case p.src[p.i] == '|':
			return &Error{Diags: []Diagnostic{diag("E_SYNTAX", tail, p.i, strconv.Quote(strings.TrimSpace(p.q[tail:p.i]))+" comes last, after every stage", "Move it to the end of this graph.",
				Fix{"Move it to the end", p.toEnd(tail, p.i)})}}
		case strings.EqualFold(p.word(), "as"):
			if pt.name != "" {
				return errf("E_SYNTAX", p.i, p.i+2, "Keep one name.", "this graph already has the name %q", pt.name)
			}
			if pt.name, err = p.name(); err != nil {
				return err
			}
		case p.src[p.i] == ')':
			return errf("E_SYNTAX", p.i, p.i+1, "Remove it, or add the ( it closes.", "a ) with no ( before it")
		default:
			return errf("E_SYNTAX", p.i, p.wordEnd(), "Remove it, or put it in a | stage.", "unexpected %q", p.word())
		}
	}
}

// name reads as "Memory".
func (p *parser) name() (string, error) {
	as := p.i
	p.i += 2
	p.ws()
	if p.i < len(p.src) && p.src[p.i] == '"' {
		s, err := p.quoted()
		if err != nil {
			return "", err
		}
		if s = strings.Join(strings.Fields(s), " "); s != "" {
			return s, nil
		}
		return "", &Error{Diags: []Diagnostic{diag("E_SYNTAX", as, p.i, "the name is empty", `Write one: as "Memory".`, Fix{"Remove it", strings.TrimSpace(replace(p.q, as, p.i, ""))})}}
	}
	end := p.i
	for end < len(p.src) && !isSep(p.src[end]) && p.src[end] != '|' && p.src[end] != '"' && p.src[end] != ')' {
		end++
	}
	d := diag("E_SYNTAX", as, max(end, as+2), "a name needs quotes", `Write it like as "Memory".`)
	if s := strings.TrimSpace(p.src[p.i:end]); s != "" {
		d.End = p.i + len(s)
		d.Fixes = []Fix{{"Add the quotes", replace(p.q, p.i, p.i+len(s), `"`+strings.TrimSpace(strings.Trim(s, "'\u2018\u2019\u201c\u201d"))+`"`)}}
	}
	return "", &Error{Diags: []Diagnostic{d}}
}

// atCompare reports whether | compare is next.
func (p *parser) atCompare() bool {
	save := p.i
	defer func() { p.i = save }()
	if !p.peek('|') {
		return false
	}
	p.i++
	return p.keyword("compare")
}

// compare reads | compare 1d, 7d.
func (p *parser) compare() ([]int64, error) {
	from := p.i
	p.i++ // the |
	p.keyword("compare")
	word := p.i
	var out []int64
	for {
		p.ws()
		at := p.i
		if at >= len(p.src) || p.src[at] < '0' || p.src[at] > '9' {
			d := diag("E_SYNTAX", from, word, "compare needs to know how much earlier", "Write a time: compare 1d for the day before, or several: compare 1d, 7d.")
			for _, s := range []string{"1h", "1d", "7d"} {
				d.Fixes = append(d.Fixes, Fix{"Compare with " + s + " earlier", replace(p.q, word, word, " "+s)})
			}
			if len(out) > 0 {
				d = diag("E_SYNTAX", from, at, "a time is missing after the comma", "Add it, or remove the comma.")
			}
			return nil, &Error{Diags: []Diagnostic{d}}
		}
		ms, err := p.duration()
		if err != nil {
			return nil, err
		}
		if ms <= 0 {
			return nil, errf("E_SYNTAX", at, p.i, "Write how much earlier, like 1h, 1d or 7d.", "%q is no time earlier", p.src[at:p.i])
		}
		out = append(out, ms)
		if !p.peek(',') {
			return out, nil
		}
		p.i++
	}
}

// compareInside is compare in parentheses, which it cannot be: it belongs to a whole graph.
func (p *parser) compareInside() error {
	from := p.i
	end := from + len("| compare")
	d := diag("E_COMPARE", from, end, "compare works on a whole graph, so it cannot stand inside parentheses", "Move it to the end of this graph.")
	if _, err := p.compare(); err == nil {
		d.End = p.i
		d.Fixes = []Fix{{"Move it to the end", p.toEnd(from, p.i)}}
	}
	return &Error{Diags: []Diagnostic{d}}
}

// toEnd is the query with q[from:to] moved to the end of the part being read.
func (p *parser) toEnd(from, to int) string {
	end := max(to, p.start+len(strings.TrimRight(p.src[p.start:nextSep(p.src, p.start)], " \t\r\n")))
	return strings.TrimRight(p.q[:from], " \t\r\n") + " " + strings.TrimSpace(p.q[to:end]) + " " + strings.TrimSpace(p.q[from:to]) + p.q[end:]
}

// graphInside explains ; & and as inside the parentheses opened at open, or nil when something else is there.
func (p *parser) graphInside(open int) error {
	if p.i >= len(p.src) || !isSep(p.src[p.i]) && !strings.EqualFold(p.word(), "as") {
		return nil
	}
	w := p.word()
	end := matching(p.src, open)
	if end < 0 {
		at := len(strings.TrimRight(p.src[:p.i], " \t\r\n"))
		return &Error{Diags: []Diagnostic{diag("E_SYNTAX", open, open+1, "a ( is not closed", "Add the ) that closes it.", Fix{"Close it", replace(p.q, at, at, ")")})}}
	}
	d := diag("E_SYNTAX", p.i, p.wordEnd(), w+" works on whole graphs, so it cannot stand inside parentheses", "Take the parentheses around it away.")
	d.Fixes = []Fix{{"Remove the parentheses", p.q[:open] + strings.TrimSpace(p.q[open+1:end]) + p.q[end+1:]}}
	return &Error{Diags: []Diagnostic{d}}
}

// sepInFilter is a ; or & where a filter term should be.
func (p *parser) sepInFilter(closer byte) error {
	w := p.src[p.i : p.i+1]
	rest := p.src[p.i:]
	if c := strings.IndexByte(rest, closer); c >= 0 && !strings.ContainsAny(rest[:c], "{(") {
		return &Error{Diags: []Diagnostic{diag("E_FILTER_SYNTAX", p.i, p.i+1, w+" does not belong in a filter", `Terms side by side must all match. To look for the character, put the text in quotes: "a`+w+`b".`,
			Fix{"Remove it", strings.TrimRight(p.q[:p.i], " \t") + " " + strings.TrimLeft(p.q[p.i+1:], " \t")})}}
	}
	at := len(strings.TrimRight(p.src[:p.i], " \t\r\n"))
	return &Error{Diags: []Diagnostic{diag("E_FILTER_SYNTAX", p.i, p.i+1, "the filter before this "+w+" is not closed", "Add "+string(closer)+" before it.",
		Fix{"Close it", replace(p.q, at, at, string(closer))})}}
}

// nextSep is the first ; or & from i on that is outside quotes and brackets, or the end.
func nextSep(src string, i int) int {
	depth := 0
	for ; i < len(src); i++ {
		switch c := src[i]; {
		case c == '"':
			i = quoteEnd(src, i)
		case c == '{':
			for i++; i < len(src) && src[i] != '}'; i++ {
				if src[i] == '"' {
					i = quoteEnd(src, i)
				}
			}
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case isSep(c) && depth == 0:
			return i
		}
	}
	return len(src)
}

// matching is the ) that closes the ( at open, or -1.
func matching(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '"':
			i = quoteEnd(src, i)
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

func quoteEnd(src string, i int) int {
	for i++; i < len(src) && src[i] != '"'; i++ {
		if src[i] == '\\' {
			i++
		}
	}
	return i
}

// cpart is a checked part.
type cpart struct {
	*part
	x     cnode   // nil: err is set
	past  []cnode // the same, read earlier: one per compare
	warns []Diagnostic
}

// checked is a query ready to run.
type checked struct {
	q      string
	plain  bool
	parts  []*cpart
	graphs [][]int // part indexes, in the order drawn
	warns  []Diagnostic
}

func numeric(kind string) bool {
	return kind != KindHistogram && kind != KindRows && kind != "traces" && kind != "spans"
}

// check parses and checks every part. The limits count over all of them.
func check(q string, o *Options) (*checked, error) {
	if o.MaxLength > 0 && len(q) > o.MaxLength {
		return nil, errf("E_QUERY_TOO_LONG", o.MaxLength, len(q), "Shorten it, or raise telemetry.query.max_length.", "the query is %d characters; the limit is %d", len(q), o.MaxLength)
	}
	parts, plain, err := split(q)
	if err != nil {
		return nil, err
	}
	ck := &checked{q: q, plain: plain}
	var failed []Diagnostic
	sources, broken := 0, 0
	for _, pt := range parts {
		cp := &cpart{part: pt}
		ck.parts = append(ck.parts, cp)
		if pt.err == nil {
			err := cp.compile(q, o, &sources)
			if err != nil && !errors.As(err, &pt.err) {
				return nil, err
			}
			if pt.err != nil {
				pt.err.fixless(&broken)
			}
		}
		if pt.err != nil {
			cp.x = nil
			failed = append(failed, pt.err.Diags...)
		}
	}
	ck.group()
	if max := o.MaxGraphs; max > 0 && len(ck.graphs) > max {
		first := ck.parts[ck.graphs[max][0]]
		return nil, errf("E_TOO_MANY_GRAPHS", first.pos, len(strings.TrimRight(q, " \t\r\n;")), "Remove some, put lines of one kind of unit in one graph with &, or raise telemetry.query.max_graphs.", "the query has %d graphs; the limit is %d", len(ck.graphs), max)
	}
	if len(failed) > 0 && !slices.ContainsFunc(ck.parts, func(c *cpart) bool { return c.x != nil }) {
		return nil, &Error{Diags: failed}
	}
	return ck, nil
}

func (cp *cpart) compile(q string, o *Options, sources *int) error {
	c := &compiler{q: q, o: o, sources: *sources}
	defer func() { *sources = c.sources }()
	x, err := c.node(cp.part.x)
	if err != nil {
		return err
	}
	cp.warns = c.warns
	if t := x.typ(); len(cp.back) > 0 && !numeric(t.kind) {
		d := diag("E_COMPARE", cp.backPos, cp.backEnd, "this gives "+plural(t.kind)+", and compare needs a line", "Roll it up first (rollup count), or remove compare.")
		drop := Fix{"Remove compare", strings.TrimRight(q[:cp.backPos], " \t\r\n") + q[cp.backEnd:]}
		if t.kind == KindHistogram {
			d.Fix = "Read a number from it first (| p95), or remove compare."
			d.Fixes = []Fix{{"Compare the p95", replace(q, cp.backPos, cp.backPos, "| p95 ")}, drop}
		} else {
			d.Fixes = []Fix{drop}
		}
		return &Error{Diags: []Diagnostic{d}}
	}
	for _, ms := range cp.back {
		past := &compiler{q: q, o: o, sources: c.sources} // its warnings are the first one's again
		px, err := past.node(cp.part.x)
		if err != nil {
			return err
		}
		c.sources = past.sources
		walk(px, func(l *leaf) { l.offsetMs += ms })
		if ranked(px) && rankedLast(px, false) { // top 5: the past of today's five (join keeps those), not the past's own five
			unrank(px)
		}
		cp.past = append(cp.past, px)
	}
	cp.x = x
	return nil
}

func plural(kind string) string {
	return map[string]string{KindHistogram: "a histogram", KindRows: "a list of events", "traces": "a list of traces", "spans": "a list of spans"}[kind]
}

// isConstant is a number without a unit: a line at that height, in whatever the graph counts.
func isConstant(x cnode) bool {
	t := x.typ()
	return t.kind == "number" && t.unit.Name == ""
}

// sharesScale says whether two parts can be drawn on one axis.
func sharesScale(a, b cnode) bool {
	s, t := a.typ(), b.typ()
	return numeric(s.kind) && numeric(t.kind) && (isConstant(a) || isConstant(b) || s.unit.Dim == t.unit.Dim && s.unit.Per == t.unit.Per)
}

// group makes the graphs: parts joined by & that share a scale are one. A
// part with an error stays with the first graph of its group.
func (ck *checked) group() {
	for i := 0; i < len(ck.parts); {
		end := i
		for end < len(ck.parts) && ck.parts[end].stmt == ck.parts[i].stmt {
			end++
		}
		var gs [][]int
		var odd *cpart
		for k := i; k < end; k++ {
			at := 0
			if p := ck.parts[k]; p.x != nil {
				at = slices.IndexFunc(gs, func(g []int) bool {
					first := ck.scaleOf(g)
					return first == nil || sharesScale(first.x, p.x)
				})
				if at < 0 && len(gs) > 0 && odd == nil {
					odd = p
				}
			}
			if at < 0 || len(gs) == 0 {
				gs = append(gs, []int{k})
			} else {
				gs[at] = append(gs[at], k)
			}
		}
		if odd != nil {
			first := ck.scaleOf(gs[0])
			why := "they are in " + orNone(first.x.typ().unit.String()) + " and " + orNone(odd.x.typ().unit.String())
			if t := first.x.typ(); !numeric(t.kind) {
				why = "the first is " + plural(t.kind)
			} else if t := odd.x.typ(); !numeric(t.kind) {
				why = "one is " + plural(t.kind)
			}
			var texts []string
			for _, g := range gs {
				texts = append(texts, ck.query(g))
			}
			ck.warns = append(ck.warns, diag("W_DIFFERENT_UNITS", odd.pos, odd.end, "these cannot share one graph ("+why+"), so each has its own", "Write ; instead of & to say so.",
				Fix{"Put them under each other", replace(ck.q, ck.parts[i].pos, ck.parts[end-1].end, strings.Join(texts, " ; "))}))
		}
		ck.graphs = append(ck.graphs, gs...)
		i = end
	}
}

// scaleOf is the part that set a graph's scale: its first one without an
// error, and a bare number only when there is nothing else.
func (ck *checked) scaleOf(g []int) (first *cpart) {
	for _, i := range g {
		if x := ck.parts[i].x; x != nil && !isConstant(x) {
			return ck.parts[i]
		} else if x != nil && first == nil {
			first = ck.parts[i]
		}
	}
	return first
}

// query is the text of one graph, which runs by itself.
func (ck *checked) query(g []int) string {
	var out []string
	for _, i := range g {
		out = append(out, ck.parts[i].text(ck.q))
	}
	return strings.Join(out, " & ")
}

// Validate checks a query without running it: the errors of every part, or else the warnings.
func Validate(q string, o Options) []Diagnostic {
	ck, err := check(q, &o)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			return e.Diags
		}
		return []Diagnostic{diag("E_SYNTAX", 0, len(q), err.Error(), "")}
	}
	var errs []Diagnostic
	warns := ck.warns
	for _, p := range ck.parts {
		if p.err != nil {
			errs = append(errs, p.err.Diags...)
		}
		warns = append(warns, p.warns...)
	}
	if len(errs) > 0 {
		return errs
	}
	return warns
}

// Kinds is what each graph of a query returns (counter, gauge, histogram,
// rows, traces, spans), or the query's errors.
func Kinds(q string, o Options) ([]string, error) {
	ck, err := check(q, &o)
	if err != nil {
		return nil, err
	}
	var errs []Diagnostic
	for _, p := range ck.parts {
		if p.err != nil {
			errs = append(errs, p.err.Diags...)
		}
	}
	if len(errs) > 0 {
		return nil, &Error{Diags: errs}
	}
	out := make([]string, len(ck.graphs))
	for i, g := range ck.graphs {
		out[i] = ck.parts[g[0]].x.typ().kind
	}
	return out, nil
}

// Several counts the parts of a query, over every ; and &.
func Several(q string) int {
	parts, _, _ := split(q)
	return len(parts)
}

// One refuses a query with several parts or compare where one number is
// needed. who needs it ("a monitor watches"), and fix says what to do for
// the others ("Make a monitor for each."). A query that does not parse
// passes, for the check that follows explains it; one that is too big to be
// read does not.
func One(q, who, fix string) error {
	parts, _, err := split(q)
	if err != nil {
		if len(q) > hardLength || len(q) > hardParts && strings.Contains(err.Error(), "E_TOO_MANY_GRAPHS") {
			return err
		}
		return nil
	}
	first := parts[0]
	if len(parts) == 1 && len(first.back) == 0 {
		return nil
	}
	var d Diagnostic
	if len(parts) == 1 {
		d = diag("E_ONE_GRAPH", first.backPos, first.backEnd, who+" one number, and compare adds the same line from earlier", "Remove compare. To watch a change over time, divide by the past: (http rollup count) / (http rollup count offset 1d).")
	} else {
		d = diag("E_ONE_GRAPH", parts[1].pos, parts[len(parts)-1].end, fmt.Sprintf("%s one number, and this query has %d parts", who, len(parts)), strings.TrimSpace("Keep one of them. "+fix))
	}
	for i, pt := range parts {
		if pt.err != nil || i == 3 {
			break
		}
		text := pt.text(q)
		if len(pt.back) > 0 {
			text = strings.TrimSpace(strings.TrimSpace(q[pt.pos:pt.backPos]) + " " + strings.TrimSpace(q[pt.backEnd:pt.end]))
		}
		label := "Keep only " + pt.title(q)
		if len(parts) == 1 {
			label = "Remove compare"
		}
		d.Fixes = append(d.Fixes, Fix{label, text})
	}
	return &Error{Diags: []Diagnostic{d}}
}

// title is what a part is called: its name, its metric, or its text.
func (pt *part) title(q string) string {
	if pt.name != "" {
		return pt.name
	}
	x := pt.x
	if s, ok := x.(*Staged); ok {
		x = s.X
	}
	if pl, ok := x.(*Pipeline); ok && pl.Filter == nil && readyByName(pl.Source) != nil {
		return pl.Source
	} else if ok && pl.Metric != "" && pl.Filter == nil {
		return pl.Metric
	}
	end := pt.end
	if len(pt.back) > 0 {
		end = pt.backPos
	}
	return strings.Join(strings.Fields(stripComments(q[pt.pos:end])), " ")
}

// read is one read of a part: now (back 0), or earlier.
type read struct {
	part int
	back int64
	x    cnode
	res  *Result
	err  error
}

// Run checks and runs a query.
func Run(ctx context.Context, b Backend, o Options, r Request) (*Result, error) {
	began := time.Now()
	ck, err := check(r.Query, &o)
	if err != nil {
		return nil, err
	}
	if ck.plain {
		x := ck.parts[0].x
		return runOne(ctx, b, &o, r, newFrame(&o, &r, hasMetric(x)), x, 0, ck.parts[0].warns)
	}

	metrics, lists := false, 0
	var now, past []*read
	for i, p := range ck.parts {
		if p.x == nil {
			continue
		}
		metrics = metrics || hasMetric(p.x)
		if k := p.x.typ().kind; k == KindRows || k == "traces" || k == "spans" {
			lists++
		}
		now = append(now, &read{part: i, x: p.x})
		for k, x := range p.past {
			past = append(past, &read{part: i, back: p.back[k], x: x})
		}
	}
	if lists > 1 { // the lists share the rows of one query
		rows := o.MaxRows
		if r.Rows > 0 && (rows <= 0 || r.Rows < rows) {
			rows = r.Rows
		}
		if rows > 0 {
			o.MaxRows, r.Rows = max(1, rows/lists), 0
		}
	}
	f := newFrame(&o, &r, metrics) // one grid: every graph has the same time axis
	reads := append(now, past...)
	runAll(ctx, b, &o, r, f, ck, reads)
	if err := ctx.Err(); errors.Is(err, context.Canceled) {
		return nil, err
	}
	res, err := ck.join(&o, reads, f.g)
	if err != nil {
		return nil, err
	}
	res.Plan.TookMs = time.Since(began).Milliseconds()
	return res, nil
}

// runAll does the reads, a few at a time (telemetry.query.parallel), all under ctx's one deadline.
func runAll(ctx context.Context, b Backend, o *Options, r Request, f frame, ck *checked, reads []*read) {
	slots := make(chan struct{}, max(1, o.Parallel))
	var wg sync.WaitGroup
	for _, rd := range reads {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil { // a goroutine's panic would end the server, not the request
					slog.Error("telemetry query: a graph panicked", "panic", p, "stack", string(debug.Stack()))
					rd.err = fmt.Errorf("internal error: %v", p)
				}
				<-slots
			}()
			var warns []Diagnostic
			f := f
			f.pos, f.endPos = ck.parts[rd.part].pos, ck.parts[rd.part].end
			if rd.back == 0 {
				warns = ck.parts[rd.part].warns
			}
			if rd.err = ctx.Err(); rd.err == nil {
				rd.res, rd.err = runOne(ctx, b, o, r, f, rd.x, rd.back, warns)
			} else if errors.Is(rd.err, context.DeadlineExceeded) {
				rd.err = errf("E_QUERY_TIMEOUT", ck.parts[rd.part].pos, ck.parts[rd.part].end, "Narrow the range or the filter, use fewer graphs, or raise telemetry.query.timeout.", "the time of the query ran out before this graph")
			}
		})
	}
	wg.Wait()
}

// join makes one answer of the reads. The first graph that could be read is
// also the answer's own series, for clients that know no graphs.
func (ck *checked) join(o *Options, reads []*read, grid grid) (*Result, error) {
	room := o.MaxSeries
	var hard error
	errs := map[int][]Diagnostic{}
	fail := func(i int, err error) {
		var e *Error
		switch {
		case errors.As(err, &e):
			errs[i] = append(errs[i], e.Diags...)
		case hard == nil:
			hard = err
			fallthrough
		default:
			why := "something went wrong inside Kild; its log says what"
			if c := connect.CodeOf(err); c != connect.CodeUnknown {
				why = err.Error()
			}
			errs[i] = append(errs[i], diag("E_GRAPH_FAILED", ck.parts[i].pos, ck.parts[i].end, "this graph could not be read: "+why, "Run the query again. If it stays, look at the store in Settings → Components."))
		}
	}
	for i, p := range ck.parts {
		if p.err != nil {
			fail(i, p.err)
		}
	}
	failed := map[int]bool{}           // parts without a line from now
	today := map[int]map[string]bool{} // the lines a ranked part has now
	for _, rd := range reads {         // this moment's lines first, so compare never takes their room
		pt := ck.parts[rd.part]
		if rd.back > 0 && failed[rd.part] {
			rd.res, rd.err = nil, nil // the line itself failed: its past alone says nothing
			continue
		}
		var e *Error
		if rd.back > 0 && errors.As(rd.err, &e) && e.Diags[0].Code == "E_RANGE_BEFORE_RETENTION" {
			rd.err = nil
			rd.res = &Result{Warnings: []Diagnostic{diag("W_RANGE_CLAMPED", pt.backPos, pt.backEnd, "there is no line from "+fmtMs(rd.back)+" earlier: that data is older than what is kept", "Compare with a time nearer to now, or keep the data longer in the store's settings.")}}
		}
		if pt.x.typ().kind == "number" && (grid.n < 1 || grid.n > hardPoints) {
			rd.err = errf("E_QUERY_TOO_LARGE", pt.pos, pt.end, "Ask for a longer step or a shorter range.", "a number is drawn as a line with a point at every step, and this range has more than %d steps", hardPoints)
		}
		if rd.err != nil {
			rd.res = nil
			fail(rd.part, rd.err)
			failed[rd.part] = failed[rd.part] || rd.back == 0
			continue
		}
		if ranked(pt.x) && len(pt.past) > 0 {
			if rd.back == 0 {
				today[rd.part] = map[string]bool{}
				for _, s := range rd.res.Series {
					today[rd.part][labelKey(s.Labels, keysIn(s.Labels))] = true
				}
			} else {
				rd.res.Series = slices.DeleteFunc(rd.res.Series, func(s SeriesOut) bool { return !today[rd.part][labelKey(s.Labels, keysIn(s.Labels))] })
			}
		}
		n := len(rd.res.Series) + len(rd.res.Heat)
		if o.MaxSeries > 0 && n > room && len(reads) > 1 {
			fail(rd.part, errf("E_SERIES_LIMIT", pt.pos, pt.end, "Group by fewer labels, keep the largest (| top 5), use fewer graphs, or raise telemetry.query.max_series.",
				"the graphs of this query make more than %d lines together", o.MaxSeries))
			failed[rd.part] = failed[rd.part] || rd.back == 0
			rd.res = nil
			continue
		}
		room -= n
	}

	graphs := make([]Graph, 0, len(ck.graphs))
	var top *Result
	var plan Plan
	warns := append([]Diagnostic{}, ck.warns...)
	for _, g := range ck.graphs {
		out := Graph{Query: ck.query(g), Parts: g, Name: ck.nameOf(g)}
		first := ck.scaleOf(g)
		for _, i := range g {
			out.Errors = append(out.Errors, errs[i]...)
			for _, rd := range reads {
				if rd.part != i || rd.res == nil {
					continue
				}
				p := ck.parts[i]
				series := rd.res.Series[:0:0]
				for _, s := range rd.res.Series {
					s.Part, s.CompareMs, s.Name = i, rd.back, p.name
					if s.Name == "" && len(g) > 1 {
						s.Name = p.title(ck.q)
					}
					if p.x.typ().kind == "number" && len(s.Points) == 1 { // a number is a line over the whole time, not a point
						v := s.Points[0][1]
						s.Points = make([][2]float64, grid.n)
						for k := range s.Points {
							s.Points[k] = [2]float64{float64(grid.t(k)), v}
						}
					}
					if from, to := p.x.typ().unit, first.x.typ().unit; !isConstant(p.x) && from.F != to.F && from.F != 0 && to.F != 0 {
						for k := range s.Points {
							s.Points[k][1] = convert(s.Points[k][1], from, to)
						}
					}
					series = append(series, s)
				}
				rd.res.Series = series
				if out.Result == nil {
					res := *rd.res
					if p != first && numeric(first.x.typ().kind) {
						res.Unit = first.x.typ().unit.String() // that part failed, or comes later; the values are in its unit all the same
					}
					out.Result = &res
				} else {
					out.Result.join(rd.res)
				}
			}
			if out.Result != nil && first.x.typ().unit.Dim == "count" && ck.parts[i].x != nil && !isConstant(ck.parts[i].x) && ck.parts[i].x.typ().unit.Name != first.x.typ().unit.Name {
				u := first.x.typ().unit
				u.Name = "" // requests and lines on one axis: neither word is right
				out.Result.Unit = u.String()
			}
		}
		if out.Result != nil {
			warns = append(warns, out.Result.Warnings...)
			plan.join(out.Result.Plan)
			if top == nil {
				top = out.Result
			}
		}
		graphs = append(graphs, out)
	}
	if top == nil {
		var all []Diagnostic
		for i := range ck.parts {
			all = append(all, errs[i]...)
		}
		if hard != nil && !slices.ContainsFunc(all, func(d Diagnostic) bool { return d.Code != "E_GRAPH_FAILED" }) {
			return nil, hard // the store is down: say that once
		}
		return nil, &Error{Diags: all}
	}
	res := *top
	res.Graphs, res.Plan, res.Warnings = graphs, plan, unique(warns)
	return &res, nil
}

// nameOf is a graph's name: its parts' names, when they all have one.
func (ck *checked) nameOf(g []int) string {
	var names []string
	for _, i := range g {
		if ck.parts[i].name == "" {
			return ""
		}
		names = append(names, ck.parts[i].name)
	}
	return strings.Join(names, " & ")
}

func keysIn(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ranked reports whether an expression keeps only its largest or smallest series.
func ranked(n cnode) bool {
	switch n := n.(type) {
	case *stagedNode:
		return ranked(n.x) || slices.ContainsFunc(n.stages, func(s *Stage) bool { return s.Name == "top" || s.Name == "bottom" })
	case *binNode:
		return ranked(n.l) || ranked(n.r)
	}
	return false
}

// rankedLast reports whether every top and bottom of n comes after what adds
// lines together, so leaving it out only leaves more lines. agg: something
// after n adds them together.
func rankedLast(n cnode, agg bool) bool {
	switch n := n.(type) {
	case *stagedNode:
		for _, s := range slices.Backward(n.stages) {
			switch s.Name {
			case "sum", "avg", "min", "max", "merge", "count_series":
				agg = true
			case "top", "bottom":
				if agg {
					return false
				}
			}
		}
		return rankedLast(n.x, agg)
	case *binNode:
		return rankedLast(n.l, agg) && rankedLast(n.r, agg)
	}
	return true
}

// unrank leaves top and bottom out.
func unrank(n cnode) {
	switch n := n.(type) {
	case *stagedNode:
		stages, types := n.stages, n.types
		n.stages, n.types = nil, nil
		for i, s := range stages {
			if s.Name != "top" && s.Name != "bottom" {
				n.stages, n.types = append(n.stages, s), append(n.types, types[i])
			}
		}
		unrank(n.x)
	case *binNode:
		unrank(n.l)
		unrank(n.r)
	}
}

// join adds another line's answer to a graph's.
func (r *Result) join(o *Result) {
	r.Series = append(r.Series, o.Series...)
	r.Warnings = unique(append(append([]Diagnostic{}, r.Warnings...), o.Warnings...))
	for _, l := range o.Labels {
		if !slices.Contains(r.Labels, l) {
			r.Labels = append(r.Labels[:len(r.Labels):len(r.Labels)], l)
		}
	}
	r.Plan.join(o.Plan)
}

func (p *Plan) join(o Plan) {
	switch {
	case p.Source == "" || p.Source == "none":
		p.Source = o.Source
	case o.Source != "" && o.Source != "none" && o.Source != p.Source:
		p.Source = "mixed"
	}
	if p.Note == "" {
		p.Note = o.Note
	}
	p.Steps = append(p.Steps[:len(p.Steps):len(p.Steps)], o.Steps...)
	p.TookMs += o.TookMs
}

// unique drops diagnostics that say the same about the same place.
func unique(ds []Diagnostic) []Diagnostic {
	out := ds[:0:0]
	for _, d := range ds {
		if !slices.ContainsFunc(out, func(x Diagnostic) bool {
			return x.Code == d.Code && x.Message == d.Message && x.Start == d.Start && x.End == d.End
		}) {
			out = append(out, d)
		}
	}
	if out == nil {
		out = []Diagnostic{}
	}
	return out
}
