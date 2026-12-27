package query

import (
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
	f, _ := Parse(`cpu service=api-* replica!=2`)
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
