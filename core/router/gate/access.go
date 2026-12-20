package gate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/router"
)

// The access check (D199): optional sign-in in front of a service, and the
// pass of a temporary share link, checked here at the router with no call to
// the core. Its config is gate_json's checks.access (AccessConfig), written
// by core/access. A request passes with a valid session cookie, a machine
// token or an allowed address; a bypass path or a path outside the policy's
// scope passes without one. Anything else is sent to the core's sign-in
// page (a browser loading a page) or refused with 401 (programs, fetches,
// WebSocket upgrades), the way oauth2-proxy answers API routes
// (https://oauth2-proxy.github.io/oauth2-proxy/features/endpoints).
//
// The service gets X-Kild-User, X-Kild-Email and X-Kild-Identity (an ES256
// JWT, as Google IAP's x-goog-iap-jwt-assertion and Pomerium's
// X-Pomerium-Jwt-Assertion are: https://docs.cloud.google.com/iap/docs/signed-headers-howto);
// the same headers from a client are always removed on a protected route.

// Access cookies and headers.
const (
	AccessCookie   = "kild_access" // a signed-in visitor, or a share link's pass
	HeaderUser     = "X-Kild-User"
	HeaderEmail    = "X-Kild-Email"
	HeaderIdentity = "X-Kild-Identity"
	// TailscaleLogin is the header tailscaled's serve sets with the tailnet
	// user's login on requests from the tailnet (Tailscale KB 1312).
	TailscaleLogin = "Tailscale-User-Login"
)

// IdentityHeaders are set only by the access check, never by a client.
var IdentityHeaders = []string{HeaderUser, HeaderEmail, HeaderIdentity}

// AccessCheck is the name of the access check in gate_json's checks.
const AccessCheck = "access"

// AccessConfig is one route's access check.
type AccessConfig struct {
	// Scope is what a session is for: the resource id, or "share:<id>".
	Scope string `json:"scope"`
	// Policy is a digest of the policy: a changed policy ends every session.
	Policy string `json:"policy"`
	// NotBefore (unix seconds): sessions issued before it go back through
	// the core once (sign everyone out, a membership change).
	NotBefore int64 `json:"notBefore,omitempty"`
	MaxAge    int   `json:"maxAge" doc:"Seconds a session lasts (access.session.max_age or the policy's)."`
	Leeway    int   `json:"leeway" doc:"Seconds of clock difference between router and core accepted (access.clock_leeway)."`
	// Hosts and Paths scope the policy (empty: every host, every path).
	Hosts []string `json:"hosts,omitempty"`
	Paths []string `json:"paths,omitempty"`
	// Bypass paths pass without a session (/healthz, /webhooks/*).
	Bypass    []string      `json:"bypass,omitempty"`
	Addresses []string      `json:"addresses,omitempty" doc:"CIDRs that pass without signing in."`
	Tokens    []AccessToken `json:"tokens,omitempty" doc:"Machine tokens: SHA-256 of each, compared in constant time."`
	// Tailscale lets in tailnet users whose login matches (exact or @domain;
	// "*" any), read from Tailscale-User-Login. Set only on routes of an n/ts
	// exposure, whose origin front is the only way in (D140).
	Tailscale []string `json:"tailscale,omitempty"`
	// Open: a share link with no password and no use limit lets everyone in
	// until Expires.
	Open bool `json:"open,omitempty"`
	// Expires (unix seconds): a share link refuses every request after it,
	// even when the core is down.
	Expires  int64        `json:"expires,omitempty"`
	Identity *IdentityKey `json:"identity,omitempty" doc:"Signs X-Kild-Identity; nil: no identity token."`
}

// AccessToken is a machine token as a router holds it.
type AccessToken struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Hash string `json:"hash" doc:"hex SHA-256 of the token."`
}

// IdentityKey is the project's ES256 key for X-Kild-Identity.
type IdentityKey struct {
	ID       string `json:"kid"`
	D        []byte `json:"d" doc:"The P-256 private scalar (base64 in JSON)."`
	Issuer   string `json:"iss"`
	Lifetime int    `json:"ttl" doc:"Seconds an identity token is valid."`
}

// HashToken is how a machine token is stored and compared.
func HashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

// Session is an access cookie's payload.
type Session struct {
	Scope   string // AccessConfig.Scope
	Policy  string // AccessConfig.Policy when issued
	Subject string // user id, email, tailnet login, "share"
	Email   string
	Method  string // password, email, kild, sso, tailscale, share
	Issued  int64  // unix seconds (the core's clock)
}

