// Package teams is people management: workspace and project members and their
// roles, instance users, invites (single-use, expiring links tied to a role,
// docs/11-platform-core.md "Authentication") and component grants (which
// workspaces, projects or users may use a component instance).
//
// Every change is authorised through core/authz and recorded in the audit log
// (core/audit) in the same transaction.
package teams

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setInviteTTL = config.NewDuration("teams.invite.ttl", 7*24*time.Hour,
		config.Desc("Invite link lifetime", "How long a new invite link works when no expiry is chosen."),
		config.UnitOf("ms"), config.Range(float64(time.Hour/time.Millisecond), float64(365*24*time.Hour/time.Millisecond)), config.In(config.ScopeInstance, config.ScopeWorkspace))
	setInviteMaxTTL = config.NewDuration("teams.invite.max_ttl", 30*24*time.Hour,
		config.Desc("Longest invite lifetime", "The latest expiry an invite link may be given."),
		config.UnitOf("ms"), config.Range(float64(time.Hour/time.Millisecond), float64(3650*24*time.Hour/time.Millisecond)))
	setInviteMaxPending = config.NewInt("teams.invite.max_pending", 200,
		config.Desc("Pending invites per workspace", "The most unexpired, unused invites a workspace (or the instance) may have at once."),
		config.Range(1, 100_000))
	setNewAccounts = config.NewEnum("teams.invite.new_accounts", "workspace_admins", []string{"workspace_admins", "instance_admins"},
		config.Desc("Who may invite new people", "workspace_admins: a workspace admin's invite can create an account on this instance. instance_admins: only instance admins can bring in new accounts; workspace admins can still add existing users."))
	setInspectMax = config.NewInt("teams.invite.inspect_max_failures", 30,
		config.Desc("Invite link checks before lockout", "Wrong invite links one address may try within the window."),
		config.Range(1, 100_000), config.IsAdvanced())
	setInspectWindow = config.NewDuration("teams.invite.inspect_window", 10*time.Minute,
		config.Desc("Invite link check window", "How long wrong invite link checks are remembered."),
		config.UnitOf("ms"), config.Range(1000, float64(24*time.Hour/time.Millisecond)), config.IsAdvanced())
)

// Store is what an engine implements to hold invites.
type Store interface {
	CreateInvite(ctx context.Context, i *domain.Invite) error // fills ID, CreatedAt
	GetInvite(ctx context.Context, id string) (*domain.Invite, error)
	GetInviteByHash(ctx context.Context, hash string) (*domain.Invite, error)
	// ListInvites: newest first. WorkspaceID "" with Instance lists invites not tied to a workspace.
	ListInvites(ctx context.Context, f InviteFilter) ([]*domain.Invite, error)
	// AcceptInvite marks a pending invite accepted; ErrConflict if it no longer is.
	AcceptInvite(ctx context.Context, id, userID string, at time.Time) error
	RevokeInvite(ctx context.Context, id string, at time.Time) error // ErrConflict unless pending
	CountPendingInvites(ctx context.Context, workspaceID string, now time.Time) (int, error)
}

// InviteFilter narrows ListInvites (defined in domain so engines need not import this package).
type InviteFilter = domain.InviteFilter

// Problem is an error the API turns into a problem document as is.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string { return p.Detail }
func (p *Problem) Problem() (int, string, string, string) {
	return p.Status, p.Code, p.Title, p.Detail
}

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// Options wire a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Auth   *auth.Service
	Authz  *authz.Authorizer
	// SSOOnly reports whether password accounts are refused (core/sso); nil: never.
	SSOOnly func(ctx context.Context) bool
	Now     func() time.Time
	// OnAccepted runs after an invite is used (committed): u joined through inv. nil: nothing.
	OnAccepted func(ctx context.Context, inv *domain.Invite, u *domain.User)
	// OnGone runs in the transaction that disables or deletes a person, who may be signed in on other
	// instances with their account here (core/peerauth). nil: nothing.
	OnGone func(ctx context.Context, tx store.Tx, userID string) error
}

// Service implements team management.
type Service struct {
	st      store.Store
	cfg     *config.Resolver
	auth    *auth.Service
	authz   *authz.Authorizer
	ssoOnly func(ctx context.Context) bool
	now     func() time.Time
	onAcc   func(ctx context.Context, inv *domain.Invite, u *domain.User)
	onGone  func(ctx context.Context, tx store.Tx, userID string) error

	mu    sync.Mutex
	fails map[string]*failure
}

