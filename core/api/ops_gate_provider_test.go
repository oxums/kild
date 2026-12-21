package api_test

import "testing"

// The challenge provider routes answer at every scope, the instance's (no {id}
// in its path) included: it answered 422 and the Settings card stayed on "Loading…".
func TestChallengeProviderScopes(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	type view struct {
		Bound *struct {
			URL       string `json:"url"`
			HasSecret bool   `json:"hasSecret"`
		} `json:"bound"`
		Effective *struct {
			URL string `json:"url"`
		} `json:"effective"`
		CanManage bool `json:"canManage"`
	}
	inst, proj := "/v1/instance/challenge-provider", "/v1/projects/"+p.Project.ID+"/challenge-provider"
	for _, path := range []string{inst, proj} {
		var v view
		owner.ok("GET", path, nil, &v)
		if v.Bound != nil || v.Effective != nil || !v.CanManage {
			t.Errorf("%s: %+v", path, v)
		}
	}
	var v view
	owner.ok("PUT", inst, map[string]string{"url": "http://cap:3000", "siteKey": "k1", "secret": "s1"}, &v)
	if v.Bound == nil || v.Bound.URL != "http://cap:3000" || !v.Bound.HasSecret {
		t.Fatalf("instance put: %+v", v)
	}
	var pv view
	owner.ok("GET", proj, nil, &pv)
	if pv.Bound != nil || pv.Effective == nil || pv.Effective.URL != "http://cap:3000" {
		t.Fatalf("the project inherits the instance's: %+v", pv)
	}
	owner.fails(428, "", "DELETE", inst, nil)
	owner.ok("DELETE", inst+"?confirm=true", nil, &v)
	if v.Bound != nil {
		t.Fatalf("instance unlink: %+v", v)
	}
}
