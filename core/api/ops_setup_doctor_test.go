package api_test

import (
	"io"
	"strings"
	"testing"
)

func TestDoctorThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var r struct {
		Host   struct{ OS, Arch string }
		Checks []struct{ ID, Group, Status, Fix, Command string }
	}
	// host and components only: network checks would reach the internet.
	owner.ok("GET", "/v1/admin/doctor?group=host,components", nil, &r)
	if r.Host.OS == "" || len(r.Checks) == 0 {
		t.Fatalf("empty report: %+v", r)
	}
	for _, c := range r.Checks {
		if c.Group == "network" {
			t.Fatalf("network check ran: %+v", c)
		}
		if (c.Status == "warn" || c.Status == "fail") && c.Fix == "" {
			t.Errorf("%s is %s without a fix", c.ID, c.Status)
		}
		// command is copied as-is: no prose label, no closing full stop, and the prose stays in fix.
		if c.Command != "" && (strings.HasSuffix(c.Command, ".") || strings.Contains(strings.SplitN(c.Command, " ", 2)[0], ":") || c.Fix == "") {
			t.Errorf("%s: command %q isn't only a command (fix %q)", c.ID, c.Command, c.Fix)
		}
	}
	owner.fails(422, "invalid_group", "GET", "/v1/admin/doctor?group=nope", nil)

	res := owner.do("GET", "/v1/admin/doctor/bundle?group=host,components", nil, nil)
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !strings.HasPrefix(string(body), "Kild diagnostic bundle") || !strings.Contains(res.Header.Get("Content-Disposition"), "kild-diagnostics-") {
		t.Fatalf("bundle: %d %s %q", res.StatusCode, res.Header, body)
	}

	user := h.user(owner, "dev@example.com", "user")
	user.fails(403, "admin_only", "GET", "/v1/admin/doctor", nil)
	h.client().fails(401, "", "GET", "/v1/admin/doctor", nil)
}

func TestSetupComponents(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var props []struct {
		Kind, Component, Reason, Existing string
		Available, Default                bool
	}
	owner.ok("GET", "/v1/setup/components", nil, &props)
	defaults := 0
	for _, p := range props {
		if p.Default {
			defaults++
		}
		if strings.HasSuffix(p.Component, "/fake") {
			t.Errorf("setup offers the development component %s", p.Component)
		}
	}
	if defaults != 10 { // 9 + f/deno (P3 functions)
		t.Fatalf("%d defaults: %+v", defaults, props)
	}
	for _, p := range props {
		// The test binary links only the fakes, so every real component is unavailable, with a reason.
		if !p.Available && p.Reason == "" {
			t.Errorf("%s unavailable without a reason", p.Component)
		}
	}
	var res []struct{ Component, ID, Status, Error string }
	owner.ok("POST", "/v1/setup/components", map[string]any{"components": []string{"n/fake", "n/fake", "c/container"}}, &res)
	if res[0].Status != "created" || res[0].ID == "" || res[1].Status != "existing" || res[1].ID != res[0].ID {
		t.Fatalf("n/fake: %+v", res)
	}
	if res[2].Status != "failed" || res[2].Error == "" {
		t.Fatalf("c/container should fail with a reason here: %+v", res[2])
	}
	h.user(owner, "dev2@example.com", "user").fails(403, "admin_only", "POST", "/v1/setup/components", map[string]any{"components": []string{"n/fake"}})
}

// add-missing creates the ready extras once (bc/none is linked into this test binary), never makes an extra a kind's default,
// and creates nothing the second time.
func TestAddMissingComponents(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	// o/victoria (linked here for other tests) would start real stores: give the kind a default first.
	owner.ok("POST", "/v1/components", map[string]any{"component": "o/fake", "isDefault": true}, nil)
	type result struct{ Component, ID, Status, Error string }
	var first []result
	owner.ok("POST", "/v1/components/add-missing", nil, &first)
	var none *result
	for i, r := range first {
		if r.Status != "created" {
			t.Errorf("%s: %+v", r.Component, r)
		}
		if r.Component == "bc/none" {
			none = &first[i]
		}
	}
	if none == nil {
		t.Fatalf("bc/none not created: %+v", first)
	}
	var comps []struct {
		ID        string
		IsDefault bool
	}
	owner.ok("GET", "/v1/components", nil, &comps)
	for _, c := range comps {
		if c.ID == none.ID && c.IsDefault {
			t.Errorf("the extra bc/none became the default of its kind")
		}
	}
	var again []result
	owner.ok("POST", "/v1/components/add-missing", nil, &again)
	if len(again) != 0 {
		t.Fatalf("second run created %+v", again)
	}
	h.user(owner, "dev3@example.com", "user").fails(403, "admin_only", "POST", "/v1/components/add-missing", nil)
}
