package authz

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
)

func principal(role domain.InstanceRole) *auth.Principal {
	return &auth.Principal{User: &domain.User{ID: "usr_me", Role: role}}
}

var (
	ws   = Resource{Kind: KindWorkspace, ID: "ws_1", WorkspaceID: "ws_1"}
	prj  = Resource{Kind: KindProject, ID: "prj_1", WorkspaceID: "ws_1", ProjectID: "prj_1"}
	env  = Resource{Kind: KindEnvironment, ID: "env_1", WorkspaceID: "ws_1", ProjectID: "prj_1", Env: &domain.Environment{ID: "env_1"}}
	prot = Resource{Kind: KindEnvironment, ID: "env_2", WorkspaceID: "ws_1", ProjectID: "prj_1",
		Env: &domain.Environment{ID: "env_2", Protected: true, Protection: &domain.Protection{Roles: []string{"deployer"}, Users: []string{"usr_friend"}}}}
)

// allowed lists, per case, which of read/create/edit/deploy/manage pass.
func TestDecideMatrix(t *testing.T) {
	all := []Action{Read, Create, Edit, Deploy, Manage}
	cases := []struct {
		name  string
		roles domain.Roles
		res   Resource
		want  string // letters r c e d m that are allowed
	}{
		{"instance owner on anything", domain.Roles{Instance: domain.InstanceOwner}, prot, "rcedm"},
		{"instance admin on component", domain.Roles{Instance: domain.InstanceAdmin}, Resource{Kind: KindComponent}, "rcedm"},
		{"user on component", domain.Roles{Instance: domain.InstanceUser}, Resource{Kind: KindComponent}, ""},
		{"user on instance", domain.Roles{Instance: domain.InstanceUser}, Resource{Kind: KindInstance}, "r"},
		{"stranger on workspace", domain.Roles{Instance: domain.InstanceUser}, ws, ""},
		{"stranger on project", domain.Roles{Instance: domain.InstanceUser}, prj, ""},
		{"ws admin on workspace", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceAdmin}, ws, "rcedm"},
		{"ws member on workspace", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceMember}, ws, "rced"},
		{"ws deployer on workspace", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceDeployer}, ws, "rd"},
		{"ws viewer on workspace", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceViewer}, ws, "r"},
		{"ws admin → project owner", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceAdmin}, prj, "rcedm"},
		{"ws member → project editor", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceMember}, prj, "rced"},
		{"ws viewer → project viewer", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceViewer}, env, "r"},
		{"project role overrides workspace (down)", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceAdmin, Project: domain.ProjectViewer}, prj, "r"},
		{"project role overrides workspace (up)", domain.Roles{Instance: domain.InstanceUser, Workspace: domain.WorkspaceViewer, Project: domain.ProjectOwner}, env, "rcedm"},
		{"project-only member", domain.Roles{Instance: domain.InstanceUser, Project: domain.ProjectDeployer}, env, "rd"},
		{"editor on protected env", domain.Roles{Instance: domain.InstanceUser, Project: domain.ProjectEditor}, prot, "r"},
		{"deployer listed on protected env", domain.Roles{Instance: domain.InstanceUser, Project: domain.ProjectDeployer}, prot, "rd"},
		{"owner on protected env", domain.Roles{Instance: domain.InstanceUser, Project: domain.ProjectOwner}, prot, "rcedm"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ""
			for _, a := range all {
				if Decide(c.roles, principal(c.roles.Instance), a, c.res) {
					got += string(a[0])
				}
			}
			if got != c.want {
				t.Fatalf("allowed %q, want %q", got, c.want)
			}
		})
	}
}

func TestProtectedEnvUserList(t *testing.T) {
	p := &auth.Principal{User: &domain.User{ID: "usr_friend", Role: domain.InstanceUser}}
	r := domain.Roles{Instance: domain.InstanceUser, Project: domain.ProjectEditor}
	if !Decide(r, p, Edit, prot) {
		t.Fatal("a user listed on the protection may edit")
	}
}

