package api_test

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/store"
)

// D309: deleting a user deletes their git credentials and own AI keys
// unless ?keepGitCredentials / ?keepAiKeys; GET .../owned counts them.
func TestDeleteUserOwnedData(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	ids := map[string]string{}
	for _, email := range []string{"bob@example.com", "carol@example.com"} {
		c := h.user(owner, email, "user")
		c.ok("POST", "/v1/me/git-credentials", map[string]any{"host": "github.com", "token": "ghp_fake0123456789abcdefWXYZ"}, nil)
		var me struct{ ID string }
		c.ok("GET", "/v1/me", nil, &me)
		ids[email] = me.ID
		for kind, id := range map[string]string{ai.RecordUserKey: me.ID + ":openai", "assistant.fixes": "dep_1:" + me.ID} {
			if err := h.st.PutRecord(context.Background(), &store.Record{Kind: kind, ID: id, Scope: "user", ScopeID: me.ID, Data: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	bob, carol := ids["bob@example.com"], ids["carol@example.com"]
	var n struct{ GitCredentials, AIKeys int }
	owner.ok("GET", "/v1/team/users/"+bob+"/owned", nil, &n)
	if n.GitCredentials != 1 || n.AIKeys != 1 {
		t.Fatalf("owned: %+v", n)
	}
	left := func(kind, user string) int {
		l, err := h.st.ListRecords(context.Background(), store.RecordFilter{Kind: kind, Scope: "user", ScopeIDs: []string{user}}, store.Page{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return len(l.Items)
	}

	owner.ok("DELETE", "/v1/team/users/"+bob+"?confirm=bob@example.com", nil, nil)
	if left(coding.KindGitCredential, bob) != 0 || left(ai.RecordUserKey, bob) != 0 || left("assistant.fixes", bob) != 0 {
		t.Fatal("bob's records survived the default delete")
	}
	owner.ok("DELETE", "/v1/team/users/"+carol+"?confirm=carol@example.com&keepGitCredentials=true&keepAiKeys=true", nil, nil)
	if left(coding.KindGitCredential, carol) != 1 || left(ai.RecordUserKey, carol) != 1 {
		t.Fatal("carol's kept records were deleted")
	}
	owner.fails(404, "", "GET", "/v1/team/users/"+bob+"/owned", nil)
}
