package fake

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

type term struct {
	attr  bool   // @name
	key   string // empty for body matches
	op    string // "=", "!=", ">=", or "" for body
	value string
}

type filter struct{ terms []term }

// syntaxError carries the byte offset where parsing failed.
type syntaxError struct {
	offset int
	msg    string
}

func (e *syntaxError) Error() string { return fmt.Sprintf("at %d: %s", e.offset, e.msg) }

var levels = map[string]int{"debug": 0, "info": 1, "warn": 2, "warning": 2, "error": 3, "fatal": 4}

func parseFilter(q string) (*filter, error) {
	f := &filter{}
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
				return nil, &syntaxError{start, "unterminated quote"}
			}
			f.terms = append(f.terms, term{value: strings.ToLower(q[i+1 : i+1+end])})
			i += end + 2
			continue
		}
		for i < len(q) && q[i] != ' ' && q[i] != '\t' {
			if q[i] == '"' { // key="quoted value"
				end := strings.IndexByte(q[i+1:], '"')
				if end < 0 {
					return nil, &syntaxError{i, "unterminated quote"}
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
				return nil, &syntaxError{start, "@" + tok[1:] + " needs a comparison, like @user_id=42"}
			}
			f.terms = append(f.terms, term{value: strings.ToLower(tok)})
			continue
		}
		key, value, _ := strings.Cut(tok, op)
		t := term{op: op, value: strings.Trim(value, `"`)}
		if strings.HasPrefix(key, "@") {
			t.attr, key = true, key[1:]
		}
		t.key = key
		switch {
		case key == "":
			return nil, &syntaxError{start, "empty key before " + op}
		case op == ">=" && (t.attr || key != "level"):
			return nil, &syntaxError{start, ">= only works on level"}
		case op == ">=":
			if _, ok := levels[strings.ToLower(t.value)]; !ok {
				return nil, &syntaxError{start + len(key) + len(op), "unknown level " + t.value}
			}
		}
		f.terms = append(f.terms, t)
	}
	return f, nil
}

func (f *filter) matchLog(r *telemetryv1.LogRecord) bool {
	body := strings.ToLower(r.Body)
	for _, t := range f.terms {
		var got string
		switch {
		case t.op == "":
			if !strings.Contains(body, t.value) {
				return false
			}
			continue
		case t.op == ">=":
			if levels[strings.ToLower(r.Level)] < levels[strings.ToLower(t.value)] {
				return false
			}
			continue
		case t.attr:
			got = r.Attributes[t.key]
		case t.key == "level":
			got = r.Level
		default:
			got = r.Labels[t.key]
		}
		if (got == t.value) != (t.op == "=") {
			return false
		}
	}
	return true
}

// metric splits a metric query into its name (the first bare word) and label terms.
func (f *filter) metric() (string, []term) {
	name := ""
	var rest []term
	for _, t := range f.terms {
		if t.op == "" && name == "" {
			name = t.value
		} else {
			rest = append(rest, t)
		}
	}
	return name, rest
}

func matchLabels(terms []term, labels map[string]string) bool {
	for _, t := range terms {
		if t.op == "" || t.op == ">=" {
			continue
		}
		if (labels[t.key] == t.value) != (t.op == "=") {
			return false
		}
	}
	return true
}

func labelValue(terms []term, key string) string {
	for _, t := range terms {
		if t.op == "=" && !t.attr && t.key == key {
			return t.value
		}
	}
	return ""
}
