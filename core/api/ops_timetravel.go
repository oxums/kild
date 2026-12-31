package api

// Points in time of a whole environment, and the way back to one
// (core/timetravel, D379). GET /v1/environments/{id}/time-travel says what can go
// back and lists the points and the runs. A plan comes before a run, and its token
// starts it: what a person looked at is what is done. Live on env.<id>:
// timetravel.point, timetravel.point.deleted and timetravel.run, with the same
// bodies. ops_timetravel_host.go is what stops, switches and starts.

import (
	"cmp"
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
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/timetravel"
)

var _ = flags.Adopt(timetravel.SetEnabled, flags.Beta)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "timetravel.done", Group: "Backups", Title: "Environment went back in time", Description: "An environment went back to an earlier moment, that was undone, or a copy of it as it was is open.", Severity: notify.Info})
	notify.RegisterEvent(notify.EventType{Name: "timetravel.failed", Group: "Backups", Title: "Going back in time failed", Description: "An environment could not go back to an earlier moment. It runs as before, unless the message says otherwise.", Severity: notify.Warning})
	notify.RegisterEvent(notify.EventType{Name: "timetravel.ready", Group: "Backups", Title: "Ready to go back in time", Description: "Every copy of an earlier moment is made and checked, and the environment waits for somebody to say when it switches.", Severity: notify.Info})
	notify.RegisterEvent(notify.EventType{Name: "timetravel.points_paused", Group: "Backups", Title: "Points in time missing", Description: "An environment gets no points in time for now, or they don't have everything. For example because its disk is nearly full, or a machine does not answer.", Severity: notify.Warning})
}

func (s *Server) startTimeTravel(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.timetravel.Run(ctx)
	}()
}

func (s *Server) newTimeTravel() *timetravel.Manager {
	o := timetravel.Options{Store: s.st, Config: s.cfg, Host: travelHost{s}, Backups: s.backupService(), Stores: s.qr.kv, Logger: s.log,
		Notify: func(ctx context.Context, n timetravel.Notice) {
			if s.p2.notify == nil {
				return
			}
			sev := notify.Info
			if n.Bad {
				sev = notify.Warning
			}
			// The web app opens the run, or the points, on its history (web/src/envs/life/LifeHost.tsx).
			link := "/p/" + n.ProjectID + "/e/" + n.EnvironmentID + "?travel=" + cmp.Or(n.Run, "points")
			if n.Copy != "" {
				link = "/p/" + n.ProjectID + "/e/" + n.Copy
			}
			if err := s.p2.notify.Send(ctx, notify.Notification{Event: n.Event, Severity: sev, Title: n.Title, Body: n.Body, ProjectID: n.ProjectID, EnvironmentID: n.EnvironmentID, Link: link, UserIDs: n.By}); err != nil {
				s.log.Warn("notification not sent", "event", n.Event, "err", err)
			}
		}}
	if s.pitr != nil {
		o.Archive = s.pitr
	}
	return timetravel.New(o)
}

// travelling refuses what a run in place keeps everybody but itself from
// (D379). resID "": the environment's settings. Deployments, restarts, pauses
// and moves of volumes are refused by the engine (deploy.SetTravel).
func (s *Server) travelling(ctx context.Context, st store.Ops, envID, resID string) error {
	if s.timetravel == nil || deploy.Travels(ctx) {
		return nil
	}
	err := s.timetravel.Refuse(ctx, st, envID, resID)
	if p := (*backup.Problem)(nil); errors.As(err, &p) { // the API's own, so that nobody takes it for a conflict of what they do
		return s.fail(err)
	}
	return err
}

// travelWhy is travelling as a sentence, for what waits until the run is over.
func (s *Server) travelWhy(ctx context.Context, envID string) (string, error) {
	err := s.travelling(ctx, s.st, envID, "")
	if p := (*Problem)(nil); errors.As(err, &p) {
		return p.Title + ". " + p.Detail, nil
	}
	return "", err
}

