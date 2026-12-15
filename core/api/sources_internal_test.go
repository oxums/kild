package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/gates"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
)

func TestGitHubAuthorAttribution(t *testing.T) {
	s, st := newInternal(t)
	s.st = st.Store // the raw engine: attribution reads its SSO identities
	ctx := store.WithActor(t.Context(), "system")
	u := &domain.User{Email: "ada@example.com", Name: "Ada", Role: domain.InstanceUser}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	ss := st.Store.(sso.Store)
	pv := &domain.SSOProvider{ID: "sso_gh", Kind: domain.SSOGitHub, Name: "GitHub", Enabled: true}
	if err := ss.CreateSSOProvider(ctx, pv); err != nil {
		t.Fatal(err)
	}
	if err := ss.PutSSOIdentity(ctx, &domain.SSOIdentity{ProviderID: pv.ID, Subject: "42", UserID: u.ID, Login: "Octo"}); err != nil {
		t.Fatal(err)
	}
	for login, want := range map[string]string{"octo": "Ada (@Octo)", "someone": "someone", "": ""} {
		if got := s.githubAuthor(ctx, login); got != want {
			t.Errorf("githubAuthor(%q) = %q, want %q", login, got, want)
		}
	}
}

func TestAccessChecksWarnOnlyWhenUsed(t *testing.T) {
	missing := &gates.SourceAccess{InstanceID: "g1", Permission: "checks: write", Pending: gates.PendingApp, AppSettingsURL: "https://github.test/settings/apps/k/permissions", Help: "steps"}
	ready := &gates.SourceAccess{InstanceID: "g2", Permission: "checks: write", Ready: true}
	used := accessChecks([]*gates.SourceAccess{missing, ready}, map[string]string{"g1": "GitHub"}, true)
	if len(used) != 2 || used[0].Status != doctor.Warn || used[1].Status != doctor.OK || used[0].Title != "GitHub: approve from GitHub" {
		t.Fatalf("approvals in use: %+v", used)
	}
	unused := accessChecks([]*gates.SourceAccess{missing}, nil, false)
	if unused[0].Status != doctor.Skip || unused[0].Fix == "" {
		t.Errorf("approvals unused: %+v, want a skipped note that still says how to fix it", unused[0])
	}
}