type failure struct {
	n     int
	first time.Time
}

func New(o Options) *Service {
	s := &Service{st: o.Store, cfg: o.Config, auth: o.Auth, authz: o.Authz, ssoOnly: o.SSOOnly, now: o.Now, onAcc: o.OnAccepted, onGone: o.OnGone, fails: map[string]*failure{}}
	if s.cfg == nil {
		s.cfg = config.NewResolver(nil, nil)
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.ssoOnly == nil {
		s.ssoOnly = func(context.Context) bool { return false }
	}
	return s
}

func (s *Service) teamStore(ops store.Ops) (Store, error) {
	ts, ok := ops.(Store)
	if !ok {
		return nil, errors.New("this database engine does not implement invites (core/teams.Store)")
	}
	return ts, nil
}

func (s *Service) manageInstance(ctx context.Context, p *auth.Principal) error {
	return s.authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
}

// ---- members ----

// Member is one person with a role on a workspace or project.
type Member struct {
	UserID       string              `json:"userId"`
	Email        string              `json:"email"`
	Name         string              `json:"name"`
	AvatarURL    string              `json:"avatarUrl,omitempty"`
	InstanceRole domain.InstanceRole `json:"instanceRole"`
	Role         string              `json:"role"`
	Scope        domain.MemberScope  `json:"scope"`
	ScopeID      string              `json:"scopeId"`
	Since        time.Time           `json:"since"`
	Disabled     bool                `json:"disabled,omitempty"`
	LastSeenAt   *time.Time          `json:"lastSeenAt,omitempty"`
}

// scopeResource checks act on a workspace or project and returns its workspace id.
func (s *Service) scopeResource(ctx context.Context, p *auth.Principal, act authz.Action, scope domain.MemberScope, id string) (*domain.Project, error) {
	switch scope {
	case domain.MemberOfWorkspace:
		_, err := s.authz.Workspace(ctx, p, act, id)
		return nil, err
	case domain.MemberOfProject:
		return s.authz.Project(ctx, p, act, id)
	}
	return nil, fmt.Errorf("%w: scope must be workspace or project", store.ErrInvalid)
}

// Members lists a workspace's or project's members: two queries (memberships, users).
func (s *Service) Members(ctx context.Context, p *auth.Principal, scope domain.MemberScope, id string) ([]Member, error) {
	if _, err := s.scopeResource(ctx, p, authz.Read, scope, id); err != nil {
		return nil, err
	}
	ms, err := s.st.ListMemberships(ctx, store.MembershipFilter{Scope: scope, ScopeID: id})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.UserID
	}
	users, err := s.st.GetUsers(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Member, 0, len(ms))
	for _, m := range ms {
		u := users[m.UserID]
		if u == nil {
			continue
		}
		out = append(out, Member{UserID: u.ID, Email: u.Email, Name: u.Name, AvatarURL: u.AvatarURL, InstanceRole: u.Role,
			Role: m.Role, Scope: m.Scope, ScopeID: m.ScopeID, Since: m.CreatedAt, Disabled: u.DisabledAt != nil, LastSeenAt: u.LastSeenAt})
	}
	slices.SortFunc(out, func(a, b Member) int {
		return strings.Compare(strings.ToLower(a.Name+a.Email), strings.ToLower(b.Name+b.Email))
	})
	return out, nil
}

// lastAdmin explains why a workspace's only admin cannot lose the role.
func lastAdmin(ms []*domain.Membership, userID string) error {
	admins := 0
	isAdmin := false
	for _, m := range ms {
		if m.Role == string(domain.WorkspaceAdmin) {
			admins++
			isAdmin = isAdmin || m.UserID == userID
		}
	}
	if isAdmin && admins == 1 {
		return problem(409, "last_admin", "A workspace needs an admin",
			"This person is the workspace's only admin. Make someone else an admin first (Team → Members → Change role), then try again.")
	}
	return nil
}

