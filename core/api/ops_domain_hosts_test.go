package api_test

import (
	"net/url"
	"strings"
	"testing"
	"time"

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

// TestNobodyGetsTheDashboardsName: what answers at the name of server.public_url is sent
// the session cookie of everybody who signs in there. So nothing newly gets that name, however
// it asks and however it writes it. Who has it already keeps it.
func TestNobodyGetsTheDashboardsName(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	proj := owner.project("shop")
	env := "/v1/environments/" + proj.Environment.ID
	web, _ := owner.stageService(proj.Environment.ID, "web")
	first, _ := owner.stageService(proj.Environment.ID, "first")
	custom := func(host string) map[string]any { return map[string]any{"kind": "custom", "host": host} }
	apply := func() {
		t.Helper()
		owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	}
	type answer struct {
		Available bool
		Message   string
	}
	free := func(host string) (out answer) {
		t.Helper()
		owner.ok("GET", "/v1/domains/available?"+url.Values{"host": {host}, "environmentId": {proj.Environment.ID}, "resourceId": {web}}.Encode(), nil, &out)
		return out
	}
	refused := func(what string, p problem, want ...string) {
		t.Helper()
		for _, w := range append(want, "Kild's own dashboard", "server.public_url") {
			if !strings.Contains(p.Detail, w) {
				t.Errorf("%s: %q does not say %q", what, p.Detail, w)
			}
		}
	}
	const own, over = "kild.example.com", "*.example.com"

	// Without a name of the dashboard's every name is free, as before.
	for _, at := range []string{"", "http://localhost:3000", "http://203.0.113.5:3000", "http://[2001:db8::1]:3000"} {
		h.set("server.public_url", at)
		for _, host := range []string{own, over, "203.0.113.5"} {
			if got := free(host); !got.Available {
				t.Errorf("server.public_url %q: %s is not free: %s", at, host, got.Message)
			}
		}
	}

	// Who had it first keeps it, and can still be changed.
	owner.ok("POST", env+"/changeset/changes", portChange(first, custom("old.example.org"), custom("*.example.org")), nil)
	apply()
	h.set("server.public_url", "https://old.example.org")
	owner.ok("POST", env+"/changeset/changes", portChange(first, custom("old.example.org"), custom("*.example.org"), custom("new.example.net")), nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	had := owner.waitStatus(proj.Environment.ID, first, func(s statusOut) bool { return s.State == "active" }).DeploymentID

	// But it cannot hand it on to another one, and once it gave it away no older version brings it back.
	put := func(what string, of map[string][]any, want ...string) {
		t.Helper()
		var doc struct{ Document map[string]any }
		res := owner.do("GET", env+"/document", nil, &doc)
		for id, domains := range of {
			doc.Document["resources"].(map[string]any)[id].(map[string]any)["spec"].(map[string]any)["config"] = map[string]any{"domains": domains}
		}
		refused(what, owner.fails(409, "domain_taken", "PUT", env+"/document", map[string]any{"document": doc.Document}, "If-Match: "+res.Header.Get("ETag")), want...)
	}
	put("a name that moves", map[string][]any{first: {custom("new.example.net")}, web: {custom("old.example.org")}}, "“web”")
	owner.ok("POST", env+"/changeset/changes", portChange(first, custom("new.example.net")), nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(proj.Environment.ID, first, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != had })
	refused("a rollback", owner.fails(409, "domain_taken", "POST", "/v1/deployments/"+had+"/rollback", nil), "“first”", "in the version you want back")
	h.set("server.public_url", "https://panel.example.net")
	owner.ok("POST", "/v1/deployments/"+had+"/rollback", nil, nil)

	// A star is one level to most routers and all of them to some.
	h.set("server.public_url", "https://kild.apps.example.com")
	for host, want := range map[string]bool{"*.apps.example.com": false, over: false, "*.kild.apps.example.com": true, "*.db.example.com": true, "apps.example.com": true} {
		if got := free(host); got.Available != want {
			t.Errorf("%s with the dashboard at kild.apps.example.com: %+v", host, got)
		}
	}
	// Where Kild has a route of its own for the name, a star does not get its visitors.
	h.set("server.public_url", "https://"+own)
	h.set("net.publish.kild.hosts", "cf="+own)
	if got := free(own); got.Available || !strings.Contains(got.Message, "Kild's own dashboard") {
		t.Errorf("the name of a route of Kild's own: %+v", got)
	}
	if got := free(over); !got.Available {
		t.Errorf("a star beside a route of Kild's own: %+v", got)
	}
	h.set("net.publish.kild.hosts", "")

	h.set("server.public_url", "https://KILD.example.com:8443/")
	for _, host := range []string{own, "Kild.Example.com.", over} {
		refused(host, owner.fails(409, "domain_taken", "POST", env+"/changeset/changes", portChange(web, custom(host))), own)
		if got := free(host); got.Available || !strings.Contains(got.Message, "Kild's own dashboard") {
			t.Errorf("%s: %+v", host, got)
		}
	}
	for _, host := range []string{"example.com", "a.kild.example.com", "*.kild.example.com", "*.apps.example.com", "kild.example.org"} {
		if got := free(host); !got.Available {
			t.Errorf("%s is somebody else's: %s", host, got.Message)
		}
	}

	// A whole document and a project file do not ask when a change is staged.
	for _, host := range []string{own, "\uff4bild\u3002example.com", over} {
		put("a document with "+host, map[string][]any{web: {custom(host)}}, "“web”")
	}
	file := map[string]any{"content": "version: 1\nenvironments:\n  staging: { resources: { site: { kind: service, spec: { source: { image: nginx }, config: { domains: [{ kind: custom, host: Kild.example.com }] } } } } }\n"}
	var plan struct {
		Hash     string
		Warnings []string
	}
	owner.ok("POST", "/v1/projects/"+proj.Project.ID+"/iac/plan", file, &plan)
	if !strings.Contains(strings.Join(plan.Warnings, " "), "Kild's own dashboard") {
		t.Errorf("the plan of a project file says nothing: %q", plan.Warnings)
	}
	file["hash"], file["createEnvironments"] = plan.Hash, true
	refused("a project file", owner.fails(409, "domain_taken", "POST", "/v1/projects/"+proj.Project.ID+"/iac/apply", file), "“site”")

	// It waits in a draft from before the dashboard moved there.
	h.set("server.public_url", "")
	owner.ok("POST", env+"/changeset/changes", portChange(web, custom(own)), nil)
	h.set("server.public_url", "https://"+own)
	refused("a draft", owner.fails(409, "domain_taken", "POST", env+"/changeset/apply", map[string]any{"deploy": false}), "“web”")

	// Names that Kild makes up are others.
	h.set("ui.forms.domains.base", "example.com")
	h.set("ui.forms.domains.suffix_length", 0)
	applied := func(id string) (host string) {
		t.Helper()
		apply()
		var head struct{ Document map[string]any }
		owner.ok("GET", env+"/document", nil, &head)
		cfg := head.Document["resources"].(map[string]any)[id].(map[string]any)["spec"].(map[string]any)["config"].(map[string]any)
		host, _ = cfg["domains"].([]any)[0].(map[string]any)["host"].(string)
		return host
	}
	generated := func(name string) string {
		t.Helper()
		id, _ := owner.stageService(proj.Environment.ID, name)
		owner.ok("POST", env+"/changeset/changes", portChange(id, map[string]any{"kind": "generated"}), nil)
		return applied(id)
	}
	owner.ok("POST", env+"/changeset/changes", portChange(web, custom("web.example.net")), nil)
	if got := generated("kild"); got != "kild-2.example.com" {
		t.Errorf("a generated name: %q", got)
	}
	h.set("server.public_url", "https://panel.example.com")
	var staged stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"source": "services:\n  panel:\n    image: acme/panel\n    x-kild: { domains: [{ port: 8080 }] }\n"}, &staged)
	if got := applied(staged.IDs["panel"]); got != "panel-2.example.com" {
		t.Errorf("a template's name: %q", got)
	}
	generated("box")
	h.set("server.public_url", "https://box-qa.example.com")
	var copied dupResult
	owner.ok("POST", env+"/duplicate", map[string]any{"name": "qa", "mode": "apply"}, &copied)
	var names []string
	for _, n := range copied.Notes {
		if n.Kind == "domain_renamed" {
			names = append(names, n.Key)
		}
	}
	if got := strings.Join(names, " "); !strings.Contains(got, "box-qa-2.example.com") || strings.Contains(got, "box-qa.example.com") {
		t.Errorf("the names of a copy: %s", got)
	}

	// A sandbox's port, by a domain of its own and by a setting that a project may change.
	h.set("server.public_url", "https://"+own)
	var sb struct{ ID, State string }
	owner.ok("POST", env+"/sandboxes?wait=true", map[string]any{"name": "box"}, &sb)
	expose := func(domain string) map[string]any { return map[string]any{"port": 3000, "domain": domain} }
	for _, host := range []string{own, "Kild.Example.com."} {
		if p := owner.fails(409, "domain_taken", "POST", "/v1/sandboxes/"+sb.ID+"/ports", expose(host)); !strings.Contains(p.Detail, "Kild's dashboard") {
			t.Errorf("a sandbox's domain %s: %s", host, p.Detail)
		}
	}
	owner.fails(409, "domain_taken", "POST", "/v1/sandboxes/"+sb.ID+"/ports", expose("New.example.net")) // first's
	h.set("sandbox.ports.host_pattern", "kild")
	if p := owner.fails(409, "invalid_pattern", "POST", "/v1/sandboxes/"+sb.ID+"/ports", expose("")); !strings.Contains(p.Detail, "Kild's dashboard") {
		t.Errorf("a sandbox's generated name: %s", p.Detail)
	}
	h.set("sandbox.ports.host_pattern", "{port}-{sandbox}")
	owner.ok("POST", "/v1/sandboxes/"+sb.ID+"/ports", expose("own.example.net"), nil)

	// Share links and TCP addresses ask the same question of every name they make up.
	for host, want := range map[string]bool{own: true, "KILD.example.com.": true, "new.example.net": true, "own.example.net": true, "nobody.example.com": false} {
		if got, err := h.api.HostTaken(t.Context(), host); err != nil || got != want {
			t.Errorf("%s taken: %v %v, want %v", host, got, err, want)
		}
	}
}

