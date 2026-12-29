package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/gates"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
)

// Deploy gates (core/gates): approvals and freeze windows, approve from
// GitHub, scheduled changes, service dependencies. Approvals themselves are
// change requests (ops_envs_protection.go); this file holds the policy, break
// glass, schedules and the start order.

// GatesView is an environment's gate settings and what they mean right now.
type GatesView struct {
	Policy           *gates.Policy       `json:"policy"`
	WorkspaceID      string              `json:"workspaceId"`
	WorkspaceWindows []gates.Window      `json:"workspaceWindows" doc:"Windows every environment of the workspace has (edit them on the workspace)."`
	Now              gates.WindowState   `json:"now" doc:"What windows say about a manual deploy at this moment."`
	Waiting          []DeploymentView    `json:"waiting" doc:"Deployments in Waiting, with the reason as their message."`
	Schedules        []*gates.Schedule   `json:"schedules" doc:"Scheduled changes that have not run yet."`
	CanManage        bool                `json:"canManage" doc:"You may change this environment's gates."`
	CanManageWs      bool                `json:"canManageWorkspace" doc:"You may change the workspace's windows."`
	CanBreakGlass    bool                `json:"canBreakGlass" doc:"You may override approvals and windows with a reason."`
	GitHub           GatesGitHubSettings `json:"github"`
}

// GatesGitHubSettings are the project's approve-from-GitHub settings, resolved.
type GatesGitHubSettings struct {
	Approvals         bool                  `json:"approvals" doc:"Config entry gates.github.approvals (project scope)."`
	WriteAccessEnough bool                  `json:"writeAccessEnough" doc:"Config entry gates.github.write_access_enough (project scope)."`
	Access            []*gates.SourceAccess `json:"access" doc:"With approvals on: each source provider's approve-from-GitHub permission state (GET /v1/sources/access), so the sheet can say what is missing."`
}

// lazyNotify sends through the notification service once it exists (it is wired after routes).
type lazyNotify struct{ s *Server }

func (l lazyNotify) Send(ctx context.Context, n notify.Notification) error {
	if l.s.p2.notify == nil {
		return nil
	}
	return l.s.p2.notify.Send(ctx, n)
}

