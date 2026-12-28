package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// ssoStore is the part of core/sso's Store this test covers (importing it would be a cycle).
type ssoStore interface {
	CreateSSOProvider(ctx context.Context, p *domain.SSOProvider) error
	DeleteSSOProvider(ctx context.Context, id string) error
	PutSSOIdentity(ctx context.Context, i *domain.SSOIdentity) error
	ListSSOProviderIdentities(ctx context.Context, providerID string) ([]*domain.SSOIdentity, error)
	MarkSSOSession(ctx context.Context, sessionID, providerID string) error
	ListSSOSessions(ctx context.Context, providerID string) ([]*domain.Session, error)
	DeleteSSOSessions(ctx context.Context, providerID, userID, exceptID string) (int, error)
	ListMainTokens(ctx context.Context) ([]*domain.Token, error)
}

// testSSOSessions: a session knows the provider it came through, the sessions of one provider are found
// and ended without touching any other, and the tokens made in sessions of the main instance are found
// whoever owns them (D388).
func testSSOSessions(t *testing.T, s store.Store) {
	sso, ok := s.(ssoStore)
	if !ok {
		t.Skip("this engine keeps no sign-in providers")
	}
	ann, ben := newUser(t, s, "ann@example.com"), newUser(t, s, "ben@example.com")
	for _, id := range []string{domain.SSOMain, "sso_other"} {
		must(t, sso.CreateSSOProvider(ctx, &domain.SSOProvider{ID: id, Kind: domain.SSOOIDC, Name: id, Enabled: true}))
	}
	hashes := map[string]string{}
	open := func(name string, u *domain.User, provider string, life time.Duration) string {
		_, hash := domain.NewSecret(domain.TokenSession)
		ses := &domain.Session{UserID: u.ID, TokenHash: hash, ExpiresAt: time.Now().Add(life)}
		must(t, s.CreateSession(ctx, ses))
		if provider != "" {
			must(t, sso.MarkSSOSession(ctx, ses.ID, provider))
		}
		hashes[name] = hash
		return ses.ID
	}
	open("ann password", ann, "", time.Hour)
	open("ann other", ann, "sso_other", time.Hour)
	annMain := open("ann main", ann, domain.SSOMain, time.Hour)
	open("ann main 2", ann, domain.SSOMain, time.Hour)
	open("ben main", ben, domain.SSOMain, time.Hour)
	open("ben ran out", ben, domain.SSOMain, -time.Minute)

	for name, want := range map[string]string{"ann password": "", "ann other": "sso_other", "ann main": domain.SSOMain} {
		got, err := s.GetSessionByHash(ctx, hashes[name])
		must(t, err)
		if got.Provider != want {
			t.Errorf("%s: provider %q, want %q", name, got.Provider, want)
		}
	}
	mine, err := s.ListSessions(ctx, ann.ID)
	must(t, err)
	byProvider := map[string]int{}
	for _, x := range mine {
		byProvider[x.Provider]++
	}
	if len(mine) != 4 || byProvider[domain.SSOMain] != 2 || byProvider["sso_other"] != 1 || byProvider[""] != 1 {
		t.Errorf("ann's sessions by provider: %v", byProvider)
	}
	if live, err := sso.ListSSOSessions(ctx, domain.SSOMain); err != nil || len(live) != 3 {
		t.Errorf("live sessions through main: %d %v, want 3 (one ran out)", len(live), err)
	}

	left := func() (n int) {
		for _, h := range hashes {
			if _, err := s.GetSessionByHash(ctx, h); err == nil {
				n++
			}
		}
		return n
	}
	// One person's, all but the one named: the other person and the other ways in stay.
	if n, err := sso.DeleteSSOSessions(ctx, domain.SSOMain, ann.ID, annMain); err != nil || n != 1 || left() != 4 {
		t.Fatalf("ended %d of ann's, %d left (%v); want 1 and 4", n, left(), err)
	}
	if n, err := sso.DeleteSSOSessions(ctx, domain.SSOMain, "", ""); err != nil || n != 3 || left() != 2 { // ann main, ben main and the one that ran out
		t.Fatalf("ended %d of everybody's, %d left (%v); want 3 and 2", n, left(), err)
	}
	if n, err := sso.DeleteSSOSessions(ctx, domain.SSOMain, "", ""); err != nil || n != 0 {
		t.Fatalf("a second time ended %d (%v)", n, err)
	}

	for _, i := range []*domain.SSOIdentity{
		{ProviderID: domain.SSOMain, Subject: "usr_1", UserID: ann.ID, LastLoginAt: time.Now().Add(-time.Hour)},
		{ProviderID: domain.SSOMain, Subject: "usr_2", UserID: ben.ID, LastLoginAt: time.Now()},
		{ProviderID: "sso_other", Subject: "x", UserID: ann.ID},
	} {
		must(t, sso.PutSSOIdentity(ctx, i))
	}
	if ids, err := sso.ListSSOProviderIdentities(ctx, domain.SSOMain); err != nil || len(ids) != 2 || ids[0].UserID != ben.ID {
		t.Fatalf("connected through main: %+v %v; want ben, then ann", ids, err)
	}
	must(t, sso.DeleteSSOProvider(ctx, domain.SSOMain))
	if ids, _ := sso.ListSSOProviderIdentities(ctx, domain.SSOMain); len(ids) != 0 {
		t.Fatalf("connections outlived their provider: %+v", ids)
	}

	token := func(u *domain.User, dev *domain.TokenDevice, life time.Duration) *domain.Token {
		_, hash := domain.NewSecret(domain.TokenPersonal)
		tk := &domain.Token{Type: domain.TokenPersonal, Name: "x", UserID: u.ID, Hash: hash, Device: dev, ExpiresAt: time.Now().Add(life)}
		must(t, s.CreateToken(ctx, tk))
		return tk
	}
	token(ann, nil, time.Hour)
	token(ann, &domain.TokenDevice{Hostname: `"via":"main"`, Client: "browser"}, time.Hour) // a name is not the mark
	a, b := token(ann, &domain.TokenDevice{Via: domain.SSOMain}, time.Hour), token(ben, &domain.TokenDevice{Client: "browser", Via: domain.SSOMain}, time.Hour)
	token(ben, &domain.TokenDevice{Via: domain.SSOMain}, -time.Minute)
	must(t, s.RevokeToken(ctx, token(ben, &domain.TokenDevice{Via: domain.SSOMain}, time.Hour).ID))
	got, err := sso.ListMainTokens(ctx)
	must(t, err)
	if len(got) != 2 || got[0].ID != b.ID || got[1].ID != a.ID {
		t.Fatalf("tokens made through main: %+v; want exactly the two valid marked ones", got)
	}
}
