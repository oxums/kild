package api_test

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

// The firewall's API (D217): every route answers, config.waf is checked
// when staged (an unknown rule id names the fix), and "add an exclusion"
// stages the change in the caller's draft, merged per path.
func TestWAFAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	env := p.Environment.ID

	var rules struct {
		Version string `json:"version"`
		Rules   []struct {
			ID   int    `json:"id"`
			Docs string `json:"docs"`
		} `json:"rules"`
	}
	owner.ok("GET", "/v1/waf/rules", nil, &rules)
	if !strings.HasPrefix(rules.Version, "v4.") || len(rules.Rules) < 200 || rules.Rules[0].Docs == "" {
		t.Fatalf("rules: %s %d", rules.Version, len(rules.Rules))
	}

	owner.fails(404, "", "GET", "/v1/waf/rules/949110/docs", nil)
	// The docs link redirects (here back to this server, so no test leaves it).
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "waf.rule_docs_url", h.srv.URL+"/v1/waf/rules?id={id}&file={file}", ""); err != nil {
		t.Fatal(err)
	}
	if res := owner.do("GET", "/v1/waf/rules/942100/docs", nil, nil); res.StatusCode != 200 || res.Request.URL.Query().Get("id") != "942100" || !strings.HasPrefix(res.Request.URL.Query().Get("file"), "REQUEST-942") {
		t.Fatalf("docs redirect: %d %v", res.StatusCode, res.Request.URL)
	}

	bad := owner.fails(422, "", "POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "web", "kind": "service", "source": map[string]string{"image": "nginx:1"},
		"config": map[string]any{"waf": map[string]any{"enabled": true, "exclusions": []any{map[string]any{"rules": []int{942999}, "path": "/search"}}}}}})
	if !strings.Contains(bad.Detail, "942999") || !strings.Contains(bad.Detail, "kild waf rules") {
		t.Fatalf("unknown rule id: %q", bad.Detail)
	}

	id, _ := owner.stageService(env, "Web app")
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"message": "service", "deploy": false}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"waf": map[string]any{"enabled": true, "mode": "block", "paranoia": 2}}}}, nil)
	type view struct {
		Policy struct {
			Enabled    *bool  `json:"enabled"`
			Mode       string `json:"mode"`
			Exclusions []struct {
				Rules []int  `json:"rules"`
				Path  string `json:"path"`
			} `json:"exclusions"`
		} `json:"policy"`
		Own       bool `json:"own"`
		On        bool `json:"on"`
		Effective struct {
			Mode      string `json:"mode"`
			Paranoia  int    `json:"paranoia"`
			Threshold int    `json:"threshold"`
		} `json:"effective"`
		Inherited struct {
			Mode string `json:"mode"`
		} `json:"inherited"`
		Version string `json:"version"`
		CanEdit bool   `json:"canEdit"`
	}
	var v view
	owner.ok("GET", "/v1/resources/"+id+"/waf", nil, &v)
	if !v.Own || !v.On || v.Effective.Mode != "block" || v.Effective.Paranoia != 2 || v.Effective.Threshold != 5 || v.Inherited.Mode != "detect" || !v.CanEdit || v.Version == "" {
		t.Fatalf("view (from the draft): %+v", v)
	}

	owner.ok("POST", "/v1/resources/"+id+"/waf/exclusions", map[string]any{"rules": []int{942100}, "path": "/search"}, &v)
	owner.ok("POST", "/v1/resources/"+id+"/waf/exclusions", map[string]any{"rules": []int{942100, 942190}, "path": "/search"}, &v)
	if len(v.Policy.Exclusions) != 1 || len(v.Policy.Exclusions[0].Rules) != 2 || v.Policy.Mode != "block" {
		t.Fatalf("merged into the path's exclusion, the rest kept: %+v", v.Policy)
	}
	if p := owner.fails(422, "", "POST", "/v1/resources/"+id+"/waf/exclusions", map[string]any{"rules": []int{1}, "path": "/x"}); !strings.Contains(p.Detail, "not a detection rule") {
		t.Fatalf("unknown id: %q", p.Detail)
	}
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"message": "firewall", "deploy": false}, nil)
	owner.ok("GET", "/v1/resources/"+id+"/waf", nil, &v)
	if len(v.Policy.Exclusions) != 1 || v.Policy.Exclusions[0].Path != "/search" {
		t.Fatalf("applied: %+v", v.Policy)
	}
}
