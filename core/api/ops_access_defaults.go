package api

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/access"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Default access policies (D313): set on the instance, a workspace or a
// project; the nearest one applies to services without their own. Live:
// access.default.updated on the scope's topic (instance, workspace.<id>,
// project.<id>), without the policy.

const instanceName = "This instance"

// accessAt is a scope a default is set at, as the caller reached it.
type accessAt struct {
	access.DefaultScope
	name, ws string
}

func (a accessAt) topic() string {
	switch a.Kind {
	case "workspace":
		return domain.TopicWorkspace(a.ID)
	case "project":
		return domain.TopicProject(a.ID)
	}
	return domain.TopicInstance
}

func (a accessAt) entry(action string) audit.Entry {
	e := audit.Entry{Action: action, TargetKind: a.Kind, TargetID: a.ID, TargetName: a.name, WorkspaceID: a.ws}
	if a.Kind == "project" {
		e.ProjectID = a.ID
	}
	return e
}

func (s *Server) accessAt(ctx context.Context, kind, id string, act authz.Action) (accessAt, error) {
	p, err := me(ctx)
	if err != nil {
		return accessAt{}, err
	}
	at := accessAt{DefaultScope: access.DefaultScope{Kind: kind, ID: id}}
	switch kind {
	case "workspace":
		ws, err := s.Authz.Workspace(ctx, p, act, id)
		if err != nil {
			return at, err
		}
		at.name, at.ws = ws.Name, ws.ID
	case "project":
		pr, err := s.Authz.Project(ctx, p, act, id)
		if err != nil {
			return at, err
		}
		at.name, at.ws = pr.Name, pr.WorkspaceID
	default:
		at.name = instanceName
		can, err := s.Authz.Can(ctx, p, act, authz.Resource{Kind: authz.KindInstance})
		if err != nil {
			return at, err
		}
		if !can {
			return at, problem(http.StatusForbidden, "admin_only", "Only instance admins can do this",
				"The instance's default access policy applies to every workspace. Ask an owner or admin to change it, or set one on a workspace or project you manage.")
		}
	}
	return at, nil
}

// defaultEffect says what a change of defaults does to the services that
// follow them: opens what was protected, or protects production too (previews
// alone starting to ask is not worth a question).
func defaultEffect(before, after access.Defaults) (opens, protects bool) {
	on := func(d access.Defaults, preview bool) bool {
		x, _ := d.For(preview)
		return x != nil && x.Policy.Protected
	}
	return on(before, false) && !on(after, false) || on(before, true) && !on(after, true), !on(before, false) && on(after, false)
}

// setAccessDefault sets (nil: removes) a scope's default, audited, and tells
// the routers and open pages.
func (s *Server) setAccessDefault(ctx context.Context, at accessAt, d *access.ProjectDflt, confirm bool) error {
	if d != nil {
		if errs := s.accessProblems(d.Policy, true); len(errs) > 0 {
			return fmt.Errorf("%w: %s. Fix the default policy and save it again", store.ErrInvalid, strings.ReplaceAll(strings.Join(errs, "; "), "config.access", "policy"))
		}
	}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		before, err := s.svcAcc.svc.SetDefault(ctx, tx, at.DefaultScope, d)
		if err != nil {
			return err
		}
		if d == nil {
			if before == nil {
				return nil
			}
			e := at.entry("access.default.remove")
			e.Before = before
			return audit.RecordWith(ctx, s.cfg, tx, e)
		}
		// Read in the transaction, so nobody changes it between the question and the answer.
		if at.Kind != "project" && !confirm {
			was, now := access.Defaults{Instance: before}, access.Defaults{Instance: d}
			if at.Kind == "workspace" {
				inst, err := s.svcAcc.svc.Default(ctx, tx, access.DefaultScope{Kind: "instance"})
				if err != nil {
					return err
				}
				was, now = access.Defaults{Workspace: before, Instance: inst}, access.Defaults{Workspace: d, Instance: inst}
			}
			what := ""
			switch opens, protects := defaultEffect(was, now); {
			case opens:
				what = "Services below that this protects become public, unless they have their own policy or a nearer default"
			case protects:
				what = "Every service below without its own policy or a nearer default then asks visitors to sign in"
			}
			if what != "" {
				return problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", what+". Repeat the request with ?confirm=true.")
			}
		}
		e := at.entry("access.default.set")
		e.Before, e.After = before, d
		return audit.RecordWith(ctx, s.cfg, tx, e)
	})
	if err != nil {
		return err
	}
	s.svcAcc.svc.Changed() // again now that it is committed: a route table built meanwhile read the old one
	s.bus.PublishEphemeral(store.NewEvent(ctx, at.topic(), "access.default.updated", at.ID, nil))
	return nil
}

