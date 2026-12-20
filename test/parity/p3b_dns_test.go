package parity

import (
	"strings"
	"testing"
)

// P3b DNS providers (D201, D243 to D246) through the public API on the dev
// instance, whose dns/fake instance holds example.test: the zone is listed,
// a custom domain in it is planned before anything is written (the exact
// CNAME and the ownership marker), applying the environment makes Kild
// create the records, the zone lists them as Kild's, and removing the
// domain deletes them. Visibility and the certificate need public DNS and a
// real router: core/dns and n/caddy's tests run those against fakes.

type dnsRec struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Data    string `json:"data"`
	Managed bool   `json:"managed"`
	Host    string `json:"host"`
}

type dnsStatus struct {
	Mode    string   `json:"mode"`
	State   string   `json:"state"`
	Message string   `json:"message"`
	Records []dnsRec `json:"records"`
	Created bool     `json:"created"`
}

func TestDNSDomainReady(t *testing.T) {
	c := item(t, "dns.domain-ready")
	p := newProject(t, c)

	var zones struct {
		Zones []struct {
			Zone      string `json:"zone"`
			Component string `json:"component"`
		} `json:"zones"`
	}
	c.ok(t, "GET", "/v1/dns/zones?fresh=true", nil, &zones)
	held := false
	for _, z := range zones.Zones {
		held = held || (z.Zone == "example.test" && z.Component == "dns/fake")
	}
	if !held {
		t.Fatalf("the dev instance's dns/fake does not list example.test: %s", toJSON(zones))
	}

	gen := strings.ToLower("web-" + p.ID[len(p.ID)-6:] + ".kild.localhost")
	custom := strings.ToLower("shop-" + p.ID[len(p.ID)-6:] + ".example.test")
	label := strings.TrimSuffix(custom, ".example.test")

	// Planned before it is added: the exact records, nothing written yet.
	var plan dnsStatus
	c.ok(t, "POST", "/v1/domains/"+custom+"/dns/plan", map[string]any{"environmentId": p.Env, "target": gen}, &plan)
	if plan.Mode != "auto" || len(plan.Records) != 2 || plan.Records[0].Type != "CNAME" || plan.Records[1].Name != "_kild."+label || plan.Created {
		t.Fatalf("plan before adding: %s", toJSON(plan))
	}

	id := p.service(t, "web", map[string]any{"domains": []map[string]any{
		{"kind": "generated", "host": gen, "port": 8080},
		{"kind": "custom", "host": custom, "port": 8080},
	}}, nil)
	p.apply(t, false, "parity: add a custom domain")

	eventually(t, func() string { return "records created: " + toJSON(plan) }, func() bool {
		plan = dnsStatus{}
		_ = c.call("POST", "/v1/domains/"+custom+"/dns/plan", map[string]any{}, &plan)
		return plan.State == "created" && plan.Created
	})

	var recs struct {
		Records []dnsRec `json:"records"`
	}
	c.ok(t, "GET", "/v1/dns/records?domain="+custom, nil, &recs)
	mine := 0
	for _, r := range recs.Records {
		if r.Managed && r.Host == custom {
			mine++
		}
	}
	if mine != 2 {
		t.Fatalf("the zone lists %d of Kild's records for %s, want the CNAME and its marker: %s", mine, custom, toJSON(recs))
	}

	// Removing the domain deletes its records.
	p.update(t, id, map[string]any{"config": map[string]any{"domains": []map[string]any{{"kind": "generated", "host": gen, "port": 8080}}}})
	p.apply(t, false, "parity: remove the custom domain")
	eventually(t, func() string { return "records deleted: " + toJSON(recs) }, func() bool {
		recs.Records = nil
		_ = c.call("GET", "/v1/dns/records?domain=example.test", nil, &recs)
		for _, r := range recs.Records {
			if r.Name == label || r.Name == "_kild."+label {
				return false
			}
		}
		return true
	})
}
