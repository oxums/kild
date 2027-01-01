package main

import (
	"net/http"
	"strings"
	"testing"
)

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
