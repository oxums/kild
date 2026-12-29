package sso_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/teams/teamstest"
)

var _ sso.Store = (*sqlite.Store)(nil)

// ---- a local OpenID provider: discovery, JWKS, PKCE-checking token endpoint ----

type grant struct {
	challenge, nonce, redirect string
	claims                     map[string]any
}

type idp struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	mu     sync.Mutex
	codes  map[string]grant
	mutate func(map[string]any) // changes the ID token's claims (attacks)
}

const clientID, clientSecret = "kild-test", "s3cret-value"

func newIDP(t *testing.T) *idp {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{t: t, key: key, codes: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		u := p.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": u, "authorization_endpoint": u + "/authorize", "token_endpoint": u + "/token",
			"jwks_uri": u + "/jwks", "userinfo_endpoint": u + "/userinfo", "code_challenge_methods_supported": []string{"S256"},
			"id_token_signing_alg_values_supported": []string{"RS256"}, "authorization_response_iss_parameter_supported": true})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", p.token)
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// authorize plays the provider's login page: it checks the request and returns a code.
func (p *idp) authorize(authURL string, claims map[string]any) (code, state string) {
	p.t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		p.t.Fatal(err)
	}
	q := u.Query()
	if q.Get("client_id") != clientID || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" ||
		!strings.Contains(q.Get("scope"), "openid") || q.Get("response_type") != "code" {
		p.t.Fatalf("bad authorization request: %s", authURL)
	}
	code = rand.Text()
	p.mu.Lock()
	p.codes[code] = grant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirect: q.Get("redirect_uri"), claims: claims}
	p.mu.Unlock()
	return code, q.Get("state")
}

func (p *idp) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id, sec, ok := r.BasicAuth()
	if !ok {
		id, sec = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	p.mu.Lock()
	g, found := p.codes[r.PostForm.Get("code")]
	delete(p.codes, r.PostForm.Get("code"))
	p.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	switch {
	case id != clientID || sec != clientSecret:
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
		return
	case !found || g.redirect != r.PostForm.Get("redirect_uri") || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge:
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}
	c := map[string]any{"iss": p.srv.URL, "aud": clientID, "nonce": g.nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix()}
	for k, v := range g.claims {
		c[k] = v
	}
	if p.mutate != nil {
		p.mutate(c)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-" + r.PostForm.Get("code"), "token_type": "Bearer", "expires_in": 300, "id_token": p.sign(c)})
}

func (p *idp) sign(claims map[string]any) string {
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: p.key, KeyID: "k1"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		p.t.Fatal(err)
	}
	b, _ := json.Marshal(claims)
	obj, err := s.Sign(b)
	if err != nil {
		p.t.Fatal(err)
	}
	out, _ := obj.CompactSerialize()
	return out
}

// ---- fixture ----

type fx struct {
	*teamstest.Env
	svc *sso.Service
	idp *idp
	now time.Time
	gh  *fakeGitHub
}

func setup(t *testing.T) *fx {
	f := &fx{Env: teamstest.New(t), idp: newIDP(t), now: time.Now()}
	f.gh = newGitHub(t)
	f.svc = sso.New(sso.Options{Store: f.St, Config: f.Cfg, Auth: f.Auth, Authz: f.Authz, Now: func() time.Time { return f.now },
		GitHubApp: func(ctx context.Context, id string) (*sso.GitHubApp, error) {
			return &sso.GitHubApp{ClientID: "Iv1.app", ClientSecret: "gh-secret", WebURL: f.gh.srv.URL, APIURL: f.gh.srv.URL}, nil
		}})
	f.Auth.PasswordPolicy = f.svc.PasswordPolicy
	return f
}

func (f *fx) provider(t *testing.T, mod func(*sso.ProviderInput)) *domain.SSOProvider {
	t.Helper()
	in := sso.ProviderInput{Kind: domain.SSOOIDC, Name: "Corp", Issuer: f.idp.srv.URL, ClientID: clientID, ClientSecret: clientSecret, Enabled: true, AutoCreate: true}
	if mod != nil {
		mod(&in)
	}
	pv, err := f.svc.CreateProvider(f.Ctx(f.Owner), f.P(t, f.Owner), in)
	if err != nil {
		t.Fatal(err)
	}
	return pv
}

