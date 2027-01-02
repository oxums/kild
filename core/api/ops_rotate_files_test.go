package api_test

import (
	"slices"
	"testing"
)

// TestRotateFindsFiles: rotating a store's token revokes the old one at once, so
// every service that has it must be deployed again. Also one that has it only in
// a secret file, which no variable shows, and one that gets it from that kind of
// service's variable. A service that has nothing of it is left alone.
func TestRotateFindsFiles(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	env := owner.project("shop").Environment.ID
	change := func(body map[string]any) { owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", body, nil) }
	change(map[string]any{"op": "create", "input": map[string]any{"name": "sessions", "kind": "kv"}})
	ids := map[string]string{}
	for _, name := range []string{"infile", "first", "second", "aside"} {
		ids[name], _ = owner.stageService(env, name)
	}
	change(map[string]any{"op": "update", "resourceId": ids["infile"], "patch": map[string]any{"files": []map[string]any{
		{"path": "/run/token", "content": "token=${{ sessions.KV_TOKEN }}", "sealed": true}}}})
	change(map[string]any{"op": "update", "resourceId": ids["first"], "patch": map[string]any{"variables": map[string]any{"TOKEN": "${{ sessions.KV_TOKEN }}"}}})
	change(map[string]any{"op": "update", "resourceId": ids["second"], "patch": map[string]any{"files": []map[string]any{
		{"path": "/run/token", "content": "token=${{ first.TOKEN }}", "sealed": true}}}})
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	var out struct{ Redeployed []string }
	owner.ok("POST", "/v1/kv/"+resourcesOf(owner, env)["sessions"]+"/rotate", map[string]any{"confirm": "sessions", "redeploy": true}, &out)
	slices.Sort(out.Redeployed)
	if want := []string{"first", "infile", "second"}; !slices.Equal(out.Redeployed, want) {
		t.Errorf("deployed again: %v, want %v", out.Redeployed, want)
	}
}
