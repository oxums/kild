// Package query is the Kild telemetry filter syntax (docs/09), shared by
// telemetry stores: o/fake matches records with it, o/victoria translates it
// to LogsQL and MetricsQL.
package query

import (
	"fmt"
	"strings"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// The Kild filter syntax (docs/09-observability.md):
//
//	service=api level>=warn @user_id=42 "connection refused" timeout
//
// key=value / key!=value match labels ("level" matches the record level),
// @attr=value / @attr!=value match attributes, level>=x compares severity,
// "quoted phrases" and bare words match the body, case-insensitively.

type Term struct {
	Attr  bool   // @name
	Key   string // empty for body matches
	Op    string // "=", "!=", ">=", or "" for body
	Value string
}

// Filter is a parsed query: every term must match.
type Filter struct{ Terms []Term }

// syntaxError carries the byte offset where parsing failed.
// SyntaxError carries the byte offset where parsing failed.
type SyntaxError struct {
	Offset int
	Msg    string
}

func (e *SyntaxError) Error() string { return fmt.Sprintf("at %d: %s", e.Offset, e.Msg) }

// Levels ranks severities for level>=x.
var Levels = map[string]int{"debug": 0, "info": 1, "warn": 2, "warning": 2, "error": 3, "fatal": 4}

// Parse reads a query.
func Parse(q string) (*Filter, error) {
	f := &Filter{}
	i := 0
	for i < len(q) {
		if q[i] == ' ' || q[i] == '\t' {
			i++
			continue
		}
		start := i
		if q[i] == '"' {
			end := strings.IndexByte(q[i+1:], '"')
			if end < 0 {
				return nil, &SyntaxError{start, "unterminated quote"}
			}
			f.Terms = append(f.Terms, Term{Value: strings.ToLower(q[i+1 : i+1+end])})
			i += end + 2
			continue
		}
		for i < len(q) && q[i] != ' ' && q[i] != '\t' {
			if q[i] == '"' { // key="quoted value"
				end := strings.IndexByte(q[i+1:], '"')
				if end < 0 {
					return nil, &SyntaxError{i, "unterminated quote"}
				}
				i += end + 1
			}
			i++
		}
		tok := q[start:i]
		op := ""
		for _, o := range []string{"!=", ">=", "="} {
			if strings.Contains(tok, o) {
				op = o
				break
			}
		}
		if op == "" {
			if strings.HasPrefix(tok, "@") {
				return nil, &SyntaxError{start, "@" + tok[1:] + " needs a comparison, like @user_id=42"}
			}
			f.Terms = append(f.Terms, Term{Value: strings.ToLower(tok)})
			continue
		}
		key, value, _ := strings.Cut(tok, op)
		t := Term{Op: op, Value: strings.Trim(value, `"`)}
		if strings.HasPrefix(key, "@") {
			t.Attr, key = true, key[1:]
		}
		t.Key = key
		switch {
		case key == "":
			return nil, &SyntaxError{start, "empty key before " + op}
		case op == ">=" && (t.Attr || key != "level"):
			return nil, &SyntaxError{start, ">= only works on level"}
		case op == ">=":
			if _, ok := Levels[strings.ToLower(t.Value)]; !ok {
				return nil, &SyntaxError{start + len(key) + len(op), "unknown level " + t.Value}
			}
		}
		f.Terms = append(f.Terms, t)
	}
	return f, nil
}

// MatchLog reports whether a record matches.
func (f *Filter) MatchLog(r *telemetryv1.LogRecord) bool {
	body := strings.ToLower(r.Body)
	for _, t := range f.Terms {
		var got string
		switch {
		case t.Op == "":
			if !strings.Contains(body, t.Value) {
				return false
			}
			continue
		case t.Op == ">=":
			if Levels[strings.ToLower(r.Level)] < Levels[strings.ToLower(t.Value)] {
				return false
			}
			continue
		case t.Attr:
			got = r.Attributes[t.Key]
		case t.Key == "level":
			got = r.Level
		default:
			got = r.Labels[t.Key]
		}
		if (got == t.Value) != (t.Op == "=") {
			return false
		}
	}
	return true
}

// Metric splits a metric query into its name (the first bare word) and label terms.
func (f *Filter) Metric() (string, []Term) {
	name := ""
	var rest []Term
	for _, t := range f.Terms {
		if t.Op == "" && name == "" {
			name = t.Value
		} else {
			rest = append(rest, t)
		}
	}
	return name, rest
}

// MatchLabels reports whether labels satisfy the comparison terms.
func MatchLabels(terms []Term, labels map[string]string) bool {
	for _, t := range terms {
		if t.Op == "" || t.Op == ">=" {
			continue
		}
		if (labels[t.Key] == t.Value) != (t.Op == "=") {
			return false
		}
	}
	return true
}

// LabelValue is the value an equality term requires for key ("" if none).
func LabelValue(terms []Term, key string) string {
	for _, t := range terms {
		if t.Op == "=" && !t.Attr && t.Key == key {
			return t.Value
		}
	}
	return ""
}
