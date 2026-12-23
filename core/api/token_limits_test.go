package api_test

import (
	"net/http"
	"testing"
	"time"
)

// TestLimitedTokensAreNoAdmins: what an admin's token was limited to counts, not only whose it is.
func TestLimitedTokensAreNoAdmins(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	shop := owner.project("shop")
	owner.project("secret plans")
	token := func(in map[string]any) *client {
		in["name"], in["expiresAt"] = "t", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		var tok struct{ Secret string }
		owner.ok("POST", "/v1/me/tokens", in, &tok)
		return h.bearer(tok.Secret)
	}
	full := token(map[string]any{"type": "pat"})
	read := token(map[string]any{"type": "pat", "scopes": []string{"read"}})
	ofProject := token(map[string]any{"type": "prj", "projectId": shop.Project.ID})
	ofEnv := token(map[string]any{"type": "prj", "environmentId": shop.Environment.ID})
	bound := map[string]*client{"project": ofProject, "environment": ofEnv}

	for _, r := range []struct {
		method, path string
		body         any
		reads        bool
	}{
		{"GET", "/v1/instance/store", nil, true}, {"GET", "/v1/instance/exports", nil, true}, {"GET", "/v1/geoip/status", nil, true},
		{"GET", "/v1/instance/memory", nil, true}, {"GET", "/v1/admin/update", nil, true}, {"GET", "/v1/capacity", nil, true},
		{"POST", "/v1/instance/exports", map[string]any{}, false}, {"GET", "/v1/instance/exports/x/download", nil, false}, {"DELETE", "/v1/instance/exports/x?confirm=true", nil, false},
		{"GET", "/v1/admin/doctor/bundle", nil, false}, {"POST", "/v1/admin/update/check", nil, false},
		{"POST", "/v1/admin/update/apply", map[string]any{"confirm": true}, false}, {"POST", "/v1/admin/update/rollback", map[string]any{"confirm": true}, false},
		{"POST", "/v1/geoip/download-all", nil, false}, {"DELETE", "/v1/geoip/databases/country?confirm=true", nil, false},
		{"GET", "/v1/setup/recovery-key", nil, false}, {"POST", "/v1/setup/recovery-key/saved", nil, false},
		{"POST", "/v1/admin/secrets/recovery-key", map[string]any{"password": "correct horse battery"}, false},
	} {
		for _, c := range bound {
			c.fails(http.StatusForbidden, "token_limited", r.method, r.path, r.body)
		}
		if !r.reads {
			read.fails(http.StatusForbidden, "token_limited", r.method, r.path, r.body)
		} else if res := read.do(r.method, r.path, r.body, nil); res.StatusCode == http.StatusForbidden {
			t.Errorf("an admin's token that may read cannot %s %s", r.method, r.path)
		}
	}
	full.ok("GET", "/v1/setup/recovery-key", nil, nil) // a token without limits is its owner

	var defs, all []struct{ Key string }
	owner.ok("GET", "/v1/config/schema", nil, &all)
	for name, c := range bound {
		var list struct {
			Projects, Environments []struct{ ID string }
		}
		c.ok("GET", "/v1/projects", nil, &list)
		if len(list.Projects) != 1 || list.Projects[0].ID != shop.Project.ID || len(list.Environments) != 1 || list.Environments[0].ID != shop.Environment.ID {
			t.Errorf("a token of the %s sees %+v", name, list)
		}
		defs = nil
		if c.ok("GET", "/v1/config/schema", nil, &defs); len(defs) == 0 || len(defs) >= len(all) {
			t.Errorf("a token of the %s sees %d of %d settings", name, len(defs), len(all))
		}
	}
}
