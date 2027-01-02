package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/reglogin"
	"github.com/lu2000luk/kild/core/store"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

func (s *Server) registerProjects() {
	// ---- workspaces ----

	huma.Register(s.api, huma.Operation{OperationID: "list-workspaces", Method: http.MethodGet, Path: "/v1/workspaces", Tags: []string{"Workspaces"},
		Summary: "Workspaces you belong to"},
		func(ctx context.Context, in *PageQuery) (*struct {
			Body store.List[*domain.Workspace]
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			f := store.WorkspaceFilter{UserID: p.User.ID}
			if p.IsAdmin() {
				f.UserID = ""
			}
			list, err := s.st.ListWorkspaces(ctx, f, in.page())
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body store.List[*domain.Workspace] }{list}, nil
		})

	type wsIn struct {
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"100"`
			Slug string `json:"slug,omitempty" pattern:"^[a-z0-9-]+$" maxLength:"63"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-workspace", Method: http.MethodPost, Path: "/v1/workspaces", Tags: []string{"Workspaces"},
		Summary: "Create a team workspace", Description: "You become its admin.", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *wsIn) (*struct{ Body *domain.Workspace }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if p.Token != nil && p.Token.Type == domain.TokenProject {
				return nil, s.fail(authz.ErrForbidden)
			}
			w := &domain.Workspace{Name: strings.TrimSpace(in.Body.Name), Slug: in.Body.Slug}
			if err := s.st.CreateWorkspace(ctx, w, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *domain.Workspace }{w}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-workspace", Method: http.MethodGet, Path: "/v1/workspaces/{id}", Tags: []string{"Workspaces"},
		Summary: "One workspace"},
		func(ctx context.Context, in *idPath) (*struct{ Body *domain.Workspace }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			w, err := s.Authz.Workspace(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *domain.Workspace }{w}, nil
		})

	// ---- projects ----

	type projectsIn struct {
		PageQuery
		WorkspaceID string `query:"workspaceId" doc:"Only this workspace."`
		Include     string `query:"include" doc:"environments (always included; accepted for compatibility)."`
	}
	type projectsOut struct {
		Body struct {
			Projects     []*domain.Project     `json:"projects"`
			Environments []*domain.Environment `json:"environments"`
			Next         string                `json:"next,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-projects", Method: http.MethodGet, Path: "/v1/projects", Tags: []string{"Projects"},
		Summary: "Projects you can see, with their environments", Description: "Two queries however many projects: one for the page, one for all their environments."},
		func(ctx context.Context, in *projectsIn) (*projectsOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &projectsOut{}
			out.Body.Projects, out.Body.Environments, out.Body.Next, err = s.visibleProjects(ctx, p, in.WorkspaceID, in.page())
			return out, s.fail(err)
		})

	type projectIn struct {
		Body struct {
			Name        string       `json:"name" minLength:"1" maxLength:"100"`
			Description string       `json:"description,omitempty" maxLength:"2000"`
			Icon        *domain.Icon `json:"icon,omitempty"`
			WorkspaceID string       `json:"workspaceId,omitempty" doc:"Default: your personal workspace."`
			Environment string       `json:"environment,omitempty" doc:"Name of the first environment. Default: production."`
		}
	}
	type projectCreated struct {
		Body struct {
			Project     *domain.Project     `json:"project"`
			Environment *domain.Environment `json:"environment"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-project", Method: http.MethodPost, Path: "/v1/projects", Tags: []string{"Projects"},
		Summary: "Create a project", Description: "Creates the project and its first environment in one transaction.", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *projectIn) (*projectCreated, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			wsID := in.Body.WorkspaceID
			if wsID == "" {
				wsID = p.User.PersonalWorkspaceID
			}
			if _, err := s.Authz.Workspace(ctx, p, authz.Create, wsID); err != nil {
				return nil, s.fail(err)
			}
			name := strings.TrimSpace(in.Body.Name)
			if err := s.uniqueProjectName(ctx, wsID, name, ""); err != nil {
				return nil, s.fail(err)
			}
			pr := &domain.Project{WorkspaceID: wsID, Name: name, Description: in.Body.Description, Icon: domain.Icon{Kind: domain.IconEmoji, Value: "✨"}}
			if in.Body.Icon != nil && in.Body.Icon.Value != "" {
				pr.Icon = *in.Body.Icon
			}
			envName := strings.TrimSpace(in.Body.Environment)
			if envName == "" {
				envName = "production"
			}
			env := &domain.Environment{Name: envName}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := tx.CreateProject(ctx, pr); err != nil {
					return err
				}
				env.ProjectID = pr.ID
				return tx.CreateEnvironment(ctx, env, nil)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			out := &projectCreated{}
			out.Body.Project, out.Body.Environment = pr, env
			return out, nil
		})

	type projectOut struct {
		ETag string `header:"ETag"`
		Body *domain.Project
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-project", Method: http.MethodGet, Path: "/v1/projects/{id}", Tags: []string{"Projects"},
		Summary: "One project"},
		func(ctx context.Context, in *idPath) (*projectOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &projectOut{ETag: etag(versionTag(pr.UpdatedAt)), Body: pr}, nil
		})

	type projectPatch struct {
		ID      string `path:"id"`
		IfMatch string `header:"If-Match" doc:"ETag from GET; 412 if the project changed since."`
		Body    struct {
			Name        *string      `json:"name,omitempty" minLength:"1" maxLength:"100"`
			Description *string      `json:"description,omitempty" maxLength:"2000"`
			Icon        *domain.Icon `json:"icon,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-project", Method: http.MethodPatch, Path: "/v1/projects/{id}", Tags: []string{"Projects"},
		Summary: "Rename or restyle a project"},
		func(ctx context.Context, in *projectPatch) (*projectOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := ifMatch(in.IfMatch, versionTag(pr.UpdatedAt)); err != nil {
				return nil, err
			}
			if in.Body.Name != nil {
				name := strings.TrimSpace(*in.Body.Name)
				if err := s.uniqueProjectName(ctx, pr.WorkspaceID, name, pr.ID); err != nil {
					return nil, s.fail(err)
				}
				pr.Name = name
			}
			if in.Body.Description != nil {
				pr.Description = *in.Body.Description
			}
			if in.Body.Icon != nil {
				pr.Icon = *in.Body.Icon
			}
			if err := s.st.UpdateProject(ctx, pr); err != nil {
				return nil, s.fail(err)
			}
			return &projectOut{ETag: etag(versionTag(pr.UpdatedAt)), Body: pr}, nil
		})

	type deleteByName struct {
		ID      string `path:"id"`
		Confirm string `query:"confirm" doc:"The exact name, to confirm deleting everything inside."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-project", Method: http.MethodDelete, Path: "/v1/projects/{id}", Tags: []string{"Projects"},
		Summary: "Delete a project", Description: "Deletes the project, its environments and their history, and its data key (crypto-shredding: its stored secrets, also in backups, can no longer be decrypted). Needs `?confirm=<project name>`.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *deleteByName) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != pr.Name {
				return nil, confirmRequired(fmt.Sprintf("Deleting project “%s” and all its environments", pr.Name)+s.andRuns(ctx, pr.ID, pr.ID), fmt.Sprintf("?confirm=%s (the project name)", pr.Name))
			}
			if err := s.st.DeleteProject(ctx, pr.ID); err != nil {
				return nil, s.fail(err)
			}
			if err := s.regs.Forget(ctx, reglogin.Place{Scope: "project", ID: pr.ID}); err != nil { // unreadable already: their key went with the project
				s.log.Warn("the registry logins of a deleted project stay behind", "project", pr.ID, "err", err)
			}
			// Nothing else would: the scheduled prune goes through the projects there are.
			ctx = context.WithoutCancel(ctx)
			s.wg.Go(func() {
				for _, x := range s.savedCaches(ctx, func(ctx context.Context, c cacheClient) error {
					_, err := c.c.Purge(ctx, connect.NewRequest(&buildcachev1.PurgeRequest{Scope: &buildcachev1.Scope{WorkspaceId: pr.WorkspaceID, ProjectId: pr.ID}}))
					return err
				}) {
					s.log.Warn("the build cache of a deleted project stays behind", "project", pr.ID, "err", x)
				}
			})
			return nil, nil
		})

	// ---- environments ----

	huma.Register(s.api, huma.Operation{OperationID: "list-environments", Method: http.MethodGet, Path: "/v1/projects/{id}/environments", Tags: []string{"Environments"},
		Summary: "A project's environments"},
		func(ctx context.Context, in *idPath) (*struct{ Body []*domain.Environment }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			envs, err := s.st.ListEnvironments(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if envs == nil {
				envs = []*domain.Environment{}
			}
			return &struct{ Body []*domain.Environment }{envs}, nil
		})

	type envIn struct {
		ID   string `path:"id"`
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"63"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-environment", Method: http.MethodPost, Path: "/v1/projects/{id}/environments", Tags: []string{"Environments"},
		Summary: "Add an empty environment", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *envIn) (*struct{ Body *domain.Environment }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Create, in.ID); err != nil {
				return nil, s.fail(err)
			}
			e := &domain.Environment{ProjectID: in.ID, Name: strings.TrimSpace(in.Body.Name)}
			if err := s.st.CreateEnvironment(ctx, e, nil); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *domain.Environment }{e}, nil
		})

	type envOut struct {
		ETag string `header:"ETag"`
		Body *domain.Environment
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-environment", Method: http.MethodGet, Path: "/v1/environments/{id}", Tags: []string{"Environments"},
		Summary: "One environment", Description: "The ETag is the head revision (\"r<number>\")."},
		func(ctx context.Context, in *idPath) (*envOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &envOut{ETag: etag(fmt.Sprintf("r%d", e.HeadRevision)), Body: e}, nil
		})

	type envPatch struct {
		ID   string `path:"id"`
		Body struct {
			Name       *string            `json:"name,omitempty" minLength:"1" maxLength:"63"`
			Protected  *bool              `json:"protected,omitempty"`
			Protection *domain.Protection `json:"protection,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-environment", Method: http.MethodPatch, Path: "/v1/environments/{id}", Tags: []string{"Environments"},
		Summary: "Rename or protect an environment", Description: "Renaming needs edit rights; protection needs manage rights."},
		func(ctx context.Context, in *envPatch) (*struct{ Body *domain.Environment }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			act := authz.Edit
			if in.Body.Protected != nil || in.Body.Protection != nil {
				act = authz.Manage
			}
			e, _, err := s.Authz.Env(ctx, p, act, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Name != nil {
				e.Name = strings.TrimSpace(*in.Body.Name)
			}
			if in.Body.Protected != nil {
				e.Protected = *in.Body.Protected
			}
			if in.Body.Protection != nil {
				e.Protection = in.Body.Protection
			}
			if err := s.st.UpdateEnvironment(ctx, e); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *domain.Environment }{e}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-environment", Method: http.MethodDelete, Path: "/v1/environments/{id}", Tags: []string{"Environments"},
		Summary: "Delete an environment", Description: "Needs `?confirm=<environment name>`.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *deleteByName) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, prj, err := s.Authz.Env(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != e.Name {
				return nil, confirmRequired(fmt.Sprintf("Deleting environment “%s” and its history", e.Name)+s.andRuns(ctx, e.ProjectID, e.ID), fmt.Sprintf("?confirm=%s (the environment name)", e.Name))
			}
			if err := s.st.Tx(ctx, func(tx store.Tx) error {
				if err := deploy.DropOwnCaches(ctx, tx, e.ID); err != nil {
					return err
				}
				return tx.DeleteEnvironment(ctx, e.ID)
			}); err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "environment.deleted", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: prj.WorkspaceID, ProjectID: e.ProjectID})
			return nil, nil
		})
}

// visibleProjects is one page of the projects p can see and all their
// environments: two queries however many projects (a project token: its one environment).
func (s *Server) visibleProjects(ctx context.Context, p *auth.Principal, wsID string, page store.Page) ([]*domain.Project, []*domain.Environment, string, error) {
	if t := p.Token; t != nil && t.EnvironmentID != "" { // a token sees only what it is bound to
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, t.EnvironmentID)
		if err != nil {
			return nil, nil, "", err
		}
		return []*domain.Project{pr}, []*domain.Environment{e}, "", nil
	} else if t != nil && t.ProjectID != "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, t.ProjectID)
		if err != nil {
			return nil, nil, "", err
		}
		envs, err := s.st.ListEnvironments(ctx, pr.ID)
		return []*domain.Project{pr}, append([]*domain.Environment{}, envs...), "", err
	}
	f := store.ProjectFilter{WorkspaceID: wsID, UserID: p.User.ID}
	if p.IsAdmin() {
		f.UserID = ""
	}
	list, err := s.st.ListProjects(ctx, f, page)
	if err != nil {
		return nil, nil, "", err
	}
	projects, envs := list.Items, []*domain.Environment{}
	if projects == nil {
		projects = []*domain.Project{}
	}
	if len(projects) > 0 {
		ids := make([]string, len(projects))
		for i, pr := range projects {
			ids[i] = pr.ID
		}
		es, err := s.st.ListEnvironments(ctx, ids...)
		if err != nil {
			return nil, nil, "", err
		}
		if es != nil {
			envs = es
		}
	}
	return projects, envs, list.Next, nil
}

func (s *Server) uniqueProjectName(ctx context.Context, wsID, name, selfID string) error {
	after := ""
	for {
		list, err := s.st.ListProjects(ctx, store.ProjectFilter{WorkspaceID: wsID}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, p := range list.Items {
			if p.ID != selfID && strings.EqualFold(p.Name, name) {
				return problem(http.StatusConflict, "name_taken", "That name is taken", fmt.Sprintf("A project named “%s” already exists in this workspace.", p.Name))
			}
		}
		if list.Next == "" {
			return nil
		}
		after = list.Next
	}
}
