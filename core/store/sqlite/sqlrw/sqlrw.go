// Package sqlrw rewrites the store's SQLite-dialect SQL for other engines. It
// works on tokens (never inside string literals or quoted identifiers), so a
// rule cannot corrupt data, and keeps track of which argument each `?` takes so
// rules may reorder or duplicate them.
package sqlrw

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// Kind is a token class.
type Kind int

const (
	Space  Kind = iota // whitespace and comments
	Word               // keyword or bare identifier
	Number             // numeric literal
	String             // '...' literal
	Quoted             // "..." identifier
	Param              // ?
	Punct              // any other single character
)

// Token is one lexeme. Arg is the argument index of a Param.
type Token struct {
	Kind Kind
	Text string
	Arg  int
}

// Is reports whether t is the word w (case-insensitive).
func (t Token) Is(w string) bool { return t.Kind == Word && strings.EqualFold(t.Text, w) }

// P reports whether t is the punctuation p.
func (t Token) P(p string) bool { return t.Kind == Punct && t.Text == p }

// Lex splits SQL into tokens. Params are numbered from 0 in order.
func Lex(sql string) []Token {
	var out []Token
	arg := 0
	for i := 0; i < len(sql); {
		c := sql[i]
		j := i + 1
		var k Kind
		switch {
		case c == '-' && j < len(sql) && sql[j] == '-':
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
			k = Space
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			for j < len(sql) && strings.IndexByte(" \t\n\r", sql[j]) >= 0 {
				j++
			}
			k = Space
		case c == '\'' || c == '"':
			for j < len(sql) {
				if sql[j] == c {
					if j+1 < len(sql) && sql[j+1] == c { // doubled quote
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			k = String
			if c == '"' {
				k = Quoted
			}
		case c == '?':
			out = append(out, Token{Kind: Param, Text: "?", Arg: arg})
			arg++
			i = j
			continue
		case c == '_' || unicode.IsLetter(rune(c)):
			for j < len(sql) && (sql[j] == '_' || sql[j] == '$' || unicode.IsLetter(rune(sql[j])) || unicode.IsDigit(rune(sql[j]))) {
				j++
			}
			k = Word
		case unicode.IsDigit(rune(c)):
			for j < len(sql) && (unicode.IsDigit(rune(sql[j])) || sql[j] == '.') {
				j++
			}
			k = Number
		default:
			k = Punct
		}
		out = append(out, Token{Kind: k, Text: sql[i:j]})
		i = j
	}
	return out
}

// Join renders tokens back to SQL.
func Join(ts []Token) string {
	var b strings.Builder
	for _, t := range ts {
		b.WriteString(t.Text)
	}
	return b.String()
}

// Args returns the arguments in the order the tokens' params take them.
func Args(ts []Token, args []any) []any {
	out := make([]any, 0, len(args))
	for _, t := range ts {
		if t.Kind == Param {
			if t.Arg < len(args) {
				out = append(out, args[t.Arg])
			} else {
				out = append(out, nil) // the driver reports the count mismatch
			}
		}
	}
	return out
}

// Next returns the index of the first non-space token at or after i (len(ts) if none).
func Next(ts []Token, i int) int {
	for i < len(ts) && ts[i].Kind == Space {
		i++
	}
	return i
}

// Prev returns the index of the last non-space token before i (-1 if none).
func Prev(ts []Token, i int) int {
	i--
	for i >= 0 && ts[i].Kind == Space {
		i--
	}
	return i
}

// Close returns the index of the ')' matching the '(' at i (len(ts) if unbalanced).
func Close(ts []Token, i int) int {
	depth := 0
	for j := i; j < len(ts); j++ {
		switch {
		case ts[j].P("("):
			depth++
		case ts[j].P(")"):
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return len(ts)
}

// Find returns the index of the first word w at paren depth 0 within ts[from:to] (-1 if none).
func Find(ts []Token, from, to int, w string) int {
	depth := 0
	for j := from; j < to && j < len(ts); j++ {
		switch {
		case ts[j].P("("):
			depth++
		case ts[j].P(")"):
			depth--
		case depth == 0 && ts[j].Is(w):
			return j
		}
	}
	return -1
}

// Split splits ts at depth-0 commas.
func Split(ts []Token) [][]Token {
	var out [][]Token
	depth, start := 0, 0
	for j, t := range ts {
		switch {
		case t.P("("):
			depth++
		case t.P(")"):
			depth--
		case depth == 0 && t.P(","):
			out = append(out, ts[start:j])
			start = j + 1
		}
	}
	return append(out, ts[start:])
}

// Trim drops leading and trailing space tokens.
func Trim(ts []Token) []Token {
	for len(ts) > 0 && ts[0].Kind == Space {
		ts = ts[1:]
	}
	for len(ts) > 0 && ts[len(ts)-1].Kind == Space {
		ts = ts[:len(ts)-1]
	}
	return ts
}

// splice replaces ts[i:j] with repl.
func splice(ts []Token, i, j int, repl ...Token) []Token {
	out := make([]Token, 0, len(ts)-(j-i)+len(repl))
	out = append(out, ts[:i]...)
	out = append(out, repl...)
	return append(out, ts[j:]...)
}

// ---- rules shared by the dialects ----

// ScalarMinMax turns two-argument MAX/MIN (SQLite's scalar form) into GREATEST/LEAST.
func ScalarMinMax(ts []Token) []Token {
	for i, t := range ts {
		if !t.Is("max") && !t.Is("min") {
			continue
		}
		open := Next(ts, i+1)
		if open >= len(ts) || !ts[open].P("(") {
			continue
		}
		if len(Split(ts[open+1:Close(ts, open)])) < 2 {
			continue
		}
		ts[i].Text = "LEAST"
		if t.Is("max") {
			ts[i].Text = "GREATEST"
		}
	}
	return ts
}

// clauseWords end a FROM item: a derived table followed by one of them has no alias.
var clauseWords = map[string]bool{"where": true, "order": true, "group": true, "union": true, "limit": true, "join": true,
	"on": true, "left": true, "right": true, "inner": true, "cross": true, "full": true, "having": true, "window": true,
	"offset": true, "for": true, "returning": true, "except": true, "intersect": true}

// AliasDerived names every derived table (FROM/JOIN (SELECT ...)) that has no alias.
func AliasDerived(ts []Token) []Token {
	n := 0
	for i := 0; i < len(ts); i++ {
		if !ts[i].P("(") {
			continue
		}
		p := Prev(ts, i)
		if p < 0 || !ts[p].Is("from") && !ts[p].Is("join") {
			continue
		}
		if s := Next(ts, i+1); s >= len(ts) || !ts[s].Is("select") {
			continue
		}
		end := Close(ts, i)
		if end >= len(ts) {
			return ts
		}
		nx := Next(ts, end+1)
		if nx < len(ts) && (ts[nx].Is("as") || ts[nx].Kind == Quoted || ts[nx].Kind == Word && !clauseWords[strings.ToLower(ts[nx].Text)]) {
			continue
		}
		n++
		ts = splice(ts, end+1, end+1, Token{Kind: Space, Text: " "}, Token{Kind: Word, Text: "AS"},
			Token{Kind: Space, Text: " "}, Token{Kind: Word, Text: "_d" + strconv.Itoa(n)})
	}
	return ts
}

// ReplaceTable replaces "FROM name" with "FROM (sub) AS name" (e.g. SQLite's sqlite_sequence).
func ReplaceTable(ts []Token, name, sub string) []Token {
	for i := 0; i < len(ts); i++ {
		if ts[i].Kind != Word || ts[i].Text != name {
			continue
		}
		if p := Prev(ts, i); p < 0 || !ts[p].Is("from") {
			continue
		}
		repl := append(append([]Token{{Kind: Punct, Text: "("}}, Lex(sub)...), Lex(") AS "+name)...)
		ts = splice(ts, i, i+1, repl...)
		i += len(repl) - 1
	}
	return ts
}

// InsertOr strips SQLite's "INSERT OR REPLACE" / "INSERT OR IGNORE" down to
// "INSERT" and returns the verb ("" for a plain statement).
func InsertOr(ts []Token) (string, []Token) {
	i := Next(ts, 0)
	if i >= len(ts) || !ts[i].Is("insert") {
		return "", ts
	}
	o := Next(ts, i+1)
	v := Next(ts, o+1)
	if v >= len(ts) || !ts[o].Is("or") || !ts[v].Is("replace") && !ts[v].Is("ignore") {
		return "", ts
	}
	return strings.ToUpper(ts[v].Text), splice(ts, i+1, v+1)
}

// InsertTarget returns the table and column names of "INSERT INTO t (cols)".
func InsertTarget(ts []Token) (table string, cols []string) {
	into := Find(ts, 0, len(ts), "into")
	if into < 0 {
		return "", nil
	}
	t := Next(ts, into+1)
	if t >= len(ts) {
		return "", nil
	}
	table = strings.Trim(ts[t].Text, `"`)
	open := Next(ts, t+1)
	if open >= len(ts) || !ts[open].P("(") {
		return table, nil
	}
	for _, c := range Split(ts[open+1 : Close(ts, open)]) {
		cols = append(cols, Join(Trim(c)))
	}
	return table, cols
}

// Tail inserts SQL before a depth-0 RETURNING, or at the end (before a trailing ';').
func Tail(ts []Token, add string) []Token {
	at := Find(ts, 0, len(ts), "returning")
	if at < 0 {
		at = len(ts)
		if e := Prev(ts, at); e >= 0 && ts[e].P(";") {
			at = e
		}
	}
	return splice(ts, at, at, Lex(" "+add+" ")...)
}

// ---- a bounded cache of rewritten statements ----

// Cache memoises rewrites by query text. It holds at most Max entries and
// starts over when full (the store's statements are a small fixed set; the cap
// only guards against IN lists of every length).
type Cache[T any] struct {
	Max int
	mu  sync.RWMutex
	m   map[string]T
}

// Get returns the cached value for q, computing it with f on a miss.
func (c *Cache[T]) Get(q string, f func(string) T) T {
	c.mu.RLock()
	v, ok := c.m[q]
	c.mu.RUnlock()
	if ok {
		return v
	}
	v = f(q)
	c.mu.Lock()
	if c.m == nil || len(c.m) >= max(c.Max, 1) {
		c.m = map[string]T{}
	}
	c.m[q] = v
	c.mu.Unlock()
	return v
}