// heldFor is the environment an undo of going back in time would bring a deleted
// resource back to, so that what it left behind has to stay. "": there is none.
// envID "": it may be any. Once nothing brings it back, travelHost.Forget is called.
func (s *Server) heldFor(ctx context.Context, envID, resID string) (string, error) {
	if s.timetravel == nil {
		return "", nil
	}
	return s.timetravel.Holds(ctx, envID, resID)
}

// mayReturn is heldFor where what nobody knows stays.
func (s *Server) mayReturn(ctx context.Context, envID, resID string) bool {
	env, err := s.heldFor(ctx, envID, resID)
	if err != nil {
		s.log.Warn("what a deleted resource left behind stays for now, because it is not known whether an undo brings it back", "resource", resID, "err", err)
	}
	return err != nil || env != ""
}

// travelProblem is a 404 for a run or a point that is not there.
func travelProblem(err error) error {
	var p *backup.Problem
	if errors.As(err, &p) && errors.Is(p.Err, store.ErrNotFound) {
		_, code, title, detail := p.Problem()
		return problem(http.StatusNotFound, code, title, detail)
	}
	return err
}

// travelEnv loads an environment for what somebody does with its past. whole:
// all of it changes or is copied. That is a change and a deploy of everything at
// once, and a protected environment takes the right to manage it. Approvals of
// changes (approvalGate) are not asked for: who may manage passes them.
func (s *Server) travelEnv(ctx context.Context, act authz.Action, envID string, whole bool) (*auth.Principal, *domain.Environment, *domain.Project, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	e, pr, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil || !whole {
		return p, e, pr, err
	}
	if err := s.travelWhole(ctx, p, e, pr); err != nil {
		return nil, nil, nil, err
	}
	return p, e, pr, nil
}

// travelWhole says whether somebody may do what changes all of an environment
// or copies it, besides the right to edit it.
func (s *Server) travelWhole(ctx context.Context, p *auth.Principal, e *domain.Environment, pr *domain.Project) error {
	need := []authz.Action{authz.Deploy}
	if e.Protected {
		need = append(need, authz.Manage)
	}
	for _, a := range need {
		if err := s.Authz.Check(ctx, p, a, authz.EnvResource(e, pr)); err != nil {
			return err
		}
	}
	return nil
}

// travelMoment is the moment that was asked for: at, or a point's.
func (s *Server) travelMoment(ctx context.Context, envID string, at *time.Time, point string) (time.Time, error) {
	switch {
	case at != nil && point != "":
		return time.Time{}, fmt.Errorf("%w: at and point both say which moment is meant. Send one of them", store.ErrInvalid)
	case point != "":
		p, err := s.timetravel.Point(ctx, s.st, envID, point)
		if err != nil {
			return time.Time{}, err
		}
		return p.At, nil
	case at != nil:
		return *at, nil
	}
	return time.Time{}, fmt.Errorf("%w: say which moment is meant: at (a time, such as 2026-12-23T14:32:10Z) or point (a point's id)", store.ErrInvalid)
}

func travelWhen(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") + " UTC" }

// travelAudit writes down who did what with an environment's past.
func (s *Server) travelAudit(ctx context.Context, action string, e *domain.Environment, pr *domain.Project) func(tx store.Tx, r *timetravel.Run) error {
	return func(tx store.Tx, r *timetravel.Run) error {
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "environment.time_travel." + action, TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
			Meta: map[string]any{"run": r.ID, "mode": r.Mode, "what": r.What, "at": r.At, "into": r.Into}})
	}
}

