// Package storetest is the engine-agnostic test suite every store engine
// must pass. An engine's test calls Run with a function that opens a fresh,
// empty store:
//
//	func TestStore(t *testing.T) {
//		storetest.Run(t, func(t *testing.T) store.Store { … })
//	}
package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Run runs every test against stores made by open.
func Run(t *testing.T, open func(t *testing.T) store.Store) {
	tests := []struct {
		name string
		fn   func(t *testing.T, s store.Store)
	}{
		{"Instance", testInstance},
		{"Users", testUsers},
		{"SessionsAndTokens", testSessionsAndTokens},
		{"SSOSessions", testSSOSessions},
		{"Tenancy", testTenancy},
		{"Pagination", testPagination},
		{"Revisions", testRevisions},
		{"RevokedTokens", testRevokedTokens},
		{"Changesets", testChangesets},
		{"ChangesetConflict", testChangesetConflict},
		{"Layout", testLayout},
		{"Deployments", testDeployments},
		{"DeploymentsAt", testDeploymentsAt},
		{"Components", testComponents},
		{"Outbox", testOutbox},
		{"Jobs", testJobs},
		{"JobLeaseExpiry", testJobLeaseExpiry},
		{"Config", testConfig},
		{"IdempotencyKeys", testIdempotencyKeys},
		{"TokensP2", testTokensP2},
		{"Records", testRecords},
		{"Backups", testBackups},
		{"Queue", testQueue},
		{"EgressUsage", testEgressUsage},
		{"Placements", testPlacements},
		{"VolumeLeases", testVolumeLeases},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.fn(t, open(t))
		})
	}
}

var ctx = store.WithActor(context.Background(), "usr_test")

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("want %v, got %v", target, err)
	}
}

func newUser(t *testing.T, s store.Store, email string) *domain.User {
	t.Helper()
	u := &domain.User{Email: email, Name: email}
	must(t, s.CreateUser(ctx, u))
	return u
}

func newEnv(t *testing.T, s store.Store) (*domain.Workspace, *domain.Project, *domain.Environment) {
	t.Helper()
	ws := &domain.Workspace{Name: "Team " + domain.NewID("x")}
	must(t, s.CreateWorkspace(ctx, ws, ""))
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(t, s.CreateProject(ctx, p))
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, s.CreateEnvironment(ctx, e, nil))
	return ws, p, e
}

