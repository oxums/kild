package api_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

type compatView struct {
	Enabled, Public bool
	Setting         string
	Blocked         string
	Problem         string
	Variables       []struct {
		Name, Value string
		Secret      bool
	}
	Keys []struct {
		ID, Name, Permission string
		Primary              bool
	}
	Supported []struct{ Name string }
}

func (v compatView) value(name string) string {
	for _, x := range v.Variables {
		if x.Name == name {
			return x.Value
		}
	}
	return ""
}

// The whole life of a connection string over the API: turned on by staging
// its config, keys made, rotated and revoked with their audit entries and
// permissions, and turned off again, which takes the variables that read it
// from the services in the same draft (edge case 9).
func TestCompatAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	env := owner.project("shop").Environment.ID
	change := func(body map[string]any) {
		t.Helper()
		owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", body, nil)
	}
	apply := func() {
		t.Helper()
		owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	}
	change(map[string]any{"op": "create", "input": map[string]any{"name": "Sessions", "kind": "kv"}})
	change(map[string]any{"op": "create", "input": map[string]any{"name": "Mails", "kind": "queue"}})
	change(map[string]any{"op": "create", "input": map[string]any{"name": "web", "kind": "service", "source": map[string]any{"image": "nginx"}}})
	apply()
	ids := resourcesOrDraft(owner, env)
	kv, queue, web := ids["Sessions"], ids["Mails"], ids["web"]

	var v compatView
	owner.ok("GET", "/v1/compat/"+kv, nil, &v)
	if v.Enabled || v.Setting != "kv.compat.enabled" || v.Blocked != "" || len(v.Keys) != 0 || len(v.Supported) < 40 {
		t.Fatalf("off: %+v", v)
	}
	owner.fails(409, "compat_not_on", "POST", "/v1/compat/"+kv+"/reveal", map[string]any{})
	owner.fails(404, "no_connection_string", "GET", "/v1/compat/"+web, nil)

	// On: the variables exist, and a service reads them through a reference.
	set := func(id string, compat map[string]any) {
		t.Helper()
		change(map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"compat": compat}}})
	}
	owner.fails(422, "bad_address", "POST", "/v1/environments/"+env+"/changeset/changes",
		map[string]any{"op": "update", "resourceId": kv, "patch": map[string]any{"config": map[string]any{"compat": map[string]any{"addresses": []string{"example.com"}}}}})
	set(kv, map[string]any{"enabled": true})
	set(queue, map[string]any{"enabled": true, "fifo": true})
	change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"variables": map[string]any{
		"REDIS_URL": "${{ Sessions.REDIS_URL }}", "CACHE": "${{ Sessions.REDIS_URL }}?x=1", "KV_URL": "${{ Sessions.KV_URL }}", "OTHER": "1"}}})
	apply()
	var secret struct {
		Key    struct{ ID string }
		Values map[string]string
	}
	owner.ok("POST", "/v1/compat/"+kv+"/reveal", map[string]any{}, &secret)
	first := secret.Values["REDIS_URL"]
	if !strings.HasPrefix(first, "redis://default:") || !strings.HasSuffix(first, "@kv-sessions.internal:6379/0") || len(secret.Values["REDIS_PASSWORD"]) != 40 {
		t.Fatalf("revealed: %v", secret.Values)
	}
	v = compatView{}
	owner.ok("GET", "/v1/compat/"+kv, nil, &v)
	if !v.Enabled || v.value("REDIS_HOST") != "kv-sessions.internal" || strings.Contains(v.value("REDIS_URL"), secret.Values["REDIS_PASSWORD"]) {
		t.Fatalf("on: %+v", v)
	}
	var q struct{ Values map[string]string }
	owner.ok("POST", "/v1/compat/"+queue+"/reveal", map[string]any{}, &q)
	if u := q.Values["SQS_QUEUE_URL"]; !strings.HasPrefix(u, "http://kild-queue.internal/") || !strings.HasSuffix(u, "/Mails.fifo") {
		t.Errorf("queue url %q", u)
	}
	if id := q.Values["AWS_ACCESS_KEY_ID"]; len(id) != 20 || !strings.HasPrefix(id, "KILD") || q.Values["SQS_ACCESS_KEY_ID"] != id {
		t.Errorf("access key %q", id)
	}

	// A service cannot take the store's private name (edge case 1).
	owner.fails(409, "hostname_taken", "POST", "/v1/environments/"+env+"/changeset/changes",
		map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"hostname": "kv-sessions"}})

	// Keys: one more, rotate (the old one stays), revoke with confirmation.
	var made struct {
		Key    struct{ ID, Permission string }
		Values map[string]string
	}
	if res := owner.do("POST", "/v1/compat/"+kv+"/keys", map[string]any{"name": "laptop", "permission": "read"}, &made); res.StatusCode != http.StatusCreated || made.Key.Permission != "read" {
		t.Fatalf("new key: %d %+v", res.StatusCode, made)
	}
	owner.fails(422, "queue_key_permission", "POST", "/v1/compat/"+queue+"/keys", map[string]any{"permission": "read"})
	var rot struct {
		Key       struct{ ID string }
		Old       string
		Connected []string
	}
	owner.ok("POST", "/v1/compat/"+kv+"/rotate", map[string]any{}, &rot)
	if rot.Old != secret.Key.ID || rot.Key.ID == rot.Old || !slices.Equal(rot.Connected, []string{"web"}) {
		t.Fatalf("rotated: %+v (first key %s)", rot, secret.Key.ID)
	}
	owner.fails(428, "confirmation_required", "DELETE", "/v1/compat/"+kv+"/keys/"+rot.Old, nil)
	owner.ok("DELETE", "/v1/compat/"+kv+"/keys/"+rot.Old+"?confirm=true", nil, nil)
	owner.fails(404, "no_such_key", "DELETE", "/v1/compat/"+kv+"/keys/"+rot.Old+"?confirm=true", nil)
	v = compatView{}
	owner.ok("GET", "/v1/compat/"+kv, nil, &v)
	if len(v.Keys) != 2 || !slices.ContainsFunc(v.Keys, func(k struct {
		ID, Name, Permission string
		Primary              bool
	}) bool {
		return k.ID == rot.Key.ID && k.Primary
	}) {
		t.Fatalf("keys: %+v", v.Keys)
	}
	owner.ok("GET", "/v1/compat/"+kv+"/traffic", nil, nil)

	// The SQS API answers on the instance address, without Kild's own sign-in.
	res, body := owner.raw("POST", "/sqs/", strings.NewReader("Action=ListQueues"))
	if res.StatusCode != 403 || !strings.Contains(string(body), "<Code>MissingAuthenticationToken</Code>") {
		t.Errorf("/sqs/: %d %s", res.StatusCode, body)
	}

	// From outside: staged like everything that exposes data, and the name
	// always holds the store's own code, whatever a project's template says.
	set(kv, map[string]any{"public": true})
	v = compatView{}
	if owner.ok("GET", "/v1/compat/"+kv, nil, &v); v.Public {
		t.Error("a click opened the store to the internet before the change was applied")
	}
	apply()
	public := func() string {
		v = compatView{}
		owner.ok("GET", "/v1/compat/"+kv, nil, &v)
		return v.value("REDIS_PUBLIC_URL")
	}
	if u := public(); !strings.HasPrefix(u, "rediss://") || !strings.Contains(u, "@kv-sessions-") || !strings.Contains(u, ".localhost:") {
		t.Errorf("public url %q", u)
	}
	if !strings.Contains(v.Problem, "only this machine knows") {
		t.Errorf("a .localhost name from outside: %q", v.Problem)
	}
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "kv.compat.public_host", "SHOP", ""); err != nil {
		t.Fatal(err)
	}
	if u := public(); !strings.Contains(u, "@shop-") {
		t.Errorf("a template without {id}: %q", u)
	}

	// Off: the services lose the variables that read it, and only those, in
	// the same draft. Changing one's mind before applying brings them back.
	has := func(n string) bool { _, ok := owner.vars(env, web)[n]; return ok }
	set(kv, map[string]any{"enabled": false})
	v = compatView{}
	if owner.ok("GET", "/v1/compat/"+kv, nil, &v); !v.Enabled {
		t.Error("turning it off cut the clients before the change was applied")
	}
	if has("REDIS_URL") || has("CACHE") || !has("KV_URL") || !has("OTHER") {
		t.Errorf("staged variables after turning it off: %v", owner.vars(env, web))
	}
	set(kv, map[string]any{"enabled": true})
	if !has("REDIS_URL") || !has("CACHE") {
		t.Errorf("staged variables after turning it on again: %v", owner.vars(env, web))
	}
	set(kv, map[string]any{"enabled": false})
	var cs struct {
		Changes []struct{ ID, ResourceID string }
	}
	owner.ok("GET", "/v1/environments/"+env+"/changeset", nil, &cs)
	for _, c := range cs.Changes {
		if c.ResourceID == kv { // discarding it in Review is a change of mind too
			owner.ok("DELETE", "/v1/environments/"+env+"/changeset/changes/"+url.PathEscape(c.ID), nil, nil)
		}
	}
	if !has("REDIS_URL") || !has("CACHE") {
		t.Errorf("staged variables after discarding the change: %v", owner.vars(env, web))
	}
	set(kv, map[string]any{"enabled": false})
	apply()
	if has("REDIS_URL") || has("CACHE") || !has("KV_URL") || !has("OTHER") {
		t.Errorf("variables after turning it off: %v", owner.vars(env, web))
	}
}