func (s *Server) registerGates() {
	s.gates = gates.New(gates.Options{Store: s.st, Config: s.cfg, Jobs: s.jobs, Deploy: s.deploy, Authz: s.Authz, Notify: lazyNotify{s},
		Log: s.log, Source: s.sourceClient, Sources: s.sourceInstances, Dashboard: func() string { return setPublicURL.Get(s.cfg, config.Instance) },
		Apply: s.applySchedule, PreviewApprove: s.approvePreviewFromForge})
	if s.builds != nil {
		s.builds.trigger.OnApproval(s.gates.HandleApproval)
		s.builds.trigger.OnAccessChanged(s.gates.AccessChanged)
	}
	tags := []string{"Deploy gates"}

	huma.Register(s.api, huma.Operation{OperationID: "get-gates", Method: http.MethodGet, Path: "/v1/environments/{id}/gates", Tags: tags,
		Summary: "An environment's deploy gates",
		Description: "Approvals, freeze and deploy windows (its own and its workspace's), break glass, waiting deployments and pending scheduled changes, in one call. " +
			"Live: gates.policy.updated, schedule.updated and change_request.updated on env.<id>."},
		func(ctx context.Context, in *idPath) (*struct{ Body *GatesView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, proj, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.gatesView(ctx, p, e, proj)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *GatesView }{v}, nil
		})

	type putIn struct {
		ID   string `path:"id"`
		Body struct {
			gates.Policy
			ConfirmWeaken bool `json:"confirmWeaken,omitempty" doc:"Required when the change turns approvals off, lowers the approvals needed, or removes a freeze."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-gates", Method: http.MethodPut, Path: "/v1/environments/{id}/gates", Tags: tags,
		Summary:     "Set an environment's deploy gates",
		Description: "Replaces the policy. Needs manage rights on the environment; audited. Turning protection down needs \"confirmWeaken\": true."},
		func(ctx context.Context, in *putIn) (*struct{ Body *GatesView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, proj, err := s.Authz.Env(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			pol := in.Body.Policy
			if err := pol.Validate(); err != nil {
				return nil, s.fail(err)
			}
			for i := range pol.Windows {
				pol.Windows[i].Workspace = false
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, err := gates.GetPolicy(ctx, tx, e.ID)
				if err != nil {
					return err
				}
				if weakens(before, &pol) && !in.Body.ConfirmWeaken {
					return confirmRequired("Lowering the protection of “"+e.Name+"” (approvals off or fewer, or a freeze removed) lets deploys through that would have waited; it",
						`"confirmWeaken": true`)
				}
				return gates.PutPolicy(ctx, tx, "environment", e.ID, e.ProjectID, proj.WorkspaceID, e.Name, &pol)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			_ = s.gates.Recheck(ctx) // waiting deployments see the new rules now; the interval retries otherwise
			v, err := s.gatesView(ctx, p, e, proj)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *GatesView }{v}, nil
		})

	type wsIn struct {
		ID string `path:"id"`
	}
	type wsOut struct {
		Body struct {
			Windows   []gates.Window `json:"windows"`
			CanManage bool           `json:"canManage"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-workspace-windows", Method: http.MethodGet, Path: "/v1/workspaces/{id}/gates/windows", Tags: tags,
		Summary: "A workspace's freeze and deploy windows", Description: "They apply to every environment of every project in the workspace (GitLab's group deploy freezes)."},
		func(ctx context.Context, in *wsIn) (*wsOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ws, err := s.Authz.Workspace(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			pol, err := gates.GetPolicy(ctx, s.st, ws.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &wsOut{}
			out.Body.Windows = orEmpty(pol.Windows)
			out.Body.CanManage, _ = s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindWorkspace, ID: ws.ID, WorkspaceID: ws.ID})
			return out, nil
		})

	type wsPutIn struct {
		ID   string `path:"id"`
		Body struct {
			Windows       []gates.Window `json:"windows"`
			ConfirmWeaken bool           `json:"confirmWeaken,omitempty" doc:"Required when a freeze is removed or disabled."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-workspace-windows", Method: http.MethodPut, Path: "/v1/workspaces/{id}/gates/windows", Tags: tags,
		Summary: "Set a workspace's freeze and deploy windows", Description: "Needs manage rights on the workspace; audited."},
		func(ctx context.Context, in *wsPutIn) (*wsOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ws, err := s.Authz.Workspace(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			pol := gates.Policy{Windows: in.Body.Windows}
			if err := pol.Validate(); err != nil {
				return nil, s.fail(err)
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, err := gates.GetPolicy(ctx, tx, ws.ID)
				if err != nil {
					return err
				}
				if weakens(before, &pol) && !in.Body.ConfirmWeaken {
					return confirmRequired("Removing a freeze from the workspace “"+ws.Name+"” lets deploys through in every environment; it", `"confirmWeaken": true`)
				}
				return gates.PutPolicy(ctx, tx, "workspace", ws.ID, "", ws.ID, ws.Name, &pol)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			_ = s.gates.Recheck(ctx)
			out := &wsOut{}
			out.Body.Windows, out.Body.CanManage = orEmpty(pol.Windows), true
			return out, nil
		})

	type previewIn struct {
		Body struct {
			Windows []gates.Window `json:"windows"`
			Trigger string         `json:"trigger,omitempty" doc:"Default manual."`
			Count   int            `json:"count,omitempty" minimum:"0" maximum:"50" doc:"Upcoming openings per window; 0: 3."`
		}
	}
	type occurrence struct {
		From  time.Time `json:"from"`
		Until time.Time `json:"until"`
	}
	type windowPreview struct {
		ID       string       `json:"id"`
		Name     string       `json:"name"`
		Error    string       `json:"error,omitempty" doc:"What is wrong with it and how to fix it."`
		OpenNow  bool         `json:"openNow"`
		Upcoming []occurrence `json:"upcoming"`
	}
	type previewOut struct {
		Body struct {
			Now     gates.WindowState `json:"now"`
			Windows []windowPreview   `json:"windows"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "preview-windows", Method: http.MethodPost, Path: "/v1/gates/windows/preview", Tags: tags,
		Summary: "Check windows before saving them", Description: "Validates each window and lists its next openings, and says whether a deploy started now would wait. Saves nothing."},
		func(ctx context.Context, in *previewIn) (*previewOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			now, n := time.Now(), in.Body.Count
			if n == 0 {
				n = 3
			}
			trigger := in.Body.Trigger
			if trigger == "" {
				trigger = deploy.TriggerManual
			}
			out := &previewOut{}
			out.Body.Windows = []windowPreview{}
			valid := []gates.Window{}
			for _, w := range in.Body.Windows {
				wp := windowPreview{ID: w.ID, Name: w.Name, Upcoming: []occurrence{}}
				if err := w.Validate(); err != nil {
					wp.Error = err.Error()
					out.Body.Windows = append(out.Body.Windows, wp)
					continue
				}
				valid = append(valid, w)
				open, end := w.Open(now)
				wp.OpenNow = open
				if open {
					wp.Upcoming = append(wp.Upcoming, occurrence{From: now, Until: end})
				}
				for t := now; len(wp.Upcoming) < n; {
					next := w.NextOpen(t)
					if next.IsZero() {
						break
					}
					_, until := w.Open(next)
					wp.Upcoming = append(wp.Upcoming, occurrence{From: next, Until: until})
					t = next.Add(time.Second)
				}
				out.Body.Windows = append(out.Body.Windows, wp)
			}
			out.Body.Now = gates.Evaluate(valid, trigger, now)
			return out, nil
		})

	type glassIn struct {
		ID   string `path:"id"`
		Body struct {
			Reason  string `json:"reason" maxLength:"2000" doc:"Why this cannot wait. Kept in the audit log and sent to the project."`
			Confirm bool   `json:"confirm,omitempty" doc:"Must be true: break glass is always audited and announced."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "break-glass", Method: http.MethodPost, Path: "/v1/deployments/{id}/break-glass", Tags: tags,
		Summary:     "Override approvals and windows for a waiting deployment",
		Description: "For people listed under the environment's Break glass. Lets one waiting deployment past approvals and freeze or deploy windows (never past its dependencies). Audited, and sent to everyone watching the project as critical."},
		func(ctx context.Context, in *glassIn) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.st.GetDeployment(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, d.EnvironmentID); err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				return nil, s.fail(confirmRequired("Breaking glass is audited, announced to the project and", `"confirm": true`))
			}
			if err := s.gates.BreakGlass(ctx, p, d, in.Body.Reason); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})

	type schedIn struct {
		ID   string `path:"id"`
		Body struct {
			gates.ScheduleInput
			ConfirmDestructive bool `json:"confirmDestructive,omitempty" doc:"Required when the changes delete resources."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "schedule-changes", Method: http.MethodPost, Path: "/v1/environments/{id}/schedules", Tags: tags,
		Summary: "Schedule your staged changes", DefaultStatus: http.StatusCreated,
		Description: "Your draft is applied at applyAt as you (rights checked again then). Scheduling the same draft again reschedules it. " +
			"If the environment needs approval, collect it before the time: approving then marks it approved and the schedule applies it."},
		func(ctx context.Context, in *schedIn) (*struct{ Body *gates.Schedule }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Deploy {
				if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, e.ID); err != nil {
					return nil, s.fail(err)
				}
			}
			var out *gates.Schedule
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				cs, err := myDraft(ctx, tx, p, e.ID)
				if err != nil {
					return err
				}
				if cs == nil || len(cs.Patches) == 0 {
					return problem(http.StatusUnprocessableEntity, "nothing_staged", "Nothing to schedule", "Stage a change first, then schedule it.")
				}
				if _, diff, err := tx.DraftDocument(ctx, cs.ID); err == nil && removes(diff) && !in.Body.ConfirmDestructive {
					return confirmRequired("Deleting resources"+s.andRuns(ctx, e.ProjectID, removed(diff)...), `"confirmDestructive": true`)
				}
				out, err = s.gates.Put(ctx, tx, e, cs, p.User.ID, in.Body.ScheduleInput)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "environment.changes_scheduled", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				Meta: map[string]any{"applyAt": out.ApplyAt, "deploy": out.Deploy, "changes": out.Changes}})
			return &struct{ Body *gates.Schedule }{out}, nil
		})

	type listSchedIn struct {
		ID    string `path:"id"`
		State string `query:"state" enum:"scheduled,applied,failed,cancelled," doc:"Only this state; empty: all, newest first."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-schedules", Method: http.MethodGet, Path: "/v1/environments/{id}/schedules", Tags: tags,
		Summary: "An environment's scheduled changes", Description: "Newest first."},
		func(ctx context.Context, in *listSchedIn) (*struct{ Body []*gates.Schedule }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := gates.ListSchedules(ctx, s.st, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := []*gates.Schedule{}
			for _, sc := range list {
				if in.State == "" || sc.State == in.State {
					out = append(out, sc)
				}
			}
			return &struct{ Body []*gates.Schedule }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "cancel-schedule", Method: http.MethodDelete, Path: "/v1/schedules/{id}", Tags: tags,
		Summary: "Cancel scheduled changes", Description: "Its author, or someone who may manage the environment. The draft stays.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sc, err := gates.GetSchedule(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			act := authz.Manage
			if sc.AuthorID == p.User.ID {
				act = authz.Read
			}
			if _, _, err := s.Authz.Env(ctx, p, act, sc.EnvironmentID); err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.st.Tx(ctx, func(tx store.Tx) error { return s.gates.Cancel(ctx, tx, sc, p.User.ID) }))
		})

	type orderOut struct {
		Body struct {
			Start [][]string `json:"start" doc:"Waves of resource ids: each wave starts after the ones before it."`
			Stop  [][]string `json:"stop" doc:"The same, reversed: dependents stop first."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "start-order", Method: http.MethodGet, Path: "/v1/environments/{id}/start-order", Tags: tags,
		Summary: "The order services start and stop in", Description: "From each resource's dependsOn (head revision), as Compose orders depends_on."},
		func(ctx context.Context, in *idPath) (*orderOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			ids := []string{}
			for id, r := range head.Document.Resources {
				if deployable(r.Kind) {
					ids = append(ids, id)
				}
			}
			out := &orderOut{}
			out.Body.Start, out.Body.Stop = orEmpty(deploy.StartOrder(head.Document, ids)), orEmpty(deploy.StopOrder(head.Document, ids))
			return out, nil
		})
}