func resource(name string) json.RawMessage {
	raw, _ := json.Marshal(domain.Resource{Kind: domain.KindService, Name: name, Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"}})
	return raw
}

func testInstance(t *testing.T, s store.Store) {
	i, err := s.GetInstance(ctx)
	must(t, err)
	if i.ID == "" || i.Name == "" {
		t.Fatalf("instance row missing: %+v", i)
	}
	i.Name, i.RegistrationOpen = "Home lab", true
	must(t, s.UpdateInstance(ctx, i))
	got, _ := s.GetInstance(ctx)
	if got.Name != "Home lab" || !got.RegistrationOpen {
		t.Fatalf("update lost: %+v", got)
	}
}

func testUsers(t *testing.T, s store.Store) {
	u := newUser(t, s, "Ada@Example.com")
	if u.Email != "ada@example.com" || u.Role != domain.InstanceUser || u.ID == "" {
		t.Fatalf("defaults not applied: %+v", u)
	}
	wantErr(t, s.CreateUser(ctx, &domain.User{Email: "ADA@example.com"}), store.ErrConflict)
	got, err := s.GetUserByEmail(ctx, "ada@EXAMPLE.com")
	must(t, err)
	if got.ID != u.ID || !got.CreatedAt.Equal(u.CreatedAt) {
		t.Fatalf("round trip: %+v vs %+v", got, u)
	}
	// A password is written alone, and only over the one that was read.
	must(t, s.SetPasswordHash(ctx, u.ID, got.PasswordHash, "one"))
	wantErr(t, s.SetPasswordHash(ctx, u.ID, got.PasswordHash, "two"), store.ErrConflict)
	wantErr(t, s.SetPasswordHash(ctx, "usr_missing", "", "two"), store.ErrConflict)
	got.Role = domain.InstanceAdmin
	must(t, s.UpdateUser(ctx, got)) // read before the password changed
	if now, err := s.GetUser(ctx, u.ID); err != nil || now.PasswordHash != "one" || now.Role != domain.InstanceAdmin {
		t.Fatalf("an update brought the old password back: %+v %v", now, err)
	}
	b := newUser(t, s, "b@example.com")
	m, err := s.GetUsers(ctx, []string{u.ID, b.ID, "usr_missing"})
	must(t, err)
	if len(m) != 2 || m[u.ID].Role != domain.InstanceAdmin {
		t.Fatalf("batch get: %+v", m)
	}
	n, _ := s.CountUsers(ctx)
	if n != 2 {
		t.Fatalf("count %d", n)
	}
	must(t, s.DeleteUser(ctx, b.ID))
	_, err = s.GetUser(ctx, b.ID)
	wantErr(t, err, store.ErrNotFound)
	wantErr(t, s.DeleteUser(ctx, b.ID), store.ErrNotFound)
}

func testSessionsAndTokens(t *testing.T, s store.Store) {
	u := newUser(t, s, "s@example.com")
	_, hash := domain.NewSecret(domain.TokenSession)
	sess := &domain.Session{UserID: u.ID, TokenHash: hash, ExpiresAt: time.Now().Add(time.Hour)}
	must(t, s.CreateSession(ctx, sess))
	got, err := s.GetSessionByHash(ctx, hash)
	must(t, err)
	if got.ID != sess.ID {
		t.Fatal("wrong session")
	}
	// An expired session is invisible and pruned.
	_, old := domain.NewSecret(domain.TokenSession)
	must(t, s.CreateSession(ctx, &domain.Session{UserID: u.ID, TokenHash: old, ExpiresAt: time.Now().Add(-time.Minute)}))
	_, err = s.GetSessionByHash(ctx, old)
	wantErr(t, err, store.ErrNotFound)
	n, err := s.PruneSessions(ctx, time.Now())
	must(t, err)
	if n != 1 {
		t.Fatalf("pruned %d", n)
	}
	must(t, s.TouchSession(ctx, sess.ID, time.Now(), time.Now().Add(2*time.Hour)))
	n, err = s.DeleteUserSessions(ctx, u.ID, sess.ID)
	must(t, err)
	if n != 0 {
		t.Fatalf("deleted the kept session")
	}
	must(t, s.DeleteSession(ctx, sess.ID))

	tok, th := domain.NewSecret(domain.TokenPersonal)
	tk := &domain.Token{Type: domain.TokenPersonal, Name: "ci", UserID: u.ID, Hash: th, Hint: domain.SecretHint(tok), ExpiresAt: time.Now().Add(time.Hour), Scopes: []string{"read"}}
	must(t, s.CreateToken(ctx, tk))
	gt, err := s.GetTokenByHash(ctx, th)
	must(t, err)
	if gt.Scopes[0] != "read" || gt.Hint != tk.Hint {
		t.Fatalf("token round trip: %+v", gt)
	}
	must(t, s.TouchToken(ctx, tk.ID, time.Now(), "10.0.0.9"))
	must(t, s.TouchToken(ctx, tk.ID, time.Now(), "10.0.0.1"))
	wantErr(t, s.TouchToken(ctx, "tok_missing", time.Now(), "10.0.0.1"), store.ErrNotFound)
	evs, err := s.EventsAfter(ctx, 0, []string{domain.TopicUser(u.ID)}, 0)
	must(t, err)
	used := 0
	for _, ev := range evs {
		if ev.Kind == "token.used" {
			used++
			if ev.SubjectID != tk.ID || !strings.Contains(string(ev.Payload), "10.0.0.9") {
				t.Fatalf("first use event: %+v", ev)
			}
		}
	}
	if used != 1 {
		t.Fatalf("%d token.used events, want one for the first use only", used)
	}
	must(t, s.RevokeToken(ctx, tk.ID))
	_, err = s.GetTokenByHash(ctx, th)
	wantErr(t, err, store.ErrNotFound)
	list, _ := s.ListTokens(ctx, u.ID)
	if len(list) != 1 || list[0].RevokedAt == nil || list[0].LastUsedIP != "10.0.0.1" {
		t.Fatalf("list: %+v", list)
	}
	wantErr(t, s.CreateToken(ctx, &domain.Token{Type: domain.TokenProject, UserID: u.ID, Hash: "h", ExpiresAt: time.Now().Add(time.Hour)}), store.ErrInvalid)
}

func testTenancy(t *testing.T, s store.Store) {
	alice, bob, carol := newUser(t, s, "alice@x.io"), newUser(t, s, "bob@x.io"), newUser(t, s, "carol@x.io")
	ws := &domain.Workspace{Name: "Acme Corp"}
	must(t, s.CreateWorkspace(ctx, ws, alice.ID))
	if ws.Slug != "acme-corp" {
		t.Fatalf("slug %q", ws.Slug)
	}
	wantErr(t, s.CreateWorkspace(ctx, &domain.Workspace{Name: "Acme  corp"}, ""), store.ErrConflict)
	p1 := &domain.Project{WorkspaceID: ws.ID, Name: "one"}
	p2 := &domain.Project{WorkspaceID: ws.ID, Name: "two"}
	must(t, s.CreateProject(ctx, p1))
	must(t, s.CreateProject(ctx, p2))
	must(t, s.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p2.ID, UserID: bob.ID, Role: string(domain.ProjectDeployer)}))
	wantErr(t, s.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p2.ID, UserID: bob.ID, Role: "admin"}), store.ErrInvalid)
	wantErr(t, s.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfProject, ScopeID: "prj_nope", UserID: bob.ID, Role: "viewer"}), store.ErrInvalid)

	r, err := s.Roles(ctx, alice.ID, ws.ID, p1.ID)
	must(t, err)
	if r.Instance != domain.InstanceUser || r.Workspace != domain.WorkspaceAdmin || r.Project != "" {
		t.Fatalf("alice roles %+v", r)
	}
	r, _ = s.Roles(ctx, bob.ID, ws.ID, p2.ID)
	if r.Workspace != "" || r.Project != domain.ProjectDeployer {
		t.Fatalf("bob roles %+v", r)
	}

	bobProjects, _ := s.ListProjects(ctx, store.ProjectFilter{UserID: bob.ID}, store.Page{})
	if len(bobProjects.Items) != 1 || bobProjects.Items[0].ID != p2.ID {
		t.Fatalf("bob sees %+v", bobProjects.Items)
	}
	aliceProjects, _ := s.ListProjects(ctx, store.ProjectFilter{WorkspaceID: ws.ID, UserID: alice.ID}, store.Page{})
	if len(aliceProjects.Items) != 2 {
		t.Fatalf("alice sees %d projects", len(aliceProjects.Items))
	}
	bobWS, _ := s.ListWorkspaces(ctx, store.WorkspaceFilter{UserID: bob.ID}, store.Page{})
	carolWS, _ := s.ListWorkspaces(ctx, store.WorkspaceFilter{UserID: carol.ID}, store.Page{})
	if len(bobWS.Items) != 1 || len(carolWS.Items) != 0 {
		t.Fatalf("workspace visibility: bob %d carol %d", len(bobWS.Items), len(carolWS.Items))
	}
	ms, _ := s.ListMemberships(ctx, store.MembershipFilter{UserID: bob.ID})
	if len(ms) != 1 {
		t.Fatalf("memberships %+v", ms)
	}
	p1.Name = "uno"
	p1.WorkspaceID = "" // the store fills it back
	must(t, s.UpdateProject(ctx, p1))
	if p1.WorkspaceID != ws.ID {
		t.Fatal("UpdateProject did not restore the workspace id")
	}
	must(t, s.DeleteMembership(ctx, domain.MemberOfProject, p2.ID, bob.ID))
	must(t, s.DeleteWorkspace(ctx, ws.ID))
	_, err = s.GetProject(ctx, p1.ID)
	wantErr(t, err, store.ErrNotFound)
	ms, _ = s.ListMemberships(ctx, store.MembershipFilter{UserID: alice.ID})
	if len(ms) != 0 {
		t.Fatal("workspace delete left memberships")
	}
}

