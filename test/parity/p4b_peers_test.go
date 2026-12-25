package parity

import (
	"net/http"
	"strings"
	"testing"
)

// P4b peers (docs/36, D377) through the public API: what another Kild's
// Instances page gets here, and what it never gets. Two instances that watch
// each other are in core/api and core/peers; here one real server answers, and
// it refuses to ask itself.
func TestPeersInstancesPage(t *testing.T) {
	c := item(t, "peers.instances-page")
	const page = "https://home.kild.example"

	var health, me struct{ Instance, ID string }
	c.ok(t, "GET", "/v1/health", nil, &health)
	c.ok(t, "GET", "/v1/instance", nil, &me)
	if me.ID == "" || health.Instance != me.ID {
		t.Fatalf("health names %q, the instance is %q", health.Instance, me.ID)
	}
	if pb := c.fails(t, 422, "address_refused", "POST", "/v1/peers", map[string]any{"address": "https://127.0.0.1"}); !strings.Contains(pb.Detail, "Use the address") {
		t.Errorf("an address of this machine: %q", pb.Detail)
	}

	// The other Kild asks, a person allows it here, and it collects its token.
	var dev struct {
		Device string `json:"device_code"`
		User   string `json:"user_code"`
	}
	guest := newClient(c.base)
	guest.ok(t, "POST", "/v1/auth/device", map[string]any{"client_id": "kild-peer", "client_name": "Kild", "scope": "instance:read project:read", "peer_origin": page, "peer_address": c.base}, &dev)
	var asks struct{ PeerOrigin string }
	c.ok(t, "GET", "/v1/auth/device/"+dev.User, nil, &asks)
	if asks.PeerOrigin != page {
		t.Fatalf("the approval page is told %q", asks.PeerOrigin)
	}
	c.ok(t, "POST", "/v1/auth/device/"+dev.User+"/approve", map[string]any{}, nil)
	var tok struct {
		Access string `json:"access_token"`
	}
	eventually(t, func() string { return "the token never came" }, func() bool {
		return guest.call("POST", "/v1/tokens/exchange", map[string]any{"device_code": dev.Device, "grant_type": "urn:ietf:params:oauth:grant-type:device_code"}, &tok) == nil
	})
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/instance/allowed-origins?confirm=true&origin="+page, nil, nil) })

	peer := c.withToken(tok.Access)
	peer.ok(t, "GET", "/v1/instance/alerts", nil, nil)
	for _, path := range []string{"/v1/projects", "/v1/me/tokens", "/v1/peers", "/v1/admin/backups"} {
		if code, _, b, err := peer.raw("GET", path, nil); err != nil || code < 400 {
			t.Errorf("a peer's token reads %s: %d %s %v", path, code, b, err)
		}
	}
	allowed := func(origin string) string {
		_, h, _, err := peer.raw("GET", "/v1/instance", nil, "Origin: "+origin, "Sec-Fetch-Site: cross-site")
		if err != nil {
			t.Fatal(err)
		}
		return h.Get("Access-Control-Allow-Origin")
	}
	if got := allowed(page); got != page {
		t.Errorf("its own page may read %q", got)
	}
	if got := allowed(page + ".evil.example"); got != "" {
		t.Errorf("another page may read %q", got)
	}

	// Cut off: the token and the page are both out at once.
	c.ok(t, "DELETE", "/v1/instance/allowed-origins?confirm=true&origin="+page, nil, nil)
	if code, _, _, err := peer.raw("GET", "/v1/instance", nil); err != nil || code != http.StatusUnauthorized {
		t.Errorf("after the cut: %d %v", code, err)
	}
	if got := allowed(page); got != "" {
		t.Errorf("after the cut its page may still read %q", got)
	}
}
