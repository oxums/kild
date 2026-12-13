package storetest

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// testTokensP2 covers project-wide, deploy and federated tokens, the rotation
// grace (ExpireToken) and pruning of expired federated tokens.
func testTokensP2(t *testing.T, s store.Store) {
	u := newUser(t, s, "tok2@example.com")
	_, p, e := newEnv(t, s)
	_, h1 := domain.NewSecret(domain.TokenProject)
	pt := &domain.Token{Type: domain.TokenProject, Name: "proj", UserID: u.ID, ProjectID: p.ID, Hash: h1, ExpiresAt: time.Now().Add(time.Hour)}
	must(t, s.CreateToken(ctx, pt))
	got, err := s.GetTokenByHash(ctx, h1)
	must(t, err)
	if got.ProjectID != p.ID || got.EnvironmentID != "" {
		t.Fatalf("project token round trip: %+v", got)
	}
	_, h2 := domain.NewSecret(domain.TokenFederated)
	ft := &domain.Token{Type: domain.TokenFederated, Name: "gha", UserID: u.ID, EnvironmentID: e.ID, TrustID: "trust_1", Subject: "repo:o/r:ref:refs/heads/main",
		Hash: h2, ExpiresAt: time.Now().Add(time.Hour)}
	must(t, s.CreateToken(ctx, ft))
	got, err = s.GetTokenByHash(ctx, h2)
	must(t, err)
	if got.TrustID != "trust_1" || got.Subject != ft.Subject {
		t.Fatalf("federated token round trip: %+v", got)
	}
	wantErr(t, s.CreateToken(ctx, &domain.Token{Type: domain.TokenDeploy, UserID: u.ID, Hash: "hd", ExpiresAt: time.Now().Add(time.Hour)}), store.ErrInvalid)

	// ExpireToken only ever moves the expiry earlier.
	must(t, s.ExpireToken(ctx, pt.ID, time.Now().Add(48*time.Hour)))
	got, _ = s.GetTokenByHash(ctx, h1)
	if got.ExpiresAt.After(time.Now().Add(2 * time.Hour)) {
		t.Fatal("ExpireToken extended a token")
	}
	must(t, s.ExpireToken(ctx, pt.ID, time.Now().Add(-time.Second)))
	_, err = s.GetTokenByHash(ctx, h1)
	wantErr(t, err, store.ErrNotFound)
	wantErr(t, s.ExpireToken(ctx, "tok_missing", time.Now()), store.ErrNotFound)

	// Pruning removes only the given types once expired or revoked.
	must(t, s.RevokeToken(ctx, ft.ID))
	n, err := s.PruneTokens(ctx, []domain.TokenType{domain.TokenFederated}, time.Now().Add(time.Second))
	must(t, err)
	if n != 1 {
		t.Fatalf("pruned %d federated tokens, want 1", n)
	}
	list, _ := s.ListTokens(ctx, u.ID)
	if len(list) != 1 || list[0].ID != pt.ID {
		t.Fatalf("after prune: %+v", list)
	}
}

func testRecords(t *testing.T, s store.Store) {
	r := &store.Record{Kind: "webhook", Scope: "project", ScopeID: "prj_a", Data: json.RawMessage(`{"url":"https://x"}`)}
	must(t, s.PutRecord(ctx, r))
	if r.ID == "" || r.CreatedAt.IsZero() || r.ID[:8] != "webhook_" {
		t.Fatalf("PutRecord did not fill id and times: %+v", r)
	}
	created := r.CreatedAt
	r.Data = json.RawMessage(`{"url":"https://y"}`)
	time.Sleep(2 * time.Millisecond)
	must(t, s.PutRecord(ctx, r))
	got, err := s.GetRecord(ctx, "webhook", r.ID)
	must(t, err)
	if string(got.Data) != `{"url":"https://y"}` || !got.CreatedAt.Equal(created) || got.ScopeID != "prj_a" {
		t.Fatalf("replace: %+v (created %v)", got, created)
	}
	_, err = s.GetRecord(ctx, "other", r.ID)
	wantErr(t, err, store.ErrNotFound)
	wantErr(t, s.PutRecord(ctx, &store.Record{Kind: "webhook", Data: json.RawMessage(`{`)}), store.ErrInvalid)

	for range 3 {
		must(t, s.PutRecord(ctx, &store.Record{Kind: "webhook.delivery", Scope: "webhook", ScopeID: r.ID}))
	}
	must(t, s.PutRecord(ctx, &store.Record{Kind: "webhook.delivery", Scope: "webhook", ScopeID: "webhook_other"}))
	l, err := s.ListRecords(ctx, store.RecordFilter{Kind: "webhook.delivery", Scope: "webhook", ScopeIDs: []string{r.ID}, Newest: true}, store.Page{Limit: 2})
	must(t, err)
	if len(l.Items) != 2 || l.Next == "" || l.Items[0].ID < l.Items[1].ID {
		t.Fatalf("newest-first page: %+v", l)
	}
	l2, err := s.ListRecords(ctx, store.RecordFilter{Kind: "webhook.delivery", Scope: "webhook", ScopeIDs: []string{r.ID}, Newest: true}, store.Page{After: l.Next, Limit: 2})
	must(t, err)
	if len(l2.Items) != 1 || l2.Next != "" {
		t.Fatalf("second page: %+v", l2)
	}
	all, _ := s.ListRecords(ctx, store.RecordFilter{Kind: "webhook.delivery"}, store.Page{})
	if len(all.Items) != 4 || all.Items[0].ID > all.Items[1].ID {
		t.Fatalf("all, oldest first: %d", len(all.Items))
	}
	_, err = s.ListRecords(ctx, store.RecordFilter{}, store.Page{})
	wantErr(t, err, store.ErrInvalid)

	n, err := s.PruneRecords(ctx, "webhook.delivery", time.Now().Add(time.Second))
	must(t, err)
	if n != 4 {
		t.Fatalf("pruned %d", n)
	}
	must(t, s.DeleteRecord(ctx, "webhook", r.ID))
	wantErr(t, s.DeleteRecord(ctx, "webhook", r.ID), store.ErrNotFound)

	// Records written in a transaction roll back with it.
	_ = s.Tx(ctx, func(tx store.Tx) error {
		must(t, tx.PutRecord(ctx, &store.Record{Kind: "notify.channel", ID: "channel_tx"}))
		return store.ErrConflict
	})
	_, err = s.GetRecord(ctx, "notify.channel", "channel_tx")
	wantErr(t, err, store.ErrNotFound)
}
