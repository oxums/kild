package teams

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// InviteInput describes a new invite. At least one of WorkspaceID or
// ProjectID, or an instance invite (neither: an account only, admins).
type InviteInput struct {
	Email         string
	InstanceRole  domain.InstanceRole // "" = user
	WorkspaceID   string
	WorkspaceRole domain.WorkspaceRole
	ProjectID     string
	ProjectRole   domain.ProjectRole
	Note          string
	ExpiresAt     time.Time // zero: teams.invite.ttl from now
}

// CreateInvite makes an invite and returns it with its secret (shown once).
func (s *Service) CreateInvite(ctx context.Context, p *auth.Principal, in InviteInput) (*domain.Invite, string, error) {
	if p == nil || p.User == nil {
		return nil, "", auth.ErrUnauthenticated
	}
	inv := &domain.Invite{Email: strings.ToLower(strings.TrimSpace(in.Email)), InstanceRole: in.InstanceRole, WorkspaceID: in.WorkspaceID,
		WorkspaceRole: in.WorkspaceRole, ProjectID: in.ProjectID, ProjectRole: in.ProjectRole, Note: strings.TrimSpace(in.Note), CreatedBy: p.User.ID}
	if inv.InstanceRole == "" {
		inv.InstanceRole = domain.InstanceUser
	}
	if inv.Email != "" && (!strings.Contains(inv.Email, "@") || len(inv.Email) > 320) {
		return nil, "", fmt.Errorf("%w: %q is not an email address", store.ErrInvalid, in.Email)
	}
	// Who may invite to what.
	switch {
	case inv.InstanceRole == domain.InstanceOwner || !inv.InstanceRole.Valid():
		return nil, "", fmt.Errorf("%w: an invite's instance role is user or admin", store.ErrInvalid)
	case inv.InstanceRole == domain.InstanceAdmin || inv.WorkspaceID == "" && inv.ProjectID == "":
		if err := s.manageInstance(ctx, p); err != nil {
			return nil, "", err
		}
	}
	if setNewAccounts.Get(s.cfg, config.Instance) == "instance_admins" && !p.IsAdmin() {
		if _, err := s.st.GetUserByEmail(ctx, inv.Email); inv.Email == "" || err != nil {
			return nil, "", problem(403, "new_accounts_admins_only", "Only instance admins can invite new people",
				"teams.invite.new_accounts is instance_admins, so a workspace admin's invite must name the email of someone who already has an account. Ask an instance admin to invite new people.")
		}
	}
	if inv.ProjectID != "" {
		prj, err := s.authz.Project(ctx, p, authz.Manage, inv.ProjectID)
		if err != nil {
			return nil, "", err
		}
		if inv.WorkspaceID != "" && inv.WorkspaceID != prj.WorkspaceID {
			return nil, "", fmt.Errorf("%w: project %s is not in workspace %s", store.ErrInvalid, prj.ID, inv.WorkspaceID)
		}
		if !inv.ProjectRole.Valid() {
			return nil, "", fmt.Errorf("%w: projectRole must be owner, editor, deployer or viewer", store.ErrInvalid)
		}
		if inv.WorkspaceID == "" { // project guests still need to see the workspace's name; no workspace role
			inv.WorkspaceID = prj.WorkspaceID
		}
	}
	if inv.WorkspaceRole != "" || inv.WorkspaceID != "" && inv.ProjectID == "" {
		if _, err := s.authz.Workspace(ctx, p, authz.Manage, inv.WorkspaceID); err != nil {
			return nil, "", err
		}
		if !inv.WorkspaceRole.Valid() {
			return nil, "", fmt.Errorf("%w: workspaceRole must be admin, member, deployer or viewer", store.ErrInvalid)
		}
	}
	now := s.now().UTC()
	maxTTL := setInviteMaxTTL.Get(s.cfg, config.Instance)
	switch {
	case in.ExpiresAt.IsZero():
		inv.ExpiresAt = now.Add(setInviteTTL.Get(s.cfg, s.wsChain(inv.WorkspaceID)))
	case !in.ExpiresAt.After(now):
		return nil, "", fmt.Errorf("%w: expiresAt is in the past", store.ErrInvalid)
	case in.ExpiresAt.Sub(now) > maxTTL+time.Minute:
		return nil, "", fmt.Errorf("%w: the latest allowed expiry is %s from now (teams.invite.max_ttl)", store.ErrInvalid, maxTTL)
	default:
		inv.ExpiresAt = in.ExpiresAt.UTC()
	}
	secret, hash := domain.NewSecret(domain.TokenInvite)
	inv.TokenHash, inv.Hint = hash, domain.SecretHint(secret)
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		ts, err := s.teamStore(tx)
		if err != nil {
			return err
		}
		n, err := ts.CountPendingInvites(ctx, inv.WorkspaceID, now)
		if err != nil {
			return err
		}
		if lim := setInviteMaxPending.Get(s.cfg, config.Instance); n >= lim {
			return problem(429, "too_many_invites", "Too many pending invites",
				fmt.Sprintf("There are %d unused invites here (teams.invite.max_pending is %d). Revoke old ones in Team → Invites, or raise the setting.", n, lim))
		}
		if err := ts.CreateInvite(ctx, inv); err != nil {
			return err
		}
		if err := tx.Emit(inviteEvent(ctx, "invite.created", inv)); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "invite.created", TargetKind: "invite", TargetID: inv.ID, TargetName: inv.Email,
			WorkspaceID: inv.WorkspaceID, ProjectID: inv.ProjectID, After: inv})
	})
	if err != nil {
		return nil, "", err
	}
	return inv, secret, nil
}

