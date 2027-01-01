// Package query is the Kild telemetry filter syntax (docs/09), shared by
// telemetry stores: o/fake matches records with it, o/victoria translates it
// to LogsQL and MetricsQL. RailQL queries (core/telemetry/ql) are lowered to
// it, so it is also the store contract for every query the explorer runs.
package query

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// The Kild filter syntax (docs/09-observability.md):
//
//	service=api level>=warn @user_id=42 "connection refused" timeout
//	@status>=500 @path=/api/* (service=api OR service=web) -"health check"
//
// key=value / key!=value match labels ("level" matches the record level),
// @attr=value / @attr!=value match attributes; * in a value is a wildcard
// (\* a literal star). =~ and !~ are the same, case-insensitive. > >= < <=
// compare numbers (level>=x compares severity). key=* needs a value,
// key!=* needs none. "Quoted phrases" and bare words match the body,
// case-insensitively. In quotes \" is a quote and \\" a backslash at the end;
// any other backslash is text. An attribute with spaces or other signs is
// quoted too: @"content type"=x. Terms are ANDed; OR (upper case) between terms,
// parentheses group, a leading - negates a term or group. Mixing AND and OR
// at one level is refused: add parentheses.

// Term is one condition. A group (Op "or" or "and") holds its parts in Any.
type Term struct {
	Attr  bool   // @name
	Key   string // empty for body matches
	Op    string // "" body, "=", "!=", "=~", "!~", ">", ">=", "<", "<=", "=*", "!=*", "or", "and"
	Value string // raw: wildcards and \* escapes are kept, and the case of quoted words (metric names have one)
	Not   bool   // a leading -
	Any   []*Filter
}

// Filter is a parsed query: every term must match.
type Filter struct{ Terms []Term }

// SyntaxError carries the byte offset where parsing failed.
type SyntaxError struct {
	Offset int
	Msg    string
}

func (e *SyntaxError) Error() string { return fmt.Sprintf("at %d: %s", e.Offset, e.Msg) }

// Levels ranks severities for level>=x.
var Levels = map[string]int{"debug": 0, "info": 1, "warn": 2, "warning": 2, "error": 3, "fatal": 4}

// Numeric reports whether op compares numbers (or severities, on level).
func Numeric(op string) bool { return op == ">" || op == ">=" || op == "<" || op == "<=" }

// ops in the order they are tried at one position: longest first.
var ops = []string{"!=*", "=*", "!=", "=~", "!~", ">=", "<=", "=", ">", "<"}