func (s *Server) registerAccessDefaults() {
	tags := []string{"Access"}
	type dfltOut struct{ Body *access.ProjectDflt }
	type accessDefaultIn struct {
		ID string `path:"id"`
	}
	type accessDefaultPutIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Workspace default: required when the change makes protected services public, or starts protecting them outside previews."`
		Body    access.ProjectDflt
	}
	type accessDefaultDelIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Required: services below may become public."`
	}
	// The instance routes have no {id}: a path field in their input would be required and always missing (422).
	type instanceAccessDefaultIn struct{}
	type instanceAccessDefaultPutIn struct {
		Confirm bool `query:"confirm" doc:"Required when the change makes protected services public, or starts protecting them outside previews."`
		Body    access.ProjectDflt
	}
	type instanceAccessDefaultDelIn struct {
		Confirm bool `query:"confirm" doc:"Required: services below may become public."`
	}
	for _, sc := range []struct{ kind, path, get string }{
		{"instance", "/v1/instance/access-default", "Needs manage rights on the instance."},
		{"workspace", "/v1/workspaces/{id}/access-default", "Needs manage rights on the workspace."},
		{"project", "/v1/projects/{id}/access-default", "Needs read rights on the project."},
	} {
		get := func(ctx context.Context, id string) (*dfltOut, error) {
			act := authz.Manage
			if sc.kind == "project" {
				act = authz.Read
			}
			at, err := s.accessAt(ctx, sc.kind, id, act)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.svcAcc.svc.Default(ctx, s.st, at.DefaultScope)
			if err != nil {
				return nil, s.fail(err)
			}
			return &dfltOut{d}, nil
		}
		put := func(ctx context.Context, id string, d access.ProjectDflt, confirm bool) (*dfltOut, error) {
			at, err := s.accessAt(ctx, sc.kind, id, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.setAccessDefault(ctx, at, &d, confirm); err != nil {
				return nil, s.fail(err)
			}
			return &dfltOut{&d}, nil
		}
		del := func(ctx context.Context, id string, confirm bool) (*dfltOut, error) {
			at, err := s.accessAt(ctx, sc.kind, id, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if !confirm {
				return nil, s.fail(problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Without this default, services that set no policy follow the next scope up, or become public. Repeat the request with ?confirm=true."))
			}
			if err := s.setAccessDefault(ctx, at, nil, true); err != nil {
				return nil, s.fail(err)
			}
			return &dfltOut{nil}, nil
		}
		getOp := huma.Operation{OperationID: "get-" + sc.kind + "-access-default", Method: http.MethodGet, Path: sc.path, Tags: tags,
			Summary: "The " + sc.kind + "'s default access policy",
			Description: "Set at exactly this scope; null: none. A service without config.access follows the nearest default: its project's, else its workspace's, else the instance's. " +
				"One with previewsOnly counts only in PR preview environments; elsewhere the next scope decides. " + sc.get}
		confirmDoc := "Needs confirm=true when it makes protected services public, or starts protecting them outside previews. "
		if sc.kind == "project" {
			confirmDoc = ""
		}
		putOp := huma.Operation{OperationID: "set-" + sc.kind + "-access-default", Method: http.MethodPut, Path: sc.path, Tags: tags,
			Summary: "Set the " + sc.kind + "'s default access policy",
			Description: "E.g. every PR preview needs a Kild login. protected false makes services here public, whatever a farther scope says. Checked like config.access. " +
				confirmDoc + "Needs manage rights on the " + sc.kind + "; audited."}
		delOp := huma.Operation{OperationID: "delete-" + sc.kind + "-access-default", Method: http.MethodDelete, Path: sc.path, Tags: tags,
			Summary:     "Remove the " + sc.kind + "'s default access policy",
			Description: "Services without their own policy follow the next scope up, or become public. Needs confirm=true and manage rights on the " + sc.kind + "; audited."}
		if sc.kind == "instance" {
			huma.Register(s.api, getOp, func(ctx context.Context, _ *instanceAccessDefaultIn) (*dfltOut, error) { return get(ctx, "") })
			huma.Register(s.api, putOp, func(ctx context.Context, in *instanceAccessDefaultPutIn) (*dfltOut, error) {
				return put(ctx, "", in.Body, in.Confirm)
			})
			huma.Register(s.api, delOp, func(ctx context.Context, in *instanceAccessDefaultDelIn) (*dfltOut, error) {
				return del(ctx, "", in.Confirm)
			})
			continue
		}
		huma.Register(s.api, getOp, func(ctx context.Context, in *accessDefaultIn) (*dfltOut, error) { return get(ctx, in.ID) })
		huma.Register(s.api, putOp, func(ctx context.Context, in *accessDefaultPutIn) (*dfltOut, error) {
			return put(ctx, in.ID, in.Body, in.Confirm)
		})
		huma.Register(s.api, delOp, func(ctx context.Context, in *accessDefaultDelIn) (*dfltOut, error) {
			return del(ctx, in.ID, in.Confirm)
		})
	}

	type accessDefaultsIn struct {
		After       string `query:"after" doc:"Cursor for the next page of projects."`
		Limit       int    `query:"limit" minimum:"0" maximum:"100000" doc:"Projects per page (0 = server default)."`
		WorkspaceID string `query:"workspaceId" doc:"Only this workspace, its projects and the instance above it."`
		ProjectID   string `query:"projectId" doc:"Only this project and the scopes above it."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-access-defaults", Method: http.MethodGet, Path: "/v1/access-defaults", Tags: tags,
		Summary: "Every default access policy you can see",
		Description: "The instance, then workspaces, then a page of projects, each with whether it sets a default (the policy itself only where you may manage it), " +
			"and what the policy editor needs. The instance and workspaces are on the first page only. A token bound to a project or environment sees its own project alone."},
		func(ctx context.Context, in *accessDefaultsIn) (*struct{ Body AccessDefaults }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.accessDefaults(ctx, p, in.WorkspaceID, in.ProjectID, store.Page{After: in.After, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AccessDefaults }{*v}, nil
		})
}

// AccessDefaults is Settings › Service access.
type AccessDefaults struct {
	Scopes  []AccessDefaultScope `json:"scopes" nullable:"false"`
	Next    string               `json:"next,omitempty" doc:"More projects: pass it as after."`
	Ready   AccessReady          `json:"ready" doc:"What each way in needs, and whether this instance has it."`
	Suggest []string             `json:"suggest" nullable:"false" doc:"Bypass paths worth considering (health checks, webhooks)."`
}

// AccessDefaultScope is one scope that can set a default.
type AccessDefaultScope struct {
	Kind         string              `json:"kind" enum:"instance,workspace,project"`
	ID           string              `json:"id" doc:"Empty for the instance."`
	Name         string              `json:"name"`
	WorkspaceID  string              `json:"workspaceId,omitempty" doc:"A project's workspace."`
	Set          bool                `json:"set" doc:"It sets a default (false: it follows the scope above)."`
	PreviewsOnly bool                `json:"previewsOnly" doc:"Its default counts in PR previews only."`
	Default      *access.ProjectDflt `json:"default,omitempty" doc:"The default, if set and you may manage this scope."`
	CanManage    bool                `json:"canManage"`
}

func (s *Server) accessDefaults(ctx context.Context, p *auth.Principal, wsID, pid string, page store.Page) (*AccessDefaults, error) {
	out := &AccessDefaults{Scopes: []AccessDefaultScope{}, Suggest: accessSuggest}
	var workspaces []*domain.Workspace
	var projects []*domain.Project
	bound := p.Token != nil && (p.Token.ProjectID != "" || p.Token.EnvironmentID != "")
	var err error
	switch {
	case bound: // it sees its project's row and nothing above it
		var pr *domain.Project
		if p.Token.EnvironmentID != "" {
			_, pr, err = s.Authz.Env(ctx, p, authz.Read, p.Token.EnvironmentID)
		} else {
			pr, err = s.Authz.Project(ctx, p, authz.Read, p.Token.ProjectID)
		}
		if err != nil {
			return nil, err
		}
		if (pid == "" || pid == pr.ID) && (wsID == "" || wsID == pr.WorkspaceID) {
			projects = []*domain.Project{pr}
		}
	case pid != "":
		pr, err := s.Authz.Project(ctx, p, authz.Read, pid)
		if err != nil {
			return nil, err
		}
		projects, wsID = []*domain.Project{pr}, pr.WorkspaceID
	default:
		f := store.ProjectFilter{WorkspaceID: wsID, UserID: p.User.ID}
		if p.IsAdmin() {
			f.UserID = ""
		}
		list, err := s.st.ListProjects(ctx, f, page)
		if err != nil {
			return nil, err
		}
		projects, out.Next = list.Items, list.Next
	}
	first := !bound && page.After == ""
	if first {
		if workspaces, err = s.accessWorkspaces(ctx, p, wsID); err != nil {
			return nil, err
		}
	}

	// Roles once for every row, instead of a Can (a query) per row.
	wsRole, prRole := map[string]domain.WorkspaceRole{}, map[string]domain.ProjectRole{}
	if !p.IsAdmin() {
		ms, err := s.st.ListMemberships(ctx, store.MembershipFilter{UserID: p.User.ID})
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if m.Scope == domain.MemberOfWorkspace {
				wsRole[m.ScopeID] = domain.WorkspaceRole(m.Role)
			} else {
				prRole[m.ScopeID] = domain.ProjectRole(m.Role)
			}
		}
	}
	wsIDs, pids := make([]string, len(workspaces)), make([]string, len(projects))
	for i, w := range workspaces {
		wsIDs[i] = w.ID
	}
	for i, pr := range projects {
		pids[i] = pr.ID
	}
	inst, wsd, prd, err := s.svcAcc.svc.DefaultsOf(ctx, first, wsIDs, pids)
	if err != nil {
		return nil, err
	}
	add := func(row AccessDefaultScope, d *access.ProjectDflt, roles domain.Roles, res authz.Resource) {
		roles.Instance = p.User.Role
		if !bound && !authz.Decide(roles, p, authz.Read, res) { // a scoped token that may not read it
			return
		}
		row.Set, row.CanManage = d != nil, authz.Decide(roles, p, authz.Manage, res)
		if d != nil {
			row.PreviewsOnly = d.PreviewsOnly
			if row.CanManage {
				row.Default = d
			}
		}
		out.Scopes = append(out.Scopes, row)
	}
	if first {
		add(AccessDefaultScope{Kind: "instance", Name: instanceName}, inst, domain.Roles{}, authz.Resource{Kind: authz.KindInstance})
	}
	for _, w := range workspaces {
		// Listed through one of its projects: its name is known to them, nothing more.
		role := cmp.Or(wsRole[w.ID], domain.WorkspaceViewer)
		add(AccessDefaultScope{Kind: "workspace", ID: w.ID, Name: w.Name}, wsd[w.ID], domain.Roles{Workspace: role}, authz.Resource{Kind: authz.KindWorkspace, ID: w.ID, WorkspaceID: w.ID})
	}
	for _, pr := range projects {
		add(AccessDefaultScope{Kind: "project", ID: pr.ID, Name: pr.Name, WorkspaceID: pr.WorkspaceID}, prd[pr.ID],
			domain.Roles{Workspace: wsRole[pr.WorkspaceID], Project: prRole[pr.ID]}, authz.ProjectResource(pr))
	}
	out.Ready = s.accessReady(ctx)
	return out, nil
}

// accessWorkspaces lists the workspaces the caller sees (id: only that one).
func (s *Server) accessWorkspaces(ctx context.Context, p *auth.Principal, id string) ([]*domain.Workspace, error) {
	f := store.WorkspaceFilter{UserID: p.User.ID}
	if p.IsAdmin() {
		f.UserID = ""
	}
	var out []*domain.Workspace
	for pg := (store.Page{Limit: 500}); ; {
		list, err := s.st.ListWorkspaces(ctx, f, pg)
		if err != nil {
			return nil, err
		}
		for _, w := range list.Items {
			if id == "" || id == w.ID {
				out = append(out, w)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		pg.After = list.Next
	}
}
