package api_test

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

// Access policies are checked when staged (D199): what a policy needs of the
// instance is named with the setting to fix (edge case 7 for SMTP), and the
// access settings' writes ask first where they should.
func TestAccessStageChecks(t *testing.T) {
	h := newHarness(t)
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "net.publish.exposure_only", false, ""); err != nil {
		t.Fatal(err)
	}
	owner := h.setupOwner()
	p := owner.project("shop")
	env := p.Environment.ID
	stage := func(policy map[string]any) problem {
		return owner.fails(422, "", "POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
			"name": "web", "kind": "service", "source": map[string]string{"image": "nginx:1"}, "config": map[string]any{"access": policy}}})
	}
	for want, policy := range map[string]map[string]any{
		"notify.smtp.host":  {"protected": true, "methods": map[string]any{"email": map[string]any{"allow": []string{"@example.com"}}}},
		"server.public_url": {"protected": true, "methods": map[string]any{"kild": map[string]any{}}},
		"exposure_only":     {"protected": true, "methods": map[string]any{"tailscale": map[string]any{}}},
		"one way in":        {"protected": true},
		"path pattern":      {"protected": true, "methods": map[string]any{"password": true}, "bypass": []string{"healthz"}},
	} {
		if p := stage(policy); !strings.Contains(p.Detail, want) {
			t.Errorf("%s: the refusal should name it: %q", want, p.Detail)
		}
	}
	// A password policy stages; the access view says the password is not set yet.
	id, _ := owner.stageService(env, "Web app")
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"access": map[string]any{"protected": true, "methods": map[string]any{"password": true, "tokens": true}}}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"message": "protect", "deploy": false}, nil)
	var v struct {
		Policy struct{ Protected bool } `json:"policy"`
		Own    bool                     `json:"own"`
		Status struct {
			HasPassword bool `json:"hasPassword"`
		} `json:"status"`
	}
	owner.ok("GET", "/v1/resources/"+id+"/access", nil, &v)
	if !v.Policy.Protected || !v.Own || v.Status.HasPassword {
		t.Fatalf("view: %+v", v)
	}
	var staged struct{ Changes []any }
	// A staged policy replaces the old one: a way in it leaves out is off (not merged back in).
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"access": map[string]any{"protected": true, "methods": map[string]any{"tokens": true}, "bypass": []string{"/healthz"}}}}}, &staged)
	if len(staged.Changes) > 0 { // else applied as staged (envs.changes.instant_apply: access needs no restart)
		owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"message": "tokens only", "deploy": false}, nil)
	}
	var rv struct {
		Policy struct {
			Methods map[string]any `json:"methods"`
			Bypass  []string       `json:"bypass"`
		} `json:"policy"`
	}
	owner.ok("GET", "/v1/resources/"+id+"/access", nil, &rv)
	if _, on := rv.Policy.Methods["password"]; on || rv.Policy.Methods["tokens"] != true || len(rv.Policy.Bypass) != 1 {
		t.Fatalf("the new policy should replace the old: %+v", rv.Policy)
	}
	owner.ok("PUT", "/v1/resources/"+id+"/access/password", map[string]any{"password": "correct horse"}, nil)
	owner.fails(428, "", "POST", "/v1/services/"+id+"/access/sign-out-all", nil)
	owner.ok("POST", "/v1/services/"+id+"/access/sign-out-all?confirm=true", nil, nil)
	owner.fails(428, "", "DELETE", "/v1/resources/"+id+"/access/password", nil)
	// A share link needs a router and a domain base: the problem says which.
	if p := owner.fails(409, "", "POST", "/v1/resources/"+id+"/shares", map[string]any{}); p.Detail == "" {
		t.Fatal("the refusal explains itself")
	}
}
