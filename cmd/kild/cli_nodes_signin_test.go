package main

import (
	"net/http"
	"strings"
	"testing"
)

// TestNodesSignIn: what brings a machine onto the tailnet is asked for by name, and
// said when the command could not get it.
func TestNodesSignIn(t *testing.T) {
	const post = "POST /v1/nodes/join-tokens"
	answer := obj{"id": "kjt_1", "via": "tailscale", "command": "curl x | sh", "rejoin": "echo x", "expiresAt": "2026-12-28T12:00:00Z", "ways": []obj{}, "listener": obj{}, "signIn": true}
	f := newFakeKild(t, map[string]http.HandlerFunc{post: func(w http.ResponseWriter, r *http.Request) { reply(answer)(w, r) }})
	_, errs, err := runPlacement(t.Context(), t, f, false, false, nodeAddCommand(), "--sign-in", "--role", "builds")
	if sent := f.body(t, post); err != nil || sent["via"] != "tailscale" || sent["signIn"] != true {
		t.Fatalf("%v, sent %v", err, sent)
	}
	hasAll(t, "with a key", errs, "with a key that is in the command")
	answer["signIn"], answer["signInProblem"] = false, "Kild has no access to Tailscale's API that makes keys"
	_, errs, err = runPlacement(t.Context(), t, f, false, false, nodeAddCommand(), "--sign-in", "--via", "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "without a key", errs, "The machine has to sign in by itself: Kild has no access", "Another way:")
	delete(answer, "signInProblem")
	answer["ways"] = []obj{{"via": "http", "problem": "of another way"}, {"via": "tailscale", "problem": "Kild could not read who runs this server's tailnet"}}
	_, errs, err = runPlacement(t.Context(), t, f, false, false, nodeAddCommand(), "--via", "tailscale")
	if err != nil || strings.Contains(errs, "another way") {
		t.Errorf("%v: %s", err, errs)
	}
	hasAll(t, "a tailnet nobody knows", errs, "Kild could not read who runs this server's tailnet")
	n := f.count(post)
	for _, args := range [][]string{{"--sign-in", "--via", "tcp"}, {"--sign-in", "--at", "10.0.0.1"}} {
		_, _, err = runPlacement(t.Context(), t, f, false, false, nodeAddCommand(), args...)
		hasAll(t, strings.Join(args, " "), errorText(t, err, "usage"), "--sign-in is for a node over Tailscale")
	}
	if f.count(post) != n {
		t.Error("it asked for a command it does not want")
	}
}

// TestConfigSaysWhoItCutsOff: the server's words are asked about, and --yes answers.
func TestConfigSaysWhoItCutsOff(t *testing.T) {
	const put = "PUT /v1/config/instance/cluster.listen"
	var f *fakeKild
	f = newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/config": reply(obj{"defs": []obj{{"key": "cluster.listen", "kind": "string", "title": "Listen", "scopes": []string{"instance"}}}, "values": []obj{{"key": "cluster.listen", "value": ""}}}),
		put: func(w http.ResponseWriter, r *http.Request) {
			if f.body(t, put)["confirm"] != true {
				problemReply(w, http.StatusPreconditionRequired, "confirmation_required", "This cuts nodes off", `berlin connects over TCP and not at this server's Tailscale address. Repeat the request with "confirm": true to confirm.`)
				return
			}
			reply(obj{"key": "cluster.listen", "value": "tailscale"})(w, r)
		},
	})
	_, _, err := runPlacement(t.Context(), t, f, false, false, registered("config", "set"), "cluster.listen", "tailscale")
	text := errorText(t, err, "confirmation_required")
	hasAll(t, "asks", text, "This cuts nodes off", "berlin connects over TCP", "--yes")
	if strings.Contains(text, "Repeat the request") {
		t.Error(text)
	}
	if _, errs, err := runPlacement(t.Context(), t, f, false, true, registered("config", "set"), "cluster.listen", "tailscale"); err != nil || f.count(put) != 3 || !strings.Contains(errs, "berlin connects over TCP") {
		t.Errorf("--yes: %v, asked %d times: %s", err, f.count(put), errs)
	}
}
