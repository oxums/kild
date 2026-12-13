package victoria

import (
	"testing"

	"github.com/lu2000luk/kild/core/telemetry/query"
)

func TestLogsQL(t *testing.T) {
	for q, want := range map[string]string{
		``:                         `*`,
		`service=api`:              `"service":="api"`,
		`service!=api @user_id=42`: `!"service":="api" "attr.user_id":="42"`,
		`level>=error`:             `"level":in("error","fatal")`,
		`"a.b (c)"`:                `_msg:~"(?i)a\\.b \\(c\\)"`,
		`deployment="d 1"`:         `"deployment":="d 1"`,
	} {
		f, err := query.Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := logsQL(f); got != want {
			t.Errorf("%q: got %s want %s", q, got, want)
		}
	}
}

func TestMetricsQL(t *testing.T) {
	f, _ := query.Parse(`net.rx service=api replica!=1`)
	if got, err := metricsQL(f); err != nil || got != `net_rx{service="api",replica!="1"}` {
		t.Fatalf("%s %v", got, err)
	}
	for _, q := range []string{`service=api`, `cpu extra`, `cpu @x=1`, `cpu level>=warn`} {
		f, _ := query.Parse(q)
		if _, err := metricsQL(f); err == nil {
			t.Errorf("%q should be refused", q)
		}
	}
}