func (s *Server) registerTimeTravel() {
	s.timetravel = s.newTimeTravel()
	s.deploy.SetTravel(s.timetravel.Refuse, s.timetravel.BeforeDeploy, s.timetravel.OldDeployment)
	tags := []string{"Environments"}

	type stateOut struct{ Body *timetravel.State }
	state := func(ctx context.Context, p *auth.Principal, e *domain.Environment, pr *domain.Project, runs int) (*stateOut, error) {
		v, err := s.timetravel.State(ctx, e.ID)
		if err != nil {
			return nil, s.fail(travelProblem(err))
		}
		called(e, v.Runs...)
		v.CanEdit = s.Authz.Check(ctx, p, authz.Edit, authz.EnvResource(e, pr)) == nil
		v.CanGoBack = v.CanEdit && s.travelWhole(ctx, p, e, pr) == nil
		v.CanCopy = v.CanGoBack && s.Authz.Check(ctx, p, authz.Create, authz.ProjectResource(pr)) == nil
		if len(v.Runs) > runs {
			v.Runs = v.Runs[:runs]
		}
		return &stateOut{v}, nil
	}
	type stateIn struct {
		ID   string `path:"id" doc:"The environment."`
		Runs int    `query:"runs" default:"20" minimum:"1" maximum:"1000" doc:"How many of its runs to list, newest first."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-time-travel", Method: http.MethodGet, Path: "/v1/environments/{id}/time-travel", Tags: tags,
		Summary: "What an environment can go back to", Description: "What Kild can do with each resource that has data, the points in time there are, its runs, and when points are taken. " +
			"Changes arrive as timetravel.point, timetravel.point.deleted and timetravel.run on env.<id>."},
		func(ctx context.Context, in *stateIn) (*stateOut, error) {
			p, e, pr, err := s.travelEnv(ctx, authz.Read, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			return state(ctx, p, e, pr, in.Runs)
		})

	type travelSetIn struct {
		ID   string `path:"id" doc:"The environment."`
		Body struct {
			Schedule      *string  `json:"schedule,omitempty" maxLength:"200" doc:"When Kild takes a point: hourly, daily, weekly, or five cron fields. Empty: only by hand."`
			Resources     []string `json:"resources,omitempty" nullable:"false" maxItems:"1000" doc:"Ids of the services, databases and key-value stores whose data a point has. With a - before each: all but those, also what is added later. An empty list: all that can."`
			KeepLast      *int     `json:"keepLast,omitempty" minimum:"0" maximum:"10000" doc:"How many of the newest points stay, however close together they were taken. With all four at 0 every point stays."`
			KeepHourly    *int     `json:"keepHourly,omitempty" minimum:"0" maximum:"10000" doc:"For how many hours the newest point of each is kept."`
			KeepDaily     *int     `json:"keepDaily,omitempty" minimum:"0" maximum:"10000"`
			KeepWeekly    *int     `json:"keepWeekly,omitempty" minimum:"0" maximum:"10000"`
			BeforeDeploy  *bool    `json:"beforeDeploy,omitempty" doc:"Take one right before a deployment of a service, database or function starts."`
			UndoKeepMs    *int64   `json:"undoKeepMs,omitempty" minimum:"60000" maximum:"31622400000" doc:"How long the data from before stays after going back, and with it the undo. For runs from now on."`
			ConfirmDelete bool     `json:"confirmDelete,omitempty" doc:"Needed when points that are kept today go with this. The 428 says how many."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-time-travel", Method: http.MethodPut, Path: "/v1/environments/{id}/time-travel", Tags: tags,
		Summary: "When points of an environment are taken, and how long they stay", Description: "What is left out stays as it is. Settings of timetravel.*, for this environment. " +
			"Answers 428 when points that are kept today would go, until confirmDelete is sent."},
		func(ctx context.Context, in *travelSetIn) (*stateOut, error) {
			p, e, pr, err := s.travelEnv(ctx, authz.Edit, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			b, sets := in.Body, map[string]any{}
			if b.Schedule != nil {
				sets[timetravel.SetSchedule.Key] = strings.TrimSpace(*b.Schedule)
			}
			if b.Resources != nil {
				head, err := s.st.GetRevision(ctx, e.ID, 0)
				if err != nil {
					return nil, s.fail(err)
				}
				for _, id := range b.Resources {
					if id = strings.TrimPrefix(id, "-"); head.Document.Resources[id] == nil {
						return nil, s.fail(fmt.Errorf("%w: %s is no resource of this environment. GET /v1/environments/%s/time-travel lists those that have data", store.ErrInvalid, id, e.ID))
					}
				}
				sets[timetravel.SetResources.Key] = strings.Join(b.Resources, ",")
			}
			for key, v := range map[string]*int{timetravel.SetKeepLast.Key: b.KeepLast, timetravel.SetKeepHourly.Key: b.KeepHourly, timetravel.SetKeepDaily.Key: b.KeepDaily, timetravel.SetKeepWeekly.Key: b.KeepWeekly} {
				if v != nil {
					sets[key] = *v
				}
			}
			if b.BeforeDeploy != nil {
				sets[timetravel.SetBeforeDeploy.Key] = *b.BeforeDeploy
			}
			if b.UndoKeepMs != nil {
				sets[timetravel.SetUndoKeep.Key] = *b.UndoKeepMs
			}
			ref, chain, next, keeps := config.Ref{Scope: config.ScopeEnvironment, ID: e.ID}, s.envChain(ctx, e), s.cfg, false
			for _, key := range sortedKeys(sets) {
				def, _ := config.Lookup(key)
				v, err := def.Normalize(sets[key])
				if err != nil {
					return nil, s.fail(fmt.Errorf("%w: %v", store.ErrInvalid, err))
				}
				if equalJSON(v, s.cfg.Resolve(key, chain).Value) { // it applies already, maybe from the project or the workspace
					delete(sets, key)
					continue
				}
				if timetravel.Retains(key) {
					if next, err = next.With(ref, key, v); err != nil {
						return nil, s.fail(err)
					}
					keeps = true
				}
			}
			if keeps && !b.ConfirmDelete {
				ls, err := s.timetravel.Less(ctx, next)
				if err := s.askDeletes(ctx, ls, err, `"confirmDelete": true`); err != nil {
					return nil, err
				}
			}
			for _, key := range sortedKeys(sets) {
				if err := s.cfg.Set(ref, key, sets[key], p.User.ID); err != nil {
					return nil, s.fail(err)
				}
				s.publishSetting(ctx, ref, key)
			}
			if len(sets) > 0 {
				s.timetravel.Again(e.ID) // the first point of a schedule is due at once
				s.auditQuiet(ctx, audit.Entry{Action: "environment.time_travel.settings", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, After: sets})
			}
			return state(ctx, p, e, pr, 20)
		})

	// ---- points ----

	type pointOut struct{ Body *timetravel.Point }
	pointAudit := func(ctx context.Context, action string, e *domain.Environment, pr *domain.Project, id string, meta map[string]any) {
		meta["point"] = id
		s.auditQuiet(ctx, audit.Entry{Action: "environment.point." + action, TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: meta})
	}
	type pointTakeIn struct {
		ID   string `path:"id" doc:"The environment."`
		Body struct {
			Name string `json:"name,omitempty" maxLength:"100" doc:"To find it again."`
			Keep *bool  `json:"keep,omitempty" doc:"Default true: it stays until somebody deletes it. false: until the schedule's numbers let it go."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "take-point-in-time", Method: http.MethodPost, Path: "/v1/environments/{id}/time-travel/points", Tags: tags,
		Summary: "Take a point in time of an environment now, to go back to it later", DefaultStatus: http.StatusCreated,
		Description: "A restore point: a snapshot of every volume and a copy of every key-value store that a point can have, as close to the same moment as the volume drivers can. Take one before a risky change. Nothing stops for it. Answers when it is done; missed says what it could not have, and why."},
		func(ctx context.Context, in *pointTakeIn) (*pointOut, error) {
			p, e, pr, err := s.travelEnv(ctx, authz.Edit, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			pt, err := s.timetravel.Take(ctx, e.ID, p.User.ID, strings.TrimSpace(in.Body.Name), in.Body.Keep == nil || *in.Body.Keep)
			if err != nil {
				return nil, s.fail(travelProblem(err))
			}
			pointAudit(ctx, "taken", e, pr, pt.ID, map[string]any{"name": pt.Name})
			return &pointOut{pt}, nil
		})

	type pointEditIn struct {
		ID    string `path:"id" doc:"The environment."`
		Point string `path:"point"`
		Body  struct {
			Name *string `json:"name,omitempty" maxLength:"100"`
			Keep *bool   `json:"keep,omitempty" doc:"true: Kild never deletes it by itself."`

			ConfirmDelete bool `json:"confirmDelete,omitempty" doc:"Needed for keep false when the schedule has no room for the point: it is deleted at once then. The 428 says so."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-point-in-time", Method: http.MethodPatch, Path: "/v1/environments/{id}/time-travel/points/{point}", Tags: tags,
		Summary: "Name a point in time, or keep it for good", Description: "Answers 428 when a point that is not kept any longer would be deleted at once, until confirmDelete is sent."},
		func(ctx context.Context, in *pointEditIn) (*pointOut, error) {
			_, e, pr, err := s.travelEnv(ctx, authz.Edit, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Keep != nil && !*in.Body.Keep && !in.Body.ConfirmDelete {
				var ls []keep.Loss
				goes, err := s.timetravel.Drops(ctx, e.ID, in.Point)
				if goes {
					ls = append(ls, keep.Loss{Note: "The schedule has no room for this point, and deletes it at once."})
				}
				if err := s.askDeletes(ctx, ls, err, `"confirmDelete": true`); err != nil {
					return nil, err
				}
			}
			pt, err := s.timetravel.Mark(ctx, e.ID, in.Point, in.Body.Name, in.Body.Keep)
			if err != nil {
				return nil, s.fail(travelProblem(err))
			}
			pointAudit(ctx, "changed", e, pr, pt.ID, map[string]any{"name": pt.Name, "kept": pt.Kept})
			return &pointOut{pt}, nil
		})

	type pointGoneIn struct {
		ID      string `path:"id" doc:"The environment."`
		Point   string `path:"point"`
		Confirm bool   `query:"confirm" doc:"Required: deleting a point can't be undone."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-point-in-time", Method: http.MethodDelete, Path: "/v1/environments/{id}/time-travel/points/{point}", Tags: tags,
		Summary: "Delete a point in time", DefaultStatus: http.StatusNoContent, Description: "Its snapshots go with it. Refused while a run uses it."},
		func(ctx context.Context, in *pointGoneIn) (*struct{}, error) {
			_, e, pr, err := s.travelEnv(ctx, authz.Edit, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			pt, err := s.timetravel.Point(ctx, s.st, e.ID, in.Point)
			if err != nil {
				return nil, s.fail(travelProblem(err))
			}
			if !in.Confirm {
				return nil, confirmRequired("Deleting the point of "+travelWhen(pt.At), "?confirm=true")
			}
			if err := s.timetravel.DeletePoint(ctx, e.ID, pt.ID); err != nil {
				return nil, s.fail(travelProblem(err))
			}
			pointAudit(ctx, "deleted", e, pr, pt.ID, map[string]any{"at": pt.At, "name": pt.Name})
			return &struct{}{}, nil
		})

	// ---- plan and runs ----

	type travelPlanIn struct {
		ID   string `path:"id" doc:"The environment."`
		Body struct {
			At    *time.Time `json:"at,omitempty" doc:"The moment. Or point."`
			Point string     `json:"point,omitempty" maxLength:"64" doc:"A point's id: the moment it was taken."`
			What  string     `json:"what,omitempty" enum:"everything,data" doc:"everything: settings, versions and data. data: today's settings and versions with the data of then. Left out: everything."`
		}
	}
	type travelPlanOut struct{ Body *timetravel.Plan }
	huma.Register(s.api, huma.Operation{OperationID: "plan-time-travel", Method: http.MethodPost, Path: "/v1/environments/{id}/time-travel/plan", Tags: tags,
		Summary: "Plan to roll back an environment with its data and settings to an earlier moment", Description: "Use it to restore, revert, undo or copy: a rollback to yesterday, to an hour ago, or to right before a bad migration or deployment. It changes nothing and shows what would happen. " +
			"One row per resource: whether its data comes back, of exactly when, and what it runs afterwards. " +
			"back and copy say whether it can be done, in place and as a copy, or everything that is in the way with the fix for each. Where the data would be of different moments, same is the newest one before at of which one point has all of it. start-time-travel then does it."},
		func(ctx context.Context, in *travelPlanIn) (*travelPlanOut, error) {
			_, e, _, err := s.travelEnv(ctx, authz.Read, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			at, err := s.travelMoment(ctx, e.ID, in.Body.At, in.Body.Point)
			if err != nil {
				return nil, s.fail(travelProblem(err))
			}
			v, err := s.timetravel.Plan(ctx, timetravel.Ask{EnvironmentID: e.ID, At: at, What: in.Body.What})
			return &travelPlanOut{v}, s.fail(travelProblem(err))
		})

	type travelRunOut struct{ Body *timetravel.Run }
	type travelStartIn struct {
		ID   string `path:"id" doc:"The environment."`
		Body struct {
			At      *time.Time `json:"at,omitempty" doc:"The moment. Or point."`
			Point   string     `json:"point,omitempty" maxLength:"64" doc:"A point's id: the moment it was taken."`
			What    string     `json:"what,omitempty" enum:"everything,data" doc:"As in the plan."`
			Mode    string     `json:"mode" enum:"copy,back" doc:"copy: a new environment with everything as it was; this one is not touched. back: this environment goes back, in place."`
			Token   string     `json:"token" minLength:"1" maxLength:"64" doc:"The plan's. When something changed since the plan was made, this is refused and a new plan has to be looked at."`
			Auto    *bool      `json:"auto,omitempty" doc:"back: switch as soon as every copy is ready. false: wait for POST /v1/time-travel/{run}/switch. Left out: true. A copy always opens by itself."`
			Name    string     `json:"name,omitempty" maxLength:"63" doc:"copy: the new environment's name. Left out: this one's with the moment."`
			Confirm string     `json:"confirm,omitempty" doc:"back: the environment's name."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "start-time-travel", Method: http.MethodPost, Path: "/v1/environments/{id}/time-travel/runs", Tags: tags,
		Summary: "Go back in time: restore an environment with its data, as a copy or in place", DefaultStatus: http.StatusAccepted,
		Description: "Answers at once; the run says how far it is. Everything that comes back is copied and checked beside what runs, and until all of it is ready nothing that runs is touched. " +
			"back then stops the environment, switches in one step and starts it again; when something does not start, it goes back to how it was by itself. What it had before stays for timetravel.undo.keep, for the undo. " +
			"back answers 428 with what will happen until confirm is the environment's name. Needs edit and deploy rights, on a protected environment the right to manage it; a copy also the right to add environments to the project."},
		func(ctx context.Context, in *travelStartIn) (*travelRunOut, error) {
			b := in.Body
			p, e, pr, err := s.travelEnv(ctx, authz.Edit, in.ID, true)
			if err != nil {
				return nil, s.fail(err)
			}
			at, err := s.travelMoment(ctx, e.ID, b.At, b.Point)
			if err != nil {
				return nil, s.fail(travelProblem(err))
			}
			name := strings.TrimSpace(b.Name)
			if b.Mode == timetravel.ModeCopy {
				if err := s.Authz.Check(ctx, p, authz.Create, authz.ProjectResource(pr)); err != nil {
					return nil, s.fail(err)
				}
				if name != "" {
					if err := s.freeEnvName(ctx, pr.ID, name); err != nil {
						return nil, s.fail(err)
					}
				} else { // one that is taken gets a number
					name = " " + at.In(backup.Timezone(s.cfg, s.envChain(ctx, e))).Format("2 Jan 15:04")
					name = cut(e.Name, 60-len(name)) + name
				}
			} else {
				if err := s.gates.Ahead(ctx, p, e, pr, true); err != nil {
					return nil, s.fail(err)
				}
				if b.Confirm != e.Name {
					goes := "its settings, versions and data go back to " + travelWhen(at)
					if b.What == timetravel.OnlyData {
						goes = "its data goes back to " + travelWhen(at) + ", with the settings of today"
					}
					return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Go back to that moment?",
						fmt.Sprintf("“%s” stops for a while, and %s. What was written since is out of use then: an undo can bring it back for %s, after that it is deleted. Repeat the request with \"confirm\": %q (the environment's name) to do it.",
							e.Name, goes, timetravel.Length(timetravel.SetUndoKeep.Get(s.cfg, s.envChain(ctx, e))), e.Name))
				}
			}
			r, err := s.timetravel.Start(ctx, timetravel.Request{Ask: timetravel.Ask{EnvironmentID: e.ID, At: at, What: b.What}, Mode: b.Mode, Token: b.Token, Auto: b.Auto == nil || *b.Auto, Name: name, By: p.User.ID, ByName: cmp.Or(p.User.Name, p.User.Email),
				OnTx: s.travelAudit(ctx, "started", e, pr)})
			return &travelRunOut{r}, s.fail(travelProblem(err))
		})

	type travelRunIn struct {
		Run string `path:"run" doc:"The run."`
	}
	type travelRunsIn struct {
		ID    string `path:"id" doc:"The environment."`
		Limit int    `query:"limit" default:"20" minimum:"1" maximum:"1000"`
	}
	type travelRunsOut struct {
		Body []*timetravel.Run `nullable:"false"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-time-travel-runs", Method: http.MethodGet, Path: "/v1/environments/{id}/time-travel/runs", Tags: tags,
		Summary: "The times an environment went back", Description: "Newest first, with those under way and those that made a copy. Asks nothing but the database: get-time-travel has them too, with all that can be gone back to."},
		func(ctx context.Context, in *travelRunsIn) (*travelRunsOut, error) {
			_, e, _, err := s.travelEnv(ctx, authz.Read, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			runs, err := s.timetravel.Runs(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			called(e, runs...)
			return &travelRunsOut{runs[:min(len(runs), in.Limit)]}, nil
		})

	type travelRunSeeIn struct {
		Run  string `path:"run" doc:"The run."`
		Wait int    `query:"wait" minimum:"0" maximum:"3600" doc:"Seconds. Answers as soon as the run is over or waits for a switch, and after this long at the latest (at most timetravel.follow.max). Left out: at once."`
	}
	type travelRunViewOut struct {
		Body struct {
			Run   *timetravel.Run   `json:"run"`
			Since *timetravel.Since `json:"since" doc:"Until the undo is over: what it takes back besides the run, and whether it can be done now."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-time-travel-run", Method: http.MethodGet, Path: "/v1/time-travel/{run}", Tags: tags,
		Summary: "How far a run is", Description: "Each copy with its state, each service with what it does now, and until when it can be undone. Changes arrive as timetravel.run on env.<id>. " +
			"After start-time-travel, call it with wait (30, for example) until state is done, ready, undone, failed or aborted."},
		func(ctx context.Context, in *travelRunSeeIn) (*travelRunViewOut, error) {
			r, _, e, _, err := s.travelRun(ctx, authz.Read, in.Run, false)
			if err == nil && in.Wait > 0 {
				r, err = s.timetravel.Follow(ctx, r.ID, time.Duration(in.Wait)*time.Second)
			}
			if err != nil {
				return nil, s.fail(travelProblem(err))
			}
			called(e, r)
			out := &travelRunViewOut{}
			if out.Body.Run = r; r.UndoUntil != nil {
				out.Body.Since, err = s.timetravel.Newer(ctx, r.ID)
			}
			return out, s.fail(travelProblem(err))
		})

	huma.Register(s.api, huma.Operation{OperationID: "switch-time-travel", Method: http.MethodPost, Path: "/v1/time-travel/{run}/switch", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "Switch to what a run prepared", Description: "For a run that is ready and was started with auto false. The environment stops, switches and starts again."},
		func(ctx context.Context, in *travelRunIn) (*travelRunOut, error) {
			r, p, e, pr, err := s.travelRun(ctx, authz.Edit, in.Run, true)
			if err == nil {
				err = s.gates.Ahead(ctx, p, e, pr, true)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			r, err = s.timetravel.Switch(ctx, r.ID, s.travelAudit(ctx, "switched", e, pr))
			return &travelRunOut{r}, s.fail(travelProblem(err))
		})

	huma.Register(s.api, huma.Operation{OperationID: "abort-time-travel", Method: http.MethodPost, Path: "/v1/time-travel/{run}/abort", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "End a run that has not switched yet", Description: "Nothing that runs was touched. Its copies are deleted."},
		func(ctx context.Context, in *travelRunIn) (*travelRunOut, error) {
			r, _, e, pr, err := s.travelRun(ctx, authz.Edit, in.Run, true)
			if err != nil {
				return nil, s.fail(err)
			}
			r, err = s.timetravel.Abort(ctx, r.ID, s.travelAudit(ctx, "stopped", e, pr))
			return &travelRunOut{r}, s.fail(travelProblem(err))
		})

	type travelUndoIn struct {
		Run  string `path:"run" doc:"The run."`
		Body struct {
			Confirm string `json:"confirm,omitempty" doc:"The environment's name."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "undo-time-travel", Method: http.MethodPost, Path: "/v1/time-travel/{run}/undo", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "Undo going back", Description: "The environment stops and has the settings, versions and data again that it had right before the run. Nothing is copied for that. " +
			"What was written since stays in volumes beside it for timetravel.undo.keep. Answers 428, with what else goes back, until confirm is the environment's name. " +
			"When it can't be done, everything runs again as before the undo: the run is done once more, and error says why."},
		func(ctx context.Context, in *travelUndoIn) (*travelRunOut, error) {
			r, p, e, pr, err := s.travelRun(ctx, authz.Edit, in.Run, true)
			if err == nil {
				err = s.gates.Ahead(ctx, p, e, pr, true)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Confirm != e.Name {
				n, err := s.timetravel.Newer(ctx, r.ID)
				if err != nil {
					return nil, s.fail(travelProblem(err))
				}
				if n.Problem != nil {
					return nil, s.fail(n.Problem)
				}
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Undo it?", travelUndoes(e, r, n))
			}
			r, err = s.timetravel.Undo(ctx, r.ID, p.User.ID, s.travelAudit(ctx, "undone", e, pr))
			return &travelRunOut{r}, s.fail(travelProblem(err))
		})
}

// travelRun loads a run for what somebody does with it. Its rights are those of
// the environment whose past it brings back.
func (s *Server) travelRun(ctx context.Context, act authz.Action, id string, whole bool) (*timetravel.Run, *auth.Principal, *domain.Environment, *domain.Project, error) {
	if _, err := me(ctx); err != nil {
		return nil, nil, nil, nil, err
	}
	r, err := s.timetravel.Get(ctx, id)
	if err != nil {
		return nil, nil, nil, nil, travelProblem(err)
	}
	p, e, pr, err := s.travelEnv(ctx, act, r.EnvironmentID, whole)
	return r, p, e, pr, err
}

// called gives runs in place the name their environment has today, which is
// what an undo asks for: it may have been renamed since.
func called(e *domain.Environment, runs ...*timetravel.Run) {
	for _, r := range runs {
		if r.Into == e.ID {
			r.IntoName = e.Name
		}
	}
}

// travelUndoes says what an undo takes back.
func travelUndoes(e *domain.Environment, r *timetravel.Run, n *timetravel.Since) string {
	also := ""
	if n.Revisions > 0 || len(n.Resources) > 0 {
		var what []string
		if n.Revisions == 1 {
			what = append(what, "one change of settings")
		} else if n.Revisions > 1 {
			what = append(what, fmt.Sprintf("%d changes of settings", n.Revisions))
		}
		if len(n.Resources) > 0 {
			what = append(what, "what was changed or deployed since: "+strings.Join(n.Resources, ", "))
		}
		also = " Taken back with it: " + strings.Join(what, ", and ") + "."
	}
	if len(n.Added) > 0 {
		also += " Removes what was added since: " + strings.Join(n.Added, ", ") + "."
	}
	if len(n.Stays) > 0 {
		also += " Marked since, so left as it is now: " + strings.Join(n.Stays, ", ") + "."
	}
	keeps := timetravel.Length(time.Duration(n.UndoKeepMs) * time.Millisecond)
	if len(n.Drops) > 0 {
		also += " What " + strings.Join(n.Drops, ", ") + " had before is deleted after " + keeps + "."
	}
	when := ""
	if r.DownFrom != nil {
		when = ", as of " + travelWhen(*r.DownFrom)
	}
	return fmt.Sprintf("“%s” stops for a while and is again as it was right before it went back%s. What was written since stays in volumes beside it for %s.%s Repeat the request with \"confirm\": %q (the environment's name) to do it.",
		e.Name, when, keeps, also, e.Name)
}

// cut shortens a name to n characters.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(slices.Clip(r[:n])))
	}
	return s
}
