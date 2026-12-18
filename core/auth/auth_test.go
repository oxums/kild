package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

func newService(t *testing.T) (*Service, store.Store, *config.Resolver) {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.NewResolver(st.ConfigStore(), nil)
	// Cheap hashing in tests (the minimum the settings allow).
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.argon2.memory", 8*1024, "")
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.argon2.time", 1, "")
	return New(Options{Store: st, Config: cfg}), st, cfg
}

func setupOwner(t *testing.T, s *Service) (*Principal, string) {
	t.Helper()
	ctx := context.Background()
	tok, err := s.EnsureSetupToken(ctx)
	if err != nil || tok == "" {
		t.Fatalf("setup token: %q %v", tok, err)
	}
	p, session, err := s.Setup(ctx, SetupInput{Token: tok, Name: "Ada", Email: "Ada@Example.com", Password: "correct horse battery"}, Meta{IP: "1.2.3.4"})
	if err != nil {
		t.Fatal(err)
	}
	return p, session
}

func TestPasswordHash(t *testing.T) {
	s, _, _ := newService(t)
	h, err := s.HashPassword("hunter2hunter2")
	if err != nil || !strings.HasPrefix(h, "$argon2id$v=19$m=8192,t=1,p=1$") {
		t.Fatalf("hash %q %v", h, err)
	}
	if ok, stale, err := verifyPassword("hunter2hunter2", h, s.params()); !ok || stale || err != nil {
		t.Fatalf("verify: %v %v %v", ok, stale, err)
	}
	if ok, _, _ := verifyPassword("wrong", h, s.params()); ok {
		t.Fatal("wrong password accepted")
	}
	if _, stale, _ := verifyPassword("hunter2hunter2", h, argonParams{memory: 19 * 1024, time: 2, threads: 1}); !stale {
		t.Fatal("weaker hash not reported stale")
	}
	if _, _, err := verifyPassword("x", "$bcrypt$nope", s.params()); err == nil {
		t.Fatal("malformed hash accepted")
	}
	if err := s.CheckPassword("short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("short password: %v", err)
	}
}

