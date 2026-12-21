package teams_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams"
)

// Deleting a user deletes their owned records of the kinds marked Delete in
// the same transaction, keeps the others, leaves other people's alone, and
// audits counts only (D309).
func TestDeleteUserOwnedRecords(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	owner := f.P(t, f.Owner)
	other := f.NewUser(t, "other@example.com", domain.InstanceUser)
	put := func(kind, user, id string) {
		t.Helper()
		if err := f.St.PutRecord(ctx, &store.Record{Kind: kind, ID: user + ":" + id, Scope: "user", ScopeID: user, Data: []byte(`{"token":"sealed-secret"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []string{"github.com", "gitlab.com", "git.example.com"} {
		put("test.git", f.User.ID, h)
	}
	put("test.ai", f.User.ID, "openai")
	put("test.git", other.ID, "github.com")

	// Counting is for instance admins and names unknown users.
	if _, err := f.svc.OwnedCounts(ctx, f.P(t, f.User), f.User.ID, "test.git"); err == nil {
		t.Fatal("a non-admin counted")
	}
	if _, err := f.svc.OwnedCounts(ctx, owner, "nobody", "test.git"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
	n, err := f.svc.OwnedCounts(ctx, owner, f.User.ID, "test.git", "test.ai", "test.none")
	if err != nil || n["test.git"] != 3 || n["test.ai"] != 1 || n["test.none"] != 0 {
		t.Fatalf("counts %v %v", n, err)
	}

	if err := f.svc.DeleteUser(ctx, owner, f.User.ID,
		teams.OwnedRecords{Kind: "test.git", Delete: true}, teams.OwnedRecords{Kind: "test.ai"}); err != nil {
		t.Fatal(err)
	}
	left := func(kind, user string) int {
		l, err := f.St.ListRecords(ctx, store.RecordFilter{Kind: kind, Scope: "user", ScopeIDs: []string{user}}, store.Page{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return len(l.Items)
	}
	if g, a, o := left("test.git", f.User.ID), left("test.ai", f.User.ID), left("test.git", other.ID); g != 0 || a != 1 || o != 1 {
		t.Fatalf("left: git %d, ai %d (kept), other's %d", g, a, o)
	}
	l, err := f.St.ListAudit(context.Background(), audit.Filter{}, store.Page{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var after string
	for _, e := range l.Items {
		if e.Action == "user.deleted" {
			after = string(e.After)
		}
	}
	if !strings.Contains(after, `"ownedDeleted":{"test.git":3}`) || !strings.Contains(after, `"ownedKept":{"test.ai":1}`) || strings.Contains(after, "sealed-secret") {
		t.Fatalf("audit after: %s", after)
	}

	// A refused delete (the owner) removes nothing: one transaction.
	put("test.git", f.Owner.ID, "github.com")
	if err := f.svc.DeleteUser(ctx, owner, f.Owner.ID, teams.OwnedRecords{Kind: "test.git", Delete: true}); err == nil {
		t.Fatal("deleted the owner")
	}
	if left("test.git", f.Owner.ID) != 1 {
		t.Fatal("a refused delete removed records")
	}
}
