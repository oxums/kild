package parity

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// P4b peers-auth (docs/36, D388) through the public API of one real server, which refuses to ask its own
// machine: what a main instance tells strangers, and what an instance without a main one does. People who
// sign in on a second server through a first one, which is then stopped, are TestOneSignIn and
// TestMainOfflineLocalSignIn in core/api.
func TestPeersOneSignIn(t *testing.T) {
	c := item(t, "peers.one-sign-in")
	const issuer = "/v1/peers/issuer"
	guest := newClient(c.base)
	guest.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	is := func(want int, what, method, path string, body any) http.Header {
		t.Helper()
		code, h, b, err := guest.raw(method, path, body)
		if err != nil || code != want || !strings.Contains(string(b), what) {
			t.Fatalf("%s %s: want %d %s, got %d %s %v", method, path, want, what, code, b, err)
		}
		return h
	}

	// Off until an admin switches it on, and only an admin can.
	is(403, "issuer_off", "GET", issuer+"/.well-known/openid-configuration", nil)
	is(401, "", "PATCH", issuer, map[string]any{"enabled": true})
	setInstance(t, c, "server.public_url", c.base)
	c.ok(t, "PATCH", issuer, map[string]any{"enabled": true}, nil)
	t.Cleanup(func() { _ = c.call("PATCH", issuer, map[string]any{"enabled": false}, nil) })

	var found struct {
		Issuer  string
		Keys    string   `json:"jwks_uri"`
		Methods []string `json:"code_challenge_methods_supported"`
	}
	guest.ok(t, "GET", issuer+"/.well-known/openid-configuration", nil, &found)
	if found.Issuer != c.base+issuer || found.Keys != found.Issuer+"/keys" || strings.Join(found.Methods, " ") != "S256" {
		t.Errorf("%+v", found)
	}
	var keys struct{ Keys []map[string]any }
	guest.ok(t, "GET", issuer+"/keys", nil, &keys)
	for _, k := range keys.Keys {
		if k["d"] != nil || k["kty"] != "EC" {
			t.Errorf("not a public key: %v", k)
		}
	}
	if len(keys.Keys) == 0 {
		t.Error("it has no key to sign with")
	}

	// A server nobody made a setup code for learns nothing, and nobody is sent to an address nobody registered.
	is(401, "unknown_client", "POST", issuer+"/register", map[string]any{"clientId": "nobody", "secret": "a guess", "nonce": "0123456789abcdef"})
	ask := url.Values{"client_id": {"nobody"}, "redirect_uri": {"https://evil.example/"}, "response_type": {"code"}, "scope": {"openid"}}
	if to := is(400, "", "GET", issuer+"/authorize?"+ask.Encode(), nil).Get("Location"); to != "" {
		t.Errorf("a stranger's request leads to %s", to)
	}

	// The main one uses no other. Without either, there is no button, a code nobody made opens nothing, and the
	// way in leads to this instance's own sign-in page.
	c.fails(t, 409, "is_main_itself", "PUT", "/v1/peers/main", map[string]any{"code": "kild_main_x"})
	c.ok(t, "PATCH", issuer, map[string]any{"enabled": false}, nil)
	c.fails(t, 422, "bad_setup_code", "PUT", "/v1/peers/main", map[string]any{"code": "kild_main_x"})
	c.fails(t, 404, "no_main", "POST", "/v1/peers/main/cut-off?confirm=true", nil)
	var main struct{ State string }
	if c.ok(t, "GET", "/v1/peers/main", nil, &main); main.State != "none" {
		t.Errorf("%+v", main)
	}
	var door struct {
		Name string
		Open bool
	}
	if guest.ok(t, "GET", "/v1/peers/signin", nil, &door); door.Name != "" || door.Open {
		t.Errorf("the sign-in page offers %+v", door)
	}
	if to := is(303, "", "GET", "/v1/peers/signin/start?to=//evil.example/", nil).Get("Location"); !strings.HasPrefix(to, "/signin?") || strings.Contains(to, "evil") {
		t.Errorf("the way in leads to %s", to)
	}
}