func (s *Service) wsChain(ws string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if ws != "" {
		c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: ws})
	}
	return c
}

func inviteEvent(ctx context.Context, kind string, inv *domain.Invite) domain.Event {
	topic := domain.TopicAudit // admins
	if inv.WorkspaceID != "" {
		topic = domain.TopicWorkspace(inv.WorkspaceID)
	}
	return store.NewEvent(ctx, topic, kind, inv.ID, inv)
}

// Invites lists invites of a workspace (its admins), or every invite (instance admins, workspaceID "").
func (s *Service) Invites(ctx context.Context, p *auth.Principal, workspaceID string) ([]*domain.Invite, error) {
	f := InviteFilter{WorkspaceID: workspaceID, Limit: 500}
	if workspaceID == "" {
		if err := s.manageInstance(ctx, p); err != nil {
			return nil, err
		}
		f.All = true
	} else if _, err := s.authz.Workspace(ctx, p, authz.Manage, workspaceID); err != nil {
		return nil, err
	}
	ts, err := s.teamStore(s.st)
	if err != nil {
		return nil, err
	}
	list, err := ts.ListInvites(ctx, f)
	if list == nil {
		list = []*domain.Invite{}
	}
	return list, err
}

// RevokeInvite stops a pending invite from working.
func (s *Service) RevokeInvite(ctx context.Context, p *auth.Principal, id string) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		ts, err := s.teamStore(tx)
		if err != nil {
			return err
		}
		inv, err := ts.GetInvite(ctx, id)
		if err != nil {
			return err
		}
		if err := s.mayManageInvite(ctx, p, inv); err != nil {
			return err
		}
		if st := inv.State(s.now()); st != "pending" {
			return problem(409, "invite_not_pending", "This invite is "+st, "Only pending invites can be revoked; this one already is "+st+".")
		}
		now := s.now().UTC()
		if err := ts.RevokeInvite(ctx, id, now); err != nil {
			return err
		}
		inv.RevokedAt = &now
		if err := tx.Emit(inviteEvent(ctx, "invite.revoked", inv)); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "invite.revoked", TargetKind: "invite", TargetID: inv.ID, TargetName: inv.Email,
			WorkspaceID: inv.WorkspaceID, ProjectID: inv.ProjectID})
	})
}

func (s *Service) mayManageInvite(ctx context.Context, p *auth.Principal, inv *domain.Invite) error {
	if p != nil && p.User != nil && p.User.ID == inv.CreatedBy && p.Token == nil {
		return nil
	}
	if inv.WorkspaceID != "" {
		if ok, err := s.authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindWorkspace, ID: inv.WorkspaceID, WorkspaceID: inv.WorkspaceID}); err != nil || ok {
			return err
		}
	}
	if err := s.manageInstance(ctx, p); err != nil {
		return fmt.Errorf("invite %s: %w", inv.ID, store.ErrNotFound)
	}
	return nil
}