// TestNameOfAnOlderVersion: what a rollback brings back is taken for as long as that version runs, though no settings
// say so. And an older version comes back with a name only while nobody else has it, also when its service was deleted.
func TestNameOfAnOlderVersion(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	a, b := owner.project("pa").Environment.ID, owner.project("pb").Environment.ID
	const name = "shop.example.com"
	stage := func(env, id string, hosts ...string) (path string, change map[string]any) {
		var domains []map[string]any
		for _, host := range hosts {
			domains = append(domains, map[string]any{"kind": "custom", "host": host})
		}
		return "/v1/environments/" + env + "/changeset/changes", portChange(id, domains...)
	}
	apply := func(env string) (path string, body map[string]any) {
		return "/v1/environments/" + env + "/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}
	}
	last := ""
	deployed := func(env, id string) string {
		t.Helper()
		was := last
		last = owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != was }).DeploymentID
		return last
	}
	put := func(env, id string, hosts ...string) string {
		t.Helper()
		path, change := stage(env, id, hosts...)
		owner.ok("POST", path, change, nil)
		path, change = apply(env)
		owner.ok("POST", path, change, nil)
		return deployed(env, id)
	}
	web, _ := owner.stageService(a, "web")
	other, _ := owner.stageService(b, "other")
	old := put(a, web, name)
	put(a, web, "www.example.com")
	owner.ok("POST", "/v1/deployments/"+old+"/rollback", nil, nil)
	deployed(a, web)

	path, change := stage(b, other, name)
	says(t, "another project", owner.fails(409, "domain_taken", "POST", path, change).Detail, "a service in another project", "an older version of it runs")
	second, _ := owner.stageService(a, "second")
	path, change = stage(a, second, name)
	owner.ok("POST", path, change, nil)
	path, body := apply(a)
	says(t, "another service beside it", owner.fails(409, "domain_taken", "POST", path, body).Detail, "“second”", "“web” in this environment", "deploying it again")
	path, change = stage(a, second)
	owner.ok("POST", path, change, nil)
	put(a, web, name) // the service itself can have it back

	// It moves within one apply: the older version that has it goes with it.
	owner.ok("POST", "/v1/deployments/"+old+"/rollback", nil, nil)
	deployed(a, web)
	path, change = stage(a, second, name)
	owner.fails(409, "domain_taken", "POST", path, change) // it is web's in the settings
	path, change = stage(a, web)
	owner.ok("POST", path, change, nil)
	put(a, second, name)
	says(t, "a rollback beside it", owner.fails(409, "domain_taken", "POST", "/v1/deployments/"+old+"/rollback", nil).Detail, "“web” and “second”", "in the version you want back")

	for _, id := range []string{web, second} {
		owner.ok("POST", "/v1/environments/"+a+"/changeset/changes", map[string]any{"op": "delete", "resourceId": id}, nil)
	}
	path, body = apply(a)
	owner.ok("POST", path, body, nil)
	var free struct{ Available bool }
	for end := time.Now().Add(15 * time.Second); !free.Available; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the name of a deleted service stays taken")
		}
		owner.ok("GET", "/v1/domains/available?host="+name+"&environmentId="+b+"&resourceId="+other, nil, &free)
	}
	last = ""
	put(b, other, name)
	says(t, "a deleted service", owner.fails(409, "domain_taken", "POST", "/v1/deployments/"+old+"/rollback", nil).Detail, "“web”", "a service in another project", "in the version you want back")
}