// String encodes it ("a1|scope|policy|subject|email|method|issued"); the
// fields are escaped so a "|" in an email cannot shift them.
func (s Session) String() string {
	e := url.PathEscape
	return "a1|" + e(s.Scope) + "|" + e(s.Policy) + "|" + e(s.Subject) + "|" + e(s.Email) + "|" + e(s.Method) + "|" + strconv.FormatInt(s.Issued, 10)
}

// ParseSession decodes a session payload.
func ParseSession(v string) (Session, bool) {
	p := strings.Split(v, "|")
	if len(p) != 7 || p[0] != "a1" {
		return Session{}, false
	}
	var f [5]string
	for i := range f {
		u, err := url.PathUnescape(p[i+1])
		if err != nil {
			return Session{}, false
		}
		f[i] = u
	}
	n, err := strconv.ParseInt(p[6], 10, 64)
	if err != nil {
		return Session{}, false
	}
	return Session{Scope: f[0], Policy: f[1], Subject: f[2], Email: f[3], Method: f[4], Issued: n}, true
}

// SessionOf verifies a request's access cookie for cfg at now: the payload,
// and why it does not hold ("" when it does). A session issued before
// NotBefore, or for another policy, does not hold.
func SessionOf(keys []Key, cfg *AccessConfig, h http.Header, now time.Time) (Session, string) {
	hr := http.Request{Header: h}
	ck, err := hr.Cookie(AccessCookie)
	if err != nil || ck.Value == "" {
		return Session{}, "no session"
	}
	leeway := time.Duration(max(cfg.Leeway, 0)) * time.Second
	// The core signs with its clock; the router checks with its own, so
	// expiry is judged leeway later (the core adds no leeway of its own).
	payload, _, ok := Verify(keys, ck.Value, now.Add(-leeway))
	if !ok {
		return Session{}, "the session expired or was not signed by Kild"
	}
	s, ok := ParseSession(payload)
	switch {
	case !ok || s.Scope != cfg.Scope:
		return Session{}, "the session is for another service"
	case s.Policy != cfg.Policy:
		return s, "the service's access policy changed"
	case s.Issued > now.Add(leeway).Unix():
		return s, fmt.Sprintf("the session was issued %ds in the future: the clocks of this router and Kild's server differ by more than access.clock_leeway (%ds); sync both with NTP", s.Issued-now.Unix(), cfg.Leeway)
	case s.Issued < cfg.NotBefore:
		return s, "the session was ended (signed out, or membership changed)"
	case cfg.MaxAge > 0 && now.Add(-leeway).Unix() >= s.Issued+int64(cfg.MaxAge):
		return s, "the session expired"
	}
	return s, ""
}

func init() {
	RegisterCheck(AccessCheck, OrderAccess, func(raw json.RawMessage) (Check, error) {
		var c AccessConfig
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		a := &accessCheck{cfg: c}
		for _, s := range c.Addresses {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				a, err := netip.ParseAddr(s)
				if err != nil {
					return nil, fmt.Errorf("address %q is not an address or CIDR", s)
				}
				p = netip.PrefixFrom(a, a.BitLen())
			}
			a.nets = append(a.nets, p.Masked())
		}
		if c.Identity != nil && len(c.Identity.D) > 0 {
			k, err := ecdsaKey(c.Identity.D)
			if err != nil {
				return nil, err
			}
			a.key = k
		}
		return a, nil
	})
}

// HasAccess reports whether a gate config carries the access check.
func HasAccess(raw string) bool {
	c, err := Parse(raw)
	return err == nil && c != nil && c.Checks[AccessCheck] != nil
}

type accessCheck struct {
	cfg  AccessConfig
	nets []netip.Prefix
	key  *ecdsa.PrivateKey
}

// strip is the answer that lets a request carry on without an identity.
func strip() *router.GateAnswer {
	h := map[string]string{}
	for _, k := range IdentityHeaders {
		h[k] = ""
	}
	return &router.GateAnswer{Request: h}
}

func (a *accessCheck) Decide(r *Request) *router.GateAnswer {
	c := &a.cfg
	now := r.Now
	if c.Expires > 0 && now.Unix() >= c.Expires {
		return accessRefuse(r.GateRequest, http.StatusGone, "expired", "this share link has expired. Ask the person who sent it for a new one.")
	}
	if !a.inScope(r.Host, r.Path) || a.bypassed(r.Path) {
		return strip()
	}
	if a.address(r.IP) {
		return a.pass(r, Session{Subject: "address:" + r.IP, Method: "address"})
	}
	if tok, ok := bearer(r.Header); ok {
		h := HashToken(tok)
		for _, t := range c.Tokens {
			if subtle.ConstantTimeCompare([]byte(h), []byte(t.Hash)) == 1 {
				ans := a.pass(r, Session{Subject: "token:" + t.Name, Method: "token"})
				ans.Request["Authorization"] = "" // Kild's token is not the app's business
				return ans
			}
		}
	}
	if login := strings.ToLower(strings.TrimSpace(r.Header.Get(TailscaleLogin))); login != "" && MatchLogin(c.Tailscale, login) {
		return a.pass(r, Session{Subject: login, Email: login, Method: "tailscale"})
	}
	if c.Open {
		return a.pass(r, Session{Subject: "share", Method: "share"})
	}
	var why string
	if r.Config != nil {
		var s Session
		if s, why = SessionOf(r.Config.Keys, c, r.Header, now); why == "" {
			return a.pass(r, s)
		}
	}
	return a.signIn(r, why)
}