// InviteView is what the redeemer sees before accepting.
type InviteView struct {
	ID            string               `json:"id"`
	State         string               `json:"state" doc:"pending, accepted, revoked or expired."`
	Email         string               `json:"email,omitempty"`
	InstanceRole  domain.InstanceRole  `json:"instanceRole"`
	WorkspaceID   string               `json:"workspaceId,omitempty"`
	WorkspaceName string               `json:"workspaceName,omitempty"`
	WorkspaceRole domain.WorkspaceRole `json:"workspaceRole,omitempty"`
	ProjectID     string               `json:"projectId,omitempty"`
	ProjectName   string               `json:"projectName,omitempty"`
	ProjectRole   domain.ProjectRole   `json:"projectRole,omitempty"`
	InvitedBy     string               `json:"invitedBy"`
	Note          string               `json:"note,omitempty"`
	ExpiresAt     time.Time            `json:"expiresAt"`
	AccountExists bool                 `json:"accountExists" doc:"An account with the invite's email exists: sign in to accept."`
	SSOOnly       bool                 `json:"ssoOnly" doc:"New accounts must sign in with SSO; password sign-up is off."`
}

var errBadInvite = problem(404, "invite_not_found", "Invite link not valid",
	"This invite link is not valid. Check that you copied all of it, or ask the person who invited you for a new link.")

func (s *Service) byToken(ctx context.Context, ops store.Ops, token, ip string) (*domain.Invite, error) {
	key := "invite|" + ip
	if wait := s.locked(key); wait > 0 {
		return nil, &auth.RateLimitError{RetryAfter: wait, What: "wrong invite links"}
	}
	token = strings.TrimSpace(token)
	if typ, err := domain.ParseSecret(token); err != nil || typ != domain.TokenInvite {
		s.fail(key)
		return nil, errBadInvite
	}
	ts, err := s.teamStore(ops)
	if err != nil {
		return nil, err
	}
	inv, err := ts.GetInviteByHash(ctx, domain.HashSecret(token))
	if errors.Is(err, store.ErrNotFound) {
		s.fail(key)
		return nil, errBadInvite
	}
	return inv, err
}

// InspectInvite shows what an invite link grants, without redeeming it.
func (s *Service) InspectInvite(ctx context.Context, token, ip string) (*InviteView, error) {
	inv, err := s.byToken(ctx, s.st, token, ip)
	if err != nil {
		return nil, err
	}
	v := &InviteView{ID: inv.ID, State: inv.State(s.now()), Email: inv.Email, InstanceRole: inv.InstanceRole, WorkspaceID: inv.WorkspaceID,
		WorkspaceRole: inv.WorkspaceRole, ProjectID: inv.ProjectID, ProjectRole: inv.ProjectRole, Note: inv.Note, ExpiresAt: inv.ExpiresAt, SSOOnly: s.ssoOnly(ctx)}
	if inv.WorkspaceID != "" {
		if w, err := s.st.GetWorkspace(ctx, inv.WorkspaceID); err == nil {
			v.WorkspaceName = w.Name
		}
	}
	if inv.ProjectID != "" {
		if pr, err := s.st.GetProject(ctx, inv.ProjectID); err == nil {
			v.ProjectName = pr.Name
		}
	}
	if u, err := s.st.GetUser(ctx, inv.CreatedBy); err == nil {
		v.InvitedBy = u.Name
	}
	if inv.Email != "" {
		_, err := s.st.GetUserByEmail(ctx, inv.Email)
		v.AccountExists = err == nil
	}
	return v, nil
}

// AcceptInput redeems an invite. With a signed-in principal the invite is
// added to that account; otherwise Name and Password create one.
type AcceptInput struct {
	Token, Email, Name, Password string
}