func orEmpty[T any](l []T) []T {
	if l == nil {
		return []T{}
	}
	return l
}

// weakens reports whether going from a to b lowers protection.
func weakens(a, b *gates.Policy) bool {
	if ra := a.Approval; ra != nil && ra.Enabled {
		rb := b.Approval
		if rb == nil || !rb.Enabled || max(rb.Required, 1) < max(ra.Required, 1) {
			return true
		}
	}
	kept := map[string]bool{}
	for _, w := range b.Windows {
		if w.Kind == gates.WindowDeny && !w.Disabled {
			kept[w.ID] = true
		}
	}
	for _, w := range a.Windows {
		if w.Kind == gates.WindowDeny && !w.Disabled && !kept[w.ID] {
			return true
		}
	}
	return false
}

func (s *Server) gatesView(ctx context.Context, p *auth.Principal, e *domain.Environment, proj *domain.Project) (*GatesView, error) {
	pol, err := gates.GetPolicy(ctx, s.st, e.ID)
	if err != nil {
		return nil, err
	}
	wp, err := gates.GetPolicy(ctx, s.st, proj.WorkspaceID)
	if err != nil {
		return nil, err
	}
	v := &GatesView{Policy: pol, WorkspaceID: proj.WorkspaceID, WorkspaceWindows: orEmpty(wp.Windows), Waiting: []DeploymentView{}, Schedules: []*gates.Schedule{}}
	all := append(append([]gates.Window{}, pol.Windows...), wp.Windows...)
	v.Now = gates.Evaluate(all, deploy.TriggerManual, time.Now())
	waiting, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: e.ID, States: []domain.DeploymentState{domain.DeployWaiting}}, store.Page{Limit: 200})
	if err != nil {
		return nil, err
	}
	for _, d := range waiting.Items {
		v.Waiting = append(v.Waiting, deploymentView(d))
	}
	scheds, err := gates.ListSchedules(ctx, s.st, e.ID)
	if err != nil {
		return nil, err
	}
	for _, sc := range scheds {
		if sc.State == gates.ScheduleWaiting {
			v.Schedules = append(v.Schedules, sc)
		}
	}
	if v.CanManage, err = s.Authz.Can(ctx, p, authz.Manage, authz.EnvResource(e, proj)); err != nil {
		return nil, err
	}
	if v.CanManageWs, err = s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindWorkspace, ID: proj.WorkspaceID, WorkspaceID: proj.WorkspaceID}); err != nil {
		return nil, err
	}
	if v.CanBreakGlass, err = s.gates.MayBreakGlass(ctx, p, e, proj); err != nil {
		return nil, err
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: proj.WorkspaceID}, {Scope: config.ScopeProject, ID: proj.ID}}
	v.GitHub = GatesGitHubSettings{Approvals: gates.SetGitHubApprovals.Get(s.cfg, chain), WriteAccessEnough: gates.SetGitHubWriteEnough.Get(s.cfg, chain),
		Access: []*gates.SourceAccess{}}
	if v.GitHub.Approvals {
		// shortcut: every source's state, not only the one this environment's services use; narrow it if instances run several GitHub Apps.
		v.GitHub.Access = s.gates.AllAccess(ctx, false)
	}
	return v, nil
}

