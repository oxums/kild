package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/store"
)

// D311: an admin lists and deletes what deleted users left (kept by D309):
// live users never show up, one record or all of them, never a secret.
func TestTeamLeftovers(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	const token, sealedKey = "ghp_fake0123456789abcdefWXYZ", "SEALED-FAKE-KEY-0000"
	ids := map[string]string{}
	var dave *client
	for _, email := range []string{"bob@example.com", "carol@example.com", "dave@example.com"} {
		c := h.user(owner, email, "user")
		c.ok("POST", "/v1/me/git-credentials", map[string]any{"host": "github.com", "token": token}, nil)
		var me struct{ ID string }
		c.ok("GET", "/v1/me", nil, &me)
		ids[email] = me.ID
		if err := h.st.PutRecord(context.Background(), &store.Record{Kind: ai.RecordUserKey, ID: me.ID + ":openai", Scope: "user", ScopeID: me.ID,
			Data: []byte(`{"instance":"openai","key":"` + sealedKey + `"}`)}); err != nil {
			t.Fatal(err)
		}
		dave = c
	}
	bob, carol, daveID := ids["bob@example.com"], ids["carol@example.com"], ids["dave@example.com"]
	keep := "&keepGitCredentials=true&keepAiKeys=true"
	owner.ok("DELETE", "/v1/team/users/"+bob+"?confirm=bob@example.com"+keep, nil, nil)
	owner.ok("DELETE", "/v1/team/users/"+carol+"?confirm=carol@example.com"+keep, nil, nil)

	type rec struct{ Kind, ID, Label, Hint string }
	type list struct {
		Users []struct {
			UserID, Email          string
			GitCredentials, AIKeys int
			Records                []rec
		}
	}
	get := func() (list, string) {
		var l list
		res := owner.do("GET", "/v1/team/leftovers", nil, &l)
		raw, _ := io.ReadAll(res.Body)
		return l, string(raw)
	}
	l, raw := get()
	if strings.Contains(raw, token) || strings.Contains(raw, sealedKey) {
		t.Fatalf("a secret leaked: %s", raw)
	}
	if len(l.Users) != 2 {
		t.Fatalf("want bob and carol only (dave is live): %s", raw)
	}
	for _, u := range l.Users {
		if u.UserID == daveID || u.GitCredentials != 1 || u.AIKeys != 1 || len(u.Records) != 2 || !strings.HasSuffix(u.Email, "@example.com") {
			t.Fatalf("leftover %+v", u)
		}
	}

	// Non-admins are refused; a live user's records are never deletable here.
	dave.fails(403, "", "GET", "/v1/team/leftovers", nil)
	dave.fails(403, "", "DELETE", "/v1/team/leftovers/"+bob, nil)
	owner.fails(404, "", "DELETE", "/v1/team/leftovers/"+daveID, nil)
	owner.fails(404, "", "DELETE", "/v1/team/leftovers/"+daveID+"/ai_key/"+url.PathEscape(daveID+":openai"), nil)
	owner.fails(404, "", "DELETE", "/v1/team/leftovers/usr_nobody", nil)
	// A record of another former user under bob's id is not bob's.
	owner.fails(404, "", "DELETE", "/v1/team/leftovers/"+bob+"/ai_key/"+url.PathEscape(carol+":openai"), nil)

	// Delete one of bob's, then all of carol's.
	owner.ok("DELETE", "/v1/team/leftovers/"+bob+"/ai_key/"+url.PathEscape(bob+":openai"), nil, nil)
	owner.fails(404, "", "DELETE", "/v1/team/leftovers/"+bob+"/ai_key/"+url.PathEscape(bob+":openai"), nil)
	owner.ok("DELETE", "/v1/team/leftovers/"+carol, nil, nil)
	owner.fails(404, "", "DELETE", "/v1/team/leftovers/"+carol, nil)
	l, raw = get()
	if len(l.Users) != 1 || l.Users[0].UserID != bob || l.Users[0].AIKeys != 0 || l.Users[0].GitCredentials != 1 || l.Users[0].Records[0].Hint == "" {
		t.Fatalf("after deletes: %s", raw)
	}
	var dv struct{ Items []any }
	dave.ok("GET", "/v1/me/git-credentials", nil, &dv)
	if len(dv.Items) != 1 {
		t.Fatalf("dave's credential was touched: %v", dv)
	}

	// Audited with kinds and counts, never a value.
	var as audit.Store = h.st
	al, err := as.ListAudit(context.Background(), audit.Filter{Action: "user.leftovers_deleted"}, store.Page{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(al.Items) != 2 {
		t.Fatalf("audit entries: %d", len(al.Items))
	}
	b, _ := json.Marshal(al.Items)
	if strings.Contains(string(b), token) || strings.Contains(string(b), sealedKey) || !strings.Contains(string(b), `"ai.user_key":1`) {
		t.Fatalf("audit: %s", b)
	}
}
