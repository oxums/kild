package parity

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// P4x TCP over HTTPS (D324 to D330) through the public API on the dev
// instance: a service's public TCP port gets an address at once, which
// describes itself to kild-tcp, refuses a client that is no WebSocket, asks
// for a sign-in once the service has a policy, and is switched off and
// revoked, which asks first. The bytes themselves, the sign-in and the router
// form run against fakes in core/tcphttp, plugins/ingress/caddy and
// tools/kild-tcp.
func TestTcphttpAddress(t *testing.T) {
	c := item(t, "tcphttp.address")
	p := newProject(t, c)
	_, hi := opsPorts()
	for k, v := range map[string]int{"ui.forms.domains.tcp_port_min": hi - 8, "ui.forms.domains.tcp_port_max": hi - 4} {
		c.ok(t, "PUT", "/v1/config/project/"+k+"?id="+p.ID, map[string]any{"value": v}, nil)
	}
	db := p.service(t, "db", map[string]any{"domains": []any{map[string]any{"kind": "tcp", "port": 5432}}}, nil)
	p.deployOne(t, db)
	list, _ := p.view(t).res(t, db).Config["domains"].([]any)
	if len(list) != 1 {
		t.Fatalf("domains: %s", toJSON(list))
	}
	port, _ := list[0].(map[string]any)["publicPort"].(float64)

	type address struct {
		ID, URL, Form, Why, Command string
		Port                        int
		SignIn, Disabled            bool
	}
	var a address
	c.fails(t, 422, "no_such_port", "POST", "/v1/resources/"+db+"/tcp-addresses", map[string]any{"publicPort": 1})
	c.ok(t, "POST", "/v1/resources/"+db+"/tcp-addresses", map[string]any{"publicPort": int(port), "form": "path", "note": "parity"}, &a)
	at, err := url.Parse(a.URL)
	if err != nil || a.Form != "path" || at.Path != "/tcp/"+a.ID || a.Port != 5432 || a.SignIn || a.Why == "" || a.Command != "kild-tcp "+a.URL {
		t.Fatalf("made: %s", toJSON(a))
	}

	get := func(accept string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, c.base+at.Path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", accept)
		res, err := http.DefaultClient.Do(req) //nolint:gosec // the dev instance
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("GET %s accepting %s: %d, want %d", at.Path, accept, res.StatusCode, want)
		}
	}
	get("application/json", 200)
	get("*/*", 426)

	p.update(t, db, map[string]any{"config": map[string]any{"access": map[string]any{"protected": true, "methods": map[string]any{"tokens": true}}}})
	p.apply(t, true, "parity: protect db")
	var all []address
	c.ok(t, "GET", p.envPath()+"/tcp-addresses?resource="+db, nil, &all)
	if len(all) != 1 || all[0].ID != a.ID || !all[0].SignIn {
		t.Fatalf("listed, with the policy: %s", toJSON(all))
	}

	c.ok(t, "PATCH", "/v1/tcp-addresses/"+a.ID, map[string]any{"disabled": true}, &a)
	if !a.Disabled {
		t.Errorf("switched off: %s", toJSON(a))
	}
	get("application/json", 410)
	pr := c.fails(t, 428, "", "DELETE", "/v1/tcp-addresses/"+a.ID, nil)
	if !strings.Contains(pr.Detail, "confirm=true") {
		t.Errorf("the refusal names the way: %s", pr.Detail)
	}
	c.ok(t, "DELETE", "/v1/tcp-addresses/"+a.ID+"?confirm=true", nil, nil)
	get("application/json", 404)
}
