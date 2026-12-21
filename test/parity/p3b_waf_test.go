package parity

import (
	"strings"
	"testing"
)

// P3b web application firewall (D217) through the public API on the dev
// instance: a service stages the managed rule set, its view fills in the
// settings, an exclusion is added from the API and an unknown rule id is
// refused naming the lookup. Inspecting real requests needs n/caddy in
// front: core/router/waf and plugins/ingress/caddy's TestWAFServe run the
// attack corpus against Coraza in process.

func TestWAFParity(t *testing.T) {
	c := item(t, "router.waf")
	p := newProject(t, c)
	id, _ := routerService(t, p, "guarded", nil)
	p.update(t, id, map[string]any{"config": map[string]any{"waf": map[string]any{"enabled": true, "mode": "block", "paranoia": 2}}})
	type view struct {
		Policy struct {
			Exclusions []struct {
				Rules []int  `json:"rules"`
				Path  string `json:"path"`
			} `json:"exclusions"`
		} `json:"policy"`
		Effective struct {
			Mode      string `json:"mode"`
			Paranoia  int    `json:"paranoia"`
			Threshold int    `json:"threshold"`
		} `json:"effective"`
		Own bool `json:"own"`
	}
	var v view
	c.ok(t, "GET", "/v1/resources/"+id+"/waf", nil, &v)
	if !v.Own || v.Effective.Mode != "block" || v.Effective.Paranoia != 2 || v.Effective.Threshold == 0 {
		t.Fatalf("view: %s", toJSON(v))
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/waf/exclusions", map[string]any{"rules": []int{942100}, "path": "/search"}, &v)
	if len(v.Policy.Exclusions) != 1 || v.Policy.Exclusions[0].Path != "/search" {
		t.Fatalf("exclusion: %s", toJSON(v))
	}
	err := c.call("POST", "/v1/resources/"+id+"/waf/exclusions", map[string]any{"rules": []int{942999}}, nil)
	wantStatus(t, err, 422)
	if !strings.Contains(err.Error(), "kild waf rules") {
		t.Fatalf("the refusal names the lookup: %v", err)
	}
	p.apply(t, true, "parity: guard")
}
