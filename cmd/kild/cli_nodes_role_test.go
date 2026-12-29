package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestNodesRole: what is changed at once, what asks first in the server's own
// words, and what a new machine is for when nobody said.
func TestNodesRole(t *testing.T) {
	const put, post = "PUT /v1/nodes/x64/role", "POST /v1/nodes/join-tokens"
	node := obj{"id": "nd_1", "name": "x64", "state": "ready", "arch": "amd64", "via": "http", "role": "services_and_builds"}
	asks := false
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/nodes/x64": reply(node),
		"GET /v1/nodes":     reply(obj{"nodes": []obj{{"id": "server", "name": "server", "server": true, "state": "ready", "role": "services"}, node}, "listener": obj{}, "joining": []obj{}}),
		put: func(w http.ResponseWriter, r *http.Request) {
			if asks && r.URL.Query().Get("confirm") != "true" {
				problemReply(w, http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", "x64 will build images for every project. Repeat the request with ?confirm=true.")
				return
			}
			reply(node)(w, r)
		},
		post: reply(obj{"id": "kjt_1", "via": "tcp", "command": "curl x | sh", "rejoin": "echo x", "expiresAt": "2026-12-28T12:00:00Z", "ways": []obj{}, "listener": obj{}}),
	})
	out, _, err := runPlacement(t.Context(), t, f, false, false, nodeRoleCommand(), "x64", "both")
	if err != nil || f.count(put) != 1 || f.body(t, put)["role"] != "services_and_builds" {
		t.Fatalf("nothing to ask: %v, asked %d times, sent %v", err, f.count(put), f.body(t, put))
	}
	hasAll(t, "show", out, "Services and builds", "Images arrive faster over TCP: kild nodes set x64 --via tcp")

	asks = true
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeRoleCommand(), "x64", "builds")
	if text := errorText(t, err, "confirmation_required"); !strings.Contains(text, "x64 will build images for every project.") || strings.Contains(text, "?confirm") || !strings.Contains(text, "kild nodes role x64 builds --yes") || f.count(put) != 2 {
		t.Errorf("asked %d times: %s", f.count(put), text)
	}
	if _, _, err = runPlacement(t.Context(), t, f, false, true, nodeRoleCommand(), "x64", "builds"); err != nil || f.count(put) != 3 || f.body(t, put)["role"] != "builds" {
		t.Errorf("--yes: %v, asked %d times, sent %v", err, f.count(put), f.body(t, put))
	}
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeRoleCommand(), "x64", "everything")
	hasAll(t, "a role that is none", errorText(t, err, "invalid"), "for services, for builds, or for both")
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeRoleCommand(), "x64")
	hasAll(t, "half a command", errorText(t, err, "usage"), "kild nodes role x64 both")
	out, _, err = runPlacement(t.Context(), t, f, false, false, registered("nodes", "list"))
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "list", strings.Join(strings.Fields(out), " "), "FOR", "services, builds 0 nd_1", "own machine - - - services - server")

	for _, x := range []struct {
		args []string
		sent obj
		says string
	}{
		{nil, obj{}, "It will run services and build nothing. To let it build images too: kild nodes add --role both"},
		{[]string{"x64", "--role", "builds"}, obj{"name": "x64", "role": "builds"}, "On the new machine"},
		{[]string{"--replace", "x64"}, obj{"replace": "x64"}, "On the new machine"},
	} {
		_, errs, err := runPlacement(t.Context(), t, f, false, false, nodeAddCommand(), x.args...)
		if err != nil {
			t.Fatalf("%v: %v", x.args, err)
		}
		want, _ := json.Marshal(x.sent)
		if got, _ := json.Marshal(f.body(t, post)); string(got) != string(want) {
			t.Errorf("%v sends %s, want %s", x.args, got, want)
		}
		if hasAll(t, strings.Join(x.args, " "), errs, x.says); x.args != nil && strings.Contains(errs, "build nothing") {
			t.Errorf("%v: %s", x.args, errs)
		}
	}
}