func testPagination(t *testing.T, s store.Store) {
	for i := range 5 {
		newUser(t, s, string(rune('a'+i))+"@page.io")
	}
	var seen []string
	p := store.Page{Limit: 2}
	for {
		l, err := s.ListUsers(ctx, p)
		must(t, err)
		for _, u := range l.Items {
			seen = append(seen, u.ID)
		}
		if l.Next == "" {
			break
		}
		p.After = l.Next
	}
	if len(seen) != 5 {
		t.Fatalf("paged %d users", len(seen))
	}
	for i := 1; i < len(seen); i++ {
		if seen[i-1] >= seen[i] {
			t.Fatal("pages out of order")
		}
	}
}

func testRevisions(t *testing.T, s store.Store) {
	_, p, e := newEnv(t, s)
	if e.HeadRevision != 1 {
		t.Fatalf("head %d", e.HeadRevision)
	}
	head, err := s.GetRevision(ctx, e.ID, 0)
	must(t, err)
	if head.Number != 1 || len(head.Document.Resources) != 0 {
		t.Fatalf("revision 1: %+v", head)
	}
	doc := head.Document.Clone()
	doc.Resources["res_a"] = &domain.Resource{Kind: domain.KindService, Name: "api"}
	time.Sleep(5 * time.Millisecond) // the two revisions have times of their own
	rev, err := s.AppendRevision(ctx, e.ID, 1, doc, "add api")
	must(t, err)
	for at, want := range map[time.Time]int64{head.CreatedAt: 1, rev.CreatedAt.Add(-time.Millisecond): 1, rev.CreatedAt: 2, rev.CreatedAt.Add(time.Hour): 2} {
		if got, err := s.RevisionAt(ctx, e.ID, at); err != nil || got.Number != want || len(got.Document.Resources) != int(want)-1 {
			t.Fatalf("at %s: %+v %v, want revision %d", at, got, err, want)
		}
	}
	_, err = s.RevisionAt(ctx, e.ID, head.CreatedAt.Add(-time.Millisecond))
	wantErr(t, err, store.ErrNotFound)
	for _, x := range []struct {
		number int64
		since  time.Time
		limit  int
		want   []int64
	}{
		{2, rev.CreatedAt, 9, []int64{2}},
		{2, rev.CreatedAt.Add(-time.Millisecond), 9, []int64{2, 1}}, // what it had then is one of them
		{2, head.CreatedAt.Add(-time.Hour), 9, []int64{2, 1}},
		{2, head.CreatedAt, 1, []int64{2}},
		{1, head.CreatedAt, 9, []int64{1}},
	} {
		got, err := s.RevisionsSince(ctx, e.ID, x.number, x.since, x.limit)
		must(t, err)
		var is []int64
		for _, r := range got {
			if is = append(is, r.Number); len(r.Document.Resources) != int(r.Number)-1 {
				t.Fatalf("revision %d has the document of another: %+v", r.Number, r.Document)
			}
		}
		if !slices.Equal(is, x.want) {
			t.Fatalf("until %d from %s, %d at most: %v, want %v", x.number, x.since, x.limit, is, x.want)
		}
	}
	if rev.Number != 2 || rev.AuthorID != "usr_test" {
		t.Fatalf("rev %+v", rev)
	}
	_, err = s.AppendRevision(ctx, e.ID, 1, doc, "stale")
	wantErr(t, err, store.ErrConflict)
	bad := doc.Clone()
	bad.Resources["res_b"] = &domain.Resource{Kind: "spaceship", Name: "x"}
	_, err = s.AppendRevision(ctx, e.ID, 2, bad, "bad")
	wantErr(t, err, store.ErrInvalid)

	e2 := &domain.Environment{ProjectID: p.ID, Name: "staging"}
	must(t, s.CreateEnvironment(ctx, e2, doc))
	wantErr(t, s.CreateEnvironment(ctx, &domain.Environment{ProjectID: p.ID, Name: "staging"}, nil), store.ErrConflict)
	heads, err := s.HeadDocuments(ctx, []string{e.ID, e2.ID})
	must(t, err)
	if heads[e.ID].Number != 2 || heads[e2.ID].Number != 1 || heads[e2.ID].Document.Resources["res_a"] == nil {
		t.Fatalf("heads %+v", heads)
	}
	envs, _ := s.ListEnvironments(ctx, p.ID)
	if len(envs) != 2 {
		t.Fatalf("envs %d", len(envs))
	}
	hist, err := s.ListRevisions(ctx, e.ID, store.Page{Limit: 1})
	must(t, err)
	if len(hist.Items) != 1 || hist.Items[0].Number != 2 || hist.Items[0].Document != nil || hist.Next != "2" {
		t.Fatalf("history page 1: %+v", hist)
	}
	hist, _ = s.ListRevisions(ctx, e.ID, store.Page{Limit: 1, After: hist.Next})
	if len(hist.Items) != 1 || hist.Items[0].Number != 1 || hist.Next != "" {
		t.Fatalf("history page 2: %+v", hist)
	}
	e.Protected, e.Protection = true, &domain.Protection{Roles: []string{"owner"}}
	must(t, s.UpdateEnvironment(ctx, e))
	got, _ := s.GetEnvironment(ctx, e.ID)
	if !got.Protected || got.Protection.Roles[0] != "owner" || got.HeadRevision != 2 {
		t.Fatalf("env update: %+v", got)
	}

	doc = doc.Clone() // res_a is deleted, and only named by what takes its place
	doc.Resources = map[string]*domain.Resource{"res_b": {Kind: domain.KindService, Name: "web", Variables: map[string]domain.Variable{"API": {Value: "${{ res_a.URL }}"}}, Spec: json.RawMessage(`{"config":{"startCommand":"run \"res_a\""}}`)}}
	_, err = s.AppendRevision(ctx, e.ID, 2, doc, "web for api")
	must(t, err)
	for id, want := range map[string]int64{"res_a": 2, "res_b": 3} {
		if got, err := s.LastRevisionWith(ctx, e.ID, id); err != nil || got.Number != want || got.Document.Resources[id] == nil {
			t.Fatalf("the last with %s: %+v %v, want revision %d", id, got, err, want)
		}
	}
	_, err = s.LastRevisionWith(ctx, e.ID, "res_c")
	wantErr(t, err, store.ErrNotFound)
}

