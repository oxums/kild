package telemetry

import (
	"strings"
	"testing"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// A request the firewall matched (D217): gate=waf and its rule ids in the
// attributes, and the ids at the end of the line, where the HTTP log's
// context menu ("Add exclusion…") reads them.
func TestAccessLineWAF(t *testing.T) {
	l := accessLine(&ingressv1.AccessLogEntry{Method: "GET", Host: "a.example.com", Path: "/search?q=x", Status: 403, Gate: "waf", RuleId: "waf:942100,942190"}, "caddy")
	if l.Attrs["gate"] != "waf" || l.Attrs["rule_id"] != "waf:942100,942190" || !strings.HasSuffix(l.Text, " waf:942100,942190") {
		t.Fatalf("%+v", l)
	}
	l = accessLine(&ingressv1.AccessLogEntry{Method: "GET", Host: "a.example.com", Path: "/", Status: 429, Gate: "rate_limited", RuleId: "rl"}, "caddy")
	if l.Attrs["gate"] != "rate_limited" || strings.Contains(l.Text, "rl") {
		t.Fatalf("other gate answers keep the line as it was: %+v", l)
	}
}
