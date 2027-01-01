package ql

// The RailQL grammar (docs.railway.com/observability/railql/language-reference),
// reconstructed from its reference and examples, plus Kild's additions:
//
//	query    := graph (";" graph)* [";"]             (kQL, graphs.go: a graph each)
//	graph    := part ("&" part)*                     (kQL: in one graph)
//	part     := additive ["|" "compare" duration ("," duration)*] ["as" "name"]
//	additive := mult (("+" | "-") mult)*
//	mult     := staged (("*" | "/" | "%") staged)*
//	staged   := primary ("|" stage)*
//	primary  := "(" additive ")" | pipeline | number [unit]
//	pipeline := source [filter] [rollup]
//	           | ready [filter] ["rollup" fn] ["by" …] ["over" …] ["offset" …]   (kQL, ready.go: runs, failed_steps…)
//	source   := "metric" name | logs | build_logs | http | spans | traces | dns | flows
//	filter   := "{" terms "}" | "(" terms ")"      (parentheses: as the explorer shows it)
//	rollup   := "rollup" fn ["(" field ")"] ["by" field ("," field)*] ["over" duration] ["offset" duration]
//	stage    := (sum|avg|min|max|merge|count_series) [(by|without) labels] | p50|p75|p90|p95|p99
//	          | quantile "(" q ")" | count | rate ["per" duration] | cumsum | to unit
//	          | ("+"|"-"|"*"|"/") number [unit] | top N | bottom N | fill number
//
// Comments run from -- to the end of the line. AND and OR are upper case.
// kQL is this plus: several graphs (; and &), as, compare, offset, top, bottom,
// fill, level>=warn, unquoted words as message search, and both filter brackets.

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Node is a parsed expression.
type Node interface{ span() (int, int) }

// Pipeline is source{filter} rollup … (stages live on Staged).
type Pipeline struct {
	Pos, End  int
	Source    string
	Metric    string // metric <name>
	MetricPos int
	Filter    FNode // nil: none
	FilterPos int
	FilterEnd int
	Rollup    *Rollup
}

// Staged is an expression with stages after it.
type Staged struct {
	Pos, End int
	X        Node
	Stages   []*Stage
	Paren    bool // X was written in parentheses
}

// Binary is arithmetic between two expressions.
type Binary struct {
	Pos, End int
	Op       byte
	L, R     Node
}

// Number is a constant, with an optional unit.
type Number struct {
	Pos, End int
	V        float64
	Unit     string
}

// Rollup is rollup fn(field) by … over … offset ….
type Rollup struct {
	Pos, End  int
	Fn        string
	FnPos     int
	Field     *FieldRef
	By        []FieldRef
	ByPos     int
	OverMs    int64
	OverPos   int
	OffsetMs  int64
	Without   bool // written, and refused
	WithoutAt int
}

// Stage is one | step.
type Stage struct {
	Pos, End  int
	Name      string
	By        []FieldRef
	Without   []FieldRef
	Q         float64 // percentile 0..1
	PerMs     int64
	PerName   string
	Unit      string
	Op        byte
	N         float64
	NUnit     string
	OverAt    int // an over written after this stage, refused
	GroupedAt int
}

// FieldRef names a field: service, total_duration, @error.code.
type FieldRef struct {
	Name     string
	Custom   bool // @
	Pos, End int
}

func (f FieldRef) String() string {
	if f.Custom {
		return "@" + f.Name
	}
	return f.Name
}

func (p *Pipeline) span() (int, int) { return p.Pos, p.End }
func (s *Staged) span() (int, int)   { return s.Pos, s.End }
func (b *Binary) span() (int, int)   { return b.Pos, b.End }
func (n *Number) span() (int, int)   { return n.Pos, n.End }

// Filter nodes.
type (
	FNode interface{ fspan() (int, int) }
	FAnd  struct {
		Pos, End int
		Items    []FNode
	}
	FOr struct {
		Pos, End int
		Items    []FNode
	}
	FNot struct {
		Pos, End int
		X        FNode
	}
	FCmp struct {
		Pos, End int
		Field    FieldRef
		Op       string // = != =~ !~ : :~ > >= < <= =* !=*
		Value    string
		ValuePos int
		Quoted   bool
	}
	FSearch struct {
		Pos, End int
		Text     string
		Bare     bool
	}
)