// testRevokedTokens: no older settings make tokens valid again that Rotate
// tokens revoked: not those of what is there, not those of what was deleted, and
// not a draft from before all that.
func testRevokedTokens(t *testing.T, s store.Store) {
	_, _, e := newEnv(t, s)
	at := func(generation string) json.RawMessage {
		return json.RawMessage(`{"kind":"kv","name":"cache","spec":{"config":{` + generation + `}}}`)
	}
	ahead := "res_" + strings.ToLower(ulid.MustNew(ulid.Timestamp(time.Now().Add(23*time.Hour)), ulid.DefaultEntropy()).String()) // by a clock that was set back since
	for _, id := range []string{domain.NewID(domain.PrefixResource), ahead, "res_a"} {
		is := func(what string, want int64) {
			t.Helper()
			head, err := s.GetRevision(ctx, e.ID, 0)
			must(t, err)
			if r := head.Document.Resources[id]; r == nil || r.TokenGeneration() != want {
				t.Fatalf("%s: %+v, want generation %d", what, r, want)
			}
		}
		write := func(generation string) { // "-": it is deleted
			t.Helper()
			head, err := s.GetRevision(ctx, e.ID, 0)
			must(t, err)
			doc := head.Document.Clone()
			if delete(doc.Resources, id); generation != "-" {
				doc.Resources[id] = new(domain.Resource)
				must(t, json.Unmarshal(at(generation), doc.Resources[id]))
			}
			rev, err := s.AppendRevision(ctx, e.ID, head.Number, doc, "")
			must(t, err)
			if stored, err := s.GetRevision(ctx, e.ID, 0); err != nil || len(domain.PatchesBetween(stored.Document, doc)) > 0 || len(domain.PatchesBetween(stored.Document, rev.Document)) > 0 {
				t.Fatalf("the caller has other settings than the store: %v", err)
			}
			// What browsers are told makes the same of the settings they have.
			evs, err := s.EventsAfter(ctx, 0, []string{domain.TopicEnv(e.ID)}, 0)
			must(t, err)
			var told struct{ Patches []domain.Patch }
			must(t, json.Unmarshal(evs[len(evs)-1].Payload, &told))
			if seen, err := domain.ApplyPatches(head.Document, told.Patches); err != nil || len(domain.PatchesBetween(seen, rev.Document)) > 0 {
				t.Fatalf("browsers were told something else: %v %+v", err, told.Patches)
			}
		}
		write(`"tokenGeneration":1`)
		write(`"tokenGeneration":2`)
		is("rotated", 2)
		write(`"tokenGeneration":1`)
		is("older settings", 2)
		write(``)
		is("settings from before the first rotation", 2)
		write("-")
		write(`"tokenGeneration":1`)
		is("back after it was deleted", 2)

		write("-")
		d, err := s.OpenChangeset(ctx, e.ID, "usr_late")
		must(t, err)
		_, err = s.AddPatch(ctx, d.ID, domain.Patch{ResourceID: id, Op: domain.PatchPut, Value: at(`"tokenGeneration":2`)})
		must(t, err)
		write(`"tokenGeneration":2`) // meanwhile somebody else brings it back, revokes its tokens and deletes it again
		write(`"tokenGeneration":3`)
		write("-")
		_, err = s.ApplyChangeset(ctx, d.ID)
		must(t, err)
		is("a draft from before", 3)
		write("-") // the next one has the same name
	}
}

func testChangesets(t *testing.T, s store.Store) {
	_, _, e := newEnv(t, s)
	cs, err := s.OpenChangeset(ctx, e.ID, "usr_a")
	must(t, err)
	again, _ := s.OpenChangeset(ctx, e.ID, "usr_a")
	if again.ID != cs.ID {
		t.Fatal("OpenChangeset made a second draft")
	}
	cs, err = s.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchPut, Value: resource("api")})
	must(t, err)
	cs, err = s.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchUpdate, Value: json.RawMessage(`{"group":"backend"}`)})
	must(t, err)
	if len(cs.Patches) != 1 || cs.Patches[0].Op != domain.PatchPut {
		t.Fatalf("patches not composed: %+v", cs.Patches)
	}
	_, err = s.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: "res_nope", Op: domain.PatchUpdate, Value: json.RawMessage(`{"name":"x"}`)})
	wantErr(t, err, store.ErrInvalid)
	doc, diff, err := s.DraftDocument(ctx, cs.ID)
	must(t, err)
	if doc.Resources["res_api"].Group != "backend" || len(diff.Resources) != 1 || diff.Resources[0].Change != domain.ResourceAdded {
		t.Fatalf("draft: %+v %+v", doc, diff)
	}
	must(t, s.SetChangesetMessage(ctx, cs.ID, "Add the API"))
	rev, err := s.ApplyChangeset(ctx, cs.ID)
	must(t, err)
	if rev.Number != 2 || rev.Message != "Add the API" || rev.ChangesetID != cs.ID {
		t.Fatalf("applied rev %+v", rev)
	}
	_, err = s.ApplyChangeset(ctx, cs.ID)
	wantErr(t, err, store.ErrConflict)
	applied, _ := s.ListChangesets(ctx, e.ID, domain.ChangesetApplied)
	if len(applied) != 1 || applied[0].AppliedRevision != 2 {
		t.Fatalf("applied list %+v", applied)
	}

	// Two drafts on the same base touching different fields both apply.
	a, _ := s.OpenChangeset(ctx, e.ID, "usr_a")
	b, _ := s.OpenChangeset(ctx, e.ID, "usr_b")
	_, err = s.AddPatch(ctx, a.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchUpdate, Value: json.RawMessage(`{"name":"api-v2"}`)})
	must(t, err)
	_, err = s.AddPatch(ctx, b.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchUpdate, Value: json.RawMessage(`{"group":"core"}`)})
	must(t, err)
	_, err = s.ApplyChangeset(ctx, a.ID)
	must(t, err)
	rev, err = s.ApplyChangeset(ctx, b.ID) // replayed onto revision 3
	must(t, err)
	head, _ := s.GetRevision(ctx, e.ID, 0)
	if rev.Number != 4 || head.Document.Resources["res_api"].Name != "api-v2" || head.Document.Resources["res_api"].Group != "core" {
		t.Fatalf("replay lost a change: %+v", head.Document.Resources["res_api"])
	}

	d, _ := s.OpenChangeset(ctx, e.ID, "usr_a")
	_, err = s.ApplyChangeset(ctx, d.ID)
	wantErr(t, err, store.ErrInvalid) // empty
	d, _ = s.AddPatch(ctx, d.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchDelete})
	d, _ = s.DiscardPatch(ctx, d.ID, "res_api")
	if len(d.Patches) != 0 {
		t.Fatal("DiscardPatch kept the patch")
	}
	must(t, s.DiscardChangeset(ctx, d.ID))
	wantErr(t, s.DiscardChangeset(ctx, d.ID), store.ErrConflict)
}

