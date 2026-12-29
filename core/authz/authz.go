// Package authz is the single place where Kild decides a permission:
// can(subject, action, resource). Decide is a pure function over the roles
// that store.Roles returns in one query; Authorizer loads those roles and the
// resource's ancestry and is called by the data-access layer (core/api's
// loaders), never by handlers making their own decisions.
//
// Roles (docs/11-platform-core.md "Permissions"):
//
//	instance:    owner, admin (everything), user
//	workspace:   admin, member, deployer, viewer
//	project:     owner, editor, deployer, viewer — overrides the workspace role
//	environment: a protected flag with the roles and users who may change it
package authz

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Action is what the subject wants to do.
type Action string

const (
	Read   Action = "read"   // see it and its live data
	Create Action = "create" // add a child: a project in a workspace, an environment in a project
	Edit   Action = "edit"   // change it: stage and apply changes, rename, move nodes
	Deploy Action = "deploy" // deploy, redeploy, restart, roll back
	Manage Action = "manage" // members, protection, settings at this scope, delete
	// Stage: put changes in your own draft, never apply them. Roles that may
	// Edit may Stage; a token scoped to "stage" may only Stage, so it can
	// propose a changeset for review but never apply one (the assistant, D106).
	Stage Action = "stage"
	// Update: install a newer Kild on the instance. Who may Manage may Update; a token scoped to
	// "instance:update" may only do this, for the Instances page of another Kild (D377).
	Update Action = "update"
)

// Kind is the type of resource.
type Kind string

const (
	KindInstance    Kind = "instance"
	KindWorkspace   Kind = "workspace"
	KindProject     Kind = "project"
	KindEnvironment Kind = "environment"
	KindComponent   Kind = "component"
	KindUser        Kind = "user"
)

// Resource names what is acted on, with the ancestry Decide needs.
type Resource struct {
	Kind        Kind
	ID          string
	WorkspaceID string              // projects and environments
	ProjectID   string              // environments
	Env         *domain.Environment // environments: protection
}

// ErrForbidden: the subject may see the resource but not do this.
var ErrForbidden = errors.New("forbidden")

// Decide is can(): pure, so the whole matrix is unit-tested.
func Decide(roles domain.Roles, p *auth.Principal, a Action, r Resource) bool {
	if p == nil || p.User == nil || p.User.DisabledAt != nil {
		return false
	}
	if !tokenAllows(p.Token, a, r) {
		return false
	}
	if a == Stage { // the roles that edit stage
		a = Edit
	}
	if a == Update { // the roles that manage update
		a = Manage
	}
	if roles.Instance == domain.InstanceOwner || roles.Instance == domain.InstanceAdmin {
		return true
	}
	switch r.Kind {
	case KindInstance:
		return a == Read
	case KindComponent:
		return false // component instances are managed by instance admins
	case KindUser:
		return r.ID == p.User.ID
	case KindWorkspace:
		return workspaceAllows(roles.Workspace, a)
	case KindProject:
		return projectAllows(effective(roles), a)
	case KindEnvironment:
		role := effective(roles)
		if !projectAllows(role, a) {
			return false
		}
		if a == Read || r.Env == nil || !r.Env.Protected || role == domain.ProjectOwner {
			return true
		}
		pr := r.Env.Protection
		return pr != nil && (slices.Contains(pr.Users, p.User.ID) ||
			slices.Contains(pr.Roles, string(role)) || (roles.Workspace != "" && slices.Contains(pr.Roles, string(roles.Workspace))))
	}
	return false
}

// Admin reports whether p is an instance owner or admin, through a credential that may do a to the instance:
// a token for one project, or with only some scopes, is no admin's.
func Admin(p *auth.Principal, a Action) bool {
	return p != nil && p.User != nil && p.IsAdmin() && Decide(domain.Roles{Instance: p.User.Role}, p, a, Resource{Kind: KindInstance})
}

// CredentialMay reports whether p's credential, whoever's it is, may do a to things of kind k: for
// operations that find what a person may see by their roles alone.
func CredentialMay(p *auth.Principal, a Action, k Kind) bool {
	return p != nil && tokenAllows(p.Token, a, Resource{Kind: k})
}