func (n *FAnd) fspan() (int, int)    { return n.Pos, n.End }
func (n *FOr) fspan() (int, int)     { return n.Pos, n.End }
func (n *FNot) fspan() (int, int)    { return n.Pos, n.End }
func (n *FCmp) fspan() (int, int)    { return n.Pos, n.End }
func (n *FSearch) fspan() (int, int) { return n.Pos, n.End }

type parser struct {
	q     string
	i     int
	src   string // q with comments blanked
	depth int    // open parentheses around the expression being read
	start int    // where the part being read begins (graphs.go)
}

// stripComments blanks -- comments (outside quotes), keeping offsets.
func stripComments(q string) string {
	b := []byte(q)
	in := false
	for i := 0; i < len(b); i++ {
		switch {
		case in && b[i] == '\\':
			i++ // an escaped character, such as \", stays in the string
		case b[i] == '"':
			in = !in
		case !in && b[i] == '-' && i+1 < len(b) && b[i+1] == '-':
			for ; i < len(b) && b[i] != '\n'; i++ {
				b[i] = ' '
			}
		}
	}
	return string(b)
}

func (p *parser) ws() {
	for p.i < len(p.src) && isSpace(p.src[p.i]) {
		p.i++
	}
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isIdent(c byte) bool {
	return c == '_' || c == '.' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// word is the identifier at i ("" if none).
func (p *parser) word() string {
	j := p.i
	for j < len(p.src) && isIdent(p.src[j]) {
		j++
	}
	if j == p.i && p.i < len(p.src) {
		_, n := utf8.DecodeRuneInString(p.src[p.i:])
		return p.src[p.i : p.i+n]
	}
	return p.src[p.i:j]
}

func (p *parser) wordEnd() int { return min(len(p.src), p.i+max(1, len(p.word()))) }

// keyword consumes w (case-insensitive) when it is the next word.
func (p *parser) keyword(w string) bool {
	p.ws()
	if strings.EqualFold(p.word(), w) {
		p.i += len(w)
		return true
	}
	return false
}

func (p *parser) peek(c byte) bool {
	p.ws()
	return p.i < len(p.src) && p.src[p.i] == c
}

func (p *parser) additive() (Node, error) {
	l, err := p.mult()
	if err != nil {
		return nil, err
	}
	for {
		p.ws()
		if p.i >= len(p.src) || (p.src[p.i] != '+' && p.src[p.i] != '-') || strings.HasPrefix(p.src[p.i:], "--") {
			return l, nil
		}
		op := p.src[p.i]
		p.i++
		r, err := p.mult()
		if err != nil {
			return nil, err
		}
		l, err = p.binary(op, l, r)
		if err != nil {
			return nil, err
		}
	}
}

func (p *parser) mult() (Node, error) {
	l, err := p.staged()
	if err != nil {
		return nil, err
	}
	for {
		p.ws()
		if p.i >= len(p.src) || strings.IndexByte("*/%", p.src[p.i]) < 0 {
			return l, nil
		}
		op := p.src[p.i]
		p.i++
		r, err := p.staged()
		if err != nil {
			return nil, err
		}
		l, err = p.binary(op, l, r)
		if err != nil {
			return nil, err
		}
	}
}

// binary joins two operands; a staged operand without its own parentheses is ambiguous.
func (p *parser) binary(op byte, l, r Node) (Node, error) {
	for _, side := range []Node{l, r} {
		s, ok := side.(*Staged)
		if !ok || len(s.Stages) == 0 {
			continue
		}
		lp, _ := l.span()
		_, re := r.span()
		whole := p.q[lp:re]
		st := s.Stages[0].Pos
		_, xe := s.X.span()
		if s.Paren {
			xe = strings.LastIndexByte(p.q[:st], ')') + 1
		}
		sideQ := strings.TrimRight(p.q[s.Pos:s.End], " \t\n") // the side's span takes the space before the operator
		fixSide := replace(whole, s.Pos-lp, s.Pos+len(sideQ)-lp, "("+sideQ+")")
		stages := strings.TrimSpace(p.q[xe:s.End])
		fixWhole := "(" + strings.TrimSpace(replace(whole, xe-lp, s.End-lp, "")) + ") " + stages
		return nil, &Error{Diags: []Diagnostic{diag("E_PAREN_PIPELINE", s.Pos, s.End,
			"the stages "+strconv.Quote(stages)+" sit inside arithmetic without parentheses, so it is unclear what they apply to",
			"Wrap the side, or the whole expression, in parentheses.",
			Fix{"Apply them to this side", replace(p.q, lp, re, fixSide)},
			Fix{"Apply them to the result", replace(p.q, lp, re, fixWhole)})}}
	}
	ls, _ := l.span()
	_, re := r.span()
	return &Binary{Pos: ls, End: re, Op: op, L: l, R: r}, nil
}

func (p *parser) staged() (Node, error) {
	p.ws()
	start := p.i
	x, paren, err := p.primary()
	if err != nil {
		return nil, err
	}
	var stages []*Stage
	for p.peek('|') {
		if p.atCompare() {
			if p.depth > 0 {
				return nil, p.compareInside()
			}
			break // it belongs to the whole part (graphs.go)
		}
		p.i++
		st, err := p.stage()
		if err != nil {
			return nil, err
		}
		stages = append(stages, st)
	}
	if len(stages) == 0 && !paren {
		return x, nil
	}
	return &Staged{Pos: start, End: p.i, X: x, Stages: stages, Paren: paren}, nil
}

func (p *parser) primary() (Node, bool, error) {
	p.ws()
	if p.i >= len(p.src) {
		return nil, false, errf("E_SYNTAX", p.i, p.i, "Finish the expression.", "the query ends where a source or number should be")
	}
	c := p.src[p.i]
	switch {
	case c == '(':
		open := p.i
		p.i++
		p.depth++
		x, err := p.additive()
		p.depth--
		if err != nil {
			return nil, false, err
		}
		if !p.peek(')') {
			if err := p.graphInside(open); err != nil {
				return nil, false, err
			}
			if matching(p.src, open) >= 0 && p.i < len(p.src) {
				return nil, false, errf("E_SYNTAX", p.i, p.wordEnd(), "Remove it, or put it in a | stage.", "unexpected %q", p.word())
			}
			return nil, false, &Error{Diags: []Diagnostic{diag("E_SYNTAX", open, open+1, "a ( is not closed", "Add the ) that closes it.", Fix{"Close it", p.close(")")})}}
		}
		p.i++
		return x, true, nil
	case c >= '0' && c <= '9' || c == '.':
		n, err := p.number()
		return n, false, err
	}
	pl, err := p.pipeline()
	return pl, false, err
}

// close is the query with a bracket added at the end of the part being read.
func (p *parser) close(b string) string {
	end := nextSep(p.src, p.i)
	return strings.TrimRight(p.q[:end], " \n\t") + b + spaceBefore(p.q[end:])
}

func spaceBefore(rest string) string {
	if rest == "" {
		return ""
	}
	return " " + rest
}

func (p *parser) number() (*Number, error) {
	start := p.i
	j := p.i
	for j < len(p.src) && (p.src[j] >= '0' && p.src[j] <= '9' || p.src[j] == '.' || p.src[j] == 'e' && j+1 < len(p.src) && (p.src[j+1] == '-' || p.src[j+1] >= '0' && p.src[j+1] <= '9')) {
		if p.src[j] == 'e' {
			j++
		}
		j++
	}
	v, err := parseNum(p.src[start:j])
	if err != nil {
		return nil, errf("E_SYNTAX", start, j, "Write a number like 2, 0.5 or 1e3.", "%q is not a number", p.src[start:j])
	}
	p.i = j
	n := &Number{Pos: start, End: j, V: v}
	// a unit right after it (2s) or after a space (8 GiB)
	k := j
	for k < len(p.src) && p.src[k] == ' ' {
		k++
	}
	u := k
	for u < len(p.src) && (isIdent(p.src[u]) || p.src[u] == '%') && p.src[u] != '.' {
		u++
	}
	if u > k {
		name := p.src[k:u]
		if _, ok := lookupUnit(name); ok {
			n.Unit, n.End, p.i = name, u, u
		} else if k == j && !isKeyword(name) {
			fix := "Units are " + strings.Join(unitNames(), " ") + "."
			if s := suggestUnit(name); s != "" {
				return nil, &Error{Diags: []Diagnostic{diag("E_UNKNOWN_UNIT", k, u, strconv.Quote(name)+" is not a unit", "Write "+s+".", Fix{"Use " + s, replace(p.q, k, u, s)})}}
			}
			return nil, errf("E_UNKNOWN_UNIT", k, u, fix, "%q is not a unit", name)
		}
	}
	return n, nil
}

func parseNum(s string) (float64, error) { return strconv.ParseFloat(s, 64) }

func isKeyword(w string) bool {
	switch strings.ToLower(w) {
	case "by", "over", "without", "per", "offset", "rollup":
		return true
	}
	return false
}

func (p *parser) pipeline() (*Pipeline, error) {
	start := p.i
	name := p.word()
	if name == "" || !isIdent(name[0]) {
		return nil, errf("E_SYNTAX", p.i, p.wordEnd(), "Start with a source: http, logs, build_logs, traces, spans or metric <name>.", "expected a source, found %q", name)
	}
	p.i += len(name)
	pl := &Pipeline{Pos: start, Source: strings.ToLower(name)}
	if pl.Source == "metric" {
		p.ws()
		pl.MetricPos = p.i
		j := p.i
		for j < len(p.src) && (isIdent(p.src[j]) || p.src[j] == '-' || p.src[j] == '/') {
			j++
		}
		if j == p.i {
			return nil, errf("E_SYNTAX", start, p.i, "Name the metric: metric memory, metric cpu, or one your app sends over OTLP.", "metric needs a name")
		}
		pl.Metric = p.src[p.i:j]
		p.i = j
	} else if sourceByName(pl.Source) == nil && readyByName(pl.Source) == nil {
		d := diag("E_UNKNOWN_SOURCE", start, p.i, strconv.Quote(name)+" is not a source", "Start with http, logs, build_logs, traces, spans, metric <name>, or a name such as failed_workflows.")
		if best := closest(pl.Source, sourceNames()); best != "" {
			d.Fixes = []Fix{{"Use " + best, replace(p.q, start, p.i, best)}}
		}
		return nil, &Error{Diags: []Diagnostic{d}}
	}
	// The filter: braces, or parentheses right after the source.
	if p.i < len(p.src) && (p.src[p.i] == '{' || p.src[p.i] == '(') || p.peek('{') {
		open := p.src[p.i]
		closer := byte('}')
		if open == '(' {
			closer = ')'
		}
		pl.FilterPos = p.i
		p.i++
		f, err := p.fexpr(closer, 0)
		if err != nil {
			return nil, err
		}
		if !p.peek(closer) {
			return nil, &Error{Diags: []Diagnostic{diag("E_FILTER_SYNTAX", pl.FilterPos, pl.FilterPos+1, "the filter is not closed", "Add "+string(closer)+".")}}
		}
		p.i++
		pl.Filter, pl.FilterEnd = f, p.i
	}
	if p.keyword("rollup") {
		r, err := p.rollup()
		if err != nil {
			return nil, err
		}
		pl.Rollup = r
	} else if readyByName(pl.Source) != nil { // by, over and offset follow the name itself
		r := &Rollup{Pos: start, FnPos: start}
		if err := p.rollupTail(r); err != nil {
			return nil, err
		}
		if len(r.By) > 0 || r.OverMs > 0 || r.OffsetMs > 0 || r.Without {
			pl.Rollup = r
		}
	}
	pl.End = p.i
	return pl, nil
}

func sourceNames() []string {
	var out []string
	for _, s := range sources {
		out = append(out, s.Name)
	}
	return append(append(out, "metric"), readyNames()...)
}

func (p *parser) rollup() (*Rollup, error) {
	p.ws()
	r := &Rollup{Pos: p.i, FnPos: p.i}
	r.Fn = strings.ToLower(p.word())
	if r.Fn == "" || !isIdent(r.Fn[0]) {
		return nil, errf("E_SYNTAX", p.i, p.i, "Name a function: count, sum(F), avg(F), min(F), max(F), first(F), last(F), count_distinct(F), histogram(F).", "rollup needs a function")
	}
	p.i += len(r.Fn)
	if p.peek('(') {
		p.i++
		p.ws()
		f, err := p.field()
		if err != nil {
			return nil, err
		}
		r.Field = &f
		if !p.peek(')') {
			return nil, errf("E_SYNTAX", p.i, p.wordEnd(), "Close the parenthesis: histogram(total_duration).", "expected ) after the field")
		}
		p.i++
	}
	return r, p.rollupTail(r)
}

// rollupTail reads by …, over … and offset ….
func (p *parser) rollupTail(r *Rollup) error {
	for {
		switch {
		case p.keyword("by"):
			r.ByPos = p.i
			by, err := p.fieldList()
			if err != nil {
				return err
			}
			r.By = append(r.By, by...)
		case p.keyword("without"):
			r.Without, r.WithoutAt = true, p.i-7
			if _, err := p.fieldList(); err != nil {
				return err
			}
		case p.keyword("over"):
			r.OverPos = p.i
			ms, err := p.duration()
			if err != nil {
				return err
			}
			r.OverMs = ms
		case p.keyword("offset"):
			ms, err := p.duration()
			if err != nil {
				return err
			}
			r.OffsetMs = ms
		default:
			r.End = p.i
			return nil
		}
	}
}

func (p *parser) duration() (int64, error) {
	ms, _, err := p.durationUnit()
	return ms, err
}

// durationUnit reads a duration and also returns its unit's name.
func (p *parser) durationUnit() (int64, string, error) {
	p.ws()
	start := p.i
	j := p.i
	for j < len(p.src) && (isIdent(p.src[j]) || p.src[j] == '.') {
		j++
	}
	s := p.src[start:j]
	ms, u, ok := durationMs(s)
	if !ok {
		if u != "" {
			if h := suggestUnit(u); h != "" {
				k := start + len(s) - len(u)
				return 0, "", &Error{Diags: []Diagnostic{diag("E_UNKNOWN_UNIT", k, j, strconv.Quote(u)+" is not a time unit", "Write "+h+": minutes are min.", Fix{"Use " + h, replace(p.q, k, j, h)})}}
			}
		}
		return 0, "", errf("E_UNKNOWN_UNIT", start, max(j, start+1), "Write a duration like 30s, 5min, 1h or 1d.", "%q is not a duration", s)
	}
	p.i = j
	return ms, u, nil
}

func (p *parser) fieldList() ([]FieldRef, error) {
	var out []FieldRef
	for {
		p.ws()
		f, err := p.field()
		if err != nil {
			return nil, err
		}
		out = append(out, f)
		if !p.peek(',') {
			return out, nil
		}
		p.i++
	}
}

// field reads service, http_status, @error.code, @"content-type", @items[0].sku.
func (p *parser) field() (FieldRef, error) {
	start := p.i
	f := FieldRef{Pos: start}
	if p.i < len(p.src) && p.src[p.i] == '@' {
		f.Custom = true
		p.i++
		var b strings.Builder
		for p.i < len(p.src) {
			c := p.src[p.i]
			switch {
			case c == '"':
				end := strings.IndexByte(p.src[p.i+1:], '"')
				if end < 0 {
					return f, errf("E_FILTER_SYNTAX", p.i, len(p.src), "Close the quote.", "unterminated quote")
				}
				b.WriteString(p.src[p.i+1 : p.i+1+end])
				p.i += end + 2
			case isIdent(c) || c == '-' || c == '[' || c == ']' || c == '*':
				b.WriteByte(c)
				p.i++
			default:
				goto done
			}
		}
	done:
		f.Name = b.String()
		if f.Name == "" {
			return f, errf("E_FILTER_SYNTAX", start, p.i+1, "Name the key: @user_id, @error.code.", "@ needs a key name")
		}
	} else {
		j := p.i
		for j < len(p.src) && isIdent(p.src[j]) {
			j++
		}
		if j == p.i {
			return f, errf("E_SYNTAX", p.i, p.wordEnd(), "Name a field, like service or total_duration.", "expected a field name, found %q", p.word())
		}
		f.Name = p.src[p.i:j]
		p.i = j
	}
	f.End = p.i
	return f, nil
}

var stageNames = []string{"sum", "avg", "min", "max", "merge", "count_series", "count", "p50", "p75", "p90", "p95", "p99", "quantile", "rate", "cumsum", "to", "top", "bottom", "fill"}

func (p *parser) stage() (*Stage, error) {
	p.ws()
	st := &Stage{Pos: p.i}
	if p.i < len(p.src) && strings.IndexByte("+-*/", p.src[p.i]) >= 0 {
		st.Op = p.src[p.i]
		st.Name = "arith"
		p.i++
		p.ws()
		n, err := p.number()
		if err != nil {
			return nil, err
		}
		st.N, st.NUnit, st.End = n.V, n.Unit, p.i
		return st, nil
	}
	w := strings.ToLower(p.word())
	if w == "" || !isIdent(w[0]) {
		return nil, errf("E_SYNTAX", p.i, p.i, "Name a stage after |: sum, p95, rate, to GiB…", "| needs a stage")
	}
	st.Name = w
	p.i += len(w)
	switch w {
	case "sum", "avg", "min", "max", "merge", "count_series":
		switch {
		case p.keyword("by"):
			by, err := p.fieldList()
			if err != nil {
				return nil, err
			}
			st.By = by
		case p.keyword("without"):
			wo, err := p.fieldList()
			if err != nil {
				return nil, err
			}
			st.Without = wo
		}
	case "p50", "p75", "p90", "p95", "p99":
		st.Q, _ = strconv.ParseFloat(w[1:], 64)
		st.Q /= 100
		st.Name = "quantile"
		p.groupedStage(st)
	case "quantile":
		if !p.peek('(') {
			return nil, errf("E_SYNTAX", st.Pos, p.i, "Give the quantile: quantile(0.999).", "quantile needs a number in parentheses")
		}
		p.i++
		p.ws()
		n, err := p.number()
		if err != nil {
			return nil, err
		}
		if !p.peek(')') {
			return nil, errf("E_SYNTAX", p.i, p.i, "Close it: quantile(0.999).", "expected )")
		}
		p.i++
		st.Q = n.V
		if st.Q > 1 && st.Q <= 100 {
			st.Q /= 100 // quantile(99.9) reads as a percentile
		}
		if st.Q < 0 || st.Q > 1 {
			return nil, errf("E_SYNTAX", n.Pos, n.End, "Give a number from 0 to 1, like 0.999.", "quantile %g is out of range", n.V)
		}
		p.groupedStage(st)
	case "count", "cumsum":
	case "rate":
		if p.keyword("per") {
			ms, u, err := p.durationUnit()
			if err != nil {
				return nil, err
			}
			st.PerMs, st.PerName = ms, u
			if ms != unitMs(u) {
				st.PerName = strconv.FormatFloat(float64(ms)/float64(unitMs(u)), 'g', -1, 64) + u
			}
		}
	case "to":
		p.ws()
		j := p.i
		for j < len(p.src) && (isIdent(p.src[j]) || p.src[j] == '%') {
			j++
		}
		st.Unit = p.src[p.i:j]
		if _, ok := lookupUnit(st.Unit); !ok {
			if h := suggestUnit(st.Unit); h != "" {
				return nil, &Error{Diags: []Diagnostic{diag("E_UNKNOWN_UNIT", p.i, j, strconv.Quote(st.Unit)+" is not a unit", "Write "+h+".", Fix{"Use " + h, replace(p.q, p.i, j, h)})}}
			}
			return nil, errf("E_UNKNOWN_UNIT", p.i, max(j, p.i+1), "Units are "+strings.Join(unitNames(), " ")+".", "%q is not a unit", st.Unit)
		}
		p.i = j
	case "top", "bottom", "fill":
		p.ws()
		n, err := p.number()
		if err != nil {
			return nil, errf("E_SYNTAX", st.Pos, p.i, "Give a number: "+w+" 5.", "%s needs a number", w)
		}
		st.N = n.V
	default:
		d := diag("E_SYNTAX", st.Pos, p.i, strconv.Quote(w)+" is not a stage", "Stages are "+strings.Join(stageNames, ", ")+", compare.")
		if best := closest(w, append(stageNames[:len(stageNames):len(stageNames)], "compare")); best != "" {
			d.Fixes = []Fix{{"Use " + best, replace(p.q, st.Pos, p.i, best)}}
		}
		return nil, &Error{Diags: []Diagnostic{d}}
	}
	if p.keyword("over") {
		st.OverAt = p.i - 4
		if _, err := p.duration(); err != nil {
			return nil, err
		}
	}
	st.End = p.i
	return st, nil
}

// groupedStage notes a by after a percentile (refused later, with a fix).
func (p *parser) groupedStage(st *Stage) {
	save := p.i
	if p.keyword("by") {
		st.GroupedAt = save
		by, err := p.fieldList()
		if err == nil {
			st.By = by
			return
		}
		p.i = save
	}
}

// ---- filters ----

// fexpr reads filter terms until closer, with RailQL's AND/OR rules.
func (p *parser) fexpr(closer byte, depth int) (FNode, error) {
	start := p.i
	var alts [][]FNode
	var cur []FNode
	sawOr, sawAnd := -1, -1
	for {
		p.ws()
		if p.i >= len(p.src) {
			return nil, &Error{Diags: []Diagnostic{diag("E_FILTER_SYNTAX", start-1, start, "the filter is not closed", "Add "+string(closer)+".",
				Fix{"Close it", p.close(string(closer))})}}
		}
		c := p.src[p.i]
		if c == closer && depth == 0 || c == ')' && depth > 0 {
			break
		}
		if p.wordIs("OR") {
			if len(cur) == 0 {
				return nil, errf("E_FILTER_SYNTAX", p.i, p.i+2, "Put a term on each side: service=api OR service=web.", "OR needs a term on each side")
			}
			sawOr = p.i
			alts, cur = append(alts, cur), nil
			p.i += 2
			continue
		}
		if p.wordIs("AND") {
			sawAnd = p.i
			p.i += 3
			continue
		}
		if w := p.word(); (strings.EqualFold(w, "or") || strings.EqualFold(w, "and")) && p.wordIsAny(w) {
			up := strings.ToUpper(w)
			return nil, &Error{Diags: []Diagnostic{diag("E_FILTER_SYNTAX", p.i, p.i+len(w), w+" must be upper case to combine terms", "Write "+up+".",
				Fix{"Use " + up, replace(p.q, p.i, p.i+len(w), up)})}}
		}
		t, err := p.fterm(closer, depth)
		if err != nil {
			return nil, err
		}
		cur = append(cur, t)
	}
	end := p.i
	if sawOr < 0 {
		if len(cur) == 1 {
			return cur[0], nil
		}
		return &FAnd{Pos: start, End: end, Items: cur}, nil
	}
	if len(cur) == 0 {
		return nil, errf("E_FILTER_SYNTAX", sawOr, sawOr+2, "Put a term on each side: service=api OR service=web.", "OR needs a term on each side")
	}
	alts = append(alts, cur)
	for _, a := range alts {
		if sawAnd >= 0 || len(a) > 1 {
			return nil, p.ambiguous(alts, sawOr)
		}
	}
	or := &FOr{Pos: start, End: end}
	for _, a := range alts {
		or.Items = append(or.Items, a[0])
	}
	return or, nil
}

// ambiguous builds E_FILTER_AMBIGUOUS with both readings as fixes.
func (p *parser) ambiguous(alts [][]FNode, at int) error {
	d := diag("E_FILTER_AMBIGUOUS", at, at+2, "AND and OR are mixed at one level", "Add parentheses to say which you mean.")
	if len(alts) == 2 {
		a, b := alts[0], alts[1]
		as, _ := a[0].fspan()
		_, ae := a[len(a)-1].fspan()
		bs, _ := b[0].fspan()
		_, be := b[len(b)-1].fspan()
		// (a b) OR c  /  a (b OR c)
		if len(a) > 1 {
			d.Fixes = append(d.Fixes, Fix{"Group the left side", p.q[:as] + "(" + p.q[as:ae] + ")" + p.q[ae:]})
			ls, _ := a[len(a)-1].fspan()
			d.Fixes = append(d.Fixes, Fix{"Group around OR", p.q[:ls] + "(" + p.q[ls:be] + ")" + p.q[be:]})
		} else if len(b) > 1 {
			d.Fixes = append(d.Fixes, Fix{"Group the right side", p.q[:bs] + "(" + p.q[bs:be] + ")" + p.q[be:]})
			_, re := b[0].fspan()
			d.Fixes = append(d.Fixes, Fix{"Group around OR", p.q[:as] + "(" + p.q[as:re] + ")" + p.q[re:]})
		}
	}
	return &Error{Diags: []Diagnostic{d}}
}

func (p *parser) wordIs(w string) bool {
	if !strings.HasPrefix(p.src[p.i:], w) {
		return false
	}
	j := p.i + len(w)
	return j == len(p.src) || isSpace(p.src[j]) || p.src[j] == '(' || p.src[j] == '"' || p.src[j] == '-'
}

// wordIsAny reports whether w at i stands alone (a lower-case and/or between terms).
func (p *parser) wordIsAny(w string) bool {
	j := p.i + len(w)
	if j < len(p.src) && !isSpace(p.src[j]) {
		return false
	}
	k := j
	for k < len(p.src) && isSpace(p.src[k]) {
		k++
	}
	return k < len(p.src) && (isIdent(p.src[k]) || p.src[k] == '@' || p.src[k] == '(' || p.src[k] == '"' || p.src[k] == '-')
}

var cmpOps = []string{"!=", "=~", "!~", ":~", ">=", "<=", "=", ":", ">", "<"}

func (p *parser) fterm(closer byte, depth int) (FNode, error) {
	start := p.i
	if c := p.src[p.i]; c == ';' || c == '&' {
		return nil, p.sepInFilter(closer)
	}
	if p.src[p.i] == '-' && p.i+1 < len(p.src) && !isSpace(p.src[p.i+1]) {
		p.i++
		x, err := p.fterm(closer, depth)
		if err != nil {
			return nil, err
		}
		_, e := x.fspan()
		return &FNot{Pos: start, End: e, X: x}, nil
	}
	switch p.src[p.i] {
	case '(':
		p.i++
		x, err := p.fexpr(closer, depth+1)
		if err != nil {
			return nil, err
		}
		if !p.peek(')') {
			return nil, errf("E_FILTER_SYNTAX", start, start+1, "Add the ) that closes it.", "a ( in the filter is not closed")
		}
		p.i++
		return x, nil
	case '"':
		s, err := p.quoted()
		if err != nil {
			return nil, err
		}
		return &FSearch{Pos: start, End: p.i, Text: s}, nil
	}
	f, err := p.field()
	if err != nil {
		return nil, err
	}
	// spaces around the operator are allowed
	save := p.i
	p.ws()
	op := ""
	for _, o := range cmpOps {
		if strings.HasPrefix(p.src[p.i:], o) {
			op = o
			break
		}
	}
	if op == "" {
		p.i = save
		if f.Custom {
			return nil, errf("E_FILTER_SYNTAX", f.Pos, f.End, "Compare it: @"+f.Name+"=value, or @"+f.Name+"=* to require it.", "@%s needs a comparison", f.Name)
		}
		// a bare word: Kild reads it as message search (RailQL wants it quoted)
		return &FSearch{Pos: f.Pos, End: f.End, Text: f.Name, Bare: true}, nil
	}
	p.i += len(op)
	p.ws()
	c := &FCmp{Pos: start, Field: f, Op: op, ValuePos: p.i}
	if p.i < len(p.src) && p.src[p.i] == '"' {
		s, err := p.quoted()
		if err != nil {
			return nil, err
		}
		c.Value, c.Quoted = s, true
	} else {
		j := p.i
		for j < len(p.src) && !isSpace(p.src[j]) && p.src[j] != closer && (depth == 0 || p.src[j] != ')') {
			j++
		}
		c.Value = p.src[p.i:j]
		p.i = j
	}
	if c.Value == "" && !c.Quoted {
		return nil, errf("E_FILTER_SYNTAX", start, p.i, "Give a value: "+f.String()+op+"…", "%s%s needs a value", f, op)
	}
	if !c.Quoted && c.Value == "*" {
		switch op {
		case "=":
			c.Op = "=*"
		case "!=":
			c.Op = "!=*"
		}
	}
	c.End = p.i
	return c, nil
}

// quoted reads "…" with \" and \\ escapes; \* stays as written (a literal star).
func (p *parser) quoted() (string, error) {
	start := p.i
	var b strings.Builder
	for j := p.i + 1; j < len(p.src); j++ {
		switch c := p.src[j]; {
		case c == '\\' && j+1 < len(p.src) && (p.src[j+1] == '"' || p.src[j+1] == '\\'):
			b.WriteByte(p.src[j+1])
			j++
		case c == '"':
			p.i = j + 1
			return b.String(), nil
		default:
			b.WriteByte(c)
		}
	}
	return "", &Error{Diags: []Diagnostic{diag("E_FILTER_SYNTAX", start, len(p.src), "a quote is not closed", "Add the closing \".")}}
}

// closest is the candidate within two edits of w, if any.
func closest(w string, cands []string) string {
	best, bd := "", 3
	for _, c := range cands {
		if d := editDistance(w, c); d < bd {
			best, bd = c, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