func testChangesetConflict(t *testing.T, s store.Store) {
	_, _, e := newEnv(t, s)
	seed, _ := s.OpenChangeset(ctx, e.ID, "usr_a")
	_, _ = s.AddPatch(ctx, seed.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchPut, Value: resource("api")})
	_, err := s.ApplyChangeset(ctx, seed.ID)
	must(t, err)
	a, _ := s.OpenChangeset(ctx, e.ID, "usr_a")
	b, _ := s.OpenChangeset(ctx, e.ID, "usr_b")
	_, _ = s.AddPatch(ctx, a.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchUpdate, Value: json.RawMessage(`{"name":"alpha"}`)})
	_, _ = s.AddPatch(ctx, b.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchUpdate, Value: json.RawMessage(`{"name":"beta"}`)})
	_, err = s.ApplyChangeset(ctx, a.ID)
	must(t, err)
	_, err = s.ApplyChangeset(ctx, b.ID)
	var ce *domain.ConflictError
	if !errors.As(err, &ce) || ce.Head != 3 || ce.Conflicts[0].Path != "/name" || ce.Conflicts[0].Head != "alpha" || ce.Conflicts[0].Mine != "beta" {
		t.Fatalf("want a conflict on /name, got %v", err)
	}
	still, _ := s.GetChangeset(ctx, b.ID)
	if still.State != domain.ChangesetDraft {
		t.Fatal("a conflicting changeset must stay a draft")
	}
}

func testLayout(t *testing.T, s store.Store) {
	_, p, e := newEnv(t, s)
	must(t, s.SetPositions(ctx, p.ID, map[string]domain.Position{"res_a": {X: 1, Y: 2}, "res_b": {X: 3, Y: 4}}))
	must(t, s.SetPositions(ctx, p.ID, map[string]domain.Position{"res_a": {X: 10, Y: 20}}))
	l, err := s.Layout(ctx, p.ID)
	must(t, err)
	if len(l) != 2 || l["res_a"].X != 10 || l["res_b"].Y != 4 {
		t.Fatalf("layout %+v", l)
	}
	env, _ := s.GetEnvironment(ctx, e.ID)
	if env.HeadRevision != 1 {
		t.Fatal("moving nodes created a revision")
	}
}

func testDeployments(t *testing.T, s store.Store) {
	_, _, e := newEnv(t, s)
	d := &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_api", Revision: 1, Snapshot: json.RawMessage(`{"image":"nginx"}`)}
	must(t, s.CreateDeployment(ctx, d))
	if d.State != domain.DeployQueued || d.TriggeredBy != "usr_test" {
		t.Fatalf("defaults: %+v", d)
	}
	d2, err := s.TransitionDeployment(ctx, d.ID, domain.DeployQueued, domain.DeployBuilding, "pull", "Building")
	must(t, err)
	if d2.State != domain.DeployBuilding || string(d2.Snapshot) != `{"image":"nginx"}` {
		t.Fatalf("transition: %+v", d2)
	}
	_, err = s.TransitionDeployment(ctx, d.ID, domain.DeployQueued, domain.DeployBuilding, "", "")
	wantErr(t, err, store.ErrConflict) // no longer queued
	_, err = s.TransitionDeployment(ctx, d.ID, domain.DeployBuilding, domain.DeployQueued, "", "")
	wantErr(t, err, store.ErrInvalid) // not an allowed edge
	d2.Step, d2.Attempt, d2.LeaseOwner = "push", 2, "node-1"
	must(t, s.UpdateDeploymentProgress(ctx, d2))
	fin, err := s.TransitionDeployment(ctx, d.ID, domain.DeployBuilding, domain.DeployFailed, "push", "registry down")
	must(t, err)
	if fin.FinishedAt == nil || fin.LeaseOwner != "" {
		t.Fatalf("terminal state not finished: %+v", fin)
	}
	tr, _ := s.ListDeploymentTransitions(ctx, d.ID)
	if len(tr) != 3 || tr[2].To != domain.DeployFailed {
		t.Fatalf("transitions %+v", tr)
	}
	// What ran before one goes on until that starts, after its gates and its build.
	waited := &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_job", Revision: 1}
	must(t, s.CreateDeployment(ctx, waited))
	from := domain.DeployQueued
	for _, to := range []domain.DeploymentState{domain.DeployWaiting, domain.DeployDeploying, domain.DeployActive} {
		time.Sleep(3 * time.Millisecond) // the clock of transitions has milliseconds
		_, err := s.TransitionDeployment(ctx, waited.ID, from, to, "", "")
		must(t, err)
		from = to
	}
	tr, _ = s.ListDeploymentTransitions(ctx, waited.ID)
	if got, err := s.GetDeployment(ctx, waited.ID); err != nil || got.BuildFinishedAt != nil || got.DeployStartedAt == nil || !got.DeployStartedAt.Equal(tr[2].At) {
		t.Fatalf("it started at %v, want %v (%v)", got.DeployStartedAt, tr[2].At, err)
	}
	if got, err := s.GetDeployment(ctx, d.ID); err != nil || got.BuildFinishedAt == nil || got.DeployStartedAt != nil { // its build failed
		t.Fatalf("%+v, %v", got, err)
	}
	newer := &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_api", Revision: 1}
	other := &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_db", Revision: 1}
	must(t, s.CreateDeployment(ctx, newer))
	must(t, s.CreateDeployment(ctx, other))
	latest, _ := s.LatestDeployments(ctx, e.ID)
	if len(latest) != 3 || latest["res_api"].ID != newer.ID {
		t.Fatalf("latest %+v", latest)
	}
	open, _ := s.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: e.ID, Unfinished: true}, store.Page{})
	if len(open.Items) != 3 || open.Items[0].ID != other.ID {
		t.Fatalf("unfinished, newest first: %+v", open.Items)
	}
	back := &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_api", Revision: 1, RollbackOf: newer.ID}
	must(t, s.CreateDeployment(ctx, back))
	if again, err := s.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: e.ID, Rollbacks: true, Unfinished: true}, store.Page{}); err != nil || len(again.Items) != 1 || again.Items[0].ID != back.ID {
		t.Fatalf("rollbacks: %+v %v", again.Items, err)
	}
}