// MatchLogin reports whether a login (an email-like name) is on a list of
// exact logins, @domains and "*".
func MatchLogin(list []string, login string) bool {
	login = strings.ToLower(login)
	for _, l := range list {
		l = strings.ToLower(strings.TrimSpace(l))
		if l == "*" || l == login || strings.HasPrefix(l, "@") && strings.HasSuffix(login, l) {
			return true
		}
	}
	return false
}

func bearer(h http.Header) (string, bool) {
	scheme, tok, ok := strings.Cut(h.Get("Authorization"), " ")
	tok = strings.TrimSpace(tok)
	return tok, ok && strings.EqualFold(scheme, "Bearer") && tok != ""
}

func (a *accessCheck) address(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, n := range a.nets {
		if n.Contains(addr) {
			return true
		}
	}
	return false
}

// CleanPath is the path a policy matches: percent-decoded once, dot
// segments resolved, a trailing slash kept. An encoded slash (%2F) or
// backslash stays distinct, so /webhooks%2F..%2Fadmin never looks like a
// path under /webhooks/ (oauth2-proxy matches the decoded path too).
func CleanPath(p string) string {
	if p == "" {
		return "/"
	}
	parts := strings.Split(p, "/")
	for i, s := range parts {
		s = strings.NewReplacer("%2f", "%252F", "%2F", "%252F", "%5c", "%255C", "%5C", "%255C").Replace(s)
		if u, err := url.PathUnescape(s); err == nil {
			parts[i] = u
		}
	}
	out := path.Clean("/" + strings.Join(parts, "/"))
	if strings.HasSuffix(p, "/") && out != "/" {
		out += "/"
	}
	return out
}

// MatchPath matches a cleaned path against a pattern: /exact, /prefix/*
// (the prefix and everything under it) or /prefix/ (the same).
func MatchPath(pattern, p string) bool {
	pattern = strings.TrimSpace(pattern)
	switch {
	case pattern == "" || pattern == "/*" || pattern == "*":
		return pattern != ""
	case strings.HasSuffix(pattern, "/*"):
		base := strings.TrimSuffix(pattern, "/*")
		return p == base || strings.HasPrefix(p, base+"/")
	case strings.HasSuffix(pattern, "/"):
		return p == strings.TrimSuffix(pattern, "/") || strings.HasPrefix(p, pattern)
	}
	return p == pattern
}

// ambiguous reports a path an app may read differently from the router: an
// encoded slash or backslash, a backslash, or an encoded percent (decoded
// twice by some stacks). Such a path is always in scope and never bypassed.
func ambiguous(p string) bool {
	l := strings.ToLower(p)
	return strings.Contains(l, "%2f") || strings.Contains(l, "%5c") || strings.Contains(l, "%25") || strings.Contains(p, "\\")
}

