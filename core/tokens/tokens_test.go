package tokens_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/tokens"
)

type fixture struct {
	t             *testing.T
	ctx           context.Context
	st            *sqlite.Store
	cfg           *config.Resolver
	auth          *auth.Service
	az            *authz.Authorizer
	svc           *tokens.Service
	sent          *fakeNotify
	ada, eve      *auth.Principal // ada owns the project; eve has no access
	proj          *domain.Project
	prod, staging *domain.Environment
	issuer        *fakeIssuer
	otherIssuer   *fakeIssuer
}

type fakeNotify struct {
	mu   sync.Mutex
	sent []notify.Notification
}

func (f *fakeNotify) Send(_ context.Context, n notify.Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, n)
	return nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx, cancel := context.WithCancel(store.WithActor(context.Background(), "usr_test"))
	t.Cleanup(cancel)
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	keys, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.NewResolver(st.ConfigStore(), nil)
	for k, v := range map[string]any{
		"auth.argon2.memory": 8 * 1024, "auth.argon2.time": 1,
		"outbound.allowed_hosts": "127.0.0.0/8", "tokens.federation.allow_http_issuers": true,
	} {
		must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""))
	}
	f := &fixture{t: t, ctx: ctx, st: st, cfg: cfg, sent: &fakeNotify{}}
	f.auth = auth.New(auth.Options{Store: st, Config: cfg})
	f.az = authz.New(st)
	f.svc = tokens.New(tokens.Options{Store: st, Config: cfg, Auth: f.auth, Authz: f.az, Notify: f.sent})
	f.ada = f.user("ada@example.com")
	f.eve = f.user("eve@example.com")
	f.proj = &domain.Project{WorkspaceID: f.ada.User.PersonalWorkspaceID, Name: "shop"}
	must(t, st.CreateProject(ctx, f.proj))
	f.prod = &domain.Environment{ProjectID: f.proj.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, f.prod, domain.NewDocument()))
	f.staging = &domain.Environment{ProjectID: f.proj.ID, Name: "staging"}
	must(t, st.CreateEnvironment(ctx, f.staging, domain.NewDocument()))
	f.issuer = newIssuer(t)
	f.otherIssuer = newIssuer(t)
	return f
}

func (f *fixture) user(email string) *auth.Principal {
	u := &domain.User{Email: email, Role: domain.InstanceUser}
	must(f.t, f.auth.CreateUser(f.ctx, u, ""))
	return &auth.Principal{User: u}
}

// as returns a principal acting through token t (as the API would after authenticating it).
func (f *fixture) as(secret string) *auth.Principal {
	f.t.Helper()
	p, err := f.auth.AuthenticateSecret(f.ctx, secret, "127.0.0.1")
	if err != nil {
		f.t.Fatalf("authenticate: %v", err)
	}
	return p
}

func (f *fixture) can(p *auth.Principal, a authz.Action, r authz.Resource) bool {
	ok, err := f.az.Can(f.ctx, p, a, r)
	must(f.t, err)
	return ok
}

// ---- a fake OIDC issuer: discovery + JWKS, RS256 ----

type fakeIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
	kid string
}

func newIssuer(t *testing.T) *fakeIssuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	fi := &fakeIssuer{key: key, kid: "k1"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": fi.srv.URL, "jwks_uri": fi.srv.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"}, "response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &fi.key.PublicKey, KeyID: fi.kid, Algorithm: "RS256", Use: "sig"}}})
	})
	fi.srv = httptest.NewServer(mux)
	t.Cleanup(fi.srv.Close)
	return fi
}

func (fi *fakeIssuer) url() string { return fi.srv.URL }