// effective is the project role: the project override, else the workspace role mapped.
func effective(r domain.Roles) domain.ProjectRole {
	if r.Project != "" {
		return r.Project
	}
	switch r.Workspace {
	case domain.WorkspaceAdmin:
		return domain.ProjectOwner
	case domain.WorkspaceMember:
		return domain.ProjectEditor
	case domain.WorkspaceDeployer:
		return domain.ProjectDeployer
	case domain.WorkspaceViewer:
		return domain.ProjectViewer
	}
	return ""
}

func workspaceAllows(role domain.WorkspaceRole, a Action) bool {
	switch role {
	case domain.WorkspaceAdmin:
		return true
	case domain.WorkspaceMember:
		return a != Manage
	case domain.WorkspaceDeployer:
		return a == Read || a == Deploy
	case domain.WorkspaceViewer:
		return a == Read
	}
	return false
}

func projectAllows(role domain.ProjectRole, a Action) bool {
	switch role {
	case domain.ProjectOwner:
		return true
	case domain.ProjectEditor:
		return a != Manage
	case domain.ProjectDeployer:
		return a == Read || a == Deploy
	case domain.ProjectViewer:
		return a == Read
	}
	return false
}

// tokenAllows narrows what a token may do below its owner's roles. Project
// tokens reach only their environment; scopes, when set, list "read",
// "<action>" or "<kind>:<action>" entries ("*" allows everything).
func tokenAllows(t *domain.Token, a Action, r Resource) bool {
	if t == nil {
		return true
	}
	switch t.Type {
	case domain.TokenProject, domain.TokenDeploy, domain.TokenFederated:
		if a == Manage || a == Update || !tokenReaches(t, a, r) {
			return false
		}
		if t.Type == domain.TokenDeploy && a != Read && a != Deploy {
			return false
		}
	}
	if len(t.Scopes) == 0 {
		return true
	}
	for _, s := range t.Scopes {
		if s == "*" || s == string(a) || s == string(r.Kind)+":"+string(a) || s == string(r.Kind)+":*" {
			return true
		}
		if a == Update && (s == string(Manage) || s == string(r.Kind)+":"+string(Manage)) { // manage includes updating
			return true
		}
		if a == Stage && (s == string(Edit) || s == string(r.Kind)+":"+string(Edit)) { // edit includes staging
			return true
		}
	}
	return false
}

// CanApply reports whether p's credential may ever apply changes: false for
// a token scoped to staging only. Instant apply (D74) checks it, so a
// stage-only caller's none-impact changes stay in the draft too.
func CanApply(p *auth.Principal) bool {
	if p == nil || p.Token == nil || len(p.Token.Scopes) == 0 {
		return true
	}
	for _, s := range p.Token.Scopes {
		if s == "*" || s == string(Edit) || strings.HasSuffix(s, ":"+string(Edit)) || strings.HasSuffix(s, ":*") {
			return true
		}
	}
	return false
}

// tokenReaches: tokens bound to an environment reach only it; tokens bound
// to a project (no environment) reach every environment of the project and
// may read the project itself.
func tokenReaches(t *domain.Token, a Action, r Resource) bool {
	if t.EnvironmentID != "" {
		return r.Kind == KindEnvironment && r.ID == t.EnvironmentID
	}
	if t.ProjectID == "" {
		return false
	}
	return (r.Kind == KindEnvironment && r.ProjectID == t.ProjectID) || (r.Kind == KindProject && r.ID == t.ProjectID && a == Read)
}

// ---- Authorizer: loads roles and ancestry, then Decides ----

// Authorizer answers can() against the store.
type Authorizer struct {
	st store.Store
	// ResourceEnv finds the environment holding a resource (for logs topics). nil: logs topics are denied.
	ResourceEnv func(ctx context.Context, resourceID string) (envID string, err error)
}

func New(st store.Store) *Authorizer { return &Authorizer{st: st} }

