package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
)

// TestTunnelDoor (D138, D140): the door answers only Kild's own names, and
// only with the token of that name's exposure (X-Kild-Exposure, which only
// the exposure's origin front sends): a Cloudflare name with Tailscale's
// token, or with none, is refused whatever net.publish.exposure_only says.
// There a request counts as HTTPS (Secure cookies) and takes the visitor's
// address the front read from its own connector (X-Kild-Client-Ip); forged
// CF-Connecting-IP and X-Forwarded-For are ignored. The main listener trusts
// none of these headers.
func TestTunnelDoor(t *testing.T) {
	s, st := newInternal(t)
	ctx := context.Background()
	for _, ci := range []*domain.ComponentInstance{
		{ID: "cf", Kind: deploy.KindIngress, Component: "n/cf", Name: "Cloudflare", Enabled: true},
		{ID: "ts", Kind: deploy.KindIngress, Component: "n/ts", Name: "Tailnet", Enabled: true},
	} {
		must(t, st.CreateComponentInstance(ctx, ci))
	}
	inst := config.Ref{Scope: config.ScopeInstance}
	must(t, s.cfg.Set(inst, deploy.SetSelfHosts.Key, "cf=kild.example.com, ts=box.tail1.ts.net, gone=old.example.com", ""))
	cfTok, tsTok := deploy.ExposureToken(s.cfg, "cf"), deploy.ExposureToken(s.cfg, "ts")

	type seen struct{ ip, proto, xff, realIP, token, cookie string }
	var got seen
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		c := s.Auth.SessionCookie(r, "tok", time.Now().Add(time.Hour))
		got = seen{s.clientIP(r), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Real-IP"), r.Header.Get(router.ExposureHeader), c.Name}
		if !c.Secure {
			got.cookie += " (not Secure)"
		}
	})
	door := s.doorHandler(inner)
	call := func(h http.Handler, host string, hdr map[string]string) int {
		t.Helper()
		got = seen{}
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/v1/session", nil)
		r.RemoteAddr = "127.0.0.1:5000" // the router, on loopback
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	with := func(token, client string) map[string]string {
		return map[string]string{router.ExposureHeader: token, router.ClientIPHeader: client,
			"CF-Connecting-IP": "6.6.6.6", "X-Forwarded-For": "6.6.6.6", "X-Real-IP": "6.6.6.6", "X-Forwarded-Proto": "http"}
	}

	if code := call(door, "kild.example.com", with(cfTok, "203.0.113.7")); code != 200 || got != (seen{"203.0.113.7", "https", "203.0.113.7", "", "", "__Host-kild_session"}) {
		t.Errorf("through Cloudflare: %d %+v", code, got)
	}
	if code := call(door, "BOX.tail1.ts.net:443", with(tsTok, "100.64.0.9")); code != 200 || got.ip != "100.64.0.9" || got.proto != "https" {
		t.Errorf("through Tailscale: %d %+v, want the tailnet visitor's address", code, got)
	}
	if code := call(door, "box.tail1.ts.net", with(tsTok, "")); code != 200 || got.ip != "127.0.0.1" || got.xff != "" {
		t.Errorf("no visitor address: %d %+v, want the router's address", code, got)
	}
	// A tailnet member sends Kild's Cloudflare name through tailscale serve (Tailscale's front, its token): refused.
	for name, hdr := range map[string]map[string]string{"Tailscale's token": with(tsTok, "6.6.6.6"), "no token": with("", "6.6.6.6"), "a made-up token": with("x", "6.6.6.6")} {
		if code := call(door, "kild.example.com", hdr); code != http.StatusMisdirectedRequest || got != (seen{}) {
			t.Errorf("Kild's Cloudflare name with %s: %d %+v, want 421", name, code, got)
		}
	}
	for _, host := range []string{"evil.example.com", "old.example.com", ""} { // not a name of Kild's, or its exposure is gone
		if code := call(door, host, with(cfTok, "6.6.6.6")); code != http.StatusMisdirectedRequest || got != (seen{}) {
			t.Errorf("the door answered %q: %d %+v, want 421", host, code, got)
		}
	}

	// The main listener: the same headers prove nothing.
	if call(inner, "kild.example.com", with(cfTok, "203.0.113.7")); got.ip != "127.0.0.1" || !strings.Contains(got.cookie, "not Secure") {
		t.Errorf("the main listener trusted tunnel headers: %+v", got)
	}

	// trust_forwarded on must not change what the door decided.
	must(t, s.cfg.Set(inst, setTrustForwarded.Key, true, ""))
	if call(door, "kild.example.com", with(cfTok, "203.0.113.7")); got.ip != "203.0.113.7" {
		t.Errorf("with server.http.trust_forwarded: %+v", got)
	}
	must(t, s.cfg.Set(inst, setTrustForwarded.Key, false, ""))

	// Without the router's exposure-only guard the door still checks the token itself.
	must(t, s.cfg.Set(inst, deploy.SetExposureOnly.Key, false, ""))
	if code := call(door, "kild.example.com", with("", "6.6.6.6")); code != http.StatusMisdirectedRequest {
		t.Errorf("exposure_only off, no token: %d, want 421", code)
	}
	if code := call(door, "kild.example.com", with(cfTok, "203.0.113.7")); code != 200 || got.ip != "203.0.113.7" {
		t.Errorf("exposure_only off, through Cloudflare: %d %+v", code, got)
	}

	// Turned off: the door closes for the name at once.
	must(t, s.cfg.Set(inst, deploy.SetSelfHosts.Key, "", ""))
	if code := call(door, "kild.example.com", with(cfTok, "203.0.113.7")); code != http.StatusMisdirectedRequest {
		t.Errorf("after turning it off: %d, want 421", code)
	}
}

// TestTunnelDoorListens: the door opens on loopback on demand, serves only
// Kild's names, and closes at shutdown.
func TestTunnelDoorListens(t *testing.T) {
	s, st := newInternal(t)
	ctx := context.Background()
	must(t, st.CreateComponentInstance(ctx, &domain.ComponentInstance{ID: "cf", Kind: deploy.KindIngress, Component: "n/cf", Name: "Cloudflare", Enabled: true}))
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, deploy.SetSelfHosts.Key, "cf=kild.example.com", ""))
	addr, err := s.selfEndpoint()
	if err != nil || !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("selfEndpoint = %q, %v", addr, err)
	}
	if again, _ := s.selfEndpoint(); again != addr {
		t.Errorf("the door moved without a change of net.publish.kild.bind: %s → %s", addr, again)
	}
	get := func(host string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/health", nil)
		req.Host = host
		req.Header.Set(router.ExposureHeader, deploy.ExposureToken(s.cfg, "cf"))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := get("kild.example.com"); code == http.StatusMisdirectedRequest || code >= 500 {
		t.Errorf("Kild's name through the door: %d", code)
	}
	if code := get(addr); code != http.StatusMisdirectedRequest {
		t.Errorf("the door's own address: %d, want 421 (only Kild's names)", code)
	}
	s.stopDoor()
	if _, err := http.Get("http://" + addr + "/v1/health"); err == nil {
		t.Errorf("the door still answers after shutdown")
	}
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, deploy.SetSelfBind.Key, "203.0.113.1", "")) // not an address of this machine
	if _, err := s.selfEndpoint(); err == nil || !strings.Contains(err.Error(), "net.publish.kild.bind") {
		t.Errorf("a bind address that can't listen: %v, want why and the fix", err)
	}
}
