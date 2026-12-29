package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestRevokedTokensStay: Rotate tokens revokes those of a key-value store, a
// queue and a service with workflows for good. Going back to older settings
// makes none valid again, also not when they were deleted since.
func TestRevokedTokensStay(t *testing.T) {
	f := newFlows(t)
	c, app, env := f.owner, f.h.client(), "/v1/environments/"+f.p.Environment.ID
	stage := func(change map[string]any) { c.ok("POST", env+"/changeset/changes", change, nil) }
	apply := func() {
		c.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false, "confirmDestructive": true}, nil)
	}
	stage(map[string]any{"op": "create", "input": map[string]any{"name": "kv", "kind": "kv"}})
	stage(map[string]any{"op": "create", "input": map[string]any{"name": "queue", "kind": "queue"}})
	apply()
	ids := resourcesOf(c, f.p.Environment.ID)
	current := func() map[string]string { // what a new container of a service would get
		var kv, queue struct{ Token string }
		c.ok("GET", "/v1/kv/"+ids["kv"]+"/connection", nil, &kv)
		c.ok("GET", "/v1/queues/"+ids["queue"]+"/connection", nil, &queue)
		return map[string]string{"kv": kv.Token, "queue": queue.Token}
	}
	use := map[string]func(token string) int{}
	for name, call := range map[string]string{"kv": "PUT /v1/data/kv/" + ids["kv"] + "/keys/a", "queue": "POST /v1/data/queues/" + ids["queue"] + "/pull", "api": "POST /v1/data/workflows/" + ids["api"] + "/events"} {
		method, path, _ := strings.Cut(call, " ")
		use[name] = func(token string) int {
			return app.do(method, path, map[string]any{"name": "x"}, nil, "Authorization: Bearer "+token).StatusCode
		}
	}
	works := func(when string, tokens map[string]string) {
		t.Helper()
		for name, token := range tokens {
			if code := use[name](token); code >= 300 {
				t.Fatalf("%s: the token of %s: %d", when, name, code)
			}
		}
	}
	old := current()
	old["api"] = f.vars(ids["api"])["KILD_WORKFLOW_TOKEN"]
	works("before", old)

	var history struct{ Head int64 }
	c.ok("GET", env+"/history", nil, &history)
	for name, id := range ids {
		stage(map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"name": name + "-2"}})
	}
	apply()
	for name, rotate := range map[string]string{"kv": "/v1/kv/" + ids["kv"] + "/rotate", "queue": "/v1/queues/" + ids["queue"] + "/rotate", "api": "/v1/services/" + ids["api"] + "/workflows/rotate-token"} {
		c.ok("POST", rotate, map[string]any{"confirm": name + "-2"}, nil)
	}
	revoked := func(when string) {
		t.Helper()
		for name, token := range old {
			if code := use[name](token); code != http.StatusUnauthorized {
				t.Fatalf("%s: the revoked token of %s: %d, want 401", when, name, code)
			}
		}
		works(when, current())
	}
	revoked("rotated")

	back := fmt.Sprintf("%s/history/%d/restore", env, history.Head)
	var plan struct {
		Diff struct {
			Resources []struct {
				Name   string
				Fields []struct{ Path string }
			}
		}
	}
	c.ok("GET", back, nil, &plan)
	for _, r := range plan.Diff.Resources {
		if len(r.Fields) != 1 || r.Fields[0].Path != "/name" {
			t.Errorf("the plan shows a change that will not happen: %+v", r)
		}
	}
	restore := func() {
		c.ok("POST", back, map[string]any{}, nil)
		apply()
		if now := resourcesOf(c, f.p.Environment.ID); len(plan.Diff.Resources) != len(ids) || now["kv"] != ids["kv"] || now["queue"] != ids["queue"] || now["api"] != ids["api"] {
			t.Fatalf("not restored: %v, was %v", now, ids)
		}
	}
	restore()
	revoked("restored")
	for _, id := range ids {
		stage(map[string]any{"op": "delete", "resourceId": id})
	}
	apply()
	restore()
	revoked("deleted and restored")
}