// SetRole adds a member or changes a member's role.
func (s *Service) SetRole(ctx context.Context, p *auth.Principal, scope domain.MemberScope, id, userID, role string) (*domain.Membership, error) {
	prj, err := s.scopeResource(ctx, p, authz.Manage, scope, id)
	if err != nil {
		return nil, err
	}
	m := &domain.Membership{Scope: scope, ScopeID: id, UserID: userID, Role: role}
	if !m.ValidRole() {
		valid := "admin, member, deployer or viewer"
		if scope == domain.MemberOfProject {
			valid = "owner, editor, deployer or viewer"
		}
		return nil, fmt.Errorf("%w: role %q is not a %s role; use %s", store.ErrInvalid, role, scope, valid)
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		u, err := tx.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		ms, err := tx.ListMemberships(ctx, store.MembershipFilter{Scope: scope, ScopeID: id})
		if err != nil {
			return err
		}
		var before *domain.Membership
		for _, x := range ms {
			if x.UserID == userID {
				before = x
			}
		}
		if before != nil && before.Role == role {
			m = before
			return nil
		}
		if scope == domain.MemberOfWorkspace && role != string(domain.WorkspaceAdmin) {
			if err := lastAdmin(ms, userID); err != nil {
				return err
			}
		}
		if err := tx.PutMembership(ctx, m); err != nil {
			return err
		}
		action := "member.added"
		if before != nil {
			action = "member.role_changed"
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
			WorkspaceID: wsOf(scope, id, prj), ProjectID: prjOf(prj), Before: roleOf(before), After: map[string]any{"scope": scope, "scopeId": id, "role": role}})
	})
	return m, err
}

func roleOf(m *domain.Membership) any {
	if m == nil {
		return nil
	}
	return map[string]any{"scope": m.Scope, "scopeId": m.ScopeID, "role": m.Role}
}

func wsOf(scope domain.MemberScope, id string, prj *domain.Project) string {
	if prj != nil {
		return prj.WorkspaceID
	}
	if scope == domain.MemberOfWorkspace {
		return id
	}
	return ""
}

func prjOf(prj *domain.Project) string {
	if prj != nil {
		return prj.ID
	}
	return ""
}

// RemoveMember removes a member. Leaving a workspace also removes the
// person's project roles in it. Anyone may remove themselves (leave), except
// a workspace's last admin.
func (s *Service) RemoveMember(ctx context.Context, p *auth.Principal, scope domain.MemberScope, id, userID string) error {
	act := authz.Manage
	if p != nil && p.User != nil && p.User.ID == userID && p.Token == nil {
		act = authz.Read // leaving
	}
	prj, err := s.scopeResource(ctx, p, act, scope, id)
	if err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		u, err := tx.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		ms, err := tx.ListMemberships(ctx, store.MembershipFilter{Scope: scope, ScopeID: id})
		if err != nil {
			return err
		}
		var before *domain.Membership
		for _, x := range ms {
			if x.UserID == userID {
				before = x
			}
		}
		if before == nil {
			return fmt.Errorf("%s is not a member: %w", u.Email, store.ErrNotFound)
		}
		if scope == domain.MemberOfWorkspace {
			if err := lastAdmin(ms, userID); err != nil {
				return err
			}
		}
		if err := tx.DeleteMembership(ctx, scope, id, userID); err != nil {
			return err
		}
		var projects []string
		if scope == domain.MemberOfWorkspace {
			own, err := tx.ListMemberships(ctx, store.MembershipFilter{UserID: userID})
			if err != nil {
				return err
			}
			var prjIDs []string
			for _, m := range own {
				if m.Scope == domain.MemberOfProject {
					prjIDs = append(prjIDs, m.ScopeID)
				}
			}
			if len(prjIDs) > 0 {
				list, err := tx.ListProjects(ctx, store.ProjectFilter{WorkspaceID: id}, store.Page{Limit: 1 << 20})
				if err != nil {
					return err
				}
				for _, pr := range list.Items {
					if slices.Contains(prjIDs, pr.ID) {
						if err := tx.DeleteMembership(ctx, domain.MemberOfProject, pr.ID, userID); err != nil {
							return err
						}
						projects = append(projects, pr.ID)
					}
				}
			}
		}
		action := "member.removed"
		if act == authz.Read {
			action = "member.left"
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
			WorkspaceID: wsOf(scope, id, prj), ProjectID: prjOf(prj), Before: roleOf(before), Meta: map[string]any{"projectRolesRemoved": projects}})
	})
}

// ---- instance users ----

// UserPatch changes an instance user. Nil fields are left alone.
type UserPatch struct {
	Role     *domain.InstanceRole
	Disabled *bool
}

