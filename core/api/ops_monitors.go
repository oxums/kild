package api

// Monitors and alerts (OXU-643, obs agent). The rules engine is core/monitors;
// semantics follow Prometheus alerting rules (for, keep_firing_for) and
// Alertmanager (repeat_interval, silences), plus a recovery threshold for
// hysteresis. Live: monitor.created/updated/deleted/state on project.<id>.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/store"
)

// checkMonitorScope checks that the monitor's environment and service are in the project.
func (s *Server) checkMonitorScope(ctx context.Context, p *auth.Principal, projectID, envID, serviceID string) error {
	if serviceID != "" {
		svcEnv, err := s.index.env(ctx, serviceID)
		if err != nil {
			return problem(422, "invalid", "Not valid", "service "+serviceID+" does not exist (it may have been deleted); pick another service or leave it empty for the whole project")
		}
		if envID == "" {
			envID = svcEnv
		} else if envID != svcEnv {
			return problem(422, "invalid", "Not valid", "service "+serviceID+" is not in environment "+envID)
		}
	}
	if envID == "" {
		return nil
	}
	e, _, err := s.Authz.Env(ctx, p, authz.Read, envID)
	if err != nil {
		return err
	}
	if e.ProjectID != projectID {
		return problem(422, "invalid", "Not valid", "environment "+envID+" is not in project "+projectID)
	}
	return nil
}

// monitorIn loads a monitor of the project after checking access.
func (s *Server) monitorIn(ctx context.Context, act authz.Action, projectID, monitorID string) (*auth.Principal, *monitors.Monitor, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.Authz.Project(ctx, p, act, projectID); err != nil {
		return nil, nil, err
	}
	m, err := s.obs2.monitors.Get(ctx, monitorID)
	if err != nil || m.ProjectID != projectID {
		return nil, nil, problem(404, "not_found", "Not found", "monitor "+monitorID+" is not in this project (it may have been deleted)")
	}
	return p, m, nil
}

