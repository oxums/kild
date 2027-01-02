package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/quota"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams"
)

// Teams: members and roles, instance users, invites, component grants and
// quota usage (docs/25-teams.md).

// MemberPath is exported: huma skips unexported embedded structs.
type MemberPath struct {
	ID     string `path:"id" doc:"Workspace or project id."`
	UserID string `path:"userId"`
}

type memberRoleIn struct {
	MemberPath
	Body struct {
		Role string `json:"role" doc:"Workspace: admin, member, deployer, viewer. Project: owner, editor, deployer, viewer."`
	}
}

type memberDeleteIn struct {
	MemberPath
	Confirm bool `query:"confirm" doc:"Must be true: the person loses access at once."`
}

// TeamUser is an instance user as admins see them.
type TeamUser struct {
	UserView
	Disabled    bool       `json:"disabled"`
	LastSeenAt  *time.Time `json:"lastSeenAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	HasPassword bool       `json:"hasPassword" doc:"False for accounts that only sign in with SSO."`
	PasswordOff bool       `json:"passwordOff,omitempty" doc:"A password would let them in nowhere: only single sign-on is allowed here, and they are not among those who keep one for emergencies."`
	LinkUntil   *time.Time `json:"passwordLinkUntil,omitempty" doc:"A link to set a new password works until then."`
	Unchecked   bool       `json:"addressUnchecked,omitempty" doc:"Somebody made this account after coming through the main instance (peers.signin.create_accounts). Its name and address are only what that instance said, and nobody checked yet that it was them."`
}

// TeamUserOwned counts what a user owns that deleting them deletes unless kept.
type TeamUserOwned struct {
	GitCredentials int `json:"gitCredentials" doc:"Personal git credentials (one per host)."`
	AIKeys         int `json:"aiKeys" doc:"Own AI provider keys (one per provider)."`
}

func (s *Server) teamUsers(ctx context.Context, list ...*domain.User) ([]TeamUser, error) {
	ids := make([]string, len(list))
	for i, u := range list {
		ids[i] = u.ID
	}
	unproven, err := sso.Unproven(ctx, s.st, ids)
	if err != nil {
		return nil, err
	}
	links, err := s.Auth.PasswordLinks(ctx, s.st, ids...)
	off := s.team.sso.PasswordOff(ctx)
	out := make([]TeamUser, len(list))
	for i, u := range list {
		out[i] = TeamUser{UserView: userView(u), Disabled: u.DisabledAt != nil, LastSeenAt: u.LastSeenAt, CreatedAt: u.CreatedAt, HasPassword: u.PasswordHash != "", PasswordOff: off(u), Unchecked: unproven[u.ID]}
		for _, l := range links[u.ID] {
			if out[i].LinkUntil == nil || l.ExpiresAt.After(*out[i].LinkUntil) {
				out[i].LinkUntil = &l.ExpiresAt
			}
		}
	}
	return out, err
}

// InviteItem is an invite with its derived state.
type InviteItem struct {
	*domain.Invite
	State string `json:"state" enum:"pending,accepted,revoked,expired"`
}

func (s *Server) registerTeam() {
	tags := []string{"Team"}
	for _, sc := range []struct {
		scope domain.MemberScope
		base  string
		name  string
	}{{domain.MemberOfWorkspace, "/v1/workspaces/{id}/members", "workspace"}, {domain.MemberOfProject, "/v1/projects/{id}/members", "project"}} {
		huma.Register(s.api, huma.Operation{OperationID: "list-" + sc.name + "-members", Method: http.MethodGet, Path: sc.base, Tags: tags,
			Summary: "Members of a " + sc.name, Description: "Two queries whatever the size. Anyone who can see the " + sc.name + " sees its members."},
			func(ctx context.Context, in *idPath) (*struct{ Body []teams.Member }, error) {
				p, err := me(ctx)
				if err != nil {
					return nil, s.fail(err)
				}
				list, err := s.team.teams.Members(ctx, p, sc.scope, in.ID)
				if err != nil {
					return nil, s.fail(err)
				}
				return &struct{ Body []teams.Member }{list}, nil
			})
		huma.Register(s.api, huma.Operation{OperationID: "set-" + sc.name + "-member", Method: http.MethodPut, Path: sc.base + "/{userId}", Tags: tags,
			Summary: "Add a member or change their role", Description: "Needs manage rights. A workspace keeps at least one admin (409 last_admin). Audited as member.added / member.role_changed."},
			func(ctx context.Context, in *memberRoleIn) (*struct{ Body *domain.Membership }, error) {
				p, err := me(ctx)
				if err != nil {
					return nil, s.fail(err)
				}
				m, err := s.team.teams.SetRole(ctx, p, sc.scope, in.ID, in.UserID, in.Body.Role)
				if err != nil {
					return nil, s.fail(err)
				}
				s.accessMembersChanged(ctx, sc.scope, in.ID) // Kild-account sessions on protected services renew (D199)
				return &struct{ Body *domain.Membership }{m}, nil
			})
		huma.Register(s.api, huma.Operation{OperationID: "remove-" + sc.name + "-member", Method: http.MethodDelete, Path: sc.base + "/{userId}", Tags: tags,
			Summary: "Remove a member (or leave)", DefaultStatus: http.StatusNoContent,
			Description: "Needs manage rights, or removes yourself (leave). Leaving a workspace also removes your project roles in it. Requires ?confirm=true. Audited."},
			func(ctx context.Context, in *memberDeleteIn) (*empty, error) {
				p, err := me(ctx)
				if err != nil {
					return nil, s.fail(err)
				}
				if !in.Confirm {
					return nil, confirmRequired("Removing a member", "?confirm=true")
				}
				if err := s.team.teams.RemoveMember(ctx, p, sc.scope, in.ID, in.UserID); err != nil {
					return nil, s.fail(err)
				}
				s.accessMembersChanged(ctx, sc.scope, in.ID) // their sessions on protected services end at the next request (D199)
				return nil, nil
			})
	}

	// ---- instance users ----

	huma.Register(s.api, huma.Operation{OperationID: "list-team-users", Method: http.MethodGet, Path: "/v1/team/users", Tags: tags,
		Summary: "Everyone on this instance, with status (admins)"},
		func(ctx context.Context, in *PageQuery) (*struct{ Body store.List[TeamUser] }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListUsers(ctx, in.page())
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := s.teamUsers(ctx, list.Items...)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body store.List[TeamUser] }{store.List[TeamUser]{Items: items, Next: list.Next}}, nil
		})

	type userPatchIn struct {
		ID   string `path:"id"`
		Body struct {
			Role     *domain.InstanceRole `json:"role,omitempty" enum:"admin,user" doc:"Only the owner makes or changes admins."`
			Disabled *bool                `json:"disabled,omitempty" doc:"Disabling signs the person out everywhere at once."`
			Checked  bool                 `json:"addressChecked,omitempty" doc:"true: the person with this address told you that they made this account, so addressUnchecked goes. Whoever signs in with a provider that confirms the address may get it then (sso.link_by_email). That you know the address is not enough: whoever made the account has its password."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-team-user", Method: http.MethodPatch, Path: "/v1/team/users/{id}", Tags: tags,
		Summary: "Change a user's instance role or disable them (admins)", Description: "Nobody changes the owner or themselves here. Audited."},
		func(ctx context.Context, in *userPatchIn) (*struct{ Body TeamUser }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			u, err := s.team.teams.UpdateUser(ctx, p, in.ID, teams.UserPatch{Role: in.Body.Role, Disabled: in.Body.Disabled})
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Checked { // UpdateUser said that p may change them
				if err := s.team.sso.AddressChecked(ctx, u); err != nil {
					return nil, s.fail(err)
				}
			}
			if u.DisabledAt != nil {
				s.deploy.ResyncRoutes() // checks the TCP connections they have open (D327)
			}
			out, err := s.teamUsers(ctx, u)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body TeamUser }{out[0]}, nil
		})

	type userOwnedIn struct {
		ID string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-team-user-owned", Method: http.MethodGet, Path: "/v1/team/users/{id}/owned", Tags: tags,
		Summary: "What a user owns (admins)", Description: "How many personal git credentials and own AI keys a user has: deleting the user deletes them unless kept. Counts only."},
		func(ctx context.Context, in *userOwnedIn) (*struct{ Body TeamUserOwned }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			n, err := s.team.teams.OwnedCounts(ctx, p, in.ID, coding.KindGitCredential, ai.RecordUserKey)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body TeamUserOwned }{TeamUserOwned{GitCredentials: n[coding.KindGitCredential], AIKeys: n[ai.RecordUserKey]}}, nil
		})

	type userDeleteIn struct {
		ID                 string `path:"id"`
		Confirm            string `query:"confirm" doc:"Must be the user's email: their account, sessions, tokens and memberships are deleted."`
		KeepGitCredentials bool   `query:"keepGitCredentials" doc:"Keep their personal git credentials (sealed) instead of deleting them with the account."`
		KeepAIKeys         bool   `query:"keepAiKeys" doc:"Keep their own AI provider keys (sealed) instead of deleting them with the account."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-team-user", Method: http.MethodDelete, Path: "/v1/team/users/{id}", Tags: tags,
		Summary: "Delete a user (admins)", DefaultStatus: http.StatusNoContent,
		Description: "Requires ?confirm=<their email>. Their personal git credentials and own AI keys go with them in the same transaction unless ?keepGitCredentials=true or ?keepAiKeys=true (see GET /v1/team/users/{id}/owned). " +
			"Their personal workspace stays for an admin to clean up. Audited with counts of what was deleted and kept."},
		func(ctx context.Context, in *userDeleteIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			u, err := s.st.GetUser(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !strings.EqualFold(in.Confirm, u.Email) {
				return nil, confirmRequired("Deleting "+u.Email, "?confirm="+u.Email)
			}
			if err := s.team.teams.DeleteUser(ctx, p, in.ID,
				teams.OwnedRecords{Kind: coding.KindGitCredential, Delete: !in.KeepGitCredentials},
				teams.OwnedRecords{Kind: ai.RecordUserKey, Delete: !in.KeepAIKeys},
				teams.OwnedRecords{Kind: recFixes, Delete: true},
				teams.OwnedRecords{Kind: auth.KindPasswordLink, Delete: true},
				teams.OwnedRecords{Kind: sso.KindUnproven, Delete: true}); err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes() // as when disabled
			return nil, nil
		})
	s.registerTeamLeftovers(tags)

	// ---- invites ----

	type invitesIn struct {
		WorkspaceID string `query:"workspaceId" doc:"A workspace's invites (its admins). Empty: every invite (instance admins)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-invites", Method: http.MethodGet, Path: "/v1/invites", Tags: tags,
		Summary: "Invites", Description: "Newest first, with state. Secrets are never returned after creation."},
		func(ctx context.Context, in *invitesIn) (*struct{ Body []InviteItem }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.team.teams.Invites(ctx, p, in.WorkspaceID)
			if err != nil {
				return nil, s.fail(err)
			}
			now := time.Now()
			out := make([]InviteItem, len(list))
			for i, x := range list {
				out[i] = InviteItem{Invite: x, State: x.State(now)}
			}
			return &struct{ Body []InviteItem }{out}, nil
		})

	type inviteIn struct {
		Body struct {
			Email         string               `json:"email,omitempty" maxLength:"320" doc:"Only this address may redeem it. Empty: anyone with the link."`
			InstanceRole  domain.InstanceRole  `json:"instanceRole,omitempty" enum:"admin,user" doc:"For a new account. admin needs an instance admin."`
			WorkspaceID   string               `json:"workspaceId,omitempty"`
			WorkspaceRole domain.WorkspaceRole `json:"workspaceRole,omitempty" enum:"admin,member,deployer,viewer"`
			ProjectID     string               `json:"projectId,omitempty"`
			ProjectRole   domain.ProjectRole   `json:"projectRole,omitempty" enum:"owner,editor,deployer,viewer"`
			Note          string               `json:"note,omitempty" maxLength:"500" doc:"Shown to the invitee."`
			ExpiresAt     time.Time            `json:"expiresAt,omitzero" doc:"Default teams.invite.ttl from now; at most teams.invite.max_ttl."`
		}
	}
	type inviteOut struct {
		Body struct {
			Invite     InviteItem `json:"invite"`
			Secret     string     `json:"secret" doc:"The invite token. Shown once."`
			URL        string     `json:"url" doc:"The link to send: <base>/invite#token=…"`
			Emailed    bool       `json:"emailed" doc:"The link was emailed to the invite's address (notify.smtp.* is set)."`
			EmailError string     `json:"emailError,omitempty" doc:"Why emailing failed; the invite still works, so share the link."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-invite", Method: http.MethodPost, Path: "/v1/invites", Tags: tags,
		Summary: "Invite someone", DefaultStatus: http.StatusCreated,
		Description: "A single-use, expiring link tied to roles. Workspace invites need workspace manage rights; project invites project manage rights; " +
			"account-only and admin invites need an instance admin. Audited as invite.created."},
		func(ctx context.Context, in *inviteIn) (*inviteOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			inv, secret, err := s.team.teams.CreateInvite(ctx, p, teams.InviteInput{Email: b.Email, InstanceRole: b.InstanceRole, WorkspaceID: b.WorkspaceID,
				WorkspaceRole: b.WorkspaceRole, ProjectID: b.ProjectID, ProjectRole: b.ProjectRole, Note: b.Note, ExpiresAt: b.ExpiresAt})
			if err != nil {
				return nil, s.fail(err)
			}
			out := &inviteOut{}
			out.Body.Invite, out.Body.Secret = InviteItem{Invite: inv, State: inv.State(time.Now())}, secret
			out.Body.URL = s.team.sso.BaseURL(requestFrom(ctx)) + "/invite#token=" + secret // a fragment never reaches server logs or Referer headers
			if n := s.Notify(); inv.Email != "" && n != nil && n.EmailConfigured() {
				if err := n.SendEmail(ctx, inv.Email, s.inviteMail(ctx, p, inv, out.Body.URL)); err != nil {
					out.Body.EmailError = err.Error()
				} else {
					out.Body.Emailed = true
				}
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "revoke-invite", Method: http.MethodDelete, Path: "/v1/invites/{id}", Tags: tags,
		Summary: "Revoke an invite", DefaultStatus: http.StatusNoContent, Description: "Its creator, the workspace's admins or an instance admin. Audited."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.team.teams.RevokeInvite(ctx, p, in.ID))
		})

	type inviteTokenIn struct {
		Body struct {
			Token string `json:"token" maxLength:"512"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "inspect-invite", Method: http.MethodPost, Path: "/v1/invites/inspect", Tags: tags, Security: public,
		Summary: "What an invite link grants", Description: "Does not redeem it. Wrong links are rate limited per address (teams.invite.inspect_*)."},
		func(ctx context.Context, in *inviteTokenIn) (*struct{ Body *teams.InviteView }, error) {
			v, err := s.team.teams.InspectInvite(ctx, in.Body.Token, s.Auth.MetaOf(requestFrom(ctx)).IP)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *teams.InviteView }{v}, nil
		})

	type acceptIn struct {
		Body struct {
			Token    string `json:"token" maxLength:"512"`
			Email    string `json:"email,omitempty" maxLength:"320" doc:"New account, when the invite names no email."`
			Name     string `json:"name,omitempty" maxLength:"200" doc:"New account."`
			Password string `json:"password,omitempty" doc:"New account. Refused in SSO-only mode: sign in with SSO, then accept."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "accept-invite", Method: http.MethodPost, Path: "/v1/invites/accept", Tags: tags, Security: public,
		Summary: "Accept an invite",
		Description: "Signed in: adds the invite's roles to your account (the invite's email must be yours). Signed out: creates an account with name and password " +
			"and signs it in. Roles you already have that are higher are kept. Audited as invite.accepted."},
		func(ctx context.Context, in *acceptIn) (*sessionOut, error) {
			r := requestFrom(ctx)
			p := principalFrom(ctx)
			np, cookie, err := s.team.teams.AcceptInvite(ctx, p, teams.AcceptInput{Token: in.Body.Token, Email: in.Body.Email, Name: in.Body.Name, Password: in.Body.Password}, s.Auth.MetaOf(r))
			if err != nil {
				return nil, s.fail(err)
			}
			out := &sessionOut{Body: s.sessionView(ctx, np)}
			if cookie != "" {
				out.SetCookie = []http.Cookie{s.Auth.SessionCookie(r, cookie, np.Session.ExpiresAt)}
			}
			return out, nil
		})

	// ---- component grants ----

	huma.Register(s.api, huma.Operation{OperationID: "list-component-grants", Method: http.MethodGet, Path: "/v1/components/{id}/grants", Tags: tags,
		Summary: "Who may use a component instance", Description: "No grants: everyone. Otherwise only the listed workspaces, projects and people. Admins only."},
		func(ctx context.Context, in *idPath) (*struct{ Body []*domain.ComponentGrant }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.team.teams.Grants(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []*domain.ComponentGrant }{list}, nil
		})
	type grantsIn struct {
		ID   string `path:"id"`
		Body struct {
			Subjects []teams.Subject `json:"subjects" doc:"The complete list; empty makes the instance usable by everyone."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-component-grants", Method: http.MethodPut, Path: "/v1/components/{id}/grants", Tags: tags,
		Summary:     "Set who may use a component instance (admins)",
		Description: "Replaces the list. Deployments binding an instance their project may not use fail at admission with code component_not_granted. Audited."},
		func(ctx context.Context, in *grantsIn) (*struct{ Body []*domain.ComponentGrant }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.team.teams.SetGrants(ctx, p, in.ID, in.Body.Subjects)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []*domain.ComponentGrant }{list}, nil
		})

	// ---- quotas ----

	huma.Register(s.api, huma.Operation{OperationID: "workspace-quota", Method: http.MethodGet, Path: "/v1/workspaces/{id}/quota", Tags: tags,
		Summary: "Quota usage and limits of a workspace and its projects",
		Description: "Usage is computed from every environment's current document (three queries). Limits are the settings quota.workspace.* and quota.project.* " +
			"(0 = unlimited); change them with PUT /v1/config/{scope}/{key}. Bucket and database storage are reported by their own areas."},
		func(ctx context.Context, in *idPath) (*struct{ Body *quota.Report }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Workspace(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			rep, err := s.team.quota.Measure(ctx, s.st, in.ID)
			if err == nil {
				s.withDBSizes(rep)
				s.quotaGPUs(rep)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *quota.Report }{rep}, nil
		})
}

// inviteMail is the invite email: who invited, to what, until when.
func (s *Server) inviteMail(ctx context.Context, p *auth.Principal, inv *domain.Invite, link string) notify.Notification {
	to := "Kild"
	if inv.ProjectID != "" {
		if pr, err := s.st.GetProject(ctx, inv.ProjectID); err == nil {
			to = pr.Name
		}
	} else if inv.WorkspaceID != "" {
		if w, err := s.st.GetWorkspace(ctx, inv.WorkspaceID); err == nil {
			to = w.Name
		}
	}
	body := p.User.Name + " invited you to " + to + " on Kild. Open the link to join; it works once."
	if inv.Note != "" {
		body += "\n\n" + inv.Note
	}
	role := string(inv.WorkspaceRole)
	if inv.ProjectRole != "" {
		role = string(inv.ProjectRole)
	}
	fields := map[string]string{"Expires": inv.ExpiresAt.Format("2 Jan 2006 15:04 MST")}
	if role != "" {
		fields["Role"] = role
	}
	return notify.Notification{Event: "team.invite", Severity: notify.Info, Title: "You're invited to " + to, Body: body, Link: link, Fields: fields}
}
