package teams_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/teams"
	"github.com/lu2000luk/kild/core/teams/teamstest"
)

var _ teams.Store = (*sqlite.Store)(nil)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fx struct {
	*teamstest.Env
	svc     *teams.Service
	clk     *clock
	ssoOnly bool
}

func setup(t *testing.T) *fx {
	f := &fx{Env: teamstest.New(t), clk: &clock{t: time.Now()}}
	f.svc = teams.New(teams.Options{Store: f.St, Config: f.Cfg, Auth: f.Auth, Authz: f.Authz, Now: f.clk.now,
		SSOOnly: func(context.Context) bool { return f.ssoOnly }})
	return f
}

// code is the problem code of err ("" when it has none).
func code(err error) string {
	var p interface {
		Problem() (int, string, string, string)
	}
	if errors.As(err, &p) {
		_, c, _, _ := p.Problem()
		return c
	}
	return ""
}

func wantCode(t *testing.T, err error, c string) {
	t.Helper()
	if code(err) != c {
		t.Fatalf("want %s, got %v (%s)", c, err, code(err))
	}
}

func actions(t *testing.T, f *fx) []string {
	t.Helper()
	l, err := f.St.ListAudit(context.Background(), audit.Filter{}, store.Page{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range l.Items {
		out = append(out, e.Action)
	}
	return out
}

func hasAction(t *testing.T, f *fx, a string) bool {
	for _, x := range actions(t, f) {
		if x == a {
			return true
		}
	}
	return false
}

func TestMembersAndLastAdmin(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	owner, user := f.P(t, f.Owner), f.P(t, f.User)
	ws := f.WS.ID

	if _, err := f.svc.SetRole(ctx, user, domain.MemberOfWorkspace, ws, f.User.ID, "admin"); err == nil {
		t.Fatal("a non-member made themselves admin")
	}
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, ws, f.User.ID, "owner"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("project role on a workspace: %v", err)
	}
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, ws, f.User.ID, "member"); err != nil {
		t.Fatal(err)
	}
	ms, err := f.svc.Members(ctx, user, domain.MemberOfWorkspace, ws)
	if err != nil || len(ms) != 2 {
		t.Fatalf("members: %v %v", ms, err)
	}
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, ws, f.Owner.ID, "member"); code(err) != "last_admin" {
		t.Fatalf("demoting the only admin: %v", err)
	}
	if err := f.svc.RemoveMember(ctx, owner, domain.MemberOfWorkspace, ws, f.Owner.ID); code(err) != "last_admin" {
		t.Fatalf("the only admin leaving: %v", err)
	}
	if err := f.svc.RemoveMember(ctx, user, domain.MemberOfWorkspace, ws, f.Owner.ID); err == nil {
		t.Fatal("a member removed an admin")
	}

	// Leaving a workspace drops project roles in it.
	prj, _ := f.Project(t, "p", domain.NewDocument())
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfProject, prj.ID, f.User.ID, "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, ws, f.User.ID, "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RemoveMember(f.Ctx(f.User), user, domain.MemberOfWorkspace, ws, f.User.ID); err != nil {
		t.Fatalf("leave: %v", err)
	}
	left, _ := f.St.ListMemberships(ctx, store.MembershipFilter{UserID: f.User.ID})
	for _, m := range left {
		if m.ScopeID == ws || m.ScopeID == prj.ID {
			t.Fatalf("membership survived leaving: %+v", m)
		}
	}
	if err := f.svc.RemoveMember(ctx, owner, domain.MemberOfWorkspace, ws, f.User.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removing a non-member: %v", err)
	}
	for _, a := range []string{"member.added", "member.role_changed", "member.left"} {
		if !hasAction(t, f, a) {
			t.Fatalf("no %s audit entry in %v", a, actions(t, f))
		}
	}
}