func (s *Server) registerMonitors() {
	tags := []string{"Monitors"}
	type projIn struct {
		ID string `path:"id" doc:"Project id."`
	}
	type oneIn struct {
		ID        string `path:"id" doc:"Project id."`
		MonitorID string `path:"monitorId"`
	}
	type monitorOut struct{ Body *monitors.Monitor }
	type listOut struct {
		Body struct {
			Items []*monitors.Monitor `json:"items" doc:"With their current state; firing first."`
		}
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-monitors", Method: http.MethodGet, Path: "/v1/projects/{id}/monitors", Tags: tags,
		Summary: "List monitors", Description: "Every monitor of the project with its alert state, firing first, then by name."},
		func(ctx context.Context, in *projIn) (*listOut, error) {
			if _, _, err := s.projectScope(ctx, authz.Read, in.ID, ""); err != nil {
				return nil, s.fail(err)
			}
			ms, err := s.obs2.monitors.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			rank := map[string]int{monitors.StateFiring: 0, monitors.StateResolving: 1, monitors.StatePending: 2, monitors.StateOK: 3, monitors.StatePaused: 4}
			slices.SortStableFunc(ms, func(a, b *monitors.Monitor) int {
				ra, rb := 3, 3
				if a.State != nil {
					ra = rank[a.State.State]
				}
				if b.State != nil {
					rb = rank[b.State.State]
				}
				if ra != rb {
					return ra - rb
				}
				switch {
				case a.Name < b.Name:
					return -1
				case a.Name > b.Name:
					return 1
				}
				return 0
			})
			out := &listOut{}
			out.Body.Items = ms
			return out, nil
		})

	type createIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body monitors.Monitor
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-monitor", Method: http.MethodPost, Path: "/v1/projects/{id}/monitors", Tags: tags, DefaultStatus: 201,
		Summary: "Create a monitor", Description: "Validates (the query must parse, the URL must be http or https) and starts evaluating it at its interval."},
		func(ctx context.Context, in *createIn) (*monitorOut, error) {
			p, _, err := s.projectScope(ctx, authz.Edit, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			m := in.Body
			m.ProjectID = in.ID
			if err := s.checkMonitorScope(ctx, p, in.ID, m.EnvironmentID, m.ServiceID); err != nil {
				return nil, s.fail(err)
			}
			if err := s.obs2.monitors.Create(ctx, &m); err != nil {
				return nil, s.fail(err)
			}
			return &monitorOut{Body: &m}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-monitor", Method: http.MethodGet, Path: "/v1/projects/{id}/monitors/{monitorId}", Tags: tags,
		Summary: "Get a monitor"},
		func(ctx context.Context, in *oneIn) (*monitorOut, error) {
			_, m, err := s.monitorIn(ctx, authz.Read, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &monitorOut{Body: m}, nil
		})

	type updateIn struct {
		ID        string `path:"id" doc:"Project id."`
		MonitorID string `path:"monitorId"`
		Body      monitors.Monitor
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-monitor", Method: http.MethodPut, Path: "/v1/projects/{id}/monitors/{monitorId}", Tags: tags,
		Summary: "Update a monitor", Description: "Replaces its settings. Changing the kind, query or URL resets the alert state; other changes keep it."},
		func(ctx context.Context, in *updateIn) (*monitorOut, error) {
			p, _, err := s.monitorIn(ctx, authz.Edit, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			m := in.Body
			m.ID, m.ProjectID = in.MonitorID, in.ID
			if err := s.checkMonitorScope(ctx, p, in.ID, m.EnvironmentID, m.ServiceID); err != nil {
				return nil, s.fail(err)
			}
			if err := s.obs2.monitors.Update(ctx, &m); err != nil {
				return nil, s.fail(err)
			}
			return &monitorOut{Body: &m}, nil
		})

	type deleteIn struct {
		ID        string `path:"id" doc:"Project id."`
		MonitorID string `path:"monitorId"`
		Confirm   string `query:"confirm" doc:"The monitor's name."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-monitor", Method: http.MethodDelete, Path: "/v1/projects/{id}/monitors/{monitorId}", Tags: tags, DefaultStatus: 204,
		Summary: "Delete a monitor", Description: "Deletes the monitor with its state and alert history. Pass ?confirm=<monitor name>. To stop it for a while instead, set enabled: false."},
		func(ctx context.Context, in *deleteIn) (*struct{}, error) {
			_, m, err := s.monitorIn(ctx, authz.Edit, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != m.Name {
				return nil, confirmRequired("Deleting monitor “"+m.Name+"” and its alert history", "?confirm="+m.Name+" (the monitor name)")
			}
			if err := s.obs2.monitors.Delete(ctx, m); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "monitor.deleted", "monitor", m.ID, m.Name, in.ID, nil)
			return nil, nil
		})

	type testIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body monitors.Monitor
	}
	type testOut struct{ Body monitors.CheckResult }
	huma.Register(s.api, huma.Operation{OperationID: "test-monitor", Method: http.MethodPost, Path: "/v1/projects/{id}/monitors/test", Tags: tags,
		Summary: "Test a monitor", Description: "Evaluates an unsaved monitor once and says what it saw and whether it would fire. Nothing is stored or sent."},
		func(ctx context.Context, in *testIn) (*testOut, error) {
			p, _, err := s.projectScope(ctx, authz.Edit, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			m := in.Body
			m.ProjectID = in.ID
			if err := s.checkMonitorScope(ctx, p, in.ID, m.EnvironmentID, m.ServiceID); err != nil {
				return nil, s.fail(err)
			}
			if err := s.obs2.monitors.Normalize(&m); err != nil {
				return nil, s.fail(err)
			}
			return &testOut{Body: s.obs2.monitors.Check(ctx, &m, false)}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "run-monitor", Method: http.MethodPost, Path: "/v1/projects/{id}/monitors/{monitorId}/test", Tags: tags,
		Summary: "Test a saved monitor", Description: "Evaluates the monitor now, with its current state's threshold (the recovery threshold while firing), without changing the state."},
		func(ctx context.Context, in *oneIn) (*testOut, error) {
			_, m, err := s.monitorIn(ctx, authz.Read, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			firing := m.State != nil && (m.State.State == monitors.StateFiring || m.State.State == monitors.StateResolving)
			return &testOut{Body: s.obs2.monitors.Check(ctx, m, firing)}, nil
		})

	type stateOut struct{ Body *monitors.AlertState }
	ack := func(on bool) func(context.Context, *oneIn) (*stateOut, error) {
		return func(ctx context.Context, in *oneIn) (*stateOut, error) {
			_, m, err := s.monitorIn(ctx, authz.Deploy, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			st, err := s.obs2.monitors.Ack(ctx, m, on)
			return &stateOut{Body: st}, s.fail(err)
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "ack-monitor", Method: http.MethodPost, Path: "/v1/projects/{id}/monitors/{monitorId}/ack", Tags: tags,
		Summary: "Acknowledge an alert", Description: "Someone is on it: no repeat notifications until the alert resolves. The acknowledgement ends when it resolves."}, ack(true))
	huma.Register(s.api, huma.Operation{OperationID: "unack-monitor", Method: http.MethodDelete, Path: "/v1/projects/{id}/monitors/{monitorId}/ack", Tags: tags,
		Summary: "Remove an acknowledgement"}, ack(false))

	type silenceIn struct {
		ID        string `path:"id" doc:"Project id."`
		MonitorID string `path:"monitorId"`
		Body      struct {
			Until           time.Time `json:"until,omitzero" doc:"Silence until this time."`
			DurationSeconds int       `json:"durationSeconds,omitempty" minimum:"0" doc:"Or for this long from now."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "silence-monitor", Method: http.MethodPost, Path: "/v1/projects/{id}/monitors/{monitorId}/silence", Tags: tags,
		Summary: "Silence a monitor", Description: "No notifications until the time (evaluation, state and the activity feed go on), like an Alertmanager silence. Give until or durationSeconds."},
		func(ctx context.Context, in *silenceIn) (*stateOut, error) {
			_, m, err := s.monitorIn(ctx, authz.Deploy, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			until := in.Body.Until
			if until.IsZero() && in.Body.DurationSeconds > 0 {
				until = time.Now().Add(time.Duration(in.Body.DurationSeconds) * time.Second)
			}
			if !until.After(time.Now()) {
				return nil, problem(422, "invalid", "Not valid", "give a future until, or durationSeconds above 0 (e.g. 3600 for an hour); to end a silence, DELETE …/silence")
			}
			st, err := s.obs2.monitors.Silence(ctx, m, until)
			if err == nil {
				s.auditObs(ctx, "monitor.silenced", "monitor", m.ID, m.Name, in.ID, map[string]any{"until": until.UTC()})
			}
			return &stateOut{Body: st}, s.fail(err)
		})
	huma.Register(s.api, huma.Operation{OperationID: "unsilence-monitor", Method: http.MethodDelete, Path: "/v1/projects/{id}/monitors/{monitorId}/silence", Tags: tags,
		Summary: "End a silence"},
		func(ctx context.Context, in *oneIn) (*stateOut, error) {
			_, m, err := s.monitorIn(ctx, authz.Deploy, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			st, err := s.obs2.monitors.Silence(ctx, m, time.Time{})
			return &stateOut{Body: st}, s.fail(err)
		})

	type historyIn struct {
		ID        string `path:"id" doc:"Project id."`
		MonitorID string `path:"monitorId"`
		Cursor    string `query:"cursor"`
		Limit     int    `query:"limit" minimum:"0" maximum:"500" doc:"Default 50."`
	}
	type historyOut struct {
		Body struct {
			Items []*monitors.AlertEvent `json:"items" doc:"Newest first."`
			Next  string                 `json:"next,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "monitor-history", Method: http.MethodGet, Path: "/v1/projects/{id}/monitors/{monitorId}/history", Tags: tags,
		Summary: "Alert history of a monitor", Description: "State changes, acknowledgements and silences, newest first. Kept for monitors.history.retention."},
		func(ctx context.Context, in *historyIn) (*historyOut, error) {
			if _, _, err := s.monitorIn(ctx, authz.Read, in.ID, in.MonitorID); err != nil {
				return nil, s.fail(err)
			}
			items, next, err := s.obs2.monitors.History(ctx, []string{in.MonitorID}, in.Cursor, cmpOr(in.Limit, 50))
			if err != nil {
				return nil, s.fail(err)
			}
			out := &historyOut{}
			out.Body.Items, out.Body.Next = items, next
			return out, nil
		})

	type alertsIn struct {
		ID     string `path:"id" doc:"Project id."`
		Cursor string `query:"cursor" doc:"Pages the history."`
		Limit  int    `query:"limit" minimum:"0" maximum:"500" doc:"History entries, default 50."`
	}
	type alertsOut struct {
		Body struct {
			Active  []*monitors.Monitor    `json:"active" doc:"Monitors that are pending, firing or resolving."`
			History []*monitors.AlertEvent `json:"history" doc:"Every monitor's history, newest first."`
			Next    string                 `json:"next,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "project-alerts", Method: http.MethodGet, Path: "/v1/projects/{id}/alerts", Tags: tags,
		Summary: "Alerts of a project", Description: "What is wrong now (active alerts) and the project's alert history, for an alerts feed."},
		func(ctx context.Context, in *alertsIn) (*alertsOut, error) {
			if _, _, err := s.projectScope(ctx, authz.Read, in.ID, ""); err != nil {
				return nil, s.fail(err)
			}
			ms, err := s.obs2.monitors.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &alertsOut{}
			out.Body.Active = []*monitors.Monitor{}
			ids := make([]string, 0, len(ms))
			for _, m := range ms {
				ids = append(ids, m.ID)
				if m.State != nil && m.State.State != monitors.StateOK && m.State.State != monitors.StatePaused {
					out.Body.Active = append(out.Body.Active, m)
				}
			}
			out.Body.History, out.Body.Next, err = s.obs2.monitors.History(ctx, ids, in.Cursor, cmpOr(in.Limit, 50))
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			return out, nil
		})
	s.registerProbes() // external probes (ops_probe.go, D285)
}

// auditObs records a dangerous observability action (deleting, muting alerts).
// A failure is logged, not returned: the action already happened.
func (s *Server) auditObs(ctx context.Context, action, kind, id, name, projectID string, meta any) {
	ctx = context.WithoutCancel(ctx)
	e := audit.Entry{Action: action, TargetKind: kind, TargetID: id, TargetName: name, ProjectID: projectID, Meta: meta}
	if pr, err := s.st.GetProject(ctx, projectID); err == nil {
		e.WorkspaceID = pr.WorkspaceID
	}
	if err := audit.RecordWith(ctx, s.cfg, s.st, e); err != nil {
		s.log.Warn("audit", "action", action, "target", id, "err", err)
	}
}

func cmpOr(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}