func TestSetupFlow(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	if pending, _ := s.SetupPending(ctx); !pending {
		t.Fatal("fresh instance should wait for setup")
	}
	tok1, _ := s.EnsureSetupToken(ctx)
	tok2, _ := s.EnsureSetupToken(ctx)                        // a fresh token replaces the old one
	if kept, _ := s.KeepSetupToken(ctx, tok2); kept != tok2 { // a restart keeps the printed link
		t.Fatalf("restart replaced the current token: %q", kept)
	}
	if got, _ := s.KeepSetupToken(ctx, tok1); got == tok1 || got == tok2 { // a stale one is not revived
		t.Fatalf("stale token kept: %q", got)
	} else {
		tok2 = got
	}
	if _, _, err := s.Setup(ctx, SetupInput{Token: tok1, Email: "a@b.c", Password: "correct horse battery"}, Meta{}); !errors.Is(err, ErrBadSetupToken) {
		t.Fatalf("old token: %v", err)
	}
	if _, _, err := s.Setup(ctx, SetupInput{Token: "kild_setup_nope", Email: "a@b.c", Password: "correct horse battery"}, Meta{}); !errors.Is(err, ErrBadSetupToken) {
		t.Fatalf("garbage token: %v", err)
	}
	p, session, err := s.Setup(ctx, SetupInput{Token: tok2, Name: "Ada", Email: "Ada@Example.com", Password: "correct horse battery"}, Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if p.User.Role != domain.InstanceOwner || p.User.Email != "ada@example.com" || p.User.PersonalWorkspaceID == "" || session == "" {
		t.Fatalf("owner: %+v", p.User)
	}
	ws, err := st.GetWorkspace(ctx, p.User.PersonalWorkspaceID)
	if err != nil || !ws.Personal {
		t.Fatalf("personal workspace: %+v %v", ws, err)
	}
	roles, _ := st.Roles(ctx, p.User.ID, ws.ID, "")
	if roles.Workspace != domain.WorkspaceAdmin {
		t.Fatalf("owner is not admin of their workspace: %+v", roles)
	}
	inst, _ := st.GetInstance(ctx)
	if inst.SetupCompletedAt == nil || inst.SetupTokenHash != "" || inst.RegistrationOpen {
		t.Fatalf("instance after setup: %+v", inst)
	}
	if _, _, err := s.Setup(ctx, SetupInput{Token: tok2, Email: "eve@b.c", Password: "correct horse battery"}, Meta{}); !errors.Is(err, ErrBadSetupToken) && !errors.Is(err, ErrSetupDone) {
		t.Fatalf("second setup: %v", err)
	}
	if tok, _ := s.EnsureSetupToken(ctx); tok != "" {
		t.Fatal("no setup token after setup")
	}
}

func TestLoginSessionsAndRateLimit(t *testing.T) {
	s, _, cfg := newService(t)
	ctx := context.Background()
	owner, _ := setupOwner(t, s)
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.login.max_failures", 3, "")

	p, session, err := s.Login(ctx, "ADA@example.com ", "correct horse battery", Meta{IP: "9.9.9.9", UserAgent: "test"})
	if err != nil || p.User.ID != owner.User.ID {
		t.Fatalf("login: %v", err)
	}
	// Cookie and Bearer both authenticate.
	r := httptest.NewRequest(http.MethodGet, "/v1/session", nil)
	r.AddCookie(&http.Cookie{Name: CookieName, Value: session})
	if got, err := s.Authenticate(r); err != nil || got.Session.ID != p.Session.ID {
		t.Fatalf("cookie auth: %v", err)
	}
	r = httptest.NewRequest(http.MethodGet, "/v1/session", nil)
	r.Header.Set("Authorization", "Bearer "+session)
	if _, err := s.Authenticate(r); err != nil {
		t.Fatalf("bearer session: %v", err)
	}
	// A typo fails the checksum without a lookup.
	last := "x"
	if strings.HasSuffix(session, "x") { // the same character would leave the token valid
		last = "y"
	}
	r.Header.Set("Authorization", "Bearer "+session[:len(session)-1]+last)
	if _, err := s.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("typo: %v", err)
	}
	// Logout revokes at once.
	if err := s.Logout(ctx, p); err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+session)
	if _, err := s.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("after logout: %v", err)
	}
	// Wrong passwords lock the email+address out; others are unaffected.
	for range 3 {
		if _, _, err := s.Login(ctx, "ada@example.com", "nope nope nope", Meta{IP: "6.6.6.6"}); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("wrong password: %v", err)
		}
	}
	var rl *RateLimitError
	if _, _, err := s.Login(ctx, "ada@example.com", "correct horse battery", Meta{IP: "6.6.6.6"}); !errors.As(err, &rl) || rl.RetryAfter <= 0 {
		t.Fatalf("lockout: %v", err)
	}
	if _, _, err := s.Login(ctx, "ada@example.com", "correct horse battery", Meta{IP: "7.7.7.7"}); err != nil {
		t.Fatalf("other address: %v", err)
	}
	if _, _, err := s.Login(ctx, "nobody@example.com", "whatever whatever", Meta{IP: "7.7.7.7"}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("unknown email: %v", err)
	}
}

func TestTokens(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	owner, _ := setupOwner(t, s)
	if _, _, err := s.CreateToken(ctx, owner.User.ID, TokenInput{Type: domain.TokenPersonal, Name: "ci"}); !errors.Is(err, ErrBadExpiry) {
		t.Fatalf("no expiry: %v", err)
	}
	if _, _, err := s.CreateToken(ctx, owner.User.ID, TokenInput{Type: domain.TokenPersonal, Name: "ci", ExpiresAt: time.Now().Add(20 * 365 * 24 * time.Hour)}); !errors.Is(err, ErrBadExpiry) {
		t.Fatalf("over max: %v", err)
	}
	tok, secret, err := s.CreateToken(ctx, owner.User.ID, TokenInput{Type: domain.TokenPersonal, Name: "ci", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil || !strings.HasPrefix(secret, "kild_pat_") || tok.Hint == "" {
		t.Fatalf("create: %q %v", secret, err)
	}
	p, err := s.AuthenticateSecret(ctx, secret, "1.1.1.1")
	if err != nil || p.Token == nil || p.Token.ID != tok.ID || p.UserID() != owner.User.ID {
		t.Fatalf("token auth: %v", err)
	}
	if err := s.Revalidate(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeToken(ctx, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AuthenticateSecret(ctx, secret, ""); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked: %v", err)
	}
	if err := s.Revalidate(ctx, p); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revalidate revoked: %v", err)
	}
}

func TestCookieHardening(t *testing.T) {
	s, _, _ := newService(t)
	r := httptest.NewRequest(http.MethodPost, "http://x/v1/session", nil)
	c := s.SessionCookie(r, "v", time.Now().Add(time.Hour))
	if c.Name != CookieName || c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Fatalf("http cookie: %+v", c)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	if c := s.SessionCookie(r, "v", time.Now().Add(time.Hour)); c.Name != CookieNameSecure || !c.Secure {
		t.Fatalf("https cookie: %+v", c)
	}
}
