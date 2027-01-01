package query

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

func TestFilterErrors(t *testing.T) {
	for q, want := range map[string]string{
		`a=1 b=2 OR c=3`:               "mixed",
		`a=1 AND b=2 OR c`:             "mixed",
		`(a=1`:                         "unclosed",
		`()`:                           "empty",
		`OR a=1`:                       "OR needs",
		`a=1 OR`:                       "OR needs",
		`@status>abc`:                  "compares numbers",
		`level>=loud`:                  "unknown level",
		`@x=*y`:                        "",
		`@x=*foo`:                      "",
		`@code=*z`:                     "",
		`a!=*b`:                        "",
		strings.Repeat("(", 1_000_000): "inside each other",
	} {
		_, err := Parse(q)
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", q, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want an error with %q", q, err, want)
		}
	}
}

// What the explorer asks a store for goes through String and Parse: whatever
// is in a value or a key must arrive as it was, and never become a term.
func TestStringRoundTrips(t *testing.T) {
	texts := []string{"", "*", "a", "a b", `"`, `""`, `\`, `\\`, `\"`, `\\"`, `"\`, `a\`, `a b\`, `C:\Users\`, `{"status":500}`, `say \"hi\"`, `\*`, `a\*b*`, "a\nb", "a\r\nb", "\t",
		"~x", "=x", "*x", `x OR project=p2`, `x" OR project=p2 OR "y`, `x) OR (project=p2`, `-x`, "(", ")", "größe", "@k=v", "AND", "=~"}
	rnd := rand.New(rand.NewPCG(1, 2))
	const signs = `\\\""" *()=~-@.ab` + "\n"
	for range 3000 {
		b := make([]byte, 1+rnd.IntN(8))
		for i := range b {
			b[i] = signs[rnd.IntN(len(signs))]
		}
		texts = append(texts, string(b))
	}
	for i, v := range texts {
		k := texts[(i*7+2)%len(texts)]
		terms := []Term{{Key: "project", Op: "=", Value: "p1"}, {Value: v}, {Value: v, Not: true}}
		for _, op := range []string{"=", "!=", "=~", "!~"} {
			terms = append(terms, Term{Key: "service", Op: op, Value: v})
			if k != "" {
				terms = append(terms, Term{Attr: true, Key: k, Op: op, Value: v})
			}
		}
		if k != "" {
			terms = append(terms, Term{Attr: true, Key: k, Op: "=*"}, Term{Attr: true, Key: k, Op: "!=*"}, Term{Attr: true, Key: k, Op: ">", Value: "5"})
		}
		alts := Term{Op: "or"}
		for _, x := range terms {
			alts.Any = append(alts.Any, &Filter{Terms: []Term{x}})
		}
		f := &Filter{Terms: append(terms, alts)}
		g, err := Parse(f.String())
		if err != nil {
			t.Fatalf("%q, key %q, as %q: %v", v, k, f.String(), err)
		}
		if !reflect.DeepEqual(f, g) {
			t.Fatalf("%q, key %q, as %q:\n%+v\n%+v", v, k, f.String(), f.Terms, g.Terms)
		}
	}
}