// sign makes a GitHub-shaped ID token; over replaces or (nil value) removes claims.
func (fi *fakeIssuer) sign(t *testing.T, key *rsa.PrivateKey, over map[string]any) string {
	t.Helper()
	now := time.Now()
	c := map[string]any{
		"iss": fi.srv.URL, "aud": "kild", "sub": "repo:acme/shop:ref:refs/heads/main",
		"exp": now.Add(5 * time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "iat": now.Unix(), "jti": "j1",
		"repository": "acme/shop", "repository_owner": "acme", "repository_owner_id": "4242", "repository_id": "777",
		"ref": "refs/heads/main", "ref_type": "branch", "environment": "production", "event_name": "push",
		"workflow_ref": "acme/shop/.github/workflows/deploy.yml@refs/heads/main", "runner_environment": "github-hosted",
	}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	if key == nil {
		key = fi.key
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", fi.kid))
	must(t, err)
	payload, _ := json.Marshal(c)
	obj, err := signer.Sign(payload)
	must(t, err)
	raw, err := obj.CompactSerialize()
	must(t, err)
	return raw
}

func (f *fixture) trust(name string, in tokens.TrustInput) *tokens.Trust {
	f.t.Helper()
	in.Name = name
	if in.Issuer == "" {
		in.Issuer = f.issuer.url()
	}
	if in.Subject == "" {
		in.Subject = "repo:acme/shop:*"
	}
	tr, err := f.svc.CreateTrust(f.ctx, f.ada, f.proj.ID, in)
	must(f.t, err)
	return tr
}

func (f *fixture) exchange(raw, trustID string) (*tokens.ExchangeResult, *tokens.ExchangeError) {
	f.t.Helper()
	res, err := f.svc.Exchange(f.ctx, tokens.ExchangeRequest{GrantType: tokens.GrantTokenExchange, SubjectToken: raw,
		SubjectTokenType: tokens.TokenTypeJWT, TrustID: trustID, IP: "203.0.113.9"})
	if err == nil {
		return res, nil
	}
	var xe *tokens.ExchangeError
	if !errors.As(err, &xe) {
		f.t.Fatalf("exchange: unexpected error type %T %v", err, err)
	}
	return nil, xe
}

// ---- tests ----

func TestTokenTypesAndReach(t *testing.T) {
	f := newFixture(t)
	exp := time.Now().Add(24 * time.Hour)
	create := func(in tokens.CreateInput) (*domain.Token, string, error) {
		in.ExpiresAt = exp
		if in.Name == "" {
			in.Name = string(in.Type)
		}
		return f.svc.Create(f.ctx, f.ada, in)
	}
	for name, in := range map[string]tokens.CreateInput{
		"pat with a project": {Type: domain.TokenPersonal, ProjectID: "prj_x"},
		"prj unbound":        {Type: domain.TokenProject},
		"dep unbound":        {Type: domain.TokenDeploy},
		"dep with project":   {Type: domain.TokenDeploy, ProjectID: "prj_x"},
		"dep edit scope":     {Type: domain.TokenDeploy, EnvironmentID: "will be set", Scopes: []string{"edit"}},
		"fed directly":       {Type: domain.TokenFederated, EnvironmentID: "x"},
		"bad scope":          {Type: domain.TokenPersonal, Scopes: []string{"fly"}},
	} {
		if in.EnvironmentID == "will be set" {
			in.EnvironmentID = f.prod.ID
		}
		if _, _, err := create(in); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	// eve may not bind tokens to ada's project.
	if _, _, err := f.svc.Create(f.ctx, f.eve, tokens.CreateInput{Type: domain.TokenDeploy, Name: "x", EnvironmentID: f.prod.ID, ExpiresAt: exp}); err == nil {
		t.Fatal("eve created a deploy token on ada's environment")
	}
	// lifetime caps per type
	must(t, f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "tokens.deploy.max_lifetime", 2*3600*1000, ""))
	if _, _, err := f.svc.Create(f.ctx, f.ada, tokens.CreateInput{Type: domain.TokenDeploy, Name: "long", EnvironmentID: f.prod.ID, ExpiresAt: time.Now().Add(48 * time.Hour)}); !errors.Is(err, auth.ErrBadExpiry) || !strings.Contains(err.Error(), "tokens.deploy.max_lifetime") {
		t.Fatalf("deploy cap: %v", err)
	}
	must(t, f.cfg.Reset(config.Ref{Scope: config.ScopeInstance}, "tokens.deploy.max_lifetime"))

	proj := authz.ProjectResource(f.proj)
	prod, staging := authz.EnvResource(f.prod, f.proj), authz.EnvResource(f.staging, f.proj)

	_, pat, err := create(tokens.CreateInput{Type: domain.TokenPersonal})
	must(t, err)
	p := f.as(pat)
	if !f.can(p, authz.Manage, proj) || !f.can(p, authz.Edit, staging) {
		t.Error("a personal token acts as its owner")
	}

	envTok, prj, err := create(tokens.CreateInput{Type: domain.TokenProject, EnvironmentID: f.prod.ID})
	must(t, err)
	if envTok.ProjectID != f.proj.ID {
		t.Errorf("env-bound project token records its project: %q", envTok.ProjectID)
	}
	p = f.as(prj)
	if !f.can(p, authz.Edit, prod) || f.can(p, authz.Read, staging) || f.can(p, authz.Read, proj) || f.can(p, authz.Manage, prod) {
		t.Error("an environment-bound project token reaches only its environment, never manage")
	}

	_, prjAll, err := create(tokens.CreateInput{Type: domain.TokenProject, ProjectID: f.proj.ID})
	must(t, err)
	p = f.as(prjAll)
	if !f.can(p, authz.Deploy, prod) || !f.can(p, authz.Edit, staging) || !f.can(p, authz.Read, proj) || f.can(p, authz.Edit, proj) {
		t.Error("a project-wide token reaches every environment and reads the project")
	}

	_, dep, err := create(tokens.CreateInput{Type: domain.TokenDeploy, EnvironmentID: f.prod.ID})
	must(t, err)
	p = f.as(dep)
	if !f.can(p, authz.Read, prod) || !f.can(p, authz.Deploy, prod) || f.can(p, authz.Edit, prod) || f.can(p, authz.Deploy, staging) {
		t.Error("a deploy token may only read and deploy its environment")
	}

	_, scoped, err := create(tokens.CreateInput{Type: domain.TokenProject, ProjectID: f.proj.ID, Scopes: []string{"read", "READ", " deploy "}})
	must(t, err)
	p = f.as(scoped)
	if got := p.Token.Scopes; strings.Join(got, ",") != "deploy,read" {
		t.Errorf("scopes normalised: %v", got)
	}
	if !f.can(p, authz.Deploy, prod) || f.can(p, authz.Edit, prod) {
		t.Error("scopes narrow a project token")
	}

	// Minting with tokens: a full personal token may, but never past its own expiry.
	pp := f.as(pat)
	if _, _, err := f.svc.Create(f.ctx, pp, tokens.CreateInput{Type: domain.TokenPersonal, Name: "child", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Errorf("full pat mints a shorter token: %v", err)
	}
	if _, _, err := f.svc.Create(f.ctx, pp, tokens.CreateInput{Type: domain.TokenPersonal, Name: "child", ExpiresAt: exp.Add(48 * time.Hour)}); !errors.Is(err, auth.ErrBadExpiry) {
		t.Errorf("a minted token outlives its parent: %v", err)
	}
	for _, s := range []string{dep, scoped} {
		if _, _, err := f.svc.Create(f.ctx, f.as(s), tokens.CreateInput{Type: domain.TokenPersonal, Name: "x", ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, authz.ErrForbidden) {
			t.Errorf("a non-personal or scoped token mints: %v", err)
		}
	}
}

func TestRotation(t *testing.T) {
	f := newFixture(t)
	old, secret, err := f.svc.Create(f.ctx, f.ada, tokens.CreateInput{Type: domain.TokenDeploy, Name: "ci", EnvironmentID: f.prod.ID, Scopes: []string{"deploy"}, ExpiresAt: time.Now().Add(30 * 24 * time.Hour)})
	must(t, err)
	grace := 2 * time.Minute
	r, err := f.svc.Rotate(f.ctx, f.ada, old.ID, &grace)
	must(t, err)
	if r.Token.Name != "ci" || r.Token.Type != domain.TokenDeploy || r.Token.EnvironmentID != f.prod.ID || strings.Join(r.Token.Scopes, ",") != "deploy" {
		t.Errorf("rotation keeps name, type, binding, scopes: %+v", r.Token)
	}
	if life := r.Token.ExpiresAt.Sub(r.Token.CreatedAt); life < 29*24*time.Hour || life > 31*24*time.Hour {
		t.Errorf("rotation keeps the lifetime length: %s", life)
	}
	if d := time.Until(r.Previous.ExpiresAt); d > grace || d < grace-time.Minute {
		t.Errorf("old token expires after the grace: %s", d)
	}
	f.as(secret)   // still works in the grace period
	f.as(r.Secret) // the new one works

	// grace 0: the old secret stops at once.
	zero := time.Duration(0)
	r2, err := f.svc.Rotate(f.ctx, f.ada, r.Token.ID, &zero)
	must(t, err)
	if _, err := f.auth.AuthenticateSecret(f.ctx, r.Secret, "x"); !errors.Is(err, auth.ErrUnauthenticated) || r2.Previous.RevokedAt == nil {
		t.Errorf("grace 0 revokes: %v", err)
	}
	if _, err := f.svc.Rotate(f.ctx, f.ada, r.Token.ID, nil); !errors.Is(err, tokens.ErrRevoked) {
		t.Errorf("rotating a revoked token: %v", err)
	}
	tooLong := 400 * 24 * time.Hour
	if _, err := f.svc.Rotate(f.ctx, f.ada, r2.Token.ID, &tooLong); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("grace over max: %v", err)
	}
	// A deploy token may rotate itself, not another token.
	other, _, err := f.svc.Create(f.ctx, f.ada, tokens.CreateInput{Type: domain.TokenPersonal, Name: "other", ExpiresAt: time.Now().Add(time.Hour)})
	must(t, err)
	self := f.as(r2.Secret)
	if _, err := f.svc.Rotate(f.ctx, self, other.ID, nil); !errors.Is(err, authz.ErrForbidden) {
		t.Errorf("a deploy token rotated another token: %v", err)
	}
	if _, err := f.svc.Rotate(f.ctx, self, r2.Token.ID, nil); err != nil {
		t.Errorf("a token rotates itself: %v", err)
	}
	// Someone else's token is not found.
	if _, err := f.svc.Rotate(f.ctx, f.eve, other.ID, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("eve rotated ada's token: %v", err)
	}
}

func TestTrustValidation(t *testing.T) {
	f := newFixture(t)
	for name, in := range map[string]tokens.TrustInput{
		"github, every repo":      {Name: "a", Issuer: tokens.GitHubIssuer, Subject: "repo:*"},
		"github, owner prefix":    {Name: "a", Issuer: tokens.GitHubIssuer, Subject: "repo:acme*"},
		"github, owner glob":      {Name: "a", Issuer: tokens.GitHubIssuer, Subject: "*", Claims: map[string]string{"repository_owner": "acme*"}},
		"any issuer, all":         {Name: "a", Issuer: f.issuer.url(), Subject: "*"},
		"http issuer":             {Name: "a", Issuer: "ftp://x", Subject: "a"},
		"sub claim":               {Name: "a", Issuer: f.issuer.url(), Subject: "a", Claims: map[string]string{"sub": "x"}},
		"ttl too long":            {Name: "a", Issuer: f.issuer.url(), Subject: "a", TTLSeconds: 7200},
		"environment elsewhere":   {Name: "a", Issuer: f.issuer.url(), Subject: "a", EnvironmentID: "env_nope"},
		"issuer with a query":     {Name: "a", Issuer: f.issuer.url() + "?x=1", Subject: "a"},
		"empty claim pattern":     {Name: "a", Issuer: f.issuer.url(), Subject: "a", Claims: map[string]string{"ref": ""}},
		"reserved claim exp":      {Name: "a", Issuer: f.issuer.url(), Subject: "a", Claims: map[string]string{"exp": "1"}},
		"github, id glob refused": {Name: "a", Issuer: tokens.GitHubIssuer, Subject: "*", Claims: map[string]string{"repository_owner_id": "42*"}},
	} {
		if _, err := f.svc.CreateTrust(f.ctx, f.ada, f.proj.ID, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, in := range map[string]tokens.TrustInput{
		"github subject":  {Issuer: tokens.GitHubIssuer, Subject: "repo:acme/shop:ref:refs/heads/main"},
		"github owner id": {Issuer: tokens.GitHubIssuer, Subject: "repo:*:environment:production", Claims: map[string]string{"repository_owner_id": "4242", "repository": "acme/shop"}},
	} {
		tr := f.trust(name, in)
		if tr.Audience != "kild" || tr.OwnerID != f.ada.User.ID || tr.TTLSeconds != 900 {
			t.Errorf("%s: defaults %+v", name, tr)
		}
	}
	if _, err := f.svc.CreateTrust(f.ctx, f.ada, f.proj.ID, tokens.TrustInput{Name: "GITHUB SUBJECT", Issuer: tokens.GitHubIssuer, Subject: "repo:acme/x:*"}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := f.svc.CreateTrust(f.ctx, f.eve, f.proj.ID, tokens.TrustInput{Name: "x", Issuer: tokens.GitHubIssuer, Subject: "repo:acme/x:*"}); err == nil {
		t.Error("eve created a trust rule on ada's project")
	}
	list, err := f.svc.ListTrusts(f.ctx, f.ada, f.proj.ID)
	must(t, err)
	if len(list) != 2 {
		t.Fatalf("list: %d", len(list))
	}
	if _, err := f.svc.DeleteTrust(f.ctx, f.ada, f.proj.ID, list[0].ID); err != nil {
		t.Fatal(err)
	}
}

func TestExchange(t *testing.T) {
	f := newFixture(t)
	main := f.trust("main deploys", tokens.TrustInput{Subject: "repo:acme/shop:ref:refs/heads/main", EnvironmentID: f.prod.ID,
		Claims: map[string]string{"repository_owner_id": "4242", "workflow_ref": "acme/shop/.github/workflows/*"}, Scopes: []string{"deploy", "read"}, TTLSeconds: 600})

	// Happy path: a GitHub-shaped token for the rule's audience.
	res, xe := f.exchange(f.issuer.sign(t, nil, nil), "")
	if xe != nil {
		t.Fatalf("happy path: %v", xe)
	}
	tok := res.Token
	if tok.Type != domain.TokenFederated || tok.UserID != f.ada.User.ID || tok.EnvironmentID != f.prod.ID || tok.TrustID != main.ID ||
		tok.Subject != "repo:acme/shop:ref:refs/heads/main" || !strings.HasPrefix(res.Secret, "kild_fed_") {
		t.Fatalf("issued token: %+v", tok)
	}
	if ttl := time.Until(tok.ExpiresAt); ttl > 10*time.Minute || ttl < 9*time.Minute {
		t.Errorf("ttl from the rule: %s", ttl)
	}
	p := f.as(res.Secret)
	if !f.can(p, authz.Deploy, authz.EnvResource(f.prod, f.proj)) || f.can(p, authz.Edit, authz.EnvResource(f.prod, f.proj)) || f.can(p, authz.Deploy, authz.EnvResource(f.staging, f.proj)) {
		t.Error("a federated token is bound and scoped like its rule")
	}
	got, err := f.svc.GetTrust(f.ctx, f.ada, f.proj.ID, main.ID)
	must(t, err)
	if got.Uses != 1 || got.LastUsedAt == nil || got.LastSubject != tok.Subject || got.LastIP != "203.0.113.9" {
		t.Errorf("trust usage recorded: %+v", got)
	}

	cases := []struct {
		name, raw, code string
		status          int
		in              string // in the description
	}{
		{"wrong audience", f.issuer.sign(t, nil, map[string]any{"aud": "sts.amazonaws.com"}), "invalid_grant", 400, "No trust rule accepts"},
		{"untrusted issuer", f.otherIssuer.sign(t, nil, nil), "invalid_grant", 400, "No trust rule accepts tokens from"},
		{"expired", f.issuer.sign(t, nil, map[string]any{"exp": time.Now().Add(-10 * time.Minute).Unix()}), "invalid_grant", 400, "expired"},
		{"not yet valid", f.issuer.sign(t, nil, map[string]any{"nbf": time.Now().Add(10 * time.Minute).Unix()}), "invalid_grant", 400, "not valid yet"},
		{"claim mismatch", f.issuer.sign(t, nil, map[string]any{"repository_owner_id": "666"}), "invalid_grant", 400, "No trust rule accepts"},
		{"branch mismatch", f.issuer.sign(t, nil, map[string]any{"sub": "repo:acme/shop:ref:refs/heads/dev"}), "invalid_grant", 400, "No trust rule accepts"},
		{"forged signature", f.issuer.sign(t, f.otherIssuer.key, nil), "invalid_grant", 400, "signature"},
		{"not a JWT", "kild_pat_abc", "invalid_request", 400, "not a JWT"},
	}
	for _, c := range cases {
		_, xe := f.exchange(c.raw, "")
		if xe == nil || xe.Code != c.code || xe.Status != c.status || !strings.Contains(xe.Description(), c.in) || !strings.Contains(xe.Description(), "Fix:") {
			t.Errorf("%s: got %+v", c.name, xe)
		}
	}
	// Request shape errors.
	for name, req := range map[string]tokens.ExchangeRequest{
		"no grant":       {SubjectToken: "x"},
		"other grant":    {GrantType: "client_credentials"},
		"bad token type": {GrantType: tokens.GrantTokenExchange, SubjectToken: "a.b.c", SubjectTokenType: "urn:x:saml"},
		"no subject":     {GrantType: tokens.GrantTokenExchange},
		"bad requested":  {GrantType: tokens.GrantTokenExchange, SubjectToken: "a.b.c", RequestedTokenType: "urn:ietf:params:oauth:token-type:refresh_token"},
		"wider scope":    {GrantType: tokens.GrantTokenExchange, SubjectToken: f.issuer.sign(t, nil, nil), Scope: "edit"},
		"unknown trust":  {GrantType: tokens.GrantTokenExchange, SubjectToken: f.issuer.sign(t, nil, nil), TrustID: "trust_nope"},
		"other audience": {GrantType: tokens.GrantTokenExchange, SubjectToken: f.issuer.sign(t, nil, nil), Audience: "other"},
		"invalid scope":  {GrantType: tokens.GrantTokenExchange, SubjectToken: f.issuer.sign(t, nil, nil), Scope: "fly"},
	} {
		req.IP = "198.51.100.1"
		if _, err := f.svc.Exchange(f.ctx, req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Narrower scope is fine.
	res, err = f.svc.Exchange(f.ctx, tokens.ExchangeRequest{GrantType: tokens.GrantTokenExchange, SubjectToken: f.issuer.sign(t, nil, nil), Scope: "read", IP: "x"})
	must(t, err)
	if strings.Join(res.Token.Scopes, ",") != "read" {
		t.Errorf("narrowed scopes: %v", res.Token.Scopes)
	}

	// A second matching rule: 409 listing both, then trust_id picks one.
	anyBranch := f.trust("any branch", tokens.TrustInput{Subject: "repo:acme/shop:*"})
	_, xe = f.exchange(f.issuer.sign(t, nil, nil), "")
	if xe == nil || xe.Status != http.StatusConflict || len(xe.Matches) != 2 {
		t.Fatalf("multiple rules: %+v", xe)
	}
	res, xe = f.exchange(f.issuer.sign(t, nil, nil), anyBranch.ID)
	if xe != nil || res.Token.TrustID != anyBranch.ID || res.Token.EnvironmentID != "" || res.Token.ProjectID != f.proj.ID {
		t.Fatalf("trust id picks: %+v %+v", res, xe)
	}
	// An explicit rule that doesn't match names the failing conditions, never the expected values.
	_, xe = f.exchange(f.issuer.sign(t, nil, map[string]any{"repository_owner_id": "1"}), main.ID)
	if xe == nil || xe.Code != "invalid_grant" || len(xe.Checks) != 1 || xe.Checks[0].Condition != "claim:repository_owner_id" || xe.Checks[0].Expected != "" {
		t.Fatalf("explicit rule mismatch: %+v", xe)
	}

	// Disabled rules are skipped; a disabled owner stops issuing.
	in := tokens.TrustInput{Name: anyBranch.Name, Issuer: anyBranch.Issuer, Subject: anyBranch.Subject, Disabled: true}
	_, err = f.svc.UpdateTrust(f.ctx, f.ada, f.proj.ID, anyBranch.ID, in)
	must(t, err)
	if _, xe := f.exchange(f.issuer.sign(t, nil, nil), ""); xe != nil {
		t.Fatalf("disabled rule still counted: %v", xe)
	}

	// Rate limit per address.
	must(t, f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "tokens.federation.rate_limit", 2, ""))
	var last error
	for range 3 {
		_, last = f.svc.Exchange(f.ctx, tokens.ExchangeRequest{GrantType: tokens.GrantTokenExchange, SubjectToken: "x", IP: "192.0.2.50"})
	}
	var rl *tokens.ExchangeError
	if !errors.As(last, &rl) || rl.Status != 429 || rl.RetryAfter <= 0 {
		t.Fatalf("rate limit: %v", last)
	}
}

func TestTestTrust(t *testing.T) {
	f := newFixture(t)
	rule := tokens.TrustInput{Name: "draft", Issuer: f.issuer.url(), Subject: "repo:acme/shop:environment:*", Claims: map[string]string{"environment": "prod*"}}
	// Claims JSON: subject fails, environment passes.
	r, err := f.svc.TestTrust(f.ctx, f.ada, f.proj.ID, tokens.TestInput{Rule: &rule, Claims: map[string]any{
		"iss": f.issuer.url(), "aud": []any{"kild"}, "sub": "repo:acme/shop:ref:refs/heads/main", "environment": "production"}})
	must(t, err)
	byName := map[string]bool{}
	for _, c := range r.Checks {
		byName[c.Condition] = c.Pass
	}
	if r.Match || !byName["issuer"] || !byName["audience"] || byName["subject"] || !byName["claim:environment"] {
		t.Fatalf("dry run: %+v", r)
	}
	// A real token, verified.
	raw := f.issuer.sign(t, nil, map[string]any{"sub": "repo:acme/shop:environment:production"})
	r, err = f.svc.TestTrust(f.ctx, f.ada, f.proj.ID, tokens.TestInput{Rule: &rule, Token: raw, Verify: true})
	must(t, err)
	if !r.Match || r.Checks[0].Condition != "signature" || !r.Checks[0].Pass {
		t.Fatalf("verified dry run: %+v", r)
	}
	r, err = f.svc.TestTrust(f.ctx, f.ada, f.proj.ID, tokens.TestInput{Rule: &rule, Token: f.issuer.sign(t, f.otherIssuer.key, nil), Verify: true})
	must(t, err)
	if r.Match || r.Checks[0].Pass {
		t.Fatalf("forged token passes the dry run: %+v", r)
	}
	if _, err := f.svc.TestTrust(f.ctx, f.eve, f.proj.ID, tokens.TestInput{Rule: &rule, Claims: map[string]any{"iss": "x"}}); err == nil {
		t.Fatal("eve tested a rule on ada's project")
	}
}

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		pattern, s string
		want       bool
	}{
		{"repo:acme/shop:*", "repo:acme/shop:ref:refs/heads/main", true},
		{"repo:acme/shop:*", "repo:acme/shopping:ref:refs/heads/main", false},
		{"repo:acme/*:environment:prod", "repo:acme/x:environment:prod", true},
		{"refs/tags/v?.*", "refs/tags/v1.2", true},
		{"a.b", "aXb", false},
		{"(x)", "(x)", true},
	} {
		if got := tokens.GlobMatch(c.pattern, c.s); got != c.want {
			t.Errorf("%q ~ %q = %v", c.pattern, c.s, got)
		}
	}
}

func TestMaintain(t *testing.T) {
	f := newFixture(t)
	soon, _, err := f.svc.Create(f.ctx, f.ada, tokens.CreateInput{Type: domain.TokenPersonal, Name: "laptop", ExpiresAt: time.Now().Add(48 * time.Hour)})
	must(t, err)
	_, _, err = f.svc.Create(f.ctx, f.ada, tokens.CreateInput{Type: domain.TokenPersonal, Name: "later", ExpiresAt: time.Now().Add(60 * 24 * time.Hour)})
	must(t, err)
	f.svc.Maintain(f.ctx)
	f.svc.Maintain(f.ctx)
	if len(f.sent.sent) != 1 || f.sent.sent[0].Event != "token.expiring" || f.sent.sent[0].ResourceID != soon.ID || f.sent.sent[0].UserIDs[0] != f.ada.User.ID {
		t.Fatalf("one warning per token: %+v", f.sent.sent)
	}
	// Federated tokens are pruned once expired past the retention.
	f.trust("rule", tokens.TrustInput{})
	res, xe := f.exchange(f.issuer.sign(t, nil, nil), "")
	if xe != nil {
		t.Fatal(xe)
	}
	must(t, f.st.ExpireToken(f.ctx, res.Token.ID, time.Now().Add(-time.Hour)))
	must(t, f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "tokens.prune.federated_after", 0, ""))
	f.svc.Maintain(f.ctx)
	list, err := f.st.ListTokens(f.ctx, f.ada.User.ID)
	must(t, err)
	for _, tk := range list {
		if tk.ID == res.Token.ID {
			t.Fatal("expired federated token not pruned")
		}
	}
}
