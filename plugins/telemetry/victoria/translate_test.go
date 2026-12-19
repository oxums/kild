package victoria

import (
	"testing"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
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

func TestLogsQLGrammar(t *testing.T) {
	for q, want := range map[string]string{
		`@path=/api/*`:                    `"attr.path":~"^/api/.*$"`,
		`@host=~*.EX.com`:                 `"attr.host":~"(?i)^.*\\.EX\\.com$"`,
		`@status>=500`:                    `"attr.status":>=500`,
		`@code=*`:                         `"attr.code":*`,
		`@code!=*`:                        `"attr.code":""`,
		`-@path=/health`:                  `!"attr.path":="/health"`,
		`-@path!=/health`:                 `"attr.path":="/health"`,
		`@method=GET OR @method=HEAD`:     `(("attr.method":="GET") or ("attr.method":="HEAD"))`,
		`(@status>=500 @status<600)`:      `("attr.status":>=500 "attr.status":<600)`,
		`-(@status>=200 @status<300) x=1`: `!("attr.status":>=200 "attr.status":<300) "x":="1"`,
		`level>=warn`:                     `"level":in("error","fatal","warn","warning")`,
		`level=ERROR`:                     `"level":~"(?i)^ERROR$"`,
	} {
		f, err := query.Parse(q)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if got := logsQL(f); got != want {
			t.Errorf("%q: got %s want %s", q, got, want)
		}
	}
}

func TestMetricsQLWildcards(t *testing.T) {
	for q, want := range map[string]string{
		`cpu service=api-*`:                    `cpu{service=~"api-.*"}`,
		`cpu service=~API`:                     `cpu{service=~"(?i)API"}`,
		`cpu service!=api-*`:                   `cpu{service!~"api-.*"}`,
		`cpu replica=*`:                        `cpu{replica!=""}`,
		`cpu replica!=*`:                       `cpu{replica=""}`,
		`cpu -service=api`:                     `cpu{service!="api"}`,
		`kild_http_requests status_class!=2xx`: `kild_http_requests{status_class!="2xx"}`,
	} {
		f, err := query.Parse(q)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if got, err := metricsQL(f); err != nil || got != want {
			t.Errorf("%q: got %s %v want %s", q, got, err, want)
		}
	}
	for _, q := range []string{`cpu (service=a OR service=b)`, `cpu replica>1`} {
		f, _ := query.Parse(q)
		if _, err := metricsQL(f); err == nil {
			t.Errorf("%q should be refused", q)
		}
	}
}

func TestStatsPipe(t *testing.T) {
	m := &telemetryv1.LogStatsRequest{StepMs: 60_000, By: []string{"service", "@method"}, Rollups: []*telemetryv1.Rollup{
		{Function: "count", Alias: "n"}, {Function: "quantile", Field: "@duration_ms", Quantile: 0.95}, {Function: "histogram", Field: "@duration_ms"},
		{Function: "count_distinct", Field: "@remote_addr"}, {Function: "first", Field: "@status"}}}
	got, err := statsPipe(m, 90_000)
	want := ` | stats by (_time:60000ms offset 30000ms, "service", "attr.method") count() as "r0", quantile(0.95, "attr.duration_ms") as "r1", histogram("attr.duration_ms") as "r2", count_uniq("attr.remote_addr") as "r3", row_min(_time, "attr.status") as "r4"`
	if err != nil || got != want {
		t.Errorf("got  %s\nwant %s (%v)", got, want, err)
	}
	for _, bad := range []*telemetryv1.Rollup{{Function: "median", Field: "x"}, {Function: "sum"}, {Function: "quantile", Field: "x", Quantile: 2}} {
		if _, err := statsPipe(&telemetryv1.LogStatsRequest{Rollups: []*telemetryv1.Rollup{bad}}, 0); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if _, err := statsPipe(&telemetryv1.LogStatsRequest{}, 0); err == nil {
		t.Error("no rollups accepted")
	}
}

func TestMetricsExpr(t *testing.T) {
	for _, c := range []struct {
		m    *telemetryv1.QueryMetricsRequest
		want string
	}{
		{&telemetryv1.QueryMetricsRequest{}, `cpu{}`},
		{&telemetryv1.QueryMetricsRequest{OverTime: "max", WindowMs: 300_000}, `max_over_time(cpu{}[300000ms])`},
		{&telemetryv1.QueryMetricsRequest{OverTime: "increase"}, `increase(cpu{}[60000ms])`},
		{&telemetryv1.QueryMetricsRequest{OverTime: "sum", Aggregate: "sum", By: []string{"service", "status_class"}}, `sum by (service, status_class) (sum_over_time(cpu{}[60000ms]))`},
	} {
		got, err := metricsExpr(`cpu{}`, c.m, 60_000)
		if err != nil || got != c.want {
			t.Errorf("%+v: got %s %v want %s", c.m, got, err, c.want)
		}
	}
	if _, err := metricsExpr(`cpu{}`, &telemetryv1.QueryMetricsRequest{OverTime: "median"}, 1); err == nil {
		t.Error("median accepted")
	}
}