func TestInvitePermissionsAndLimits(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	owner, user := f.P(t, f.Owner), f.P(t, f.User)
	ws := f.WS.ID
	in := teams.InviteInput{Email: "new@example.com", WorkspaceID: ws, WorkspaceRole: domain.WorkspaceMember}

	if _, _, err := f.svc.CreateInvite(ctx, user, in); err == nil {
		t.Fatal("a non-admin invited to a workspace")
	}
	if _, _, err := f.svc.CreateInvite(ctx, user, teams.InviteInput{Email: "x@example.com"}); err == nil {
		t.Fatal("a user made an account-only invite")
	}
	// A workspace admin (not an instance admin) may not hand out instance admin.
	wsAdmin := f.NewUser(t, "wsadmin@example.com", domain.InstanceUser)
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, ws, wsAdmin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	wa := f.P(t, wsAdmin)
	if _, _, err := f.svc.CreateInvite(ctx, wa, teams.InviteInput{WorkspaceID: ws, WorkspaceRole: "admin", InstanceRole: domain.InstanceAdmin}); err == nil {
		t.Fatal("a workspace admin invited an instance admin")
	}
	if _, _, err := f.svc.CreateInvite(ctx, owner, teams.InviteInput{InstanceRole: domain.InstanceOwner}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("owner invite: %v", err)
	}
	if _, _, err := f.svc.CreateInvite(ctx, owner, teams.InviteInput{Email: "nope", WorkspaceID: ws, WorkspaceRole: "member"}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("bad email: %v", err)
	}
	past := in
	past.ExpiresAt = f.clk.now().Add(-time.Hour)
	if _, _, err := f.svc.CreateInvite(ctx, owner, past); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("past expiry: %v", err)
	}
	far := in
	far.ExpiresAt = f.clk.now().Add(365 * 24 * time.Hour)
	if _, _, err := f.svc.CreateInvite(ctx, owner, far); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("expiry past teams.invite.max_ttl: %v", err)
	}

	// new_accounts=instance_admins: workspace admins may only invite existing accounts.
	f.Set(t, config.Ref{Scope: config.ScopeInstance}, "teams.invite.new_accounts", "instance_admins")
	_, _, err := f.svc.CreateInvite(ctx, wa, in)
	wantCode(t, err, "new_accounts_admins_only")
	if _, _, err := f.svc.CreateInvite(ctx, wa, teams.InviteInput{Email: f.User.Email, WorkspaceID: ws, WorkspaceRole: "member"}); err != nil {
		t.Fatalf("existing account: %v", err)
	}
	if _, _, err := f.svc.CreateInvite(ctx, owner, in); err != nil {
		t.Fatalf("instance admins still may: %v", err)
	}

	f.Set(t, config.Ref{Scope: config.ScopeInstance}, "teams.invite.max_pending", 2)
	_, _, err = f.svc.CreateInvite(ctx, owner, in)
	wantCode(t, err, "too_many_invites")

	// Revoke: the creator, a workspace admin or an instance admin; no one else.
	list, err := f.svc.Invites(ctx, wa, ws)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v %v", list, err)
	}
	if _, err := f.svc.Invites(ctx, user, ws); err == nil {
		t.Fatal("a non-admin listed invites")
	}
	if err := f.svc.RevokeInvite(ctx, user, list[0].ID); err == nil {
		t.Fatal("a stranger revoked an invite")
	}
	if err := f.svc.RevokeInvite(ctx, wa, list[0].ID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.svc.RevokeInvite(ctx, owner, list[0].ID), "invite_not_pending")
}