// AcceptInvite redeems an invite. It returns the principal and, for a new
// account, the new session's cookie value.
func (s *Service) AcceptInvite(ctx context.Context, p *auth.Principal, in AcceptInput, meta auth.Meta) (*auth.Principal, string, error) {
	pre, err := s.byToken(ctx, s.st, in.Token, meta.IP)
	if err != nil {
		return nil, "", err
	}
	if st := pre.State(s.now()); st != "pending" {
		return nil, "", inviteGone(st)
	}
	var hash string
	if p == nil {
		if s.ssoOnly(ctx) {
			return nil, "", problem(403, "sso_only", "Sign in with SSO to accept",
				"This instance only allows single sign-on. Sign in with your identity provider on the sign-in page, then open the invite link again.")
		}
		if err := s.auth.CheckPassword(in.Password, in.Name, cmp.Or(pre.Email, in.Email)); err != nil {
			return nil, "", err
		}
		if hash, err = s.auth.HashPassword(in.Password); err != nil { // before the transaction: hashing is slow
			return nil, "", err
		}
	} else if p.Token != nil {
		return nil, "", problem(403, "browser_only", "Accept invites in the browser", "API tokens cannot accept invites. Open the link while signed in.")
	}
	var out *auth.Principal
	var cookie string
	var used *domain.Invite
	var joiner *domain.User
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		ts, err := s.teamStore(tx)
		if err != nil {
			return err
		}
		inv, err := ts.GetInvite(ctx, pre.ID)
		if err != nil {
			return err
		}
		if st := inv.State(s.now()); st != "pending" {
			return inviteGone(st)
		}
		var u *domain.User
		created := false
		if p != nil {
			if u, err = tx.GetUser(ctx, p.User.ID); err != nil {
				return err
			}
			if inv.Email != "" && !strings.EqualFold(inv.Email, u.Email) {
				return problem(403, "invite_other_email", "This invite is for someone else",
					fmt.Sprintf("It was sent to %s and you are signed in as %s. Sign out and sign in as %s, or ask for an invite to your address.", mask(inv.Email), u.Email, mask(inv.Email)))
			}
			if inv.InstanceRole == domain.InstanceAdmin && u.Role == domain.InstanceUser { // never a downgrade
				u.Role = domain.InstanceAdmin
				if err := tx.UpdateUser(ctx, u); err != nil {
					return err
				}
				if err := auth.EndMainSessions(ctx, tx, u.ID); err != nil { // as an admin they come in through the main instance anew
					return err
				}
			}
		} else {
			email := inv.Email
			if email == "" {
				email = strings.ToLower(strings.TrimSpace(in.Email))
			}
			if _, err := tx.GetUserByEmail(ctx, email); err == nil {
				return problem(409, "account_exists", "You already have an account",
					"An account with "+email+" exists. Sign in with it, then open the invite link again to join. If you never made one, somebody else used your address: ask an admin here to delete that account (Team, Users).")
			}
			u = &domain.User{Email: email, Name: strings.TrimSpace(in.Name), Role: inv.InstanceRole}
			if err := s.auth.NewUserTx(ctx, tx, u, hash); err != nil {
				return err
			}
			created = true
		}
		if err := ts.AcceptInvite(ctx, inv.ID, u.ID, s.now().UTC()); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return inviteGone("already used")
			}
			return err
		}
		if err := grantInvite(ctx, tx, inv, u.ID); err != nil {
			return err
		}
		used, joiner = inv, u
		ctx := store.WithActor(ctx, u.ID)
		if err := tx.Emit(inviteEvent(ctx, "invite.accepted", inv)); err != nil {
			return err
		}
		if err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "invite.accepted", ActorID: u.ID, TargetKind: "invite", TargetID: inv.ID, TargetName: u.Email,
			WorkspaceID: inv.WorkspaceID, ProjectID: inv.ProjectID, Meta: map[string]any{"newAccount": created, "invitedBy": inv.CreatedBy}}); err != nil {
			return err
		}
		if p != nil {
			out = &auth.Principal{User: u, Session: p.Session}
			return nil
		}
		out, cookie, err = s.auth.OpenSession(ctx, tx, u, meta)
		return err
	})
	if err == nil && s.onAcc != nil && used != nil {
		s.onAcc(context.WithoutCancel(ctx), used, joiner)
	}
	return out, cookie, err
}

func inviteGone(state string) error {
	return problem(410, "invite_gone", "This invite no longer works",
		"The invite is "+state+". Ask the person who invited you for a new link.")
}

// grantInvite gives the invite's roles, keeping a higher role the user already has.
func grantInvite(ctx context.Context, tx store.Tx, inv *domain.Invite, userID string) error {
	put := func(scope domain.MemberScope, id, role string, rank map[string]int) error {
		ms, err := tx.ListMemberships(ctx, store.MembershipFilter{Scope: scope, ScopeID: id})
		if err != nil {
			return err
		}
		for _, m := range ms {
			if m.UserID == userID && rank[m.Role] >= rank[role] {
				return nil
			}
		}
		return tx.PutMembership(ctx, &domain.Membership{Scope: scope, ScopeID: id, UserID: userID, Role: role})
	}
	if inv.WorkspaceRole != "" {
		if err := put(domain.MemberOfWorkspace, inv.WorkspaceID, string(inv.WorkspaceRole), wsRank); err != nil {
			return err
		}
	}
	if inv.ProjectRole != "" {
		return put(domain.MemberOfProject, inv.ProjectID, string(inv.ProjectRole), prjRank)
	}
	return nil
}

var (
	wsRank  = map[string]int{"viewer": 1, "deployer": 2, "member": 3, "admin": 4}
	prjRank = map[string]int{"viewer": 1, "deployer": 2, "editor": 3, "owner": 4}
)

// mask shows the first letter and the domain: j•••@example.com.
func mask(email string) string {
	local, dom, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		return "another address"
	}
	return local[:1] + "•••@" + dom
}
