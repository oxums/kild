package fake

import (
	"testing"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestFilter(t *testing.T) {
	r := &telemetryv1.LogRecord{Level: "error", Body: "Connection refused by db", Labels: map[string]string{"service": "api"}, Attributes: map[string]string{"user_id": "42"}}
	for q, want := range map[string]bool{
		``: true, `service=api`: true, `service=web`: false, `service!=web`: true, `@user_id=42`: true, `@user_id!=42`: false,
		`level>=warn`: true, `level>=fatal`: false, `level=error`: true, `"connection refused"`: true, `refused db`: true,
		`timeout`: false, `service="api" "by db"`: true,
	} {
		f, err := parseFilter(q)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if got := f.MatchLog(r); got != want {
			t.Errorf("%q matched %v, want %v", q, got, want)
		}
	}
	for q, off := range map[string]int{`service=api "open`: 12, `=x`: 0, `a=1 @user`: 4, `service>=x`: 0, `level>=loud`: 7, `a="b`: 2} {
		_, err := parseFilter(q)
		se, ok := err.(*syntaxError)
		if !ok || se.Offset != off {
			t.Errorf("%q: got %v, want a syntax error at %d", q, err, off)
		}
	}
}