// testDeploymentsAt: which deployment a resource had at a moment.
func testDeploymentsAt(t *testing.T, s store.Store) {
	_, _, e := newEnv(t, s)
	_, _, elsewhere := newEnv(t, s)
	step := func(d *domain.Deployment, to ...domain.DeploymentState) time.Time {
		t.Helper()
		for _, x := range to {
			cur, err := s.GetDeployment(ctx, d.ID)
			must(t, err)
			_, err = s.TransitionDeployment(ctx, d.ID, cur.State, x, "", "")
			must(t, err)
		}
		tr, err := s.ListDeploymentTransitions(ctx, d.ID)
		must(t, err)
		time.Sleep(3 * time.Millisecond) // the clock of transitions has milliseconds
		return tr[len(tr)-1].At
	}
	add := func(env, res string) *domain.Deployment {
		t.Helper()
		d := &domain.Deployment{EnvironmentID: env, ResourceID: res, Revision: 1, Snapshot: json.RawMessage(`{"image":"` + res + `"}`)}
		must(t, s.CreateDeployment(ctx, d))
		return d
	}
	want := func(at time.Time, res string, d *domain.Deployment) {
		t.Helper()
		got, err := s.DeploymentsAt(ctx, e.ID, at)
		must(t, err)
		switch x := got[res]; {
		case d == nil && x != nil:
			t.Fatalf("%s at %s: %s, want none", res, at, x.ID)
		case d != nil && (x == nil || x.ID != d.ID || len(x.Snapshot) == 0):
			t.Fatalf("%s at %s: %+v, want %s with its snapshot", res, at, x, d.ID)
		}
	}
	state := func(at time.Time, res string, want domain.DeploymentState) {
		t.Helper()
		if got, err := s.DeploymentsAt(ctx, e.ID, at); err != nil || got[res] == nil || got[res].State != want {
			t.Fatalf("%s at %s: %+v, %v, want it %s", res, at, got[res], err, want)
		}
	}
	one := add(e.ID, "res_api")
	first := step(one, domain.DeployActive)
	two := add(e.ID, "res_api")
	building := step(two, domain.DeployBuilding, domain.DeployDeploying)
	asleep := step(one, domain.DeploySleeping)
	second := step(two, domain.DeployActive)
	step(one, domain.DeployDraining, domain.DeployRemoved)
	three := add(e.ID, "res_api")
	failed := step(three, domain.DeployBuilding, domain.DeployFailed)
	held := add(e.ID, "res_web")
	paused := step(held, domain.DeployDeploying, domain.DeployPaused)
	step(add(elsewhere.ID, "res_api"), domain.DeployActive)

	want(first.Add(-time.Millisecond), "res_api", nil)
	want(first, "res_api", one)
	want(building, "res_api", one)
	want(asleep, "res_api", one)
	want(second, "res_api", two)
	want(failed, "res_api", two) // one that never ran does not count
	want(second, "res_web", nil)
	want(paused, "res_web", held)
	state(first, "res_api", domain.DeployActive) // it is removed by now
	state(asleep, "res_api", domain.DeploySleeping)
	state(paused, "res_web", domain.DeployPaused)
	behind := func(at time.Time, res string, want bool) {
		t.Helper()
		if got, err := s.DeploymentsAt(ctx, e.ID, at); err != nil || got[res] == nil || got[res].Behind != want {
			t.Fatalf("%s at %s: %+v, %v, want behind %v", res, at, got[res], err, want)
		}
	}
	behind(first, "res_api", false)
	behind(building, "res_api", true) // two is on its way
	behind(second, "res_api", false)  // three did not exist yet
	behind(failed, "res_api", true)
	behind(paused, "res_web", false)
	job := add(e.ID, "res_job")
	runs := step(job, domain.DeployActive)
	step(add(e.ID, "res_job"), domain.DeployDeploying, domain.DeployCrashed) // it never ran, so it is no crash of what did
	fine := step(job, domain.DeploySleeping)
	crashed := step(job, domain.DeployCrashed)
	state(runs, "res_job", domain.DeployActive)
	state(fine, "res_job", domain.DeploySleeping)
	state(crashed, "res_job", domain.DeployCrashed)

	// Somebody stops one for good: it is over, whatever failed before that. One that
	// makes room for the next one is not.
	off := add(e.ID, "res_off")
	serves := step(off, domain.DeployActive)
	step(add(e.ID, "res_off"), domain.DeployBuilding, domain.DeployFailed)
	draining := step(off, domain.DeployDraining)
	over := step(off, domain.DeployRemoved)
	state(serves, "res_off", domain.DeployActive)
	state(draining, "res_off", domain.DeployRemoved)
	state(over, "res_off", domain.DeployRemoved)
	want(over, "res_off", off)
	next := add(e.ID, "res_off")
	state(step(next, domain.DeployDeploying), "res_off", domain.DeployRemoved) // it does not run yet
	again := step(next, domain.DeployActive)
	want(again, "res_off", next)
	state(again, "res_off", domain.DeployActive)
	heir := add(e.ID, "res_off")
	step(heir, domain.DeployDeploying)
	gone := step(next, domain.DeployDraining, domain.DeployRemoved)
	want(gone, "res_off", next)
	state(gone, "res_off", domain.DeployActive)
	state(step(heir, domain.DeployFailed), "res_off", domain.DeployActive)

	// A release that is taken back: the older one served all the time.
	old := add(e.ID, "res_two")
	step(old, domain.DeployActive)
	trial := add(e.ID, "res_two")
	want(step(trial, domain.DeployActive), "res_two", trial)
	back := step(trial, domain.DeployDraining, domain.DeployRemoved)
	want(back, "res_two", old)
	state(back, "res_two", domain.DeployActive)
	behind(back, "res_two", true)
	if got, err := s.DeploymentsAt(ctx, "env_missing", paused); err != nil || len(got) != 0 {
		t.Fatalf("an environment that does not exist: %v, %v", got, err)
	}
}

