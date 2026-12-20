package gate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/router"
)

const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"

// accessGate is a gate whose only check is access, with one signing key.
func accessGate(t *testing.T, ac AccessConfig) (*Gate, string, Key, *clock) {
	t.Helper()
	b, err := json.Marshal(ac)
	if err != nil {
		t.Fatal(err)
	}
	k := NewKey("k1")
	raw := cfgJSON(t, Config{Version: 1, Resource: "res_1", Keys: []Key{k}, Checks: map[string]json.RawMessage{AccessCheck: b}})
	g := New()
	c := newClock()
	g.Now = c.now
	return g, raw, k, c
}

func browserGet(path string) router.GateRequest {
	h := http.Header{}
	h.Set("User-Agent", browserUA)
	h.Set("Accept", "text/html,application/xhtml+xml")
	return router.GateRequest{Method: "GET", Host: "app.example.com", Path: path, IP: "203.0.113.9", Header: h}
}

func withSession(r router.GateRequest, k Key, s Session, exp time.Time) router.GateRequest {
	r.Header = r.Header.Clone()
	r.Header.Add("Cookie", AccessCookie+"="+Sign(k, s.String(), exp))
	return r
}

func passes(a *router.GateAnswer) bool { return a == nil || a.Status == 0 }

func TestSessionRoundTrip(t *testing.T) {
	s := Session{Scope: "res_1", Policy: "p|1", Subject: "u|x", Email: "a|b@x.io", Method: "email", Issued: 42}
	got, ok := ParseSession(s.String())
	if !ok || got != s {
		t.Fatalf("round trip: %+v %v", got, ok)
	}
	for _, bad := range []string{"", "a1|x", "a2|a|b|c|d|e|1", "a1|a|b|c|d|e|x", "a1|%zz|b|c|d|e|1"} {
		if _, ok := ParseSession(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
	}
}

// Edge case 2: a changed policy (or a removed one) ends every session.
func TestPolicyRemoved(t *testing.T) {
	g, raw, k, c := accessGate(t, AccessConfig{Scope: "res_1", Policy: "new", MaxAge: 3600})
	old := Session{Scope: "res_1", Policy: "old", Subject: "u1", Method: "password", Issued: c.now().Unix()}
	a := g.Checks("r", raw, withSession(browserGet("/"), k, old, c.now().Add(time.Hour)), "")
	if passes(a) || a.Status != http.StatusFound {
		t.Fatalf("a session for the old policy must go back to sign in, got %+v", a)
	}
	// No access check at all (the policy removed): the route is public.
	plain := cfgJSON(t, Config{Version: 1, Resource: "res_1", Keys: []Key{k}})
	if a := g.Checks("r", plain, withSession(browserGet("/"), k, old, c.now().Add(time.Hour)), ""); a != nil {
		t.Fatalf("without a policy nothing is checked, got %+v", a)
	}
}

// Edge case 3 (router half): sessions issued before NotBefore end.
func TestMembershipChangeRevokesAtRouter(t *testing.T) {
	g, raw, k, c := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", MaxAge: 3600, Leeway: 5, NotBefore: time.Now().Unix() + 1})
	s := Session{Scope: "res_1", Policy: "p", Subject: "u1", Method: "kild", Issued: c.now().Unix()}
	if a := g.Checks("r", raw, withSession(browserGet("/"), k, s, c.now().Add(time.Hour)), ""); passes(a) {
		t.Fatal("a session issued before notBefore must not hold")
	}
	s.Issued = c.now().Unix() + 1
	if a := g.Checks("r", raw, withSession(browserGet("/"), k, s, c.now().Add(time.Hour)), ""); !passes(a) {
		t.Fatalf("a session issued at notBefore holds, got %+v", a)
	}
}

// Edge case 4: bypass and scope match the normalised path.
func TestBypassNormalised(t *testing.T) {
	g, raw, _, _ := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", Bypass: []string{"/healthz", "/webhooks/*"}})
	for path, bypass := range map[string]bool{
		"/healthz":                   true,
		"/healthz/":                  false, // exact means exact: a trailing slash asks
		"/webhooks":                  true,
		"/webhooks/github":           true,
		"/webhooks/../admin":         false,
		"/webhooks/%2E%2E/admin":     false,
		"/webhooks%2F..%2Fadmin":     false,
		"/webhooks%2fgithub":         false,
		"/healthz/../admin":          false,
		"//healthz/../../admin":      false,
		"/webhooks/a/../../admin":    false,
		"/%68ealthz":                 true,  // %68 is h: decoded once, as the app sees it
		"/webhooks/%5C..%5Cadmin":    false, // an app may read %5C as a separator
		"/webhooks/..\\admin":        false,
		"/webhooks/%252e%252e/admin": false,
		"/admin":                     false,
		"/healthzx":                  false,
		"/HEALTHZ":                   false,
		"/webhooksx/a":               false,
		"/./webhooks/./a":            true,
		"/webhooks/x/%2e%2e/%2e%2e":  false,
	} {
		a := g.Checks("r", raw, browserGet(path), "")
		if got := passes(a); got != bypass {
			t.Errorf("%s: passes=%v, want %v (%+v)", path, got, bypass, a)
		}
	}
	// Paths scope the policy the same way.
	g2, raw2, _, _ := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", Paths: []string{"/admin/*"}})
	for path, protected := range map[string]bool{"/admin": true, "/admin/x": true, "/public/../admin": true, "/%61dmin/x": true, "/admin%2Fx": true, "/x/..%5Cadmin": true, "/administrator": false, "/": false} {
		if got := !passes(g2.Checks("r", raw2, browserGet(path), "")); got != protected {
			t.Errorf("scope %s: protected=%v, want %v", path, got, protected)
		}
	}
}

// Edge case 5: programs, fetches and WebSocket upgrades get 401, never a redirect.
func TestExpiredSessionNoRedirectForPrograms(t *testing.T) {
	g, raw, k, c := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", MaxAge: 60})
	s := Session{Scope: "res_1", Policy: "p", Subject: "u1", Method: "password", Issued: c.now().Add(-2 * time.Minute).Unix()}
	expired := func(r router.GateRequest) router.GateRequest { return withSession(r, k, s, c.now().Add(time.Hour)) }

	page := g.Checks("r", raw, expired(browserGet("/dash?tab=1")), "")
	if page == nil || page.Status != http.StatusFound || page.Location != "/.kild/access/login?rd="+"%2Fdash%3Ftab%3D1" {
		t.Fatalf("a browser page load goes to sign in, got %+v", page)
	}
	ws := browserGet("/socket")
	ws.Header.Set("Upgrade", "websocket")
	ws.Header.Set("Connection", "Upgrade")
	fetch := browserGet("/api/x")
	fetch.Header.Set("Sec-Fetch-Mode", "cors")
	xhr := browserGet("/api/x")
	xhr.Header.Set("X-Requested-With", "XMLHttpRequest")
	post := browserGet("/form")
	post.Method = "POST"
	curl := router.GateRequest{Method: "GET", Host: "app.example.com", Path: "/", Header: http.Header{"User-Agent": {"curl/8.5"}, "Accept": {"*/*"}}}
	jsonReq := router.GateRequest{Method: "GET", Host: "app.example.com", Path: "/", Header: http.Header{"Accept": {"application/json"}}}
	for name, r := range map[string]router.GateRequest{"websocket": ws, "fetch": fetch, "xhr": xhr, "post": post, "curl": curl, "json": jsonReq} {
		a := g.Checks("r", raw, expired(r), "")
		if a == nil || a.Status != http.StatusUnauthorized || a.Location != "" || a.Headers["WWW-Authenticate"] == "" {
			t.Fatalf("%s: want 401 with WWW-Authenticate and no redirect, got %+v", name, a)
		}
		if !strings.Contains(a.Body, "expired") {
			t.Errorf("%s: the answer must say the session expired: %q", name, a.Body)
		}
	}
	if a := g.Checks("r", raw, expired(jsonReq), ""); a.Headers["Content-Type"] != "application/json" || !json.Valid([]byte(a.Body)) {
		t.Fatalf("Accept: json gets JSON: %+v", a)
	}
}

// Edge case 8: a valid session needs no core; with the core down a sign-in
// page answers 502 with a retry, and a router that cannot run the check
// refuses instead of serving the app.
func TestAccessFailsClosed(t *testing.T) {
	g, raw, k, c := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", MaxAge: 3600})
	s := Session{Scope: "res_1", Policy: "p", Subject: "u1", Method: "password", Issued: c.now().Unix()}
	if a := g.Checks("r", raw, withSession(browserGet("/"), k, s, c.now().Add(time.Hour)), ""); !passes(a) {
		t.Fatalf("a valid session passes on the router alone, got %+v", a)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens: the core is down
	rec := httptest.NewRecorder()
	Forward(&Config{Core: addr}, "203.0.113.9", "https").ServeHTTP(rec, httptest.NewRequest("GET", "/.kild/access/login?rd=%2F", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "Try again") {
		t.Fatalf("core down: want 502 with a retry, got %d %q", rec.Code, rec.Body.String())
	}

	// A config naming a check this router does not know, or one it cannot
	// read, refuses every request.
	for name, cfg := range map[string]Config{
		"unknown": {Version: 1, Checks: map[string]json.RawMessage{"access2": json.RawMessage(`{}`)}},
		"broken":  {Version: 1, Checks: map[string]json.RawMessage{AccessCheck: json.RawMessage(`{"addresses":["not-an-ip"]}`)}},
	} {
		a := g.Checks("r", cfgJSON(t, cfg), browserGet("/"), "")
		if a == nil || a.Status != http.StatusServiceUnavailable || !strings.Contains(a.Body, "Update the router") {
			t.Fatalf("%s: want 503 naming the fix, got %+v", name, a)
		}
	}
	if a := g.Checks("r", `{"v":1,"checks":`, browserGet("/"), ""); a == nil || a.Status != http.StatusServiceUnavailable {
		t.Fatalf("an unreadable gate config: want 503, got %+v", a)
	}
}

// Edge case 9: clocks within the leeway are fine; beyond it the answer names the clock.
func TestClockLeeway(t *testing.T) {
	ac := AccessConfig{Scope: "res_1", Policy: "p", MaxAge: 600, Leeway: 60}
	g, raw, k, c := accessGate(t, ac)
	at := func(issued time.Time) *router.GateAnswer {
		s := Session{Scope: "res_1", Policy: "p", Subject: "u1", Method: "password", Issued: issued.Unix()}
		return g.Checks("r", raw, withSession(browserGet("/"), k, s, issued.Add(600*time.Second)), "")
	}
	if a := at(c.now().Add(30 * time.Second)); !passes(a) {
		t.Fatalf("issued 30s ahead (core clock fast) is within the leeway, got %+v", a)
	}
	if a := at(c.now().Add(-630 * time.Second)); !passes(a) {
		t.Fatalf("expired 30s ago by the router's clock is within the leeway, got %+v", a)
	}
	if a := at(c.now().Add(-661 * time.Second)); passes(a) {
		t.Fatal("expired past the leeway must not hold")
	}
	s := Session{Scope: "res_1", Policy: "p", Subject: "u1", Method: "password", Issued: c.now().Add(2 * time.Minute).Unix()}
	h := withSession(browserGet("/"), k, s, c.now().Add(time.Hour)).Header
	cfg := ac
	if _, why := SessionOf([]Key{k}, &cfg, h, c.now()); !strings.Contains(why, "access.clock_leeway") || !strings.Contains(why, "NTP") {
		t.Fatalf("beyond the leeway the reason names the setting and the fix: %q", why)
	}
}

// Edge case 10: the router refuses an expired share link by its own config.
func TestShareExpiresWithoutCore(t *testing.T) {
	g, raw, k, c := accessGate(t, AccessConfig{Scope: "share:shr_1", Policy: "s1", Open: true, Expires: time.Now().Add(time.Minute).Unix()})
	if a := g.Checks("r", raw, browserGet("/"), ""); !passes(a) || a.Tag != "access:share" {
		t.Fatalf("an open link passes before it expires, got %+v", a)
	}
	c.add(time.Minute)
	s := Session{Scope: "share:shr_1", Policy: "s1", Subject: "share", Method: "share", Issued: c.now().Unix()}
	a := g.Checks("r", raw, withSession(browserGet("/"), k, s, c.now().Add(time.Hour)), "")
	if a == nil || a.Status != http.StatusGone || !strings.Contains(a.Body, "expired") {
		t.Fatalf("an expired link refuses even a valid pass, got %+v", a)
	}
	// A link with a password sends browsers to the share page, not the login page.
	g2, raw2, _, _ := accessGate(t, AccessConfig{Scope: "share:shr_2", Policy: "s2", Expires: time.Now().Add(time.Hour).Unix()})
	if a := g2.Checks("r", raw2, browserGet("/x"), ""); a == nil || !strings.HasPrefix(a.Location, "/.kild/access/share?rd=") {
		t.Fatalf("a password link goes to the share page, got %+v", a)
	}
}

// Edge case 15: client-sent identity headers never reach the app.
func TestIdentityHeadersStripped(t *testing.T) {
	d, err := NewIdentityKey()
	if err != nil {
		t.Fatal(err)
	}
	g, raw, k, c := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", MaxAge: 3600, Bypass: []string{"/healthz"},
		Identity: &IdentityKey{ID: "kid1", D: d, Issuer: "https://kild.example.com", Lifetime: 300}})
	forged := func(r router.GateRequest) router.GateRequest {
		for _, h := range IdentityHeaders {
			r.Header.Set(h, "admin")
		}
		return r
	}
	// Bypassed: carries on with the forged headers removed.
	a := g.Checks("r", raw, forged(browserGet("/healthz")), "")
	if a == nil || a.Status != 0 {
		t.Fatalf("bypass carries on, got %+v", a)
	}
	for _, h := range IdentityHeaders {
		if v, ok := a.Request[h]; !ok || v != "" {
			t.Errorf("bypass: %s must be removed, got %q %v", h, v, ok)
		}
	}
	// Signed in: the headers carry the real identity, and the token verifies.
	s := Session{Scope: "res_1", Policy: "p", Subject: "usr_1", Email: "ana@example.com", Method: "kild", Issued: c.now().Unix()}
	a = g.Checks("r", raw, forged(withSession(browserGet("/"), k, s, c.now().Add(time.Hour))), "")
	if a == nil || a.Request[HeaderUser] != "usr_1" || a.Request[HeaderEmail] != "ana@example.com" {
		t.Fatalf("signed in: identity headers, got %+v", a)
	}
	jwk, err := PublicJWK("kid1", d)
	if err != nil {
		t.Fatal(err)
	}
	claims := verifyJWT(t, a.Request[HeaderIdentity], jwk)
	if claims["sub"] != "usr_1" || claims["aud"] != "res_1" || claims["iss"] != "https://kild.example.com" || claims["host"] != "app.example.com" {
		t.Fatalf("identity claims: %v", claims)
	}
	if exp, iat := claims["exp"].(float64), claims["iat"].(float64); exp-iat != 300 {
		t.Fatalf("identity lifetime: %v", exp-iat)
	}
}

func verifyJWT(t *testing.T, tok string, jwk JWK) map[string]any {
	t.Helper()
	p := strings.Split(tok, ".")
	if len(p) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	dec := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var hdr map[string]string
	if err := json.Unmarshal(dec(p[0]), &hdr); err != nil || hdr["alg"] != "ES256" || hdr["kid"] != jwk.Kid {
		t.Fatalf("header %v %v", hdr, err)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, dec(jwk.X)...), dec(jwk.Y)...))
	if err != nil {
		t.Fatalf("the published key is not a P-256 point: %v", err)
	}
	sig := dec(p[2])
	sum := sha256.Sum256([]byte(p[0] + "." + p[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("the identity token does not verify with the published key")
	}
	var claims map[string]any
	if err := json.Unmarshal(dec(p[1]), &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

// Edge case 16 (router half): only the hash is in the route config; the
// token itself lets a program in and is removed before the app.
func TestMachineTokenHashed(t *testing.T) {
	const tok = "kat_0123456789abcdef"
	g, raw, _, _ := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", Tokens: []AccessToken{{ID: "t1", Name: "ci", Hash: HashToken(tok)}}})
	if strings.Contains(raw, tok) {
		t.Fatal("the route config must not hold the token")
	}
	req := func(auth string) router.GateRequest {
		return router.GateRequest{Method: "POST", Host: "app.example.com", Path: "/api", Header: http.Header{"Authorization": {auth}}}
	}
	a := g.Checks("r", raw, req("Bearer "+tok), "")
	if !passes(a) || a.Request[HeaderUser] != "token:ci" || a.Request["Authorization"] != "" {
		t.Fatalf("a valid token passes and is stripped, got %+v", a)
	}
	if _, ok := a.Request["Authorization"]; !ok {
		t.Fatal("Authorization must be removed, not left")
	}
	for _, bad := range []string{"Bearer kat_wrong", "Basic " + tok, "Bearer ", tok} {
		if a := g.Checks("r", raw, req(bad), ""); passes(a) || a.Status != http.StatusUnauthorized {
			t.Fatalf("%q: want 401, got %+v", bad, a)
		}
	}
}

// Edge case 18: a route without an access check is public.
func TestNoPolicyIsPublic(t *testing.T) {
	g := New()
	if a := g.Checks("r", cfgJSON(t, Config{Version: 1, Resource: "res_1"}), browserGet("/"), ""); a != nil {
		t.Fatalf("no checks: nil, got %+v", a)
	}
	if HasAccess(cfgJSON(t, Config{Version: 1})) || HasAccess("") {
		t.Fatal("HasAccess without the check")
	}
}

func TestAddressesAndTailscale(t *testing.T) {
	g, raw, _, _ := accessGate(t, AccessConfig{Scope: "res_1", Policy: "p", Addresses: []string{"10.0.0.0/8", "2001:db8::1"}, Tailscale: []string{"@corp.com"}})
	r := browserGet("/")
	for ip, ok := range map[string]bool{"10.1.2.3": true, "::ffff:10.1.2.3": true, "2001:db8::1": true, "11.0.0.1": false, "bad": false} {
		r.IP = ip
		if got := passes(g.Checks("r", raw, r, "")); got != ok {
			t.Errorf("address %s: %v", ip, got)
		}
	}
	r.IP = "198.51.100.1"
	for login, ok := range map[string]bool{"ana@corp.com": true, "ANA@Corp.com": true, "ana@evilcorp.com": false, "": false} {
		r.Header = r.Header.Clone()
		r.Header.Set(TailscaleLogin, login)
		if got := passes(g.Checks("r", raw, r, "")); got != ok {
			t.Errorf("tailnet login %q: %v", login, got)
		}
	}
}