// applySchedule applies a scheduled changeset as its author (gates.Options.Apply).
func (s *Server) applySchedule(ctx context.Context, sc *gates.Schedule) (int64, error) {
	u, err := s.st.GetUser(ctx, sc.AuthorID)
	if err != nil {
		return 0, err
	}
	if u.DisabledAt != nil {
		return 0, problem(http.StatusForbidden, "author_disabled", "Its author's account is disabled", "Only the author's own changes are applied for them; ask someone else to stage and apply them.")
	}
	p := &auth.Principal{User: u}
	ctx = deploy.WithTrigger(store.WithActor(ctx, u.ID), deploy.TriggerSchedule)
	e, _, err := s.Authz.Env(ctx, p, authz.Edit, sc.EnvironmentID)
	if err != nil {
		return 0, err
	}
	if sc.Deploy {
		if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, e.ID); err != nil {
			return 0, err
		}
	}
	if gateErr := s.approvalGate(ctx, p, e); gateErr != nil {
		list, err := envs.ListRequests(ctx, s.st, e.ID, envs.RequestApproved)
		if err != nil {
			return 0, err
		}
		approved := false
		for _, r := range list {
			approved = approved || r.ChangesetID == sc.ChangesetID
		}
		if !approved {
			return 0, problem(http.StatusConflict, "not_approved", "Not approved in time",
				fmt.Sprintf("“%s” needs approval for changes and nobody approved these before %s. Ask for approval (Review › Ask for approval), then schedule them again.",
					e.Name, sc.ApplyAt.Format(time.RFC1123)))
		}
	}
	rev, _, err := s.applyChangeset(ctx, p, e, func(tx store.Tx) (*domain.Changeset, error) { return tx.GetChangeset(ctx, sc.ChangesetID) },
		firstNonEmpty(sc.Message, "Scheduled changes"), sc.Deploy, true, nil) // destructive changes were confirmed when scheduled
	if err != nil {
		return 0, err
	}
	return rev.Number, nil
}