// Can loads the subject's roles for r in one query (none for instance admins) and decides.
func (a *Authorizer) Can(ctx context.Context, p *auth.Principal, act Action, r Resource) (bool, error) {
	if p == nil || p.User == nil {
		return false, nil
	}
	roles := domain.Roles{Instance: p.User.Role}
	if !p.IsAdmin() && (r.WorkspaceID != "" || r.ProjectID != "") {
		var err error
		roles, err = a.st.Roles(ctx, p.User.ID, r.WorkspaceID, r.ProjectID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil // user deleted or disabled since sign-in
		}
		if err != nil {
			return false, err
		}
	}
	return Decide(roles, p, act, r), nil
}

// Check is Can as an error: store.ErrNotFound when the subject may not even
// read the resource (its existence is not revealed), ErrForbidden otherwise.
func (a *Authorizer) Check(ctx context.Context, p *auth.Principal, act Action, r Resource) error {
	ok, err := a.Can(ctx, p, act, r)
	if err != nil || ok {
		return err
	}
	if act != Read && r.Kind != KindInstance && r.Kind != KindComponent {
		if canRead, err := a.Can(ctx, p, Read, r); err == nil && !canRead {
			return fmt.Errorf("%s %s: %w", r.Kind, r.ID, store.ErrNotFound)
		}
	}
	if act == Read {
		return fmt.Errorf("%s %s: %w", r.Kind, r.ID, store.ErrNotFound)
	}
	return fmt.Errorf("%w: you may not %s this %s", ErrForbidden, act, r.Kind)
}

// Workspace loads a workspace and checks act on it.
func (a *Authorizer) Workspace(ctx context.Context, p *auth.Principal, act Action, id string) (*domain.Workspace, error) {
	w, err := a.st.GetWorkspace(ctx, id)
	if err != nil {
		return nil, err
	}
	return w, a.Check(ctx, p, act, Resource{Kind: KindWorkspace, ID: id, WorkspaceID: id})
}

// Project loads a project and checks act on it.
func (a *Authorizer) Project(ctx context.Context, p *auth.Principal, act Action, id string) (*domain.Project, error) {
	pr, err := a.st.GetProject(ctx, id)
	if err != nil {
		return nil, err
	}
	return pr, a.Check(ctx, p, act, ProjectResource(pr))
}

