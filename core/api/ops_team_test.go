package api_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

// The team endpoints end to end: path and query parameters reach the
// handlers, invites redeem over HTTP, the audit log pages and filters, and a
// deploy over quota fails with the explained reason.
func TestTeamAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("team")
	ws := p.Project.WorkspaceID
	bob := h.user(owner, "bob@example.com", "user")
	var users []struct{ ID, Email string }
	var page struct {
		Items []struct{ ID, Email string }
	}
	owner.ok("GET", "/v1/team/users", nil, &page)
	users = page.Items
	bobID := ""
	for _, u := range users {
		if u.Email == "bob@example.com" {
			bobID = u.ID
		}
	}
	if bobID == "" {
		t.Fatalf("users: %+v", users)
	}

	// Members: PUT and DELETE carry {id} and {userId}.
	members := "/v1/workspaces/" + ws + "/members"
	bob.fails(404, "", "PUT", members+"/"+bobID, map[string]string{"role": "admin"})
	owner.ok("PUT", members+"/"+bobID, map[string]string{"role": "member"}, nil)
	var list []struct{ UserID, Role string }
	owner.ok("GET", members, nil, &list)
	if len(list) != 2 {
		t.Fatalf("members: %+v", list)
	}
	owner.fails(428, "", "DELETE", members+"/"+bobID, nil)
	owner.ok("DELETE", members+"/"+bobID+"?confirm=true", nil, nil)

	// Invites: create, inspect and accept signed out.
	var inv struct {
		Invite struct{ ID string }
		Secret string
		URL    string
	}
	owner.ok("POST", "/v1/invites", map[string]any{"email": "carol@example.com", "workspaceId": ws, "workspaceRole": "viewer"}, &inv)
	if !strings.Contains(inv.URL, "/invite#token="+inv.Secret) {
		t.Fatalf("invite url: %+v", inv)
	}
	anon := h.client()
	var view struct{ State, WorkspaceRole string }
	anon.ok("POST", "/v1/invites/inspect", map[string]string{"token": inv.Secret}, &view)
	if view.State != "pending" || view.WorkspaceRole != "viewer" {
		t.Fatalf("inspect: %+v", view)
	}
	anon.ok("POST", "/v1/invites/accept", map[string]string{"token": inv.Secret, "name": "Carol", "password": "correct horse battery"}, nil)
	anon.ok("GET", members, nil, &list) // signed in by the accept
	anon.fails(410, "invite_gone", "POST", "/v1/invites/accept", map[string]string{"token": inv.Secret, "password": "correct horse battery"})
	// Its creator hears about it, in their inbox.
	var inbox struct{ Items []struct{ Title string } }
	owner.ok("GET", "/v1/me/notifications", nil, &inbox)
	if !slices.ContainsFunc(inbox.Items, func(i struct{ Title string }) bool { return i.Title == "Carol accepted your invite" }) {
		t.Fatalf("inviter's inbox: %+v", inbox.Items)
	}

	// Audit: filters and paging are real query parameters.
	var a struct {
		Items []struct{ ID, Action, ActorKind string }
		Next  string
	}
	owner.ok("GET", "/v1/audit?action=member.&limit=1", nil, &a)
	if len(a.Items) != 1 || a.Next == "" || !strings.HasPrefix(a.Items[0].Action, "member.") {
		t.Fatalf("audit page 1: %+v", a)
	}
	first := a.Items[0].ID
	owner.ok("GET", "/v1/audit?action=member.&limit=1&after="+a.Next, nil, &a)
	if len(a.Items) != 1 || a.Items[0].ID == first {
		t.Fatalf("audit page 2: %+v", a)
	}
	owner.ok("GET", "/v1/audit?id="+first, nil, &a)
	if len(a.Items) != 1 || a.Items[0].ID != first {
		t.Fatalf("audit by id: %+v", a)
	}
	owner.ok("GET", "/v1/audit?action=member.&actorKind=system", nil, &a)
	if len(a.Items) != 0 {
		t.Fatalf("actorKind filter: %+v", a)
	}
	bob.fails(403, "", "GET", "/v1/audit", nil)

	// Password sign-ins, failures and sign-outs are audited.
	h.client().fails(401, "", "POST", "/v1/session", map[string]string{"email": "bob@example.com", "password": "wrong password here"})
	owner.ok("GET", "/v1/audit?action=auth.sign_in_failed", nil, &a)
	if len(a.Items) != 1 || a.Items[0].ActorKind != "system" {
		t.Fatalf("failed sign-in: %+v", a)
	}
	owner.ok("GET", "/v1/audit?action=auth.signed_in&actor="+bobID, nil, &a)
	if len(a.Items) != 1 {
		t.Fatalf("sign-in: %+v", a)
	}
	bob.ok("DELETE", "/v1/session", nil, nil)
	owner.ok("GET", "/v1/audit?action=auth.signed_out&actor="+bobID, nil, &a)
	if len(a.Items) != 1 {
		t.Fatalf("sign-out: %+v", a)
	}
	var v struct{ OK bool }
	owner.ok("GET", "/v1/audit/verify", nil, &v)
	if !v.OK {
		t.Fatal("chain broken")
	}

	var pol struct {
		SSOOnly           bool
		CurrentSessionSSO bool `json:"currentSessionSso"`
	}
	owner.ok("GET", "/v1/admin/sso/policy", nil, &pol)
	if pol.SSOOnly || pol.CurrentSessionSSO {
		t.Fatalf("policy: %+v", pol)
	}
	owner.fails(409, "sso_session_required", "PUT", "/v1/admin/sso/policy", map[string]any{"ssoOnly": true, "confirm": true})

	// Quota: the second service is refused at deploy, with the reason.
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeWorkspace, ID: ws}, "quota.workspace.services", 1, ""); err != nil {
		t.Fatal(err)
	}
	env := "/v1/environments/" + p.Environment.ID
	owner.stageService(p.Environment.ID, "one")
	two, _ := owner.stageService(p.Environment.ID, "two")
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	st := owner.waitStatus(p.Environment.ID, two, func(s statusOut) bool { return s.LastDeployFailed || s.State == "failed" })
	if !strings.Contains(st.Message, "quota.workspace.services") {
		var q struct{ Usage map[string]float64 }
		owner.ok("GET", "/v1/workspaces/"+ws+"/quota", nil, &q)
		t.Fatalf("quota refusal not explained: %+v (usage %v)", st, q.Usage)
	}
}