func testComponents(t *testing.T, s store.Store) {
	a := &domain.ComponentInstance{Kind: "c", Component: "c/fake", Name: "fake one", Config: json.RawMessage(`{"x":1}`)}
	b := &domain.ComponentInstance{Kind: "c", Component: "c/fake", Name: "fake two"}
	must(t, s.CreateComponentInstance(ctx, a))
	must(t, s.CreateComponentInstance(ctx, b))
	must(t, s.SetDefaultComponentInstance(ctx, "c", a.ID))
	must(t, s.SetDefaultComponentInstance(ctx, "c", b.ID))
	list, _ := s.ListComponentInstances(ctx, "c")
	defaults := 0
	for _, ci := range list {
		if ci.IsDefault {
			defaults++
			if ci.ID != b.ID {
				t.Fatal("wrong default")
			}
		}
	}
	if defaults != 1 {
		t.Fatalf("%d defaults", defaults)
	}
	wantErr(t, s.SetDefaultComponentInstance(ctx, "b", a.ID), store.ErrNotFound)
	g := &domain.ComponentGrant{InstanceID: a.ID, SubjectKind: domain.GrantProject, SubjectID: "prj_x"}
	must(t, s.PutComponentGrant(ctx, g))
	must(t, s.PutComponentGrant(ctx, g)) // idempotent
	grants, _ := s.ListComponentGrants(ctx, a.ID, b.ID)
	if len(grants) != 1 {
		t.Fatalf("grants %+v", grants)
	}
	must(t, s.DeleteComponentInstance(ctx, a.ID))
	grants, _ = s.ListComponentGrants(ctx)
	if len(grants) != 0 {
		t.Fatal("grants survived their instance")
	}
}

func testOutbox(t *testing.T, s store.Store) {
	var mu sync.Mutex
	var got []domain.Event
	s.AfterCommit(func(c store.Commit) {
		mu.Lock()
		got = append(got, c.Events...)
		mu.Unlock()
	})
	head0, _ := s.HeadSeq(ctx)
	_, p, e := newEnv(t, s)
	mu.Lock()
	n := len(got)
	mu.Unlock()
	if n != 3 {
		t.Fatalf("want 3 events (workspace, project, environment), got %d", n)
	}
	for i, ev := range got {
		if ev.Seq <= head0 || (i > 0 && ev.Seq <= got[i-1].Seq) || ev.ActorID != "usr_test" {
			t.Fatalf("bad event %d: %+v", i, ev)
		}
	}
	// A rolled-back transaction writes and announces nothing.
	boom := errors.New("boom")
	err := s.Tx(ctx, func(tx store.Tx) error {
		if err := tx.CreateProject(ctx, &domain.Project{WorkspaceID: p.WorkspaceID, Name: "ghost"}); err != nil {
			return err
		}
		return boom
	})
	wantErr(t, err, boom)
	mu.Lock()
	if len(got) != 3 {
		t.Fatal("rolled-back events were announced")
	}
	mu.Unlock()
	// Emit inside a Tx commits with it.
	must(t, s.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), "custom.thing", e.ID, map[string]int{"n": 1}))
	}))
	evs, err := s.EventsAfter(ctx, head0, []string{domain.TopicEnv(e.ID)}, 0)
	must(t, err)
	if len(evs) != 1 || evs[0].Kind != "custom.thing" || string(evs[0].Payload) != `{"n":1}` {
		t.Fatalf("EventsAfter: %+v", evs)
	}
	head, _ := s.HeadSeq(ctx)
	if head != got[len(got)-1].Seq {
		t.Fatalf("head %d vs last %d", head, got[len(got)-1].Seq)
	}
	// Pruning keeps the newest rows and never moves the head.
	pruned, err := s.PruneEvents(ctx, time.Now().Add(time.Hour), 2)
	must(t, err)
	all, _ := s.EventsAfter(ctx, 0, nil, 0)
	if pruned == 0 || len(all) != 2 {
		t.Fatalf("pruned %d, left %d", pruned, len(all))
	}
	oldest, _ := s.OldestSeq(ctx)
	head2, _ := s.HeadSeq(ctx)
	if oldest != all[0].Seq || head2 != head {
		t.Fatalf("oldest %d head %d", oldest, head2)
	}
	_, _ = s.PruneEvents(ctx, time.Now().Add(time.Hour), 0)
	head3, _ := s.HeadSeq(ctx)
	if head3 != head {
		t.Fatal("head moved after pruning everything")
	}
}

