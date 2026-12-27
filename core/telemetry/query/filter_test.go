package query

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestFilterGrammar(t *testing.T) {
	r := &telemetryv1.LogRecord{Level: "error", Body: "GET /api/users 503 in 1200ms", Labels: map[string]string{"service": "api", "stream": "http"},
		Attributes: map[string]string{"status": "503", "path": "/api/users", "duration_ms": "1200", "method": "GET", "host": "Shop.Example.com"}}
	for q, want := range map[string]bool{
		`@status>=500`:                  true,
		`@status>500 @status<600`:       true,
		`@status<=499`:                  false,
		`@path=/api/*`:                  true,
		`@path=/web/*`:                  false,
		`@path=*users`:                  true,
		`@path=*/us*s`:                  true,
		`@path!=/api/*`:                 false,
		`@host=~*.example.com`:          true,
		`@host=*.example.com`:           false, // = is case-sensitive
		`@host!~shop.*`:                 false,
		`@method=*`:                     true,
		`@trace_id=*`:                   false,
		`@trace_id!=*`:                  true,
		`(service=web OR service=api)`:  true,
		`(service=web OR service=db)`:   false,
		`service=web OR service=api`:    true,
		`-service=web`:                  true,
		`-(service=web OR service=api)`: false,
		`-"503"`:                        false,
		`level>warn`:                    true,
		`level<error`:                   false,
		`level=ERROR`:                   true,
		`(@status>=500 @method=GET) OR level=info`: true,
		`level=info OR (@status>=500 @method=GET)`: true,
		`@duration_ms>1000 AND @duration_ms<2000`:  true,
		`a->b`:            false, // a word, not a comparison
		`@path="/api/\*"`: false,
	} {
		f, err := Parse(q)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if got := f.MatchLog(r); got != want {
			t.Errorf("%q matched %v, want %v", q, got, want)
		}
		// Rendering round-trips.
		g, err := Parse(f.String())
		if err != nil {
			t.Fatalf("%q rendered as %q: %v", q, f.String(), err)
		}
		if g.MatchLog(r) != want {
			t.Errorf("%q rendered as %q matches differently", q, f.String())
		}
	}
}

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

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		p, s string
		fold bool
		want bool
	}{
		{"a*c", "abc", false, true}, {"a*c", "ac", false, true}, {"a*c", "acb", false, false},
		{"*", "", false, true}, {`a\*`, "a*", false, true}, {`a\*`, "ab", false, false},
		{"A*", "abc", true, true}, {"*b*b*", "abab", false, true}, {"ab*ba", "aba", false, false},
	} {
		if got := Glob(c.p, c.s, c.fold); got != c.want {
			t.Errorf("Glob(%q, %q) = %v", c.p, c.s, got)
		}
	}
}

func TestMatchLabelsAndLabelValue(t *testing.T) {
	if f, _ := Parse(`"queueDepth" service=api`); f.Terms[0].Value != "queueDepth" { // an app's own metric, as it was sent
		t.Error("case of a metric's name:", f.Terms)
	}
	f, _ := Parse(`CPU service=api-* replica!=2`)
	name, terms := f.Metric()
	if name != "cpu" || len(terms) != 2 {
		t.Fatal(name, terms)
	}
	if !MatchLabels(terms, map[string]string{"service": "api-1", "replica": "1"}) || MatchLabels(terms, map[string]string{"service": "web", "replica": "1"}) {
		t.Error("MatchLabels")
	}
	if LabelValue(terms, "service") != "" { // a wildcard is not one value
		t.Error("LabelValue")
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

// Filters saved before \" was a quote mean what they meant.
func TestOldQuotesStay(t *testing.T) {
	for q, want := range map[string][]string{
		`"C:\"`:                  {`C:\`},
		`"C:\" "D:\"`:            {`C:\`, `D:\`},
		`"C:\" Timeout`:          {`C:\`, `timeout`},
		`@path="C:\" "D: \" x`:   {`C:\`, `D: \`, `x`},
		`"a\b" "\*"`:             {`a\b`, `\*`},
		`"say \"hi\" now"`:       {`say "hi" now`},
		`"{\"status\":500}"`:     {`{"status":500}`},
		`@msg="a \"b\"" timeout`: {`a "b"`, `timeout`},
		`@"content type"=json x`: {`json`, `x`},
	} {
		f, err := Parse(q)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		var got []string
		for _, x := range f.Terms {
			got = append(got, x.Value)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", q, got, want)
		}
	}
	if _, err := Parse(`service=api "half open`); err == nil {
		t.Error("a quote that is not closed")
	}
}