// Env loads an environment and its project and checks act on the environment.
func (a *Authorizer) Env(ctx context.Context, p *auth.Principal, act Action, id string) (*domain.Environment, *domain.Project, error) {
	e, err := a.st.GetEnvironment(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	pr, err := a.st.GetProject(ctx, e.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	return e, pr, a.Check(ctx, p, act, EnvResource(e, pr))
}

func ProjectResource(p *domain.Project) Resource {
	return Resource{Kind: KindProject, ID: p.ID, WorkspaceID: p.WorkspaceID, ProjectID: p.ID}
}

func EnvResource(e *domain.Environment, p *domain.Project) Resource {
	return Resource{Kind: KindEnvironment, ID: e.ID, WorkspaceID: p.WorkspaceID, ProjectID: p.ID, Env: e}
}

// ScopeResource maps a settings scope to the resource whose Manage right
// allows overriding settings there (user scope: only yourself).
func (a *Authorizer) Scope(ctx context.Context, ref config.Ref) (Resource, error) {
	switch ref.Scope {
	case config.ScopeInstance:
		return Resource{Kind: KindInstance}, nil
	case config.ScopeUser:
		return Resource{Kind: KindUser, ID: ref.ID}, nil
	case config.ScopeWorkspace:
		return Resource{Kind: KindWorkspace, ID: ref.ID, WorkspaceID: ref.ID}, nil
	case config.ScopeProject:
		p, err := a.st.GetProject(ctx, ref.ID)
		if err != nil {
			return Resource{}, err
		}
		return ProjectResource(p), nil
	case config.ScopeEnvironment:
		e, err := a.st.GetEnvironment(ctx, ref.ID)
		if err != nil {
			return Resource{}, err
		}
		p, err := a.st.GetProject(ctx, e.ProjectID)
		if err != nil {
			return Resource{}, err
		}
		return EnvResource(e, p), nil
	}
	return Resource{}, fmt.Errorf("%w: unknown scope %q", store.ErrInvalid, ref.Scope)
}

// Topic decides whether p may read a live topic (already mapped: "user" is "user.<id>").
func (a *Authorizer) Topic(ctx context.Context, p *auth.Principal, topic string) bool {
	parts := strings.Split(topic, ".")
	ok := func(act Action, r Resource, err error) bool {
		if err != nil {
			return false
		}
		allowed, err := a.Can(ctx, p, act, r)
		return err == nil && allowed
	}
	switch {
	case topic == domain.TopicAudit, topic == domain.TopicNodes: // the audit log (core/audit) and the machines (core/nodes): instance admins
		return ok(Manage, Resource{Kind: KindInstance}, nil)
	case topic == domain.TopicInstance:
		return ok(Read, Resource{Kind: KindInstance}, nil)
	case len(parts) == 2 && parts[0] == "user":
		return p != nil && p.User != nil && parts[1] == p.User.ID && tokenAllows(p.Token, Read, Resource{Kind: KindUser, ID: parts[1]})
	case len(parts) == 2 && parts[0] == "workspace":
		return ok(Read, Resource{Kind: KindWorkspace, ID: parts[1], WorkspaceID: parts[1]}, nil)
	case parts[0] == "project" && (len(parts) == 2 || len(parts) == 3 && (parts[2] == "automations" || parts[2] == "issues" || parts[2] == "workflows")):
		pr, err := a.st.GetProject(ctx, parts[1])
		return err == nil && ok(Read, ProjectResource(pr), nil)
	case parts[0] == "env" && (len(parts) == 2 || len(parts) == 3 && (parts[2] == "metrics" || parts[2] == "wires")):
		return a.envReadable(ctx, p, parts[1])
	case len(parts) == 2 && parts[0] == "component":
		return ok(Read, Resource{Kind: KindComponent, ID: parts[1]}, nil)
	case len(parts) == 3 && parts[0] == "resource" && parts[2] == "logs":
		if a.ResourceEnv == nil {
			return false
		}
		envID, err := a.ResourceEnv(ctx, parts[1])
		return err == nil && a.envReadable(ctx, p, envID)
	case len(parts) >= 2 && len(parts) <= 3 && parts[0] == "config":
		ref := config.Ref{Scope: config.Scope(parts[1])}
		if len(parts) == 3 {
			ref.ID = parts[2]
		}
		if (ref.Scope == config.ScopeInstance) != (ref.ID == "") {
			return false
		}
		r, err := a.Scope(ctx, ref)
		return ok(Read, r, err)
	}
	return false
}

// Event reports whether p may see one event of a topic it already reads.
// component.* events are also written to (and echoed on) the instance topic,
// which every user reads; only those who may read component.<id> see them.
func (a *Authorizer) Event(ctx context.Context, p *auth.Principal, ev *domain.Event) bool {
	if ev.Topic == domain.TopicInstance && strings.HasPrefix(ev.Kind, "component.") {
		return a.Topic(ctx, p, domain.TopicComponent(ev.SubjectID))
	}
	if ev.Topic == domain.TopicInstance && (strings.HasPrefix(ev.Kind, "secrets.") || strings.HasPrefix(ev.Kind, "instance_export.") || strings.HasPrefix(ev.Kind, "images.") || strings.HasPrefix(ev.Kind, "peer.")) { // master key audit, instance exports, node image prunes, other instances: admins only
		allowed, err := a.Can(ctx, p, Manage, Resource{Kind: KindInstance})
		return err == nil && allowed
	}
	return true
}

func (a *Authorizer) envReadable(ctx context.Context, p *auth.Principal, envID string) bool {
	e, err := a.st.GetEnvironment(ctx, envID)
	if err != nil {
		return false
	}
	pr, err := a.st.GetProject(ctx, e.ProjectID)
	if err != nil {
		return false
	}
	allowed, err := a.Can(ctx, p, Read, EnvResource(e, pr))
	return err == nil && allowed
}