func testJobs(t *testing.T, s store.Store) {
	var jobsSignalled bool
	s.AfterCommit(func(c store.Commit) { jobsSignalled = jobsSignalled || c.JobsChanged })
	j, ins, err := s.EnqueueJob(ctx, &domain.Job{Kind: "build", MaxAttempts: 3, UniqueKey: "build:res_a", Args: json.RawMessage(`{"r":"a"}`)})
	must(t, err)
	if !ins || !jobsSignalled {
		t.Fatal("first enqueue not inserted or not signalled")
	}
	dup, ins, _ := s.EnqueueJob(ctx, &domain.Job{Kind: "build", MaxAttempts: 3, UniqueKey: "build:res_a"})
	if ins || dup.ID != j.ID {
		t.Fatal("unique key ignored")
	}
	later, _, _ := s.EnqueueJob(ctx, &domain.Job{Kind: "build", MaxAttempts: 1, RunAt: time.Now().Add(time.Hour)})
	_, _, _ = s.EnqueueJob(ctx, &domain.Job{Kind: "other", MaxAttempts: 1})

	now := time.Now()
	claimed, err := s.ClaimJobs(ctx, "w1", []string{"build"}, 10, now, time.Minute)
	must(t, err)
	if len(claimed) != 1 || claimed[0].ID != j.ID || claimed[0].Attempt != 1 || claimed[0].State != domain.JobRunning {
		t.Fatalf("claim: %+v", claimed)
	}
	next, _ := s.NextJobRunAt(ctx, []string{"build"})
	if next == nil || next.After(later.RunAt) {
		t.Fatalf("next run %v", next)
	}
	cancel, err := s.ExtendJobLease(ctx, j.ID, "w1", now.Add(2*time.Minute))
	must(t, err)
	if cancel {
		t.Fatal("unexpected cancel")
	}
	_, err = s.ExtendJobLease(ctx, j.ID, "w2", now.Add(time.Minute))
	wantErr(t, err, store.ErrConflict)
	// Retry later; the unique key is still held while pending.
	must(t, s.FinishJob(ctx, j.ID, "w1", domain.JobPending, now.Add(-time.Second), "flaky"))
	wantErr(t, s.FinishJob(ctx, j.ID, "w1", domain.JobSucceeded, time.Time{}, ""), store.ErrConflict)
	claimed, _ = s.ClaimJobs(ctx, "w1", []string{"build"}, 10, now, time.Minute)
	if len(claimed) != 1 || claimed[0].Attempt != 2 || claimed[0].LastError != "flaky" {
		t.Fatalf("retry claim: %+v", claimed)
	}
	must(t, s.FinishJob(ctx, j.ID, "w1", domain.JobSucceeded, time.Time{}, ""))
	done, _ := s.GetJob(ctx, j.ID)
	if done.State != domain.JobSucceeded || done.FinishedAt == nil {
		t.Fatalf("finish: %+v", done)
	}
	// The key is free again once finished.
	_, ins, _ = s.EnqueueJob(ctx, &domain.Job{Kind: "build", MaxAttempts: 3, UniqueKey: "build:res_a"})
	if !ins {
		t.Fatal("finished job still holds its unique key")
	}
	c, err := s.CancelJob(ctx, later.ID)
	must(t, err)
	if c.State != domain.JobCancelled {
		t.Fatalf("cancel pending: %+v", c)
	}
	r, err := s.RetryJob(ctx, later.ID)
	must(t, err)
	if r.State != domain.JobPending || r.Attempt != 0 {
		t.Fatalf("retry: %+v", r)
	}
	list, _ := s.ListJobs(ctx, store.JobFilter{Kinds: []string{"other"}}, store.Page{})
	if len(list.Items) != 1 {
		t.Fatalf("list by kind: %d", len(list.Items))
	}
	n, err := s.PruneJobs(ctx, time.Now().Add(time.Hour))
	must(t, err)
	if n != 1 {
		t.Fatalf("pruned %d finished jobs", n)
	}
}

func testJobLeaseExpiry(t *testing.T, s store.Store) {
	j, _, _ := s.EnqueueJob(ctx, &domain.Job{Kind: "k", MaxAttempts: 2})
	t0 := time.Now()
	c, _ := s.ClaimJobs(ctx, "dead-worker", nil, 1, t0, time.Second)
	if len(c) != 1 {
		t.Fatal("no claim")
	}
	// Lease still valid: nobody else gets it.
	c, _ = s.ClaimJobs(ctx, "w2", nil, 1, t0.Add(500*time.Millisecond), time.Second)
	if len(c) != 0 {
		t.Fatal("claimed a leased job")
	}
	// The worker died; after the lease expires another worker reclaims it.
	c, _ = s.ClaimJobs(ctx, "w2", nil, 1, t0.Add(2*time.Second), time.Second)
	if len(c) != 1 || c[0].LeaseOwner != "w2" || c[0].Attempt != 2 {
		t.Fatalf("reclaim: %+v", c)
	}
	// The dead worker's late result is refused (fencing by owner).
	wantErr(t, s.FinishJob(ctx, j.ID, "dead-worker", domain.JobSucceeded, time.Time{}, ""), store.ErrConflict)
	// Out of attempts: an expired lease fails the job instead of running it a third time.
	c, _ = s.ClaimJobs(ctx, "w3", nil, 1, t0.Add(4*time.Second), time.Second)
	if len(c) != 0 {
		t.Fatal("ran past max attempts")
	}
	got, _ := s.GetJob(ctx, j.ID)
	if got.State != domain.JobFailed || got.LastError == "" {
		t.Fatalf("want failed, got %+v", got)
	}
	// Cancelling a running job is a request the worker sees on its next heartbeat.
	k, _, _ := s.EnqueueJob(ctx, &domain.Job{Kind: "k", MaxAttempts: 5})
	_, _ = s.ClaimJobs(ctx, "w4", nil, 1, time.Now(), time.Minute)
	c2, _ := s.CancelJob(ctx, k.ID)
	if c2.State != domain.JobRunning || !c2.CancelRequested {
		t.Fatalf("cancel running: %+v", c2)
	}
	stop, _ := s.ExtendJobLease(ctx, k.ID, "w4", time.Now().Add(time.Minute))
	if !stop {
		t.Fatal("heartbeat did not report the cancel")
	}
}

func testConfig(t *testing.T, s store.Store) {
	key := "storetest.sample." + domain.NewID("k")[3:]
	setting := config.NewInt(key, 7, config.In(config.ScopeProject))
	r := config.NewResolver(s.ConfigStore(), nil)
	proj := config.Ref{Scope: config.ScopeProject, ID: "prj_1"}
	chain := config.Chain{config.Ref{Scope: config.ScopeInstance}, proj}
	if setting.Get(r, chain) != 7 {
		t.Fatal("default")
	}
	must(t, r.Set(config.Ref{Scope: config.ScopeInstance}, key, 8, "usr_a"))
	must(t, r.Set(proj, key, 9, "usr_a"))
	if v := setting.Get(r, chain); v != 9 {
		t.Fatalf("project override: %d", v)
	}
	if v := setting.Get(r, config.Instance); v != 8 {
		t.Fatalf("instance override: %d", v)
	}
	rows, err := s.ListOverrides(ctx, chain)
	must(t, err)
	if len(rows) != 2 {
		t.Fatalf("ListOverrides for a chain: %d rows", len(rows))
	}
	must(t, r.Reset(proj, key))
	must(t, r.Reset(proj, key)) // resetting twice is fine
	if v := setting.Get(r, chain); v != 8 {
		t.Fatalf("after reset: %d", v)
	}
	evs, _ := s.EventsAfter(ctx, 0, []string{domain.TopicConfig("project", "prj_1")}, 0)
	if len(evs) != 2 || evs[0].Kind != "config.changed" {
		t.Fatalf("config events: %+v", evs)
	}
}
