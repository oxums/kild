package api_test

import (
	"net/url"
	"testing"

	"github.com/lu2000luk/kild/core/config"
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
	// Kild's own dashboard through a tunnel: nobody gets its visitors.
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "net.publish.kild.hosts", "cf=kild.example.com", ""); err != nil {
		t.Fatal(err)
	}
	owner.fails(409, "domain_taken", "POST", envA+"/changeset/changes", change(webA, []map[string]any{{"kind": "custom", "host": "Kild.example.com"}}))
	if c := check("kild.example.com", a.Environment.ID, webA); c.Available || c.Code != "taken" {
		t.Fatalf("the dashboard's name: %+v", c)
	}
	// Unchanged hosts are never re-checked: editing web's port keeps working.
	owner.ok("POST", envA+"/changeset/changes", change(webA, []map[string]any{{"kind": "custom", "host": "shop.example.com", "targetPort": 9000}}), nil)
}

// TestDomainInOtherLetters: DNS reads capitals, full-width letters, another dot and one at the end as the plain name.
// So a whole document (kild apply, a project file) gets a name in no other spelling than the plain one either.
func TestDomainInOtherLetters(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	put := func(env string, hosts ...string) (path string, body map[string]any, etag string) {
		t.Helper()
		var doc struct{ Document map[string]any }
		res := owner.do("GET", "/v1/environments/"+env+"/document", nil, &doc)
		var domains []map[string]any
		for _, host := range hosts {
			domains = append(domains, map[string]any{"kind": "custom", "host": host})
		}
		for _, r := range doc.Document["resources"].(map[string]any) {
			r.(map[string]any)["spec"].(map[string]any)["config"] = map[string]any{"domains": domains}
		}
		return "/v1/environments/" + env + "/document", map[string]any{"document": doc.Document}, "If-Match: " + res.Header.Get("ETag")
	}
	var envs []string
	for _, name := range []string{"pa", "pb"} {
		env := owner.project(name).Environment.ID
		owner.stageService(env, "web")
		owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
		envs = append(envs, env)
	}
	path, body, etag := put(envs[0], "shop.example.com", "b\u00fccher.example.com")
	owner.ok("PUT", path, body, nil, etag)
	for _, host := range []string{"shop.example.com", "Shop.Example.com.", "\uff53hop.example.com", "shop\u3002example.com", "xn--bcher-kva.example.com", "B\u00dcCHER.example.com"} {
		path, body, etag = put(envs[1], host)
		owner.fails(409, "domain_taken", "PUT", path, body, etag)
	}
	path, body, etag = put(envs[1], "\uff53hop2.example.com")
	owner.ok("PUT", path, body, nil, etag)
}