// approvePreviewFromForge approves a fork preview from a forge click
// (gates.Options.PreviewApprove). Linked users need deploy rights; unlinked
// ("github:<id>") only reach here when write access is enough.
func (s *Server) approvePreviewFromForge(ctx context.Context, envID, userID, sha string) error {
	if !strings.HasPrefix(userID, "github:") {
		u, err := s.st.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		if _, _, err := s.Authz.Env(ctx, &auth.Principal{User: u}, authz.Deploy, envID); err != nil {
			s.log.Warn("fork preview approval from GitHub refused", "environment", envID, "user", userID, "err", err)
			return nil
		}
	}
	_, err := s.previews.Approve(ctx, envID, userID, sha)
	var pp *previews.Problem
	if errors.As(err, &pp) {
		s.log.Info("fork preview approval from GitHub not applied", "environment", envID, "why", pp.Detail)
		return nil
	}
	return err
}

// previewApprovalCheck and previewPending are the previews seams (previews.Options).
func (s *Server) previewApprovalCheck(ctx context.Context, p *previews.Preview, approved bool) {
	if s.gates == nil || p == nil {
		return
	}
	pc := gates.PreviewCheck{Source: p.Source, ProjectID: p.ProjectID, EnvironmentID: p.EnvironmentID, Repository: p.Repository, SHA: p.HeadSHA, Number: p.Number, Approved: approved}
	if err := s.gates.ReportPreview(ctx, s.st, pc); err != nil {
		s.log.Warn("fork preview approval check not queued", "environment", p.EnvironmentID, "err", err)
	}
}