// Parse reads a query.
func Parse(q string) (*Filter, error) {
	p := &parser{q: q}
	f, err := p.conj(0)
	if p.open && strings.Contains(q, `\"`) {
		// Filters saved before \" was a quote end the text there: "C:\" stays C:\.
		f, err = (&parser{q: q, plain: true}).conj(0)
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

// maxDepth is how many parentheses may stand inside each other. The parser
// calls itself for each, and Go ends the whole server when a stack is full.
const maxDepth = 1000

type parser struct {
	q     string
	i     int
	open  bool // a quote was not closed
	plain bool // backslashes before a quote are text
}

// quoted reads the quoted text s starts with and returns how many bytes it
// takes, 0 when s starts with none or it is not closed.
func (p *parser) quoted(s string) (string, int) {
	if !strings.HasPrefix(s, `"`) {
		return "", 0
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		n := 0 // backslashes from here
		for !p.plain && i+n < len(s) && s[i+n] == '\\' {
			n++
		}
		if i += n; i == len(s) || s[i] != '"' {
			b.WriteString(s[i-n : min(i+1, len(s))])
			continue
		}
		b.WriteString(s[i-n : i-n+n/2])
		if n%2 == 0 {
			return b.String(), i + 1
		}
		b.WriteByte('"')
	}
	p.open = true
	return "", 0
}

var reBeforeQuote = regexp.MustCompile(`\\*("|$)`)

// quote writes s so that quoted reads it back.
func quote(s string) string {
	return `"` + reBeforeQuote.ReplaceAllStringFunc(s, func(m string) string {
		if t, ok := strings.CutSuffix(m, `"`); ok {
			return t + t + `\"`
		}
		return m + m
	}) + `"`
}

func (p *parser) ws() {
	for p.i < len(p.q) && (p.q[p.i] == ' ' || p.q[p.i] == '\t' || p.q[p.i] == '\n' || p.q[p.i] == '\r') {
		p.i++
	}
}

// keyword reports whether the input at i is the word w followed by a separator.
func (p *parser) keyword(w string) bool {
	if !strings.HasPrefix(p.q[p.i:], w) {
		return false
	}
	j := p.i + len(w)
	return j == len(p.q) || strings.IndexByte(" \t\n\r(\"-", p.q[j]) >= 0
}

// conj reads terms until the end or, inside a group, the closing parenthesis.
func (p *parser) conj(depth int) (*Filter, error) {
	var alts [][]Term
	var cur []Term
	sawOr, sawAnd := false, false
	orAt := -1
	for {
		p.ws()
		if p.i >= len(p.q) || (depth > 0 && p.q[p.i] == ')') {
			break
		}
		if p.keyword("OR") {
			if len(cur) == 0 {
				return nil, &SyntaxError{p.i, "OR needs a term on each side"}
			}
			sawOr, orAt = true, p.i
			alts, cur = append(alts, cur), nil
			p.i += 2
			continue
		}
		if p.keyword("AND") {
			sawAnd = true
			p.i += 3
			continue
		}
		t, err := p.term(depth)
		if err != nil {
			return nil, err
		}
		cur = append(cur, t)
	}
	if !sawOr {
		return &Filter{Terms: cur}, nil
	}
	if len(cur) == 0 {
		return nil, &SyntaxError{orAt, "OR needs a term on each side"}
	}
	alts = append(alts, cur)
	for _, a := range alts {
		if sawAnd || len(a) > 1 {
			return nil, &SyntaxError{orAt, "AND and OR are mixed at one level: add parentheses, like (a b) OR c or a (b OR c)"}
		}
	}
	or := Term{Op: "or"}
	for _, a := range alts {
		or.Any = append(or.Any, &Filter{Terms: a})
	}
	return &Filter{Terms: []Term{or}}, nil
}

func (p *parser) term(depth int) (Term, error) {
	start := p.i
	not := false
	if p.q[p.i] == '-' && p.i+1 < len(p.q) && strings.IndexByte(" \t\n\r", p.q[p.i+1]) < 0 {
		not = true
		p.i++
	}
	if p.q[p.i] == '(' {
		if depth == maxDepth {
			return Term{}, &SyntaxError{start, "too many parentheses inside each other"}
		}
		p.i++
		sub, err := p.conj(depth + 1)
		if err != nil {
			return Term{}, err
		}
		if p.i >= len(p.q) {
			return Term{}, &SyntaxError{start, "unclosed parenthesis"}
		}
		p.i++ // ')'
		if len(sub.Terms) == 0 {
			return Term{}, &SyntaxError{start, "empty parentheses"}
		}
		if len(sub.Terms) == 1 {
			t := sub.Terms[0]
			t.Not = t.Not != not
			return t, nil
		}
		return Term{Op: "and", Any: []*Filter{sub}, Not: not}, nil
	}
	if p.q[p.i] == '"' {
		text, n := p.quoted(p.q[p.i:])
		if n == 0 {
			return Term{}, &SyntaxError{p.i, "unterminated quote"}
		}
		p.i += n
		return Term{Value: text, Not: not}, nil
	}
	tokStart := p.i
	for p.i < len(p.q) && strings.IndexByte(" \t\n\r", p.q[p.i]) < 0 && (depth == 0 || p.q[p.i] != ')') {
		if p.q[p.i] == '"' { // key="quoted value"
			_, n := p.quoted(p.q[p.i:])
			if n == 0 {
				return Term{}, &SyntaxError{p.i, "unterminated quote"}
			}
			p.i += n - 1
		}
		p.i++
	}
	tok := p.q[tokStart:p.i]
	t, err := p.comparison(tok, tokStart)
	if err != nil {
		return Term{}, err
	}
	if t == nil {
		if strings.HasPrefix(tok, "@") {
			return Term{}, &SyntaxError{start, "@" + tok[1:] + " needs a comparison, like @user_id=42"}
		}
		return Term{Value: strings.ToLower(tok), Not: not}, nil
	}
	t.Not = not
	return *t, nil
}

// comparison reads key<op>value, or nil when tok is a bare word.
func (p *parser) comparison(tok string, at int) (*Term, error) {
	name, attr := strings.CutPrefix(tok, "@")
	key, k := "", 0
	if attr {
		key, k = p.quoted(name)
	}
	word := k == 0
	for word && k < len(name) && keyChar(name[k]) {
		k++
		key = name[:k]
	}
	if attr {
		k++
	}
	op := ""
	for _, o := range ops {
		if strings.HasPrefix(tok[k:], o) {
			op = o
			break
		}
	}
	if (op == "=*" || op == "!=*") && len(tok) > k+len(op) {
		op = op[:len(op)-1] // key=*suffix is a wildcard, not "is set"
	}
	if op == "" {
		if k == 0 && len(tok) > 0 && strings.IndexByte("=!<>", tok[0]) >= 0 {
			return nil, &SyntaxError{at, "empty key before " + tok[:1]}
		}
		return nil, nil
	}
	if word && (strings.HasSuffix(key, "-") || strings.HasSuffix(key, ".")) {
		return nil, nil // a word like a->b, not a comparison
	}
	value := tok[k+len(op):]
	text, n := p.quoted(value)
	quoted := n > 0 && n == len(value)
	if quoted {
		value = text
	} else {
		value = strings.Trim(value, `"`)
	}
	t := &Term{Attr: attr, Key: key, Op: op, Value: value}
	switch {
	case key == "":
		return nil, &SyntaxError{at, "empty key before " + op}
	case op == "=" && value == "*" && !quoted:
		t.Op, t.Value = "=*", ""
	case op == "!=" && value == "*" && !quoted:
		t.Op, t.Value = "!=*", ""
	case Numeric(op) && !t.Attr && key == "level":
		if _, ok := Levels[strings.ToLower(value)]; !ok {
			return nil, &SyntaxError{at + k + len(op), "unknown level " + value + ": use debug, info, warn, error or fatal"}
		}
	case Numeric(op):
		if _, err := strconv.ParseFloat(value, 64); err != nil {
			return nil, &SyntaxError{at, op + " compares numbers: " + key + op + value + " needs a number after " + op}
		}
	}
	return t, nil
}

func keyChar(c byte) bool {
	return c == '_' || c == '.' || c == '-' || c == '[' || c == ']' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// String renders the filter back to Kild syntax; Parse(f.String()) is f.
func (f *Filter) String() string {
	parts := make([]string, 0, len(f.Terms))
	for _, t := range f.Terms {
		parts = append(parts, t.String())
	}
	return strings.Join(parts, " ")
}

// OneLabel reports whether a group is a choice between values of one label, which metric stores can filter by too.
func (t *Term) OneLabel() bool {
	for _, f := range t.Any {
		if len(f.Terms) != 1 || f.Terms[0].Op != "=" || f.Terms[0].Not || f.Terms[0].Attr || f.Terms[0].Key != t.Any[0].Terms[0].Key {
			return false
		}
	}
	return t.Op == "or" && len(t.Any) > 0
}

// String renders one term.
func (t Term) String() string {
	s := ""
	switch t.Op {
	case "":
		s = quote(t.Value)
	case "or":
		alts := make([]string, 0, len(t.Any))
		for _, a := range t.Any {
			if len(a.Terms) == 1 {
				alts = append(alts, a.Terms[0].String())
			} else {
				alts = append(alts, "("+a.String()+")")
			}
		}
		s = "(" + strings.Join(alts, " OR ") + ")"
	case "and":
		s = "(" + t.Any[0].String() + ")"
	default:
		k := t.Key
		if t.Attr {
			if strings.HasSuffix(k, "-") || strings.HasSuffix(k, ".") || strings.ContainsFunc(k, func(r rune) bool { return r > 127 || !keyChar(byte(r)) }) {
				k = quote(k)
			}
			k = "@" + k
		}
		v := t.Value
		if v == "" && t.Op != "=*" && t.Op != "!=*" || strings.ContainsAny(v, " \t\n\r()\"") || v == "*" || strings.HasPrefix(v, "~") {
			v = quote(v)
		}
		s = k + t.Op + v
	}
	if t.Not {
		s = "-" + s
	}
	return s
}

// Record is what a filter reads from one record.
type Record struct {
	Body   string                             // matched by bare words, already lower-cased
	Get    func(attr bool, key string) string // a label, attribute or field
	Level  bool                               // level>= compares severities (log records)
	NoBody bool                               // body terms always match (metric labels)
}

// Match reports whether the record satisfies every term.
func (f *Filter) Match(r Record) bool {
	for i := range f.Terms {
		if !f.Terms[i].match(r) {
			return false
		}
	}
	return true
}

func (t *Term) match(r Record) bool {
	return t.eval(r) != t.Not
}

func (t *Term) eval(r Record) bool {
	switch t.Op {
	case "":
		return r.NoBody || strings.Contains(r.Body, strings.ToLower(t.Value))
	case "or":
		for _, a := range t.Any {
			if a.Match(r) {
				return true
			}
		}
		return false
	case "and":
		return t.Any[0].Match(r)
	}
	got := r.Get(t.Attr, t.Key)
	switch t.Op {
	case "=*":
		return got != ""
	case "!=*":
		return got == ""
	case "=":
		if r.Level && !t.Attr && t.Key == "level" {
			return strings.EqualFold(got, t.Value)
		}
		return Glob(t.Value, got, false)
	case "!=":
		if r.Level && !t.Attr && t.Key == "level" {
			return !strings.EqualFold(got, t.Value)
		}
		return !Glob(t.Value, got, false)
	case "=~":
		return Glob(t.Value, got, true)
	case "!~":
		return !Glob(t.Value, got, true)
	}
	var a, b float64
	if !t.Attr && t.Key == "level" && r.Level {
		ra, ok := Levels[strings.ToLower(got)]
		if !ok {
			return false
		}
		a, b = float64(ra), float64(Levels[strings.ToLower(t.Value)])
	} else {
		x, err := strconv.ParseFloat(got, 64)
		if err != nil || math.IsNaN(x) {
			return false
		}
		a = x
		b, _ = strconv.ParseFloat(t.Value, 64)
	}
	switch t.Op {
	case ">":
		return a > b
	case ">=":
		return a >= b
	case "<":
		return a < b
	}
	return a <= b
}

// GlobParts splits a pattern at its unescaped stars; star reports whether it has any.
func GlobParts(p string) (parts []string, star bool) {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch {
		case p[i] == '\\' && i+1 < len(p) && p[i+1] == '*':
			b.WriteByte('*')
			i++
		case p[i] == '*':
			parts, star = append(parts, b.String()), true
			b.Reset()
		default:
			b.WriteByte(p[i])
		}
	}
	return append(parts, b.String()), star
}

// Glob matches s against pattern p (* any run, \* a star), optionally ignoring case.
func Glob(p, s string, fold bool) bool {
	if fold {
		p, s = strings.ToLower(p), strings.ToLower(s)
	}
	parts, star := GlobParts(p)
	if !star {
		return s == parts[0]
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return len(s) >= len(last) && strings.HasSuffix(s, last)
}

// MatchLog reports whether a record matches.
func (f *Filter) MatchLog(r *telemetryv1.LogRecord) bool {
	return f.Match(Record{Body: strings.ToLower(r.Body), Level: true, Get: func(attr bool, key string) string {
		switch {
		case attr:
			return r.Attributes[key]
		case key == "level":
			return r.Level
		}
		return r.Labels[key]
	}})
}

// Metric splits a metric query into its name (the first bare word) and label terms.
func (f *Filter) Metric() (string, []Term) {
	name := ""
	var rest []Term
	for _, t := range f.Terms {
		if t.Op == "" && !t.Not && name == "" {
			name = t.Value
		} else {
			rest = append(rest, t)
		}
	}
	return name, rest
}

// MatchLabels reports whether labels satisfy the comparison terms (words are ignored).
func MatchLabels(terms []Term, labels map[string]string) bool {
	return (&Filter{Terms: terms}).Match(Record{NoBody: true, Get: func(_ bool, key string) string { return labels[key] }})
}

// LabelValue is the value an equality term requires for key ("" if none).
func LabelValue(terms []Term, key string) string {
	for _, t := range terms {
		if t.Op == "=" && !t.Not && !t.Attr && t.Key == key {
			if _, star := GlobParts(t.Value); !star {
				return t.Value
			}
		}
	}
	return ""
}