func TestAcceptInvite(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	owner := f.P(t, f.Owner)
	ws := f.WS.ID
	meta := auth.Meta{IP: "198.51.100.7"}

	inv, secret, err := f.svc.CreateInvite(ctx, owner, teams.InviteInput{Email: "New@Example.com", WorkspaceID: ws, WorkspaceRole: domain.WorkspaceMember})
	if err != nil || inv.Email != "new@example.com" || !strings.HasPrefix(secret, "kild_inv_") {
		t.Fatalf("create: %+v %q %v", inv, secret, err)
	}
	v, err := f.svc.InspectInvite(context.Background(), secret, meta.IP)
	if err != nil || v.State != "pending" || v.WorkspaceName != f.WS.Name || v.AccountExists {
		t.Fatalf("inspect: %+v %v", v, err)
	}
	if _, _, err := f.svc.AcceptInvite(context.Background(), nil, teams.AcceptInput{Token: secret, Password: "short"}, meta); err == nil {
		t.Fatal("weak password accepted")
	}
	p, cookie, err := f.svc.AcceptInvite(context.Background(), nil, teams.AcceptInput{Token: secret, Name: "New", Password: teamstest.Password}, meta)
	if err != nil || cookie == "" || p.User.Email != "new@example.com" || p.User.Role != domain.InstanceUser {
		t.Fatalf("accept: %+v %q %v", p, cookie, err)
	}
	ms, _ := f.St.ListMemberships(ctx, store.MembershipFilter{UserID: p.User.ID, Scope: domain.MemberOfWorkspace, ScopeID: ws})
	if len(ms) != 1 || ms[0].Role != "member" {
		t.Fatalf("membership: %+v", ms)
	}
	_, _, err = f.svc.AcceptInvite(context.Background(), nil, teams.AcceptInput{Token: secret, Password: teamstest.Password}, meta)
	wantCode(t, err, "invite_gone")

	// Signed in with another address.
	inv2, s2, _ := f.svc.CreateInvite(ctx, owner, teams.InviteInput{Email: "someone@example.com", WorkspaceID: ws, WorkspaceRole: "viewer"})
	_, _, err = f.svc.AcceptInvite(ctx, f.P(t, f.User), teams.AcceptInput{Token: s2}, meta)
	wantCode(t, err, "invite_other_email")
	if strings.Contains(err.Error(), "someone@") {
		t.Fatalf("the invited address leaked: %v", err)
	}
	// Tokens cannot accept.
	tp := f.P(t, f.User)
	tp.Token, tp.Session = &domain.Token{ID: "tok_x"}, nil
	_, _, err = f.svc.AcceptInvite(ctx, tp, teams.AcceptInput{Token: s2}, meta)
	wantCode(t, err, "browser_only")
	// An existing account must sign in rather than sign up.
	_, s3, _ := f.svc.CreateInvite(ctx, owner, teams.InviteInput{WorkspaceID: ws, WorkspaceRole: "viewer"})
	_, _, err = f.svc.AcceptInvite(context.Background(), nil, teams.AcceptInput{Token: s3, Email: f.User.Email, Password: teamstest.Password}, meta)
	wantCode(t, err, "account_exists")
	// Signed in, open invite: a lower role never downgrades.
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, ws, f.User.ID, "member"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.AcceptInvite(ctx, f.P(t, f.User), teams.AcceptInput{Token: s3}, meta); err != nil {
		t.Fatal(err)
	}
	ms, _ = f.St.ListMemberships(ctx, store.MembershipFilter{UserID: f.User.ID, Scope: domain.MemberOfWorkspace, ScopeID: ws})
	if len(ms) != 1 || ms[0].Role != "member" {
		t.Fatalf("downgraded: %+v", ms)
	}

	// Revoked and expired links.
	if err := f.svc.RevokeInvite(ctx, owner, inv2.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.svc.AcceptInvite(context.Background(), nil, teams.AcceptInput{Token: s2, Password: teamstest.Password}, meta)
	wantCode(t, err, "invite_gone")
	_, s4, _ := f.svc.CreateInvite(ctx, owner, teams.InviteInput{Email: "late@example.com", WorkspaceID: ws, WorkspaceRole: "viewer"})
	f.clk.add(8 * 24 * time.Hour)
	_, _, err = f.svc.AcceptInvite(context.Background(), nil, teams.AcceptInput{Token: s4, Password: teamstest.Password}, meta)
	wantCode(t, err, "invite_gone")

	// SSO-only: no password sign-up.
	_, s5, _ := f.svc.CreateInvite(ctx, owner, teams.InviteInput{Email: "sso@example.com", WorkspaceID: ws, WorkspaceRole: "viewer"})
	f.ssoOnly = true
	_, _, err = f.svc.AcceptInvite(context.Background(), nil, teams.AcceptInput{Token: s5, Password: teamstest.Password}, meta)
	wantCode(t, err, "sso_only")

	if !hasAction(t, f, "invite.accepted") || !hasAction(t, f, "invite.revoked") {
		t.Fatalf("audit: %v", actions(t, f))
	}
}

func TestInviteAdminUpgradeAndProjectGuest(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	owner := f.P(t, f.Owner)
	prj, _ := f.Project(t, "p", domain.NewDocument())
	_, s, err := f.svc.CreateInvite(ctx, owner, teams.InviteInput{Email: f.User.Email, InstanceRole: domain.InstanceAdmin, ProjectID: prj.ID, ProjectRole: domain.ProjectEditor})
	if err != nil {
		t.Fatal(err)
	}
	p, cookie, err := f.svc.AcceptInvite(ctx, f.P(t, f.User), teams.AcceptInput{Token: s}, auth.Meta{})
	if err != nil || cookie != "" || p.User.Role != domain.InstanceAdmin {
		t.Fatalf("accept signed in: %+v %q %v", p, cookie, err)
	}
	ms, _ := f.St.ListMemberships(ctx, store.MembershipFilter{UserID: f.User.ID})
	var prjRole, wsRole string
	for _, m := range ms {
		switch m.ScopeID {
		case prj.ID:
			prjRole = m.Role
		case f.WS.ID:
			wsRole = m.Role
		}
	}
	if prjRole != "editor" || wsRole != "" {
		t.Fatalf("project guest got ws=%q prj=%q", wsRole, prjRole)
	}
}

func TestInspectRateLimit(t *testing.T) {
	f := setup(t)
	f.Set(t, config.Ref{Scope: config.ScopeInstance}, "teams.invite.inspect_max_failures", 3)
	ctx := context.Background()
	_, good, _ := f.svc.CreateInvite(f.Ctx(f.Owner), f.P(t, f.Owner), teams.InviteInput{WorkspaceID: f.WS.ID, WorkspaceRole: "viewer"})
	for i := 0; i < 3; i++ {
		_, err := f.svc.InspectInvite(ctx, "kild_inv_nope", "203.0.113.9")
		wantCode(t, err, "invite_not_found")
	}
	var rl *auth.RateLimitError
	if _, err := f.svc.InspectInvite(ctx, good, "203.0.113.9"); !errors.As(err, &rl) {
		t.Fatalf("not locked out: %v", err)
	}
	if _, err := f.svc.InspectInvite(ctx, good, "203.0.113.10"); err != nil {
		t.Fatalf("another address is unaffected: %v", err)
	}
	f.clk.add(11 * time.Minute)
	if _, err := f.svc.InspectInvite(ctx, good, "203.0.113.9"); err != nil {
		t.Fatalf("window over: %v", err)
	}
}

func TestUpdateAndDeleteUserGuards(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	owner, user := f.P(t, f.Owner), f.P(t, f.User)
	admin := f.NewUser(t, "admin@example.com", domain.InstanceAdmin)
	ap := f.P(t, admin)
	adminRole, ownerRole, userRole := domain.InstanceAdmin, domain.InstanceOwner, domain.InstanceUser
	yes := true

	if _, err := f.svc.UpdateUser(ctx, user, admin.ID, teams.UserPatch{Disabled: &yes}); err == nil {
		t.Fatal("a user disabled an admin")
	}
	_, err := f.svc.UpdateUser(ctx, ap, admin.ID, teams.UserPatch{Role: &userRole})
	wantCode(t, err, "self_change")
	_, err = f.svc.UpdateUser(ctx, ap, f.Owner.ID, teams.UserPatch{Disabled: &yes})
	wantCode(t, err, "owner_protected")
	_, err = f.svc.UpdateUser(ctx, ap, f.User.ID, teams.UserPatch{Role: &adminRole})
	wantCode(t, err, "owner_only")
	_, err = f.svc.UpdateUser(ctx, owner, f.User.ID, teams.UserPatch{Role: &ownerRole})
	wantCode(t, err, "owner_transfer_unsupported")
	other := f.NewUser(t, "other-admin@example.com", domain.InstanceAdmin)
	_, err = f.svc.UpdateUser(ctx, ap, other.ID, teams.UserPatch{Disabled: &yes})
	wantCode(t, err, "owner_only")

	// Disabling signs the person out everywhere.
	if _, _, err := f.Auth.Login(ctx, f.User.Email, teamstest.Password, auth.Meta{}); err != nil {
		t.Fatal(err)
	}
	u, err := f.svc.UpdateUser(ctx, ap, f.User.ID, teams.UserPatch{Disabled: &yes})
	if err != nil || u.DisabledAt == nil {
		t.Fatalf("disable: %+v %v", u, err)
	}
	if n, _ := f.St.DeleteUserSessions(ctx, f.User.ID, ""); n != 0 {
		t.Fatalf("%d sessions survived disabling", n)
	}

	// Deleting a workspace's only admin is refused.
	_, err = f.svc.UpdateUser(ctx, owner, admin.ID, teams.UserPatch{Role: &userRole})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, f.WS.ID, admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfWorkspace, f.WS.ID, f.Owner.ID, "member"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.svc.DeleteUser(ctx, owner, admin.ID), "last_admin")
	if err := f.svc.DeleteUser(ctx, owner, f.User.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.St.GetUser(ctx, f.User.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("user still there: %v", err)
	}
	for _, a := range []string{"user.disabled", "user.role_changed", "user.deleted"} {
		if !hasAction(t, f, a) {
			t.Fatalf("no %s in %v", a, actions(t, f))
		}
	}
}

func TestGrantsAndSources(t *testing.T) {
	f := setup(t)
	ctx := f.Ctx(f.Owner)
	owner, user := f.P(t, f.Owner), f.P(t, f.User)
	ci := &domain.ComponentInstance{Kind: "g", Component: "g/github", Name: "github"}
	if err := f.St.CreateComponentInstance(ctx, ci); err != nil {
		t.Fatal(err)
	}
	mine, _ := f.Project(t, "mine", domain.NewDocument())
	other, _ := f.Project(t, "other", domain.NewDocument())
	if _, err := f.svc.SetRole(ctx, owner, domain.MemberOfProject, mine.ID, f.User.ID, "editor"); err != nil {
		t.Fatal(err)
	}
	b := map[string]string{"g": ci.ID}
	if err := teams.AdmitBindings(ctx, f.St, other, "", b); err != nil {
		t.Fatalf("no grants means everyone: %v", err)
	}
	if _, err := f.svc.SetGrants(ctx, user, ci.ID, nil); err == nil {
		t.Fatal("a user changed grants")
	}
	if _, err := f.svc.SetGrants(ctx, owner, ci.ID, []teams.Subject{{Kind: domain.GrantProject, ID: "prj_missing"}}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("missing subject: %v", err)
	}
	gs, err := f.svc.SetGrants(ctx, owner, ci.ID, []teams.Subject{{Kind: domain.GrantProject, ID: mine.ID}})
	if err != nil || len(gs) != 1 {
		t.Fatalf("set: %v %v", gs, err)
	}
	if err := teams.AdmitBindings(ctx, f.St, mine, "", b); err != nil {
		t.Fatalf("granted project: %v", err)
	}
	err = teams.AdmitBindings(ctx, f.St, other, "", b)
	wantCode(t, err, "component_not_granted")
	if !strings.Contains(err.Error(), "Access") {
		t.Fatalf("no fix in %v", err)
	}
	if ok, _ := teams.MayUseComponent(ctx, f.St, ci.ID, other, f.Owner.ID); ok {
		t.Fatal("picker shows an ungranted instance")
	}
	if !teams.Allowed([]*domain.ComponentGrant{{SubjectKind: domain.GrantUser, SubjectID: "usr_a"}}, "w", "p", "usr_a") ||
		teams.Allowed([]*domain.ComponentGrant{{SubjectKind: domain.GrantUser, SubjectID: "usr_a"}}, "w", "p", "") {
		t.Fatal("user grants")
	}

	// sources.github.share
	if err := f.svc.MayUseSource(ctx, user, ci.ID, mine); err != nil {
		t.Fatalf("members mode: %v", err)
	}
	if err := f.svc.MayUseSource(ctx, user, ci.ID, other); err == nil {
		t.Fatal("no edit right on the project")
	}
	f.Set(t, config.Ref{Scope: config.ScopeInstance}, "sources.github.share", "admins")
	wantCode(t, f.svc.MayUseSource(ctx, user, ci.ID, mine), "source_not_shared")
	if err := f.svc.MayUseSource(ctx, owner, ci.ID, mine); err != nil {
		t.Fatalf("admin in admins mode: %v", err)
	}
	f.Set(t, config.Ref{Scope: config.ScopeWorkspace, ID: f.WS.ID}, "sources.github.share", "grants")
	if err := f.svc.MayUseSource(ctx, user, ci.ID, mine); err != nil {
		t.Fatalf("granted project in grants mode: %v", err)
	}
	if _, err := f.svc.SetGrants(ctx, owner, ci.ID, []teams.Subject{{Kind: domain.GrantProject, ID: other.ID}}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.svc.MayUseSource(ctx, user, ci.ID, mine), "source_not_shared")
	if !hasAction(t, f, "component.grants_changed") {
		t.Fatal("grants not audited")
	}
}
