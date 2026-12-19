package api_test

import (
	"net/url"
	"testing"
)

// TestDomainHostsUnique (D153): a web host goes to one service in the
// instance. Staging refuses a host another resource of the draft or another
// environment's head has; applying refuses one another environment applied
// first (two drafts staged it); the availability check says the same before
// staging, and a resource's own host isn't taken for it.
func TestDomainHostsUnique(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a, b := owner.project("pa"), owner.project("pb")
	envA, envB := "/v1/environments/"+a.Environment.ID, "/v1/environments/"+b.Environment.ID
	webA, _ := owner.stageService(a.Environment.ID, "web")
	apiA, _ := owner.stageService(a.Environment.ID, "api")
	webB, _ := owner.stageService(b.Environment.ID, "web")
	change := func(id string, domains []map[string]any) map[string]any {
		return map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"domains": domains}}}
	}
	shop := []map[string]any{{"kind": "custom", "host": "Shop.Example.com."}}
	type avail struct {
		Available bool   `json:"available"`
		Code      string `json:"code"`
	}
	check := func(host, env, res string) avail {
		var out avail
		owner.ok("GET", "/v1/domains/available?"+url.Values{"host": {host}, "environmentId": {env}, "resourceId": {res}}.Encode(), nil, &out)
		return out
	}

	owner.fails(422, "invalid_domain", "POST", envA+"/changeset/changes", change(webA, []map[string]any{{"kind": "custom", "host": "bad_name.example.com"}}))
	if c := check("bad_name.example.com", a.Environment.ID, webA); c.Available || c.Code != "invalid" {
		t.Fatalf("invalid name: %+v", c)
	}

	// In one draft: web takes it, so api can't, and web's own host is free for web.
	owner.ok("POST", envA+"/changeset/changes", change(webA, shop), nil)
	owner.fails(409, "domain_taken", "POST", envA+"/changeset/changes", change(apiA, []map[string]any{{"kind": "custom", "host": "shop.example.com"}}))
	if c := check("shop.example.com", a.Environment.ID, apiA); c.Available || c.Code != "taken" {
		t.Fatalf("taken in the draft: %+v", c)
	}
	if c := check("SHOP.example.com.", a.Environment.ID, webA); !c.Available {
		t.Fatalf("a resource's own host: %+v", c)
	}

	// Two drafts in two environments: both stage, the first applied keeps it.
	owner.ok("POST", envB+"/changeset/changes", change(webB, shop), nil)
	owner.ok("POST", envA+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.fails(409, "domain_taken", "POST", envB+"/changeset/apply", map[string]any{"deploy": false})
	if c := check("shop.example.com", b.Environment.ID, webB); c.Available {
		t.Fatalf("taken by another environment's head: %+v", c)
	}
	// Unchanged hosts are never re-checked: editing web's port keeps working.
	owner.ok("POST", envA+"/changeset/changes", change(webA, []map[string]any{{"kind": "custom", "host": "shop.example.com", "targetPort": 9000}}), nil)
}
