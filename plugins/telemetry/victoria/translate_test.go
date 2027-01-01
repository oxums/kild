package victoria

import (
	"testing"

	"github.com/lu2000luk/kild/core/telemetry/query"
)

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