// UpdateUser changes a user's instance role or disables them. Instance admins
// manage users; only the owner changes admins; nobody changes the owner or themselves.
func (s *Service) UpdateUser(ctx context.Context, p *auth.Principal, id string, patch UserPatch) (*domain.User, error) {
	if err := s.manageInstance(ctx, p); err != nil {
		return nil, err
	}
	var out *domain.User
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		u, err := tx.GetUser(ctx, id)
		if err != nil {
			return err
		}
		if err := s.mayChangeUser(p, u); err != nil {
			return err
		}
		before := map[string]any{"role": u.Role, "disabled": u.DisabledAt != nil}
		var actions []string
		if patch.Role != nil && *patch.Role != u.Role {
			switch {
			case *patch.Role == domain.InstanceOwner:
				return problem(422, "owner_transfer_unsupported", "Ownership cannot be given this way",
					"An instance has one owner. Make the person an admin instead; ownership transfer is not available yet.")
			case !patch.Role.Valid():
				return fmt.Errorf("%w: instance role must be admin or user", store.ErrInvalid)
			case *patch.Role == domain.InstanceAdmin && p.User.Role != domain.InstanceOwner:
				return problem(403, "owner_only", "Only the owner can make admins", "Ask the instance owner to make this person an admin.")
			}
			u.Role = *patch.Role
			actions = append(actions, "user.role_changed")
			if u.Role == domain.InstanceAdmin { // as an admin they come in through the main instance anew (core/auth/main.go)
				if err := auth.EndMainSessions(ctx, tx, u.ID); err != nil {
					return err
				}
			}
		}
		if patch.Disabled != nil && *patch.Disabled != (u.DisabledAt != nil) {
			if *patch.Disabled {
				t := s.now().UTC()
				u.DisabledAt = &t
				actions = append(actions, "user.disabled")
				if s.onGone != nil {
					if err := s.onGone(ctx, tx, u.ID); err != nil {
						return err
					}
				}
			} else {
				u.DisabledAt = nil
				actions = append(actions, "user.enabled")
			}
		}
		if len(actions) == 0 {
			out = u
			return nil
		}
		if err := tx.UpdateUser(ctx, u); err != nil {
			return err
		}
		if u.DisabledAt != nil {
			if _, err := tx.DeleteUserSessions(ctx, u.ID, ""); err != nil {
				return err
			}
			if _, err := s.auth.EndPasswordLinks(ctx, tx, u.ID); err != nil { // or they work again once it is enabled
				return err
			}
		}
		out = u
		for _, a := range actions {
			if err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: a, TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
				Before: before, After: map[string]any{"role": u.Role, "disabled": u.DisabledAt != nil}}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// PasswordTarget is somebody p may make a link for that sets a new password: whoever they may change.
func (s *Service) PasswordTarget(ctx context.Context, p *auth.Principal, id string) (*domain.User, error) {
	if err := s.manageInstance(ctx, p); err != nil {
		return nil, err
	}
	u, err := s.st.GetUser(ctx, id)
	if err != nil {
		return nil, err
	}
	switch {
	case u.ID == p.User.ID:
		return nil, problem(409, "self_change", "A link is for somebody who forgot their password", "Change your own with the one you have: Team → Linked accounts, or kild password. If you forgot it, ask the owner for a link. The owner sets theirs on the server: sudo kild password reset")
	case u.Role == domain.InstanceOwner:
		return nil, problem(403, "owner_protected", "Nobody makes a link for the owner", "Whoever had it would own this Kild. The owner sets a new password on the server itself: sudo kild password reset")
	}
	return u, s.mayChangeUser(p, u)
}

func (s *Service) mayChangeUser(p *auth.Principal, u *domain.User) error {
	switch {
	case u.ID == p.User.ID:
		return problem(409, "self_change", "You cannot change your own account here", "Ask another admin to change your role or disable your account.")
	case u.Role == domain.InstanceOwner:
		return problem(403, "owner_protected", "The owner cannot be changed", "The instance owner cannot be demoted, disabled or deleted.")
	case u.Role == domain.InstanceAdmin && p.User.Role != domain.InstanceOwner:
		return problem(403, "owner_only", "Only the owner can change admins", "Ask the instance owner to change this admin.")
	}
	return nil
}

// OwnedRecords is a kind of record a person owns (scope user, scope id their
// user id) that outlives their account unless deleted with it: personal git
// credentials, own AI keys. Delete false keeps them (D309).
type OwnedRecords struct {
	Kind   string
	Delete bool
}

// ownedRecordIDs lists the ids of user's records of kind, every page.
func ownedRecordIDs(ctx context.Context, ops store.Ops, kind, user string) ([]string, error) {
	var ids []string
	page := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kind, Scope: "user", ScopeIDs: []string{user}}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			ids = append(ids, r.ID)
		}
		if l.Next == "" {
			return ids, nil
		}
		page.After = l.Next
	}
}

