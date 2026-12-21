package tmpl

import (
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The template routers (n/nginx, n/traefik, n/envoy) never see request
// bodies, so they declare no WAF (D217): staging a firewall on a service
// they serve is refused, naming n/caddy. A route that still carries one (a
// table from before a router swap) is refused with 503, never served
// without its firewall.
func TestNoWAFCapability(t *testing.T) {
	for _, name := range []string{"nginx", "traefik", "envoy"} {
		if (&Router{f: &Flavor{ID: "n/" + name, Router: name}}).Capabilities().GetWaf() {
			t.Fatalf("%s declares waf", name)
		}
	}
	w, _ := json.Marshal(gate.WAFConfig{Mode: gate.WAFBlock})
	b, _ := json.Marshal(gate.Config{Resource: "res_w", Keys: []gate.Key{gate.NewKey("k1")}, Core: "127.0.0.1:1", Checks: map[string]json.RawMessage{gate.WAFCheck: w}})
	ep := []*ingressv1.Endpoint{{Address: "10.0.0.9:80", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	s := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{{Id: "w", Hosts: []string{"waf.example.com"}, PathPrefix: "/", Endpoints: ep, GateJson: string(b)}}}
	d := &responder{flavor: "traefik"}
	d.set(s, build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }))
	if rec := decide(t, d, "traefik", "waf.example.com", "/", nil); rec.Code != 503 {
		t.Fatalf("a route with a firewall on a template router: %d %q", rec.Code, rec.Body.String())
	}
}