var req = httptest.NewRequest(http.MethodGet, "https://kild.test/v1/sso/x/start", nil)

// login runs a whole sign-in: start, the provider's page, the callback.
func (f *fx) login(t *testing.T, pv *domain.SSOProvider, claims map[string]any, link string) (*sso.Result, error) {
	t.Helper()
	authURL, cookie, err := f.svc.Start(context.Background(), req, pv.ID, "/projects", link)
	if err != nil {
		t.Fatal(err)
	}
	code, state := f.idp.authorize(authURL, claims)
	return f.svc.Callback(context.Background(), pv.ID, url.Values{"code": {code}, "state": {state}, "iss": {f.idp.srv.URL}}, cookie, auth.Meta{IP: "192.0.2.1"})
}

func code(err error) string {
	var p interface {
		Problem() (int, string, string, string)
	}
	if errors.As(err, &p) {
		_, c, _, _ := p.Problem()
		return c
	}
	return ""
}

func wantCode(t *testing.T, err error, c string) {
	t.Helper()
	if code(err) != c {
		t.Fatalf("want %s, got %v", c, err)
	}
}

func audited(t *testing.T, f *fx, action string) bool {
	l, err := f.St.ListAudit(context.Background(), audit.Filter{Action: action}, store.Page{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return len(l.Items) > 0
}

func alice(extra ...any) map[string]any {
	c := map[string]any{"sub": "alice-1", "email": "alice@corp.test", "email_verified": true, "name": "Alice"}
	for i := 0; i+1 < len(extra); i += 2 {
		c[extra[i].(string)] = extra[i+1]
	}
	return c
}

// ---- tests ----

func TestProviderValidation(t *testing.T) {
	f := setup(t)
	ctx, owner := f.Ctx(f.Owner), f.P(t, f.Owner)
	cases := map[string]sso.ProviderInput{
		"plain http issuer": {Kind: domain.SSOOIDC, Name: "x", Issuer: "http://idp.example.com", ClientID: "c", ClientSecret: "s"},
		"no client id":      {Kind: domain.SSOOIDC, Name: "x", Issuer: f.idp.srv.URL, ClientSecret: "s"},
		"no secret":         {Kind: domain.SSOOIDC, Name: "x", Issuer: f.idp.srv.URL, ClientID: "c"},
		"bad mapping":       {Kind: domain.SSOOIDC, Name: "x", Issuer: f.idp.srv.URL, ClientID: "c", ClientSecret: "s", Mappings: []domain.GroupMapping{{Group: "g", Scope: "instance", Role: "owner"}}},
		"github no app":     {Kind: domain.SSOGitHub, Name: "GitHub"},
	}
	for name, in := range cases {
		if _, err := f.svc.CreateProvider(ctx, owner, in); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err := f.svc.CreateProvider(ctx, owner, sso.ProviderInput{Kind: domain.SSOOIDC, Name: "x", Issuer: "http://127.0.0.1:1", ClientID: "c", ClientSecret: "s"})
	wantCode(t, err, "sso_discovery_failed")
	if _, err := f.svc.CreateProvider(ctx, f.P(t, f.User), sso.ProviderInput{Kind: domain.SSOOIDC, Name: "x", Issuer: f.idp.srv.URL, ClientID: "c", ClientSecret: "s"}); err == nil {
		t.Fatal("a user added a provider")
	}
	pv := f.provider(t, nil)
	if pv.ClientSecret == "" || strings.Contains(pv.ClientSecret, clientSecret) {
		t.Fatalf("secret not sealed: %q", pv.ClientSecret)
	}
	d, err := f.svc.Test(ctx, pv, "https://kild.test/cb")
	if err != nil || d.TokenEndpoint != f.idp.srv.URL+"/token" || !d.IssParameter {
		t.Fatalf("test: %+v %v", d, err)
	}
	pub, _ := f.svc.Public(ctx)
	if len(pub) != 1 || pub[0].ID != pv.ID {
		t.Fatalf("public: %+v", pub)
	}
}

func TestOIDCSignIn(t *testing.T) {
	f := setup(t)
	pv := f.provider(t, nil)
	res, err := f.login(t, pv, alice(), "")
	if err != nil || !res.Created || res.Cookie == "" || res.Principal.User.Email != "alice@corp.test" || res.Redirect != "/projects" {
		t.Fatalf("first sign-in: %+v %v", res, err)
	}
	again, err := f.login(t, pv, alice("email", "renamed@corp.test"), "")
	if err != nil || again.Created || again.Principal.User.ID != res.Principal.User.ID {
		t.Fatalf("returning user is found by subject: %+v %v", again, err)
	}
	if !audited(t, f, "auth.sso_signed_in") {
		t.Fatal("not audited")
	}
	if p, err := f.Auth.AuthenticateSecret(context.Background(), res.Cookie, "192.0.2.1"); err != nil || p.User.ID != res.Principal.User.ID {
		t.Fatalf("session does not work: %v", err)
	}
	if sso.SafeRedirect("//evil.test/x") != "/" || sso.SafeRedirect("https://evil.test") != "/" || sso.SafeRedirect("/\\evil") != "/" || sso.SafeRedirect("/\t/evil.test") != "/" || sso.SafeRedirect("/ok?a=1") != "/ok?a=1" {
		t.Fatal("open redirect")
	}
}

func TestCallbackAttacks(t *testing.T) {
	f := setup(t)
	pv := f.provider(t, nil)
	ctx := context.Background()
	start := func() (string, string, string) {
		authURL, cookie, err := f.svc.Start(ctx, req, pv.ID, "/", "")
		if err != nil {
			t.Fatal(err)
		}
		code, state := f.idp.authorize(authURL, alice())
		return code, state, cookie
	}
	cb := func(key, code, state, cookie, iss string) error {
		_, err := f.svc.Callback(ctx, key, url.Values{"code": {code}, "state": {state}, "iss": {iss}}, cookie, auth.Meta{})
		return err
	}
	iss := f.idp.srv.URL

	c, s, _ := start()
	wantCode(t, cb(pv.ID, c, s, "other-browser", iss), "sso_state_mismatch")
	if err := cb(pv.ID, c, s, s, iss); err != nil { // a forged try does not cancel the real one
		t.Fatalf("the real browser after a forged try: %v", err)
	}
	wantCode(t, cb(pv.ID, c, s, s, iss), "sso_state_mismatch") // one use

	c, s, k := start()
	wantCode(t, cb("sso_other", c, s, k, iss), "sso_mixup")
	c, s, k = start()
	wantCode(t, cb(pv.ID, c, s, k, "https://evil.test"), "sso_mixup")

	c, s, k = start()
	f.now = f.now.Add(11 * time.Minute)
	wantCode(t, cb(pv.ID, c, s, k, iss), "sso_state_mismatch")
	f.now = time.Now()

	_, err := f.svc.Callback(ctx, pv.ID, url.Values{"error": {"access_denied"}, "error_description": {"user said no"}}, "", auth.Meta{})
	wantCode(t, err, "sso_denied")

	for name, m := range map[string]func(map[string]any){
		"nonce":    func(c map[string]any) { c["nonce"] = "replayed" },
		"audience": func(c map[string]any) { c["aud"] = "another-app" },
		"expired":  func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
		"issuer":   func(c map[string]any) { c["iss"] = "https://evil.test" },
	} {
		f.idp.mutate = m
		c, s, k = start()
		err := cb(pv.ID, c, s, k, iss)
		if want := map[bool]string{true: "sso_bad_nonce", false: "sso_bad_id_token"}[name == "nonce"]; code(err) != want {
			t.Errorf("%s: want %s, got %v", name, want, err)
		}
	}
	f.idp.mutate = nil

	// A code from one flow cannot finish another: the verifier differs (PKCE).
	c1, _, _ := start()
	_, s2, k2 := start()
	wantCode(t, cb(pv.ID, c1, s2, k2, iss), "sso_exchange_failed")
}

func TestAccountLinkingRules(t *testing.T) {
	f := setup(t)
	pv := f.provider(t, nil)
	// An existing account is linked only by a verified address.
	_, err := f.login(t, pv, map[string]any{"sub": "u-1", "email": f.User.Email, "email_verified": false}, "")
	wantCode(t, err, "sso_unverified_link")
	res, err := f.login(t, pv, map[string]any{"sub": "u-1", "email": f.User.Email, "email_verified": "true"}, "")
	if err != nil || res.Principal.User.ID != f.User.ID || res.Created {
		t.Fatalf("verified link: %+v %v", res, err)
	}
	f.Set(t, config.Ref{Scope: config.ScopeInstance}, "sso.link_by_email", false)
	bo := f.NewUser(t, "bo@example.com", domain.InstanceUser)
	_, err = f.login(t, pv, map[string]any{"sub": "b-1", "email": bo.Email, "email_verified": true}, "")
	wantCode(t, err, "sso_unverified_link")

	_, err = f.login(t, pv, map[string]any{"sub": "nomail"}, "")
	wantCode(t, err, "sso_no_email")

	strict := f.provider(t, func(in *sso.ProviderInput) { in.AutoCreate = false; in.AllowedDomains = []string{"@Corp.test"} })
	_, err = f.login(t, strict, map[string]any{"sub": "x", "email": "x@gmail.test", "email_verified": true}, "")
	wantCode(t, err, "sso_domain")
	_, err = f.login(t, strict, map[string]any{"sub": "x", "email": "x@corp.test", "email_verified": false}, "")
	wantCode(t, err, "sso_domain")
	_, err = f.login(t, strict, map[string]any{"sub": "x", "email": "x@corp.test", "email_verified": true}, "")
	wantCode(t, err, "sso_no_account")

	// A disabled account cannot sign in through SSO either.
	u, _ := f.St.GetUser(context.Background(), f.User.ID)
	now := time.Now()
	u.DisabledAt = &now
	if err := f.St.UpdateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	if _, err := f.login(t, pv, map[string]any{"sub": "u-1", "email": f.User.Email}, ""); !errors.Is(err, auth.ErrDisabled) {
		t.Fatalf("disabled: %v", err)
	}
}

// TestProviderOpensNotTheOwner: every admin can add a provider, or point one somewhere else, and it says what they
// like. So neither an address nor a user id from before opens the owner's account. They connect it themselves.
func TestProviderOpensNotTheOwner(t *testing.T) {
	f := setup(t)
	pv := f.provider(t, nil)
	claims := map[string]any{"sub": "o-1", "email": f.Owner.Email, "email_verified": true}
	_, err := f.login(t, pv, claims, "")
	wantCode(t, err, "sso_unverified_link")
	if !strings.Contains(err.Error(), "connect Corp") {
		t.Errorf("no way out: %v", err)
	}
	if _, err := f.login(t, pv, claims, f.Owner.ID); err != nil { // from their account page
		t.Fatal(err)
	}
	if res, err := f.login(t, pv, claims, ""); err != nil || res.Principal.User.ID != f.Owner.ID {
		t.Fatalf("connected: %+v %v", res, err)
	}
	if _, err := f.login(t, pv, alice(), ""); err != nil {
		t.Fatal(err)
	}

	in := sso.ProviderInput{Kind: domain.SSOOIDC, Name: "Corp SSO", Issuer: f.idp.srv.URL, ClientID: clientID, Enabled: true, AutoCreate: true}
	ctx := f.Ctx(f.Owner)
	if _, err := f.svc.UpdateProvider(ctx, f.P(t, f.Owner), pv.ID, in); err != nil {
		t.Fatal(err)
	}
	if _, err := f.login(t, pv, claims, ""); err != nil {
		t.Errorf("only its name changed: %v", err)
	}
	other := newIDP(t)
	in.Issuer = other.srv.URL
	if _, err := f.svc.UpdateProvider(ctx, f.P(t, f.Owner), pv.ID, in); err != nil {
		t.Fatal(err)
	}
	f.idp = other
	_, err = f.login(t, pv, claims, "")
	wantCode(t, err, "sso_unverified_link")
	if res, err := f.login(t, pv, alice(), ""); err != nil || res.Created {
		t.Errorf("everybody else stays connected, for a provider that only moved: %+v %v", res, err)
	}
}

func TestGroupMappings(t *testing.T) {
	f := setup(t)
	ws := f.WS.ID
	pv := f.provider(t, func(in *sso.ProviderInput) {
		in.GroupsClaim, in.SyncRemove = "roles", true
		in.Mappings = []domain.GroupMapping{{Group: "kild-admins", Scope: "instance", Role: "admin"}, {Group: "devs", Scope: "workspace", WorkspaceID: ws, Role: "member"},
			{Group: "ops", Scope: "workspace", WorkspaceID: ws, Role: "deployer"}}
	})
	res, err := f.login(t, pv, alice("roles", []any{"kild-admins", "devs", "ops"}), "")
	if err != nil || res.Principal.User.Role != domain.InstanceAdmin {
		t.Fatalf("mapped admin: %+v %v", res, err)
	}
	role := func(uid string) string {
		ms, _ := f.St.ListMemberships(context.Background(), store.MembershipFilter{UserID: uid, Scope: domain.MemberOfWorkspace, ScopeID: ws})
		if len(ms) == 0 {
			return ""
		}
		return ms[0].Role
	}
	if r := role(res.Principal.User.ID); r != "member" {
		t.Fatalf("best mapped role: %q", r)
	}
	res, err = f.login(t, pv, alice("roles", "ops"), "") // a space/comma separated string claim
	if err != nil || res.Principal.User.Role != domain.InstanceUser || role(res.Principal.User.ID) != "deployer" {
		t.Fatalf("sync down: %+v %v %q", res, err, role(res.Principal.User.ID))
	}
	res, _ = f.login(t, pv, alice(), "")
	if r := role(res.Principal.User.ID); r != "" {
		t.Fatalf("sync remove: %q", r)
	}
	// The owner is never demoted, and a workspace keeps its only admin.
	if _, err := f.login(t, pv, map[string]any{"sub": "owner-1"}, f.Owner.ID); err != nil {
		t.Fatal(err)
	}
	own, err := f.login(t, pv, map[string]any{"sub": "owner-1", "email": f.Owner.Email, "email_verified": true}, "")
	if err != nil || own.Principal.User.Role != domain.InstanceOwner || role(f.Owner.ID) != "admin" {
		t.Fatalf("owner: %+v %v %q", own, err, role(f.Owner.ID))
	}
}

func TestSSOOnlyAndBreakGlass(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	pv := f.provider(t, nil)
	admin := f.NewUser(t, "admin@example.com", domain.InstanceAdmin)

	_, err := f.svc.SetSSOOnly(ctx, f.P(t, f.Owner), true)
	wantCode(t, err, "sso_session_required")
	if _, err := f.svc.SetSSOOnly(ctx, f.P(t, f.User), true); err == nil {
		t.Fatal("a user changed the policy")
	}
	if _, err := f.login(t, pv, map[string]any{"sub": "owner-1"}, f.Owner.ID); err != nil {
		t.Fatal(err)
	}
	res, err := f.login(t, pv, map[string]any{"sub": "owner-1", "email": f.Owner.Email, "email_verified": true}, "")
	if err != nil {
		t.Fatal(err)
	}
	pol, err := f.svc.SetSSOOnly(ctx, res.Principal, true)
	if err != nil || !pol.SSOOnly || !f.svc.SSOOnly(ctx) {
		t.Fatalf("enable: %+v %v", pol, err)
	}

	meta := auth.Meta{IP: "192.0.2.5"}
	_, _, err = f.Auth.Login(ctx, f.User.Email, teamstest.Password, meta)
	wantCode(t, err, "sso_only")
	_, _, err = f.Auth.Login(ctx, admin.Email, teamstest.Password, meta)
	wantCode(t, err, "sso_only")
	if _, _, err := f.Auth.Login(ctx, f.Owner.Email, teamstest.Password, meta); err != nil {
		t.Fatalf("owner break-glass: %v", err)
	}
	if !audited(t, f, "auth.break_glass") {
		t.Fatal("break-glass not audited")
	}
	f.Set(t, config.Ref{Scope: config.ScopeInstance}, "sso.break_glass.admins", true)
	if _, _, err := f.Auth.Login(ctx, admin.Email, teamstest.Password, meta); err != nil {
		t.Fatalf("admin break-glass when allowed: %v", err)
	}

	// The last provider cannot go while SSO-only is on.
	wantCode(t, f.svc.DeleteProvider(ctx, f.P(t, f.Owner), pv.ID), "last_provider")
	_, err = f.svc.UpdateProvider(ctx, f.P(t, f.Owner), pv.ID, sso.ProviderInput{Kind: domain.SSOOIDC, Name: "Corp", Issuer: f.idp.srv.URL, ClientID: clientID})
	wantCode(t, err, "last_provider")

	changed, err := sso.Unlock(ctx, f.St, f.Cfg)
	if err != nil || !changed || f.svc.SSOOnly(ctx) {
		t.Fatalf("unlock: %v %v", changed, err)
	}
	if changed, _ := sso.Unlock(ctx, f.St, f.Cfg); changed {
		t.Fatal("unlock twice")
	}
	if !audited(t, f, "sso.only_enabled") || !audited(t, f, "sso.only_disabled") {
		t.Fatal("policy changes not audited")
	}
	if err := f.svc.DeleteProvider(ctx, f.P(t, f.Owner), pv.ID); err != nil {
		t.Fatalf("delete after unlock: %v", err)
	}
}

func TestLinkAndUnlink(t *testing.T) {
	f := setup(t)
	pv := f.provider(t, nil)
	res, err := f.login(t, pv, map[string]any{"sub": "gh-user", "email": "whatever@corp.test"}, f.User.ID)
	if err != nil || res.Cookie != "" || res.Principal.User.ID != f.User.ID {
		t.Fatalf("link: %+v %v", res, err)
	}
	_, err = f.login(t, pv, map[string]any{"sub": "gh-user"}, f.Owner.ID)
	wantCode(t, err, "identity_taken")
	signed, err := f.login(t, pv, map[string]any{"sub": "gh-user"}, "")
	if err != nil || signed.Principal.User.ID != f.User.ID {
		t.Fatalf("a linked identity signs in: %+v %v", signed, err)
	}
	if err := f.svc.Unlink(context.Background(), f.P(t, f.User), pv.ID); err != nil {
		t.Fatalf("unlink with a password: %v", err)
	}
	// An SSO-only account cannot drop its only sign-in method.
	created, err := f.login(t, pv, alice(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.svc.Unlink(context.Background(), f.P(t, created.Principal.User), pv.ID), "last_sign_in")
	if err := f.svc.Unlink(context.Background(), f.P(t, f.User), pv.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unlink twice: %v", err)
	}
}

// ---- GitHub (through the instance's GitHub App) ----

type fakeGitHub struct {
	srv       *httptest.Server
	mu        sync.Mutex
	codes     map[string]string // code → PKCE challenge
	refreshed int
}

func newGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{codes: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f := r.PostForm
		if f.Get("client_id") != "Iv1.app" || f.Get("client_secret") != "gh-secret" {
			http.Error(w, `{"error":"incorrect_client_credentials"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if f.Get("grant_type") == "refresh_token" {
			if f.Get("refresh_token") != "ghr_1" {
				http.Error(w, `{"error":"bad_refresh_token"}`, http.StatusBadRequest)
				return
			}
			g.mu.Lock()
			g.refreshed++
			g.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ghu_2", "refresh_token": "ghr_1", "expires_in": 28800, "token_type": "bearer"})
			return
		}
		g.mu.Lock()
		ch := g.codes[f.Get("code")]
		delete(g.codes, f.Get("code"))
		g.mu.Unlock()
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if ch == "" || base64.RawURLEncoding.EncodeToString(sum[:]) != ch {
			http.Error(w, `{"error":"bad_verification_code"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ghu_1", "refresh_token": "ghr_1", "expires_in": 28800, "token_type": "bearer"})
	})
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if a := r.Header.Get("Authorization"); a != "Bearer ghu_1" && a != "Bearer ghu_2" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	js := func(v any) http.HandlerFunc {
		return auth(func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(v) })
	}
	mux.HandleFunc("GET /user", js(map[string]any{"id": 4242, "login": "octo", "name": "", "email": "public@octo.test"}))
	mux.HandleFunc("GET /user/emails", js([]map[string]any{{"email": "spam@octo.test", "primary": false, "verified": true}, {"email": "octo@corp.test", "primary": true, "verified": true}}))
	mux.HandleFunc("GET /user/orgs", js([]map[string]any{{"login": "acme"}}))
	mux.HandleFunc("GET /user/teams", js([]map[string]any{{"slug": "platform", "organization": map[string]any{"login": "acme"}}}))
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func TestGitHubSignInAndUserToken(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	ci := &domain.ComponentInstance{Kind: "g", Component: "g/github", Name: "github"}
	if err := f.St.CreateComponentInstance(ctx, ci); err != nil {
		t.Fatal(err)
	}
	pv, err := f.svc.CreateProvider(ctx, f.P(t, f.Owner), sso.ProviderInput{Kind: domain.SSOGitHub, Name: "GitHub", SourceInstanceID: ci.ID, Enabled: true, AutoCreate: true,
		ClientID: "ignored", Mappings: []domain.GroupMapping{{Group: "acme/platform", Scope: "workspace", WorkspaceID: f.WS.ID, Role: "deployer"}}})
	if err != nil || pv.ClientID != "" {
		t.Fatalf("create: %+v %v", pv, err)
	}
	authURL, cookie, err := f.svc.Start(context.Background(), req, pv.ID, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	q := u.Query()
	if !strings.HasPrefix(authURL, f.gh.srv.URL+"/login/oauth/authorize") || q.Get("redirect_uri") != "https://kild.test/v1/sso/github/callback" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize URL: %s", authURL)
	}
	f.gh.mu.Lock()
	f.gh.codes["c1"] = q.Get("code_challenge")
	f.gh.mu.Unlock()
	if _, err := f.svc.Callback(context.Background(), pv.ID, url.Values{"code": {"c1"}, "state": {q.Get("state")}}, cookie, auth.Meta{}); code(err) != "sso_state_mismatch" && code(err) != "sso_mixup" {
		t.Fatalf("GitHub answers only on its fixed callback: %v", err)
	}
	authURL, cookie, _ = f.svc.Start(context.Background(), req, pv.ID, "/", "")
	u, _ = url.Parse(authURL)
	q = u.Query()
	f.gh.mu.Lock()
	f.gh.codes["c2"] = q.Get("code_challenge")
	f.gh.mu.Unlock()
	res, err := f.svc.Callback(context.Background(), sso.GitHubKey, url.Values{"code": {"c2"}, "state": {q.Get("state")}}, cookie, auth.Meta{})
	if err != nil || res.Principal.User.Email != "octo@corp.test" || res.Principal.User.Name != "octo" {
		t.Fatalf("github sign-in: %+v %v", res, err)
	}
	uid := res.Principal.User.ID
	ms, _ := f.St.ListMemberships(ctx, store.MembershipFilter{UserID: uid, Scope: domain.MemberOfWorkspace, ScopeID: f.WS.ID})
	if len(ms) != 1 || ms[0].Role != "deployer" {
		t.Fatalf("team mapping: %+v", ms)
	}
	ids, _ := f.svc.Identities(ctx, uid)
	if len(ids) != 1 || ids[0].Login != "octo" || !ids[0].HasToken || strings.Contains(ids[0].AccessToken, "ghu_1") {
		t.Fatalf("identity: %+v", ids)
	}

	tok, login, err := f.svc.GitHubUserToken(ctx, uid, ci.ID)
	if err != nil || tok != "ghu_1" || login != "octo" {
		t.Fatalf("token: %q %q %v", tok, login, err)
	}
	f.now = f.now.Add(9 * time.Hour) // past expires_in: refreshed with the refresh token
	tok, _, err = f.svc.GitHubUserToken(ctx, uid, ci.ID)
	if err != nil || tok != "ghu_2" || f.gh.refreshed != 1 {
		t.Fatalf("refresh: %q %v %d", tok, err, f.gh.refreshed)
	}
	if _, _, err := f.svc.GitHubUserToken(ctx, f.User.ID, ""); !errors.Is(err, sso.ErrNoGitHubIdentity) {
		t.Fatalf("no identity: %v", err)
	}
	if _, _, err := f.svc.GitHubUserToken(ctx, uid, "c_other"); !errors.Is(err, sso.ErrNoGitHubIdentity) {
		t.Fatalf("another App: %v", err)
	}
}