func (a *accessCheck) inScope(host, p string) bool {
	if len(a.cfg.Hosts) > 0 {
		host = strings.ToLower(host)
		found := false
		for _, h := range a.cfg.Hosts {
			if strings.EqualFold(h, host) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	if len(a.cfg.Paths) == 0 || ambiguous(p) {
		return true
	}
	cp := CleanPath(p)
	for _, pat := range a.cfg.Paths {
		if MatchPath(pat, cp) {
			return true
		}
	}
	return false
}

func (a *accessCheck) bypassed(p string) bool {
	if ambiguous(p) {
		return false
	}
	cp := CleanPath(p)
	for _, pat := range a.cfg.Bypass {
		if MatchPath(pat, cp) {
			return true
		}
	}
	return false
}

// pass lets the request carry on with the visitor's identity.
func (a *accessCheck) pass(r *Request, s Session) *router.GateAnswer {
	ans := strip()
	ans.Tag = "access:" + s.Method
	ans.Request[HeaderUser] = s.Subject
	ans.Request[HeaderEmail] = s.Email
	if a.key != nil {
		if tok, err := a.identity(s, r.Host, r.Now); err == nil {
			ans.Request[HeaderIdentity] = tok
		}
	}
	return ans
}

// signIn answers a request without a valid session: a browser loading a
// page goes to the sign-in page (silently renewed there when it can be);
// anything else gets 401, since a program cannot sign in.
func (a *accessCheck) signIn(r *Request, why string) *router.GateAnswer {
	reserved := router.DefaultReserved
	if r.Config != nil {
		reserved = r.Config.ReservedPath()
	}
	page := reserved + "/access/login"
	if strings.HasPrefix(a.cfg.Scope, "share:") {
		page = reserved + "/access/share"
	}
	g := r.GateRequest
	upgrade := strings.EqualFold(g.Header.Get("Upgrade"), "websocket") || strings.Contains(strings.ToLower(g.Header.Get("Connection")), "upgrade")
	if (g.Method == "GET" || g.Method == "HEAD") && !upgrade && router.IsBrowser(g.Header.Get("User-Agent"), g.Header.Get("Accept")) &&
		g.Header.Get("Sec-Fetch-Mode") != "cors" && g.Header.Get("X-Requested-With") == "" {
		rd := g.Path
		if g.Query != "" {
			rd += "?" + g.Query
		}
		return &router.GateAnswer{Status: http.StatusFound, Location: page + "?rd=" + url.QueryEscape(rd), Tag: "access:sign_in",
			Headers: map[string]string{"Cache-Control": "no-store"}}
	}
	if why == "" {
		why = "no session"
	}
	return accessRefuse(g, http.StatusUnauthorized, "sign_in_required",
		"this service needs you to sign in ("+why+"). Open it in a browser to sign in, or send a machine token as Authorization: Bearer <token> (Access settings › Machine tokens).")
}

func accessRefuse(g router.GateRequest, status int, code, msg string) *router.GateAnswer {
	h := map[string]string{"Cache-Control": "no-store"}
	body := "Kild: " + msg + "\n"
	if status == http.StatusUnauthorized {
		h["WWW-Authenticate"] = `Bearer realm="kild"`
	}
	if strings.Contains(g.Header.Get("Accept"), "json") {
		h["Content-Type"] = "application/json"
		b, _ := json.Marshal(map[string]string{"error": code, "message": msg})
		body = string(b) + "\n"
	} else {
		h["Content-Type"] = "text/plain; charset=utf-8"
	}
	return &router.GateAnswer{Status: status, Headers: h, Body: body, Tag: "access:" + code}
}

// ---- X-Kild-Identity ----

func ecdsaKey(d []byte) (*ecdsa.PrivateKey, error) {
	k, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
	if err != nil {
		return nil, fmt.Errorf("identity key is not a P-256 private key: %w", err)
	}
	return k, nil
}

// NewIdentityKey makes a P-256 private key, as its raw 32-byte scalar.
func NewIdentityKey() ([]byte, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return k.Bytes()
}

// JWK is a public key as JSON Web Key Sets publish it (RFC 7517).
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

// PublicJWK is the public half of an identity key.
func PublicJWK(kid string, d []byte) (JWK, error) {
	k, err := ecdsaKey(d)
	if err != nil {
		return JWK{}, err
	}
	pt, err := k.PublicKey.Bytes() // 0x04 || X || Y
	if err != nil || len(pt) != 65 {
		return JWK{}, fmt.Errorf("identity key: public point: %v", err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return JWK{Kty: "EC", Crv: "P-256", X: enc(pt[1:33]), Y: enc(pt[33:]), Kid: kid, Alg: "ES256", Use: "sig"}, nil
}

// identity signs a short-lived token (JWT, ES256) naming the visitor.
func (a *accessCheck) identity(s Session, host string, now time.Time) (string, error) {
	id := a.cfg.Identity
	ttl := id.Lifetime
	if ttl <= 0 {
		ttl = 300
	}
	hdr, _ := json.Marshal(map[string]string{"alg": "ES256", "typ": "JWT", "kid": id.ID})
	claims, _ := json.Marshal(map[string]any{"iss": id.Issuer, "aud": a.cfg.Scope, "sub": s.Subject, "email": s.Email, "method": s.Method,
		"host": host, "iat": now.Unix(), "nbf": now.Unix() - int64(max(a.cfg.Leeway, 0)), "exp": now.Unix() + int64(ttl)})
	enc := base64.RawURLEncoding.EncodeToString
	signing := enc(hdr) + "." + enc(claims)
	sum := sha256.Sum256([]byte(signing))
	r, sv, err := ecdsa.Sign(rand.Reader, a.key, sum[:])
	if err != nil {
		return "", err
	}
	sig := append(r.FillBytes(make([]byte, 32)), sv.FillBytes(make([]byte, 32))...)
	return signing + "." + enc(sig), nil
}
