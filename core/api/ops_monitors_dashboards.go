package api

// Dashboards (OXU-643, obs agent): generated ones per project and per service,
// plus custom ones people save, private or shared with the project. The model
// follows Grafana's dashboard JSON (panels on a grid, one query each). Panels
// read through GET /v1/projects/{id}/telemetry/{metrics,logs,logs/count} and
// /traces. Live: dashboard.created/updated/deleted on project.<id> (shared ones).

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
)

// builtinDashboards are the project overview and one per service (not volumes) across its environments, by name.
func (s *Server) builtinDashboards(ctx context.Context, projectID string) ([]*monitors.Dashboard, error) {
	out := []*monitors.Dashboard{monitors.BuiltinProject(projectID)}
	envs, err := s.st.ListEnvironments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var svc []*monitors.Dashboard
	for _, e := range envs {
		doc, _, err := s.envState(ctx, e.ID)
		if err != nil {
			continue // an environment being created or deleted: its services show up on the next read
		}
		for id, r := range doc.Resources {
			if r.Kind == domain.KindVolume || seen[id] {
				continue
			}
			seen[id] = true
			name := r.Name
			if len(envs) > 1 {
				name += " · " + e.Name
			}
			svc = append(svc, monitors.BuiltinService(projectID, id, name, workflowsOn(r)))
		}
	}
	slices.SortFunc(svc, func(a, b *monitors.Dashboard) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return append(out, svc...), nil
}

// dashboardIn returns a dashboard the caller may see (built-in or custom) in the project.
func (s *Server) dashboardIn(ctx context.Context, p *auth.Principal, projectID, id string) (*monitors.Dashboard, error) {
	notFound := problem(404, "not_found", "Not found", "dashboard "+id+" is not in this project, or it is someone's private dashboard")
	switch {
	case id == monitors.BuiltinProjectID:
		return monitors.BuiltinProject(projectID), nil
	case strings.HasPrefix(id, monitors.BuiltinServicePrefix):
		sid := strings.TrimPrefix(id, monitors.BuiltinServicePrefix)
		envID, err := s.index.env(ctx, sid)
		if err != nil {
			return nil, notFound
		}
		e, _, err := s.Authz.Env(ctx, p, authz.Read, envID)
		if err != nil || e.ProjectID != projectID {
			return nil, notFound
		}
		doc, _, err := s.envState(ctx, envID)
		if err != nil || doc.Resources[sid] == nil {
			return nil, notFound
		}
		return monitors.BuiltinService(projectID, sid, doc.Resources[sid].Name, workflowsOn(doc.Resources[sid])), nil
	}
	d, err := s.obs2.monitors.Dashboard(ctx, id)
	if err != nil || d.ProjectID != projectID || (!d.Shared && d.OwnerID != p.UserID()) {
		return nil, notFound
	}
	return d, nil
}

// canWriteDashboard: a private dashboard is its owner's; a shared one needs edit on the project.
func (s *Server) canWriteDashboard(ctx context.Context, p *auth.Principal, d *monitors.Dashboard) error {
	if d.Builtin {
		return problem(409, "builtin", "Built-in dashboard", monitors.ErrBuiltin.Error()+" (POST …/dashboards/"+d.ID+"/duplicate).")
	}
	if d.Shared || d.OwnerID != p.UserID() {
		_, err := s.Authz.Project(ctx, p, authz.Edit, d.ProjectID)
		return err
	}
	return nil
}

func (s *Server) registerDashboards() {
	tags := []string{"Dashboards"}
	type projIn struct {
		ID string `path:"id" doc:"Project id."`
	}
	type oneIn struct {
		ID          string `path:"id" doc:"Project id."`
		DashboardID string `path:"dashboardId" doc:"A custom dashboard id, builtin-project, or builtin-service-<resource id>."`
	}
	type dashOut struct{ Body *monitors.Dashboard }
	type listOut struct {
		Body struct {
			Items []*monitors.Dashboard `json:"items" doc:"Built-in first (project overview, then one per service), then custom ones by name. Panels are left out: GET one for them."`
		}
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-dashboards", Method: http.MethodGet, Path: "/v1/projects/{id}/dashboards", Tags: tags,
		Summary: "List dashboards", Description: "The generated dashboards, the project's shared ones and your private ones."},
		func(ctx context.Context, in *projIn) (*listOut, error) {
			p, _, err := s.projectScope(ctx, authz.Read, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			built, err := s.builtinDashboards(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			custom, err := s.obs2.monitors.Dashboards(ctx, in.ID, p.UserID())
			if err != nil {
				return nil, s.fail(err)
			}
			slices.SortFunc(custom, func(a, b *monitors.Dashboard) int {
				return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
			})
			out := &listOut{}
			for _, d := range append(built, custom...) {
				c := *d
				c.Panels = []monitors.Panel{}
				out.Body.Items = append(out.Body.Items, &c)
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-dashboard", Method: http.MethodGet, Path: "/v1/projects/{id}/dashboards/{dashboardId}", Tags: tags,
		Summary: "Get a dashboard"},
		func(ctx context.Context, in *oneIn) (*dashOut, error) {
			p, _, err := s.projectScope(ctx, authz.Read, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.dashboardIn(ctx, p, in.ID, in.DashboardID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &dashOut{Body: d}, nil
		})

	type createIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body monitors.Dashboard
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-dashboard", Method: http.MethodPost, Path: "/v1/projects/{id}/dashboards", Tags: tags, DefaultStatus: 201,
		Summary: "Create a dashboard", Description: "Private to you unless shared is true (sharing needs edit permission on the project)."},
		func(ctx context.Context, in *createIn) (*dashOut, error) {
			act := authz.Read
			if in.Body.Shared {
				act = authz.Edit
			}
			if _, _, err := s.projectScope(ctx, act, in.ID, ""); err != nil {
				return nil, s.fail(err)
			}
			d := in.Body
			d.ID, d.ProjectID = "", in.ID
			if err := s.obs2.monitors.SaveDashboard(ctx, &d); err != nil {
				return nil, s.fail(err)
			}
			return &dashOut{Body: &d}, nil
		})

	type updateIn struct {
		ID          string `path:"id" doc:"Project id."`
		DashboardID string `path:"dashboardId"`
		Body        monitors.Dashboard
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-dashboard", Method: http.MethodPut, Path: "/v1/projects/{id}/dashboards/{dashboardId}", Tags: tags,
		Summary: "Update a dashboard", Description: "Replaces name, panels, range and sharing. Shared dashboards need edit permission; private ones are their owner's."},
		func(ctx context.Context, in *updateIn) (*dashOut, error) {
			p, _, err := s.projectScope(ctx, authz.Read, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			old, err := s.dashboardIn(ctx, p, in.ID, in.DashboardID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.canWriteDashboard(ctx, p, old); err != nil {
				return nil, s.fail(err)
			}
			d := in.Body
			if d.Shared && !old.Shared { // sharing a private dashboard publishes it
				if _, err := s.Authz.Project(ctx, p, authz.Edit, in.ID); err != nil {
					return nil, s.fail(err)
				}
			}
			d.ID, d.ProjectID = old.ID, in.ID
			if err := s.obs2.monitors.SaveDashboard(ctx, &d); err != nil {
				return nil, s.fail(err)
			}
			if old.Shared && !d.Shared { // unshared: gone for everyone else
				s.obs2.monitors.Emit(ctx, in.ID, "dashboard.deleted", d.ID, map[string]string{"id": d.ID})
			}
			return &dashOut{Body: &d}, nil
		})

	type deleteIn struct {
		ID          string `path:"id" doc:"Project id."`
		DashboardID string `path:"dashboardId"`
		Confirm     string `query:"confirm" doc:"The dashboard's name."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-dashboard", Method: http.MethodDelete, Path: "/v1/projects/{id}/dashboards/{dashboardId}", Tags: tags, DefaultStatus: 204,
		Summary: "Delete a dashboard", Description: "Pass ?confirm=<dashboard name>. Built-in dashboards cannot be deleted."},
		func(ctx context.Context, in *deleteIn) (*struct{}, error) {
			p, _, err := s.projectScope(ctx, authz.Read, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.dashboardIn(ctx, p, in.ID, in.DashboardID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.canWriteDashboard(ctx, p, d); err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != d.Name {
				return nil, confirmRequired("Deleting dashboard “"+d.Name+"”", "?confirm="+d.Name+" (the dashboard name)")
			}
			if err := s.obs2.monitors.DeleteDashboard(ctx, d); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "dashboard.deleted", "dashboard", d.ID, d.Name, in.ID, nil)
			return nil, nil
		})

	type dupIn struct {
		ID          string `path:"id" doc:"Project id."`
		DashboardID string `path:"dashboardId"`
		Body        struct {
			Name   string `json:"name,omitempty" maxLength:"120" doc:"Default: \"<name> copy\"."`
			Shared bool   `json:"shared,omitempty" doc:"Share the copy with the project (needs edit permission)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "duplicate-dashboard", Method: http.MethodPost, Path: "/v1/projects/{id}/dashboards/{dashboardId}/duplicate", Tags: tags, DefaultStatus: 201,
		Summary: "Duplicate a dashboard", Description: "An editable copy, private to you unless shared. This is how a built-in dashboard is customized."},
		func(ctx context.Context, in *dupIn) (*dashOut, error) {
			act := authz.Read
			if in.Body.Shared {
				act = authz.Edit
			}
			p, _, err := s.projectScope(ctx, act, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			src, err := s.dashboardIn(ctx, p, in.ID, in.DashboardID)
			if err != nil {
				return nil, s.fail(err)
			}
			d := *src
			d.ID, d.ProjectID, d.Builtin, d.Shared = "", in.ID, false, in.Body.Shared
			d.Panels = slices.Clone(src.Panels)
			d.Name = in.Body.Name
			if d.Name == "" {
				d.Name = src.Name + " copy"
			}
			if err := s.obs2.monitors.SaveDashboard(ctx, &d); err != nil {
				return nil, s.fail(err)
			}
			return &dashOut{Body: &d}, nil
		})

	s.registerDashboardPanel(tags) // ops_dashboard_panel.go
}