// OwnedCounts counts a user's records of each kind (instance admins), for the
// delete confirmation.
func (s *Service) OwnedCounts(ctx context.Context, p *auth.Principal, id string, kinds ...string) (map[string]int, error) {
	if err := s.manageInstance(ctx, p); err != nil {
		return nil, err
	}
	if _, err := s.st.GetUser(ctx, id); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(kinds))
	for _, k := range kinds {
		ids, err := ownedRecordIDs(ctx, s.st, k, id)
		if err != nil {
			return nil, err
		}
		out[k] = len(ids)
	}
	return out, nil
}

// DeleteUser deletes a user, their sessions, tokens and memberships, and in
// the same transaction their owned records of each kind marked Delete. Their
// personal workspace stays for an admin to clean up. The audit entry counts
// what was deleted and kept, never values.
func (s *Service) DeleteUser(ctx context.Context, p *auth.Principal, id string, owned ...OwnedRecords) error {
	if err := s.manageInstance(ctx, p); err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		u, err := tx.GetUser(ctx, id)
		if err != nil {
			return err
		}
		if err := s.mayChangeUser(p, u); err != nil {
			return err
		}
		ws, err := tx.ListMemberships(ctx, store.MembershipFilter{UserID: id, Scope: domain.MemberOfWorkspace})
		if err != nil {
			return err
		}
		for _, m := range ws {
			if m.Scope != domain.MemberOfWorkspace || m.ScopeID == u.PersonalWorkspaceID {
				continue
			}
			all, err := tx.ListMemberships(ctx, store.MembershipFilter{Scope: domain.MemberOfWorkspace, ScopeID: m.ScopeID})
			if err != nil {
				return err
			}
			if err := lastAdmin(all, id); err != nil {
				return problem(409, "last_admin", "This person is a workspace's only admin",
					"They are the only admin of workspace "+m.ScopeID+". Make someone else its admin first, then delete the account.")
			}
		}
		deleted, kept := map[string]int{}, map[string]int{}
		for _, o := range owned {
			ids, err := ownedRecordIDs(ctx, tx, o.Kind, id)
			if err != nil {
				return err
			}
			if !o.Delete {
				kept[o.Kind] = len(ids)
				continue
			}
			for _, rid := range ids {
				if err := tx.DeleteRecord(ctx, o.Kind, rid); err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
			deleted[o.Kind] = len(ids)
		}
		if s.onGone != nil {
			if err := s.onGone(ctx, tx, id); err != nil {
				return err
			}
		}
		if err := tx.DeleteUser(ctx, id); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "user.deleted", TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
			Before: map[string]any{"email": u.Email, "name": u.Name, "role": u.Role},
			After:  map[string]any{"ownedDeleted": deleted, "ownedKept": kept}})
	})
}

// ---- component grants ----

// Subject is one grant target.
type Subject struct {
	Kind domain.GrantSubject `json:"kind" enum:"workspace,project,user"`
	ID   string              `json:"id" minLength:"1"`
}

// Grants lists an instance's grants (admins; others see whether they may use it).
func (s *Service) Grants(ctx context.Context, instanceID string) ([]*domain.ComponentGrant, error) {
	list, err := s.st.ListComponentGrants(ctx, instanceID)
	if list == nil {
		list = []*domain.ComponentGrant{}
	}
	return list, err
}

// SetGrants replaces an instance's grants. An empty list makes it usable by everyone.
func (s *Service) SetGrants(ctx context.Context, p *auth.Principal, instanceID string, subjects []Subject) ([]*domain.ComponentGrant, error) {
	if err := s.manageInstance(ctx, p); err != nil {
		return nil, err
	}
	var out []*domain.ComponentGrant
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		ci, err := tx.GetComponentInstance(ctx, instanceID)
		if err != nil {
			return err
		}
		old, err := tx.ListComponentGrants(ctx, instanceID)
		if err != nil {
			return err
		}
		want := map[Subject]bool{}
		for _, sub := range subjects {
			if err := s.checkSubject(ctx, tx, sub); err != nil {
				return err
			}
			want[sub] = true
		}
		for _, g := range old {
			if !want[Subject{g.SubjectKind, g.SubjectID}] {
				if err := tx.DeleteComponentGrant(ctx, g); err != nil {
					return err
				}
			}
		}
		for sub := range want {
			g := &domain.ComponentGrant{InstanceID: instanceID, SubjectKind: sub.Kind, SubjectID: sub.ID}
			if err := tx.PutComponentGrant(ctx, g); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
		}
		if out, err = tx.ListComponentGrants(ctx, instanceID); err != nil {
			return err
		}
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicComponent(instanceID), "component.grants", instanceID, out)); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "component.grants_changed", TargetKind: "component", TargetID: ci.ID, TargetName: ci.Name,
			Before: subjectsOf(old), After: subjectsOf(out)})
	})
	if out == nil {
		out = []*domain.ComponentGrant{}
	}
	return out, err
}