func TestTokens(t *testing.T) {
	owner := domain.Roles{Instance: domain.InstanceOwner}
	exp := time.Now().Add(time.Hour)
	projTok := &auth.Principal{User: &domain.User{ID: "usr_me", Role: domain.InstanceOwner},
		Token: &domain.Token{Type: domain.TokenProject, EnvironmentID: "env_1", ExpiresAt: exp}}
	if !Decide(owner, projTok, Deploy, env) {
		t.Fatal("project token may deploy its environment")
	}
	if Decide(owner, projTok, Manage, env) {
		t.Fatal("project token may not manage")
	}
	if Decide(owner, projTok, Read, prot) || Decide(owner, projTok, Read, prj) || Decide(owner, projTok, Read, Resource{Kind: KindInstance}) {
		t.Fatal("project token reaches only its environment")
	}
	readOnly := &auth.Principal{User: &domain.User{ID: "usr_me", Role: domain.InstanceOwner},
		Token: &domain.Token{Type: domain.TokenPersonal, Scopes: []string{"read", "environment:deploy"}, ExpiresAt: exp}}
	if !Decide(owner, readOnly, Read, prj) || !Decide(owner, readOnly, Deploy, env) {
		t.Fatal("scoped token: allowed actions")
	}
	if Decide(owner, readOnly, Edit, env) || Decide(owner, readOnly, Deploy, prj) {
		t.Fatal("scoped token: other actions refused")
	}
	disabled := &auth.Principal{User: &domain.User{ID: "usr_me", Role: domain.InstanceOwner, DisabledAt: &exp}}
	if Decide(owner, disabled, Read, prj) {
		t.Fatal("disabled user refused")
	}
	if Decide(owner, nil, Read, prj) {
		t.Fatal("nil subject refused")
	}
}

// Component data is admin-only, also where component events share the instance topic.
func TestComponentTopicsAdminOnly(t *testing.T) {
	a := New(nil) // these checks need no store
	ctx := t.Context()
	user, admin := principal(domain.InstanceUser), principal(domain.InstanceAdmin)
	if a.Topic(ctx, user, "component.cmp_1") || !a.Topic(ctx, admin, "component.cmp_1") {
		t.Fatal("component.<id> must be admin-only")
	}
	if !a.Topic(ctx, user, domain.TopicInstance) {
		t.Fatal("every user reads the instance topic")
	}
	comp := &domain.Event{Topic: domain.TopicInstance, Kind: "component.state", SubjectID: "cmp_1"}
	other := &domain.Event{Topic: domain.TopicInstance, Kind: "user.created", SubjectID: "usr_2"}
	if a.Event(ctx, user, comp) || !a.Event(ctx, admin, comp) || !a.Event(ctx, user, other) {
		t.Fatal("component events on the instance topic must reach admins only")
	}
}

// P2 token types: project-wide, deploy and federated tokens.
func TestTokensP2(t *testing.T) {
	owner := domain.Roles{Instance: domain.InstanceOwner}
	exp := time.Now().Add(time.Hour)
	tok := func(tk domain.Token) *auth.Principal {
		tk.ExpiresAt = exp
		return &auth.Principal{User: &domain.User{ID: "usr_me", Role: domain.InstanceOwner}, Token: &tk}
	}
	projWide := tok(domain.Token{Type: domain.TokenProject, ProjectID: "prj_1"})
	if !Decide(owner, projWide, Edit, env) || !Decide(owner, projWide, Deploy, prot) || !Decide(owner, projWide, Read, prj) {
		t.Fatal("project-wide token reaches every environment of its project and reads the project")
	}
	other := Resource{Kind: KindEnvironment, ID: "env_9", WorkspaceID: "ws_1", ProjectID: "prj_9"}
	if Decide(owner, projWide, Read, other) || Decide(owner, projWide, Edit, prj) || Decide(owner, projWide, Manage, env) {
		t.Fatal("project-wide token: other projects, project edits and manage refused")
	}
	deploy := tok(domain.Token{Type: domain.TokenDeploy, EnvironmentID: "env_1"})
	if !Decide(owner, deploy, Read, env) || !Decide(owner, deploy, Deploy, env) || Decide(owner, deploy, Edit, env) || Decide(owner, deploy, Deploy, prot) {
		t.Fatal("deploy token: read and deploy its environment only")
	}
	fed := tok(domain.Token{Type: domain.TokenFederated, EnvironmentID: "env_1", Scopes: []string{"read", "deploy"}})
	if !Decide(owner, fed, Deploy, env) || Decide(owner, fed, Edit, env) || Decide(owner, fed, Read, prj) {
		t.Fatal("federated token: bound and scoped")
	}
	unbound := tok(domain.Token{Type: domain.TokenFederated})
	if Decide(owner, unbound, Read, env) {
		t.Fatal("a federated token bound to nothing reaches nothing")
	}
}
