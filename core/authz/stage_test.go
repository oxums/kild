package authz

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
)

// Stage is what the assistant and AI agents get: they put changes in a
// draft and can never apply them (D106).
func TestStageScope(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	tok := func(scopes ...string) *auth.Principal {
		return &auth.Principal{User: &domain.User{ID: "usr_me", Role: domain.InstanceUser}, Token: &domain.Token{Type: domain.TokenPersonal, Scopes: scopes, ExpiresAt: exp}}
	}
	editor := domain.Roles{Instance: domain.InstanceUser, Project: domain.ProjectOwner}
	viewer := domain.Roles{Instance: domain.InstanceUser, Project: domain.ProjectViewer}
	cases := []struct {
		name     string
		roles    domain.Roles
		p        *auth.Principal
		stage    bool
		edit     bool
		canApply bool
	}{
		{"session editor", editor, principal(domain.InstanceUser), true, true, true},
		{"stage token on an editor", editor, tok("read", "stage"), true, false, false},
		{"environment:stage token", editor, tok("environment:stage"), true, false, false},
		{"edit token stages too", editor, tok("edit"), true, true, true},
		{"environment:* token", editor, tok("environment:*"), true, true, true},
		{"read token", editor, tok("read"), false, false, false},
		{"stage token on a viewer: the role still decides", viewer, tok("stage"), false, false, false},
		{"unscoped token", editor, tok(), true, true, true},
	}
	for _, c := range cases {
		if got := Decide(c.roles, c.p, Stage, env); got != c.stage {
			t.Errorf("%s: stage %v, want %v", c.name, got, c.stage)
		}
		if got := Decide(c.roles, c.p, Edit, env); got != c.edit {
			t.Errorf("%s: edit %v, want %v", c.name, got, c.edit)
		}
		if got := CanApply(c.p); got != c.canApply {
			t.Errorf("%s: CanApply %v, want %v", c.name, got, c.canApply)
		}
	}
	if Decide(editor, tok("stage"), Deploy, env) || Decide(editor, tok("stage"), Manage, env) {
		t.Error("a stage token may not deploy or manage")
	}
}