func (s *Server) previewPending(ctx context.Context, envID string) []string {
	if s.gates == nil {
		return nil
	}
	return s.gates.Pending(ctx, envID)
}

// approveVia is where an approval through the API came from.
func approveVia(p *auth.Principal) string {
	if p.Token != nil {
		return "cli"
	}
	return "dashboard"
}

// gatesApprove records an approval through core/gates. It returns a view
// when the request is handled (more approvals needed, a deploy approval,
// or a scheduled draft); nil means "apply the draft now" (the caller's path).
func (s *Server) gatesApprove(ctx context.Context, p *auth.Principal, r *envs.ChangeRequest, e *domain.Environment) (*ChangeRequestView, error) {
	out, err := s.gates.Approve(ctx, p, r, e, approveVia(p), "")
	if err != nil || out == gates.OutcomeApply {
		return nil, err
	}
	v, err := s.requestViews(ctx, p, e, []*envs.ChangeRequest{r}, false)
	if err != nil {
		return nil, err
	}
	return &v[0], nil
}

// checkDependsOn refuses a dependsOn edit of resource id in draft that names
// a missing or unsuitable resource or closes a cycle, when it is staged.
func checkDependsOn(draft *domain.Document, id string, deps []domain.Dependency) error {
	doc := draft.Clone()
	r := doc.Resources[id]
	if r == nil {
		return nil // created in the same patch: checked when applied
	}
	r.DependsOn = deps
	var errs []string
	for _, d := range deps {
		switch t := doc.Resources[d.Service]; {
		case d.Service == id:
			errs = append(errs, "a service cannot depend on itself")
		case t == nil:
			errs = append(errs, d.Service+" is not in this environment")
		case t.Kind == domain.KindVolume || t.Kind == domain.KindBucket || t.Kind == domain.KindQueue || t.Kind == domain.KindKV:
			errs = append(errs, "“"+t.Name+"” is a "+string(t.Kind)+"; only services, databases, functions and crons can be waited for")
		}
		if d.Condition != "" && d.Condition != domain.DependStarted && d.Condition != domain.DependHealthy && d.Condition != domain.DependCompleted {
			errs = append(errs, "condition "+d.Condition+" is not started, healthy or completed")
		}
	}
	if len(errs) > 0 {
		return problem(http.StatusUnprocessableEntity, "bad_dependency", "That dependency cannot be added", strings.Join(errs, "; ")+".")
	}
	if c := domain.DependencyCycle(doc); len(c) > 0 {
		names := make([]string, len(c))
		for i, x := range c {
			names[i] = doc.Resources[x].Name
		}
		return problem(http.StatusConflict, "dependency_cycle", "That would make a cycle",
			"With it, "+strings.Join(names, " → ")+" wait for each other, so none could start first. Remove one of these dependencies instead.")
	}
	return nil
}

