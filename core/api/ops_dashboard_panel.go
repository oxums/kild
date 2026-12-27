package api

// add-dashboard-panel (D156): one call that puts a telemetry query on a
// dashboard, found by id or name or made for it. The assistant's tool for
// "add this to a dashboard": dashboards are not deploys, so it writes
// directly, with the caller's own permissions (canWriteDashboard).

import (
	"context"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/telemetry/ql"
)

// defaultPanelKind is how a query is shown when no kind is asked for, as the explorer would.
func defaultPanelKind(query string) string {
	kinds, _ := ql.Kinds(query, ql.Options{Admin: true})
	if len(kinds) == 0 {
		return "line"
	}
	switch kinds[0] { // the first graph's; the others take their own (monitors.NormalizeDashboard)
	case ql.KindHistogram:
		return "heatmap"
	case ql.KindRows:
		return "logs"
	case "traces", "spans":
		return "traces"
	}
	return "line"
}

func (s *Server) registerDashboardPanel(tags []string) {
	type in struct {
		ID   string `path:"id" doc:"Project id."`
		Body struct {
			Dashboard string   `json:"dashboard,omitempty" maxLength:"120" doc:"A custom dashboard's id, or its name (case ignored). When no dashboard you may see has it, a new one is made with this name (empty: \"Queries\")."`
			Shared    bool     `json:"shared,omitempty" doc:"Only when a new dashboard is made: share it with the project (needs edit permission). Otherwise it is private to you."`
			Title     string   `json:"title" minLength:"1" maxLength:"120" doc:"The panel's title."`
			Query     string   `json:"query" minLength:"1" doc:"A telemetry query in kQL (check it with validate-telemetry-query first). CPU and memory in one panel: metric cpu ; metric memory."`
			Kind      string   `json:"kind,omitempty" enum:"line,area,bar,stacked,step,indexed,pie,table,stat,logs,traces,heatmap,histogram" doc:"How it is shown. Default: heatmap for a histogram rollup, logs for rows, traces for traces and spans, else line."`
			Views     []string `json:"views,omitempty" nullable:"false" maxItems:"64" enum:"line,area,bar,stacked,step,indexed,pie,table,stat,logs,traces,heatmap,histogram," doc:"For a query with several graphs: how each is shown, in their order. An empty or missing one takes kind, or what fits its result."`
			Unit      string   `json:"unit,omitempty" enum:"none,percent,bytes,bps,ms,s,cores,count" doc:"How values are formatted."`
			Color     string   `json:"color,omitempty" doc:"A palette name (blue, green, orange, purple, red, teal, yellow, pink); empty for automatic."`
			W         int      `json:"w,omitempty" minimum:"0" maximum:"12" doc:"Width in grid columns (of 12). Default 12 for heatmaps, logs and traces, else 6."`
			H         int      `json:"h,omitempty" minimum:"0" maximum:"12" doc:"Height in grid rows. Default 4 for heatmaps, logs and traces, else 3, and 2 more for each further graph of the query."`
		}
	}
	type out struct {
		Body struct {
			DashboardID   string         `json:"dashboardId"`
			DashboardName string         `json:"dashboardName"`
			Shared        bool           `json:"shared"`
			Created       bool           `json:"created" doc:"The dashboard was made for this panel."`
			Panel         monitors.Panel `json:"panel"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "add-dashboard-panel", Method: http.MethodPost, Path: "/v1/projects/{id}/dashboards/panels", Tags: tags, DefaultStatus: 201,
		Summary: "Add a query panel to a dashboard",
		Description: "Puts a telemetry query on a custom dashboard, under its last row, picking the dashboard by id or name or making a new one. " +
			"Changing a shared dashboard needs edit permission on the project; a private one is its owner's. Built-in dashboards cannot be changed (duplicate one first)."},
		func(ctx context.Context, in *in) (*out, error) {
			p, _, err := s.projectScope(ctx, authz.Read, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			pn := monitors.Panel{Title: strings.TrimSpace(b.Title), Kind: b.Kind, Signal: "query", Query: strings.TrimSpace(b.Query), Views: b.Views, Unit: b.Unit, Color: b.Color, W: b.W, H: b.H}
			if pn.Kind == "" {
				pn.Kind = defaultPanelKind(pn.Query)
			}
			big := pn.Kind == "heatmap" || pn.Kind == "logs" || pn.Kind == "traces"
			if pn.W == 0 {
				pn.W = 6
				if big {
					pn.W = 12
				}
			}
			if pn.H == 0 {
				pn.H = 3
				if big {
					pn.H = 4
				}
				if ks, err := ql.Kinds(pn.Query, ql.Options{Admin: true}); err == nil {
					pn.H = min(12, pn.H+2*(len(ks)-1))
				}
			}
			want := strings.TrimSpace(b.Dashboard)
			var d *monitors.Dashboard
			if want != "" {
				if found, err := s.dashboardIn(ctx, p, in.ID, want); err == nil {
					d = found
				} else {
					list, err := s.obs2.monitors.Dashboards(ctx, in.ID, p.UserID())
					if err != nil {
						return nil, s.fail(err)
					}
					for _, c := range list {
						if strings.EqualFold(c.Name, want) && (d == nil || c.OwnerID == p.UserID()) { // a name both you and the project use: yours
							d = c
						}
					}
				}
			}
			res := &out{}
			if d == nil {
				if b.Shared {
					if _, err := s.Authz.Project(ctx, p, authz.Edit, in.ID); err != nil {
						return nil, s.fail(err)
					}
				}
				name := want
				if name == "" {
					name = "Queries"
				}
				d = &monitors.Dashboard{ProjectID: in.ID, Name: name, Shared: b.Shared, Range: "1h", Panels: []monitors.Panel{pn}}
				res.Body.Created = true
			} else {
				if err := s.canWriteDashboard(ctx, p, d); err != nil {
					return nil, s.fail(err)
				}
				for _, o := range d.Panels {
					pn.Y = max(pn.Y, o.Y+o.H)
				}
				d.Panels = append(d.Panels, pn)
			}
			if err := s.obs2.monitors.SaveDashboard(ctx, d); err != nil {
				return nil, s.fail(err)
			}
			res.Body.DashboardID, res.Body.DashboardName, res.Body.Shared, res.Body.Panel = d.ID, d.Name, d.Shared, d.Panels[len(d.Panels)-1]
			return res, nil
		})
}