func subjectsOf(gs []*domain.ComponentGrant) []Subject {
	out := []Subject{}
	for _, g := range gs {
		out = append(out, Subject{g.SubjectKind, g.SubjectID})
	}
	return out
}

func (s *Service) checkSubject(ctx context.Context, ops store.Ops, sub Subject) error {
	var err error
	switch sub.Kind {
	case domain.GrantWorkspace:
		_, err = ops.GetWorkspace(ctx, sub.ID)
	case domain.GrantProject:
		_, err = ops.GetProject(ctx, sub.ID)
	case domain.GrantUser:
		_, err = ops.GetUser(ctx, sub.ID)
	default:
		return fmt.Errorf("%w: grant kind must be workspace, project or user", store.ErrInvalid)
	}
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %s %s does not exist", store.ErrInvalid, sub.Kind, sub.ID)
	}
	return err
}

// Allowed reports whether grants let a project (in workspace ws) or user use
// an instance. No grants: everyone may.
func Allowed(grants []*domain.ComponentGrant, ws, prj, user string) bool {
	if len(grants) == 0 {
		return true
	}
	for _, g := range grants {
		switch g.SubjectKind {
		case domain.GrantWorkspace:
			if g.SubjectID == ws {
				return true
			}
		case domain.GrantProject:
			if g.SubjectID == prj {
				return true
			}
		case domain.GrantUser:
			if user != "" && g.SubjectID == user {
				return true
			}
		}
	}
	return false
}

// AdmitBindings checks every component instance a deployment binds against
// its grants (one query). userID is who triggered it ("" for pushes).
func AdmitBindings(ctx context.Context, ops store.Ops, project *domain.Project, userID string, bindings map[string]string) error {
	ids := make([]string, 0, len(bindings))
	for _, id := range bindings {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	grants, err := ops.ListComponentGrants(ctx, ids...)
	if err != nil {
		return err
	}
	by := map[string][]*domain.ComponentGrant{}
	for _, g := range grants {
		by[g.InstanceID] = append(by[g.InstanceID], g)
	}
	kinds := make([]string, 0, len(bindings))
	for k := range bindings {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	for _, kind := range kinds {
		id := bindings[kind]
		if !Allowed(by[id], project.WorkspaceID, project.ID, userID) {
			return &GrantError{InstanceID: id, Kind: kind, ProjectID: project.ID, ProjectName: project.Name}
		}
	}
	return nil
}

// GrantError explains a component instance the project may not use.
type GrantError struct {
	InstanceID, Kind, ProjectID, ProjectName string
}

func (e *GrantError) Error() string {
	return fmt.Sprintf("Project %s may not use component instance %s (kind %q): an admin restricted it to other workspaces, projects or people. "+
		"Bind another instance in the service's Settings, or ask an admin to grant this project access in Settings → Components → %s → Access.",
		e.ProjectName, e.InstanceID, e.Kind, e.InstanceID)
}

func (e *GrantError) Problem() (int, string, string, string) {
	return 403, "component_not_granted", "Component not granted", e.Error()
}

// ---- rate limiting of invite link checks (defence in depth: links carry ~190 random bits) ----

func (s *Service) locked(key string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fails[key]
	if f == nil {
		return 0
	}
	window := setInspectWindow.Get(s.cfg, config.Instance)
	if el := s.now().Sub(f.first); el > window {
		delete(s.fails, key)
		return 0
	} else if f.n >= setInspectMax.Get(s.cfg, config.Instance) {
		return window - el
	}
	return 0
}

func (s *Service) fail(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.fails) > 100_000 {
		clear(s.fails) // bound memory under a spray; the window restarts for everyone
	}
	f := s.fails[key]
	if f == nil {
		f = &failure{first: s.now()}
		s.fails[key] = f
	}
	f.n++
}