// Dependent is a resource that waits for one being deleted (has_dependents).
type Dependent struct {
	ID        string              `json:"id"`
	Name      string              `json:"name"`
	Kind      domain.ResourceKind `json:"kind"`
	Icon      domain.Icon         `json:"icon,omitzero"`
	Condition string              `json:"condition,omitempty" doc:"What it waits for: started, healthy or completed (empty: healthy)."`
}

// dependentPatches answers what deleting id from draft does to the resources
// whose dependsOn names it: 409 has_dependents listing them, or with remove,
// one merge patch each dropping that dependency (applied with the delete).
func dependentPatches(draft *domain.Document, id string, remove bool) ([]domain.Patch, error) {
	var deps []Dependent
	var out []domain.Patch
	for rid, r := range draft.Resources {
		if r == nil || rid == id {
			continue
		}
		keep := make([]domain.Dependency, 0, len(r.DependsOn))
		var hit *domain.Dependency
		for _, d := range r.DependsOn {
			if d.Service == id {
				hit = &d
			} else {
				keep = append(keep, d)
			}
		}
		if hit == nil {
			continue
		}
		deps = append(deps, Dependent{ID: rid, Name: r.Name, Kind: r.Kind, Icon: r.Icon, Condition: hit.Condition})
		var v any = keep
		if len(keep) == 0 {
			v = nil
		}
		out = append(out, domain.Patch{ResourceID: rid, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"dependsOn": v})})
	}
	if len(deps) == 0 || remove {
		return out, nil
	}
	slices.SortFunc(deps, func(a, b Dependent) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	names := make([]string, len(deps))
	for i, d := range deps {
		names[i] = "“" + d.Name + "”"
	}
	who, verb := names[0], "waits"
	if len(names) > 1 {
		who, verb = strings.Join(names[:len(names)-1], ", ")+" and "+names[len(names)-1], "wait"
	}
	gone := draft.Resources[id].Name
	p := problem(http.StatusConflict, "has_dependents", "Other services wait for “"+gone+"”",
		fmt.Sprintf("%s %s for “%s” to start (Starts after). Deleting it alone would leave them waiting for a resource that is gone, so the next deploy would fail. "+
			"Remove the dependency from them too (in the dashboard: “Remove the dependency and delete”; in the API: \"removeDependencies\": true), or delete them first.", who, verb, gone))
	p.Dependents = deps
	return nil, p
}

// dependentsFirst orders ids so a resource comes before what it depends on:
// deleting a set in this order never trips has_dependents inside the set.
func dependentsFirst(doc *domain.Document, ids []string) []string {
	in := map[string]bool{}
	for _, id := range ids {
		in[id] = true
	}
	done := map[string]bool{}
	out := make([]string, 0, len(ids))
	var visit func(id string)
	visit = func(id string) {
		if done[id] {
			return
		}
		done[id] = true
		for _, o := range ids { // what waits for id goes first
			if r := doc.Resources[o]; r != nil && !done[o] && slices.ContainsFunc(r.DependsOn, func(d domain.Dependency) bool { return d.Service == id }) {
				visit(o)
			}
		}
		out = append(out, id)
	}
	for _, id := range ids {
		visit(id)
	}
	return out
}
