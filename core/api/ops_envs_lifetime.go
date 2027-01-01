package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
)

// Environment lifetimes (docs/17 "Environment lifetimes"; design notes in
// core/envs/lifetime.go). Expiry runs from the envlife tick: warn once
// (envs.lifetime.warn_before ahead, with Extend), then sleep, or delete:
// final backups (wait; a failure stops the deletion), services torn down,
// the environment deleted after envs.lifetime.delete_grace, audited.

// LifetimeView is an environment's lifetime and what expiry would do.
type LifetimeView struct {
	Lifetime     *envs.Lifetime `json:"lifetime,omitempty" doc:"Absent: the environment never expires."`
	Deadline     *time.Time     `json:"deadline,omitempty" doc:"When it expires, as of now."`
	LastActivity *time.Time     `json:"lastActivity,omitempty" doc:"idle lifetimes: the newest deploy, traffic or extension."`
	Protected    bool           `json:"protected" doc:"Protected environments cannot have a lifetime."`
	Preview      bool           `json:"preview" doc:"A PR environment: the project's default applies unless it has its own."`
	PRDefault    struct {
		Days   int    `json:"days" doc:"envs.lifetime.pr_idle_days (0 = off)."`
		Action string `json:"action"`
	} `json:"prDefault"`
	ExtendDays int          `json:"extendDays" doc:"What Extend adds by default (envs.lifetime.extend_days)."`
	Deletes    []DeleteItem `json:"deletes" doc:"What deleting the environment removes, for the confirmation."`
}

// DeleteItem is one thing an environment deletion removes.
type DeleteItem struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Data bool   `json:"data" doc:"Holds data that is lost (databases, volumes, buckets)."`
}

func (s *Server) registerEnvsLifetime() {
	tags := []string{"Environments"}
	out := func(v *LifetimeView) *struct{ Body *LifetimeView } { return &struct{ Body *LifetimeView }{v} }

	huma.Register(s.api, huma.Operation{OperationID: "get-lifetime", Method: http.MethodGet, Path: "/v1/environments/{id}/lifetime", Tags: tags,
		Summary: "An environment's lifetime", Description: "When it expires, what then happens, and what a deletion would remove."},
		func(ctx context.Context, in *idPath) (*struct{ Body *LifetimeView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.lifetimeView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return out(v), nil
		})

	type putIn struct {
		ID   string `path:"id"`
		Body struct {
			Mode        string `json:"mode" enum:"fixed,idle"`
			Days        int    `json:"days" minimum:"1" maximum:"3650"`
			Action      string `json:"action" enum:"sleep,delete"`
			FinalBackup bool   `json:"finalBackup,omitempty"`
			Confirm     string `json:"confirm,omitempty" doc:"The environment's name; required when action is delete."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-lifetime", Method: http.MethodPut, Path: "/v1/environments/{id}/lifetime", Tags: tags,
		Summary: "Set an environment's lifetime",
		Description: "fixed: expires days from now. idle: expires after days without deploys, traffic or an extension. " +
			"On expiry it sleeps, or is deleted (after a final backup when asked). Protected environments cannot have one. Needs manage rights."},
		func(ctx context.Context, in *putIn) (*struct{ Body *LifetimeView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, prj, err := s.Authz.Env(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if e.Protected {
				return nil, problem(http.StatusConflict, "protected_environment", "Protected environments cannot expire",
					fmt.Sprintf("“%s” is protected, so it cannot have a lifetime. Turn protection off first (Environment › Protection) if it really should expire.", e.Name))
			}
			b := in.Body
			if b.Action == envs.ExpireDelete && b.Confirm != e.Name {
				return nil, confirmRequired(fmt.Sprintf("A lifetime that deletes “%s” on expiry removes its services, data and history then, which", e.Name),
					fmt.Sprintf(`"confirm": %q (the environment name)`, e.Name))
			}
			l := &envs.Lifetime{EnvironmentID: e.ID, ProjectID: e.ProjectID, Mode: b.Mode, Days: b.Days, Action: b.Action, FinalBackup: b.FinalBackup, SetBy: p.User.ID}
			if err := l.Validate(); err != nil {
				return nil, problem(http.StatusUnprocessableEntity, "bad_lifetime", "The lifetime is not valid", err.Error())
			}
			now := time.Now().UTC()
			if l.Mode == envs.LifetimeFixed {
				t := now.Add(time.Duration(l.Days) * 24 * time.Hour)
				l.ExpiresAt = &t
			} else {
				l.ExtendedAt = &now // setting an idle limit starts its clock now
			}
			var before *envs.Lifetime
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, _ = getRecord[envs.Lifetime](ctx, tx, envs.RecordLifetime, e.ID)
				if before != nil && (before.State == envs.LifeDeleting || before.State == envs.LifeBackingUp) {
					return problem(http.StatusConflict, "being_deleted", "Already being deleted", "This environment's lifetime ended and it is being deleted. Extend it first to stop the deletion (while its services are still running).")
				}
				if err := putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l); err != nil {
					return err
				}
				return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.lifetime", EnvironmentID: e.ID,
					Text: fmt.Sprintf("Set %s to %s after %s", e.Name, l.Action, describeLifetime(l))}))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "environment.lifetime_set", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: prj.WorkspaceID, ProjectID: e.ProjectID, Before: before, After: l})
			v, err := s.lifetimeView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return out(v), nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "remove-lifetime", Method: http.MethodDelete, Path: "/v1/environments/{id}/lifetime", Tags: tags,
		Summary: "Never expire", Description: "Removes the lifetime; a PR environment also stops following the project's default. Stops a deletion that is still waiting for its final backups."},
		func(ctx context.Context, in *idPath) (*struct{ Body *LifetimeView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, prj, err := s.Authz.Env(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			preview := s.isPreview(ctx, e.ID)
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				cur, err := getRecord[envs.Lifetime](ctx, tx, envs.RecordLifetime, e.ID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if cur != nil && cur.State == envs.LifeDeleting {
					return problem(http.StatusConflict, "being_deleted", "Too late to keep it", "Its services were already stopped and it is deleted at the end of the grace period (envs.lifetime.delete_grace).")
				}
				if preview {
					return putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, &envs.Lifetime{EnvironmentID: e.ID, ProjectID: e.ProjectID, Off: true, SetBy: p.User.ID})
				}
				if err := tx.DeleteRecord(ctx, envs.RecordLifetime, e.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), envs.RecordLifetime+".updated", e.ID, nil))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "environment.lifetime_removed", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: prj.WorkspaceID, ProjectID: e.ProjectID})
			v, err := s.lifetimeView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return out(v), nil
		})

	type extendIn struct {
		ID   string `path:"id"`
		Body struct {
			Days int `json:"days,omitempty" minimum:"0" maximum:"3650" doc:"0 = envs.lifetime.extend_days."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "extend-lifetime", Method: http.MethodPost, Path: "/v1/environments/{id}/lifetime/extend", Tags: tags,
		Summary: "Extend an environment's lifetime",
		Description: "Moves the expiry days later (from now or from the current deadline, whichever is later). An expired, sleeping environment wakes; " +
			"a deletion still waiting for its final backups stops. Needs deploy rights."},
		func(ctx context.Context, in *extendIn) (*struct{ Body *LifetimeView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, prj, err := s.Authz.Env(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			days := in.Body.Days
			if days <= 0 {
				days = setLifeExtendDays.Get(s.cfg, s.envChain(ctx, e))
			}
			l, last, err := s.effectiveLifetime(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			if l == nil {
				return nil, problem(http.StatusConflict, "no_lifetime", "Nothing to extend", fmt.Sprintf("“%s” never expires.", e.Name))
			}
			if l.State == envs.LifeDeleting {
				return nil, problem(http.StatusConflict, "being_deleted", "Too late to extend", "Its services were already stopped and it is deleted at the end of the grace period. Duplicate an environment to start again.")
			}
			wasExpired := l.State == envs.LifeExpired
			l.Extend(days, time.Now().UTC(), l.Deadline(last))
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l); err != nil {
					return err
				}
				if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.extended", EnvironmentID: e.ID,
					Text: fmt.Sprintf("Extended %s by %d days", e.Name, days)})); err != nil {
					return err
				}
				if !wasExpired || l.Action != envs.ExpireSleep {
					return nil
				}
				_, err := jobs.Enqueue(ctx, tx, s.cfg, jobEnvSleepNow, envArgs{EnvironmentID: e.ID, WakeAll: true, By: store.Actor(ctx)}, jobs.UniqueKey("envs:wake:"+e.ID), jobs.MaxAttempts(3))
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "environment.lifetime_extended", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: prj.WorkspaceID, ProjectID: e.ProjectID, Meta: map[string]any{"days": days}})
			v, err := s.lifetimeView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return out(v), nil
		})

	type expireIn struct {
		ID   string `path:"id"`
		Body struct {
			Confirm string `json:"confirm,omitempty" doc:"The environment's name; required when the lifetime deletes."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "expire-environment", Method: http.MethodPost, Path: "/v1/environments/{id}/lifetime/expire", Tags: tags,
		Summary:     "Expire an environment now",
		Description: "Runs the lifetime's action now (sleep, or delete with its final backups), e.g. to retry a deletion a failed backup stopped. Needs manage rights."},
		func(ctx context.Context, in *expireIn) (*struct{ Body *LifetimeView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			l, _, err := s.effectiveLifetime(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			if l == nil {
				return nil, problem(http.StatusConflict, "no_lifetime", "No lifetime", fmt.Sprintf("Set a lifetime on “%s” first, or delete it from Environment › Delete.", e.Name))
			}
			if e.Protected {
				return nil, problem(http.StatusConflict, "protected_environment", "Protected environments cannot expire", "Turn protection off first.")
			}
			if l.Action == envs.ExpireDelete && in.Body.Confirm != e.Name {
				return nil, confirmRequired(fmt.Sprintf("Deleting “%s” now", e.Name)+s.andRuns(ctx, e.ProjectID, e.ID), fmt.Sprintf(`"confirm": %q (the environment name)`, e.Name))
			}
			if l.State == envs.LifeDeleting || l.State == envs.LifeBackingUp {
				return nil, problem(http.StatusConflict, "being_deleted", "Already being deleted", "Wait for it to finish; the environment's activity shows each step.")
			}
			l.State = envs.LifeActive
			if err := s.expireEnv(ctx, e, l, "expired by hand"); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.lifetimeView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return out(v), nil
		})
}

func describeLifetime(l *envs.Lifetime) string {
	if l.Mode == envs.LifetimeFixed {
		return fmt.Sprintf("%d days", l.Days)
	}
	return fmt.Sprintf("%d idle days", l.Days)
}

func (s *Server) isPreview(ctx context.Context, envID string) bool {
	_, err := s.st.GetRecord(ctx, previews.RecordKind, envID)
	return err == nil
}

// effectiveLifetime is the environment's lifetime record, or the project's
// PR environment default for a preview without one (nil: never expires),
// with the newest activity for idle lifetimes.
func (s *Server) effectiveLifetime(ctx context.Context, e *domain.Environment) (*envs.Lifetime, time.Time, error) {
	l, err := getRecord[envs.Lifetime](ctx, s.st, envs.RecordLifetime, e.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, time.Time{}, err
	}
	if l == nil || l.Default {
		if !s.isPreview(ctx, e.ID) {
			return nil, time.Time{}, nil
		}
		chain := s.envChain(ctx, e)
		days := setLifePRDays.Get(s.cfg, chain)
		if days <= 0 {
			return nil, time.Time{}, nil
		}
		if l == nil {
			l = &envs.Lifetime{EnvironmentID: e.ID, ProjectID: e.ProjectID, Mode: envs.LifetimeIdle, Default: true}
		}
		l.Days, l.Action = days, setLifePRAction.Get(s.cfg, chain)
	}
	if l.Off {
		return l, time.Time{}, nil
	}
	last := e.CreatedAt
	if l.Mode == envs.LifetimeIdle {
		if last, err = s.lastActivity(ctx, e, l.Days); err != nil {
			return nil, time.Time{}, err
		}
	}
	return l, last, nil
}

// lastActivity is the newest deploy or service-to-service traffic (two queries).
// shortcut: traffic through the router is not counted until router analytics (P3b) stores it; an app only used from outside counts as idle unless deployed.
func (s *Server) lastActivity(ctx context.Context, e *domain.Environment, days int) (time.Time, error) {
	last := e.CreatedAt
	deps, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: e.ID}, store.Page{Limit: 1})
	if err != nil {
		return last, err
	}
	if len(deps.Items) > 0 && deps.Items[0].CreatedAt.After(last) {
		last = deps.Items[0].CreatedAt
	}
	rows, err := s.st.WireTraffic(ctx, e.ID, time.Now().Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		return last, err
	}
	for _, r := range rows {
		if r.LastSeen.After(last) {
			last = r.LastSeen
		}
	}
	return last, nil
}

func (s *Server) lifetimeView(ctx context.Context, e *domain.Environment) (*LifetimeView, error) {
	v := &LifetimeView{Protected: e.Protected, Preview: s.isPreview(ctx, e.ID), Deletes: []DeleteItem{}}
	chain := s.envChain(ctx, e)
	v.PRDefault.Days, v.PRDefault.Action = setLifePRDays.Get(s.cfg, chain), setLifePRAction.Get(s.cfg, chain)
	v.ExtendDays = setLifeExtendDays.Get(s.cfg, chain)
	l, last, err := s.effectiveLifetime(ctx, e)
	if err != nil {
		return nil, err
	}
	if l != nil {
		v.Lifetime = l
		if !l.Off {
			d := l.Deadline(last)
			v.Deadline = &d
			if l.Mode == envs.LifetimeIdle {
				v.LastActivity = &last
			}
		}
	}
	head, err := s.st.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	for id, r := range head.Document.Resources {
		data := r.Kind == domain.KindDatabase || r.Kind == domain.KindVolume || r.Kind == domain.KindBucket || r.Kind == domain.KindQueue || r.Kind == domain.KindKV || r.Kind == domain.KindVM
		v.Deletes = append(v.Deletes, DeleteItem{ID: id, Name: r.Name, Kind: string(r.Kind), Data: data})
	}
	sort.Slice(v.Deletes, func(i, j int) bool {
		if v.Deletes[i].Data != v.Deletes[j].Data {
			return v.Deletes[i].Data
		}
		return v.Deletes[i].Name < v.Deletes[j].Name
	})
	return v, nil
}

// ---- reconciler ----

func (s *Server) reconcileLifetimes(ctx context.Context, now time.Time) error {
	list, err := listRecords[envs.Lifetime](ctx, s.st, envs.RecordLifetime)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, l := range list {
		have[l.EnvironmentID] = true
	}
	// PR environments without a lifetime follow the project default (effectiveLifetime fills it in).
	prs, err := listRecords[previews.Preview](ctx, s.st, previews.RecordKind)
	if err != nil {
		return err
	}
	for _, p := range prs {
		if !have[p.EnvironmentID] {
			list = append(list, &envs.Lifetime{EnvironmentID: p.EnvironmentID, ProjectID: p.ProjectID, Default: true})
		}
	}
	var errs []error
	for _, rec := range list {
		if rec.Off || rec.State != envs.LifeActive {
			continue // the delete job drives the other states
		}
		// Cheap skip: a stored deadline not yet within the warning window needs no query (activity only moves it later).
		if rec.ExpiresAt != nil && !rec.Default && now.Before(rec.ExpiresAt.Add(-setLifeWarnMax)) {
			continue
		}
		if err := s.reconcileLifetime(ctx, now, rec.EnvironmentID); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rec.EnvironmentID, err))
		}
	}
	return errors.Join(errs...)
}

// setLifeWarnMax bounds envs.lifetime.warn_before for the cheap skip (its range maximum).
const setLifeWarnMax = 30 * 24 * time.Hour

func (s *Server) reconcileLifetime(ctx context.Context, now time.Time, envID string) error {
	e, err := s.st.GetEnvironment(ctx, envID)
	if errors.Is(err, store.ErrNotFound) {
		if err := s.st.DeleteRecord(ctx, envs.RecordLifetime, envID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	} else if err != nil {
		return err
	}
	if e.Protected {
		return nil // protected environments never expire, whatever a record says
	}
	l, last, err := s.effectiveLifetime(ctx, e)
	if err != nil || l == nil || l.Off {
		return err
	}
	deadline := l.Deadline(last)
	chain := s.envChain(ctx, e)
	switch l.Due(deadline, now, setLifeWarn.Get(s.cfg, chain)) {
	case envs.StepWarn:
		t := now.UTC()
		l.WarnedAt, l.ExpiresAt = &t, &deadline
		what := "put to sleep"
		if l.Action == envs.ExpireDelete {
			what = "deleted with its data"
		}
		s.lifeNotify(ctx, notify.Notification{Event: "environment.expiring", Severity: notify.Warning,
			Title:     fmt.Sprintf("%s expires %s", e.Name, deadline.UTC().Format("Mon Jan 2 15:04 MST")),
			Body:      fmt.Sprintf("Its lifetime (%s) ends then and it will be %s. Extend it to keep it: open it and press Extend, or POST /v1/environments/%s/lifetime/extend.", describeLifetime(l), what, e.ID),
			ProjectID: e.ProjectID, EnvironmentID: e.ID, Link: envPath(e) + "?lifetime=extend", DedupKey: "envs.expiring:" + e.ID + ":" + strconv.FormatInt(deadline.Unix(), 10),
			Fields: map[string]string{"Environment": e.Name, "Expires": deadline.UTC().Format(time.RFC3339), "Then": l.Action}})
		return s.st.Tx(ctx, func(tx store.Tx) error {
			return putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l)
		})
	case envs.StepExpire:
		return s.expireEnv(ctx, e, l, "lifetime ended")
	}
	if l.ExpiresAt == nil || !l.ExpiresAt.Equal(deadline) { // cache the deadline for the cheap skip
		l.ExpiresAt = &deadline
		if !l.Default || l.WarnedAt != nil {
			return s.st.Tx(ctx, func(tx store.Tx) error { return putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l) })
		}
	}
	return nil
}

// expireEnv runs a lifetime's action: sleep, or start the deletion.
func (s *Server) expireEnv(ctx context.Context, e *domain.Environment, l *envs.Lifetime, why string) error {
	act := "sleep"
	if l.Action == envs.ExpireDelete {
		act = "teardown"
	}
	if err := s.lifeGate(ctx, e, act); err != nil {
		return err
	}
	t := time.Now().UTC()
	l.ExpiredAt = &t
	prj, _ := s.st.GetProject(ctx, e.ProjectID)
	wsID := ""
	if prj != nil {
		wsID = prj.WorkspaceID
	}
	if l.Action == envs.ExpireSleep {
		_, failed := s.sleepEnv(ctx, e, nil, "Sleeping: the environment's lifetime ended. Extend it to wake it")
		l.State, l.Note = envs.LifeExpired, fmt.Sprintf("Expired %s (%s) and was put to sleep. Extend it to wake it.", t.Format("Jan 2 15:04 MST"), why)
		if len(failed) > 0 {
			l.Note += " Not everything stopped: " + joinFailures(failed)
		}
		if err := s.st.Tx(ctx, func(tx store.Tx) error {
			if err := putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l); err != nil {
				return err
			}
			return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.expired", EnvironmentID: e.ID, Text: e.Name + " expired and was put to sleep", Message: why}))
		}); err != nil {
			return err
		}
		s.auditQuiet(ctx, audit.Entry{Action: "environment.expired", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: wsID, ProjectID: e.ProjectID, Meta: l})
		s.lifeNotify(ctx, notify.Notification{Event: "environment.expired", Severity: notify.Info, Title: e.Name + " expired and is asleep",
			Body: "Its volumes and settings are kept. Extend its lifetime to wake it.", ProjectID: e.ProjectID, EnvironmentID: e.ID, Link: envPath(e) + "?lifetime=extend"})
		return nil
	}
	if l.FinalBackup && s.backups != nil {
		// Dumps run inside the database, so a sleeping one is woken first.
		if starting, failed := s.wakeEnv(ctx, e, nil); len(starting)+len(failed) > 0 {
			return s.blockDelete(ctx, e, l, "it could not be woken for its final backups: "+joinFailures(append(failed, starting...)))
		}
		pols, err := s.backups.PoliciesFor(ctx, e.ID)
		if err != nil {
			return err
		}
		l.Backups = nil
		for _, rp := range pols {
			b, _, err := s.backups.BackupNow(ctx, backup.Request{EnvironmentID: e.ID, ResourceID: rp.ResourceID, Trigger: "lifetime", Note: "Final backup before the environment's lifetime ended"})
			if err != nil {
				return s.blockDelete(ctx, e, l, fmt.Sprintf("the final backup of %s could not start: %v", rp.ResourceName, err))
			}
			l.Backups = append(l.Backups, b.ID)
		}
		l.State, l.Note = envs.LifeBackingUp, fmt.Sprintf("Expired (%s): taking %d final backups before deleting.", why, len(l.Backups))
		return s.st.Tx(ctx, func(tx store.Tx) error {
			if err := putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l); err != nil {
				return err
			}
			if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.expired", EnvironmentID: e.ID, Text: e.Name + " expired: final backups before deletion", Message: why})); err != nil {
				return err
			}
			return s.bookLifeDelete(ctx, tx, e.ID, setLifePoll.Get(s.cfg, config.Instance))
		})
	}
	return s.teardownExpired(ctx, e, l, wsID, why)
}

// teardownExpired stops every service and books the deletion after the grace period (a preview closes through core/previews).
func (s *Server) teardownExpired(ctx context.Context, e *domain.Environment, l *envs.Lifetime, wsID, why string) error {
	grace := setLifeGrace.Get(s.cfg, config.Instance)
	l.State = envs.LifeDeleting
	l.Note = fmt.Sprintf("Expired (%s): services stopped; deleted at %s.", why, time.Now().Add(grace).UTC().Format("Jan 2 15:04 MST"))
	if s.isPreview(ctx, e.ID) && s.previews != nil {
		if err := s.previews.Close(ctx, e.ID, "Lifetime ended"); err != nil {
			return err
		}
		if err := s.st.Tx(ctx, func(tx store.Tx) error { return putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l) }); err != nil {
			return err
		}
	} else if err := s.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		for _, id := range sortedKeys(head.Document.Resources) {
			if err := s.deploy.Teardown(ctx, tx, e.ID, id); err != nil {
				return err
			}
		}
		if err := putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.expired", EnvironmentID: e.ID, Text: "Deleting " + e.Name + ": its lifetime ended", Message: l.Note})); err != nil {
			return err
		}
		return s.bookLifeDelete(ctx, tx, e.ID, grace)
	}); err != nil {
		return err
	}
	s.auditQuiet(ctx, audit.Entry{Action: "environment.expired", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: wsID, ProjectID: e.ProjectID, Meta: l})
	s.lifeNotify(ctx, notify.Notification{Event: "environment.expired", Severity: notify.Info, Title: e.Name + " expired and is being deleted",
		Body: l.Note, ProjectID: e.ProjectID, EnvironmentID: e.ID, Link: envPath(e)})
	return nil
}

func (s *Server) blockDelete(ctx context.Context, e *domain.Environment, l *envs.Lifetime, why string) error {
	l.State = envs.LifeBlocked
	l.Note = "Not deleted: " + why + ". Fix it, then Expire now to retry, or Extend to keep the environment."
	s.lifeNotify(ctx, notify.Notification{Event: "environment.delete_blocked", Severity: notify.Critical, Title: e.Name + " was not deleted",
		Body: l.Note, ProjectID: e.ProjectID, EnvironmentID: e.ID, Link: envPath(e) + "?lifetime=1"})
	return s.st.Tx(ctx, func(tx store.Tx) error { return putEnvRecord(ctx, tx, envs.RecordLifetime, e.ID, e.ProjectID, e.ID, l) })
}

func (s *Server) bookLifeDelete(ctx context.Context, ops store.Ops, envID string, after time.Duration) error {
	at := time.Now().Add(after)
	_, err := jobs.Enqueue(ctx, ops, s.cfg, jobLifeDelete, envArgs{EnvironmentID: envID},
		jobs.UniqueKey("envs:lifedel:"+envID+":"+strconv.FormatInt(at.UnixNano(), 10)), jobs.At(at))
	return err
}

// lifeDeleteJob advances a deletion: final backups → teardown → delete.
func (s *Server) lifeDeleteJob(ctx context.Context, job *domain.Job) error {
	var a envArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ctx = store.WithActor(ctx, "system")
	l, err := getRecord[envs.Lifetime](ctx, s.st, envs.RecordLifetime, a.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // extended or removed meanwhile
	} else if err != nil {
		return err
	}
	e, err := s.st.GetEnvironment(ctx, a.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return s.st.DeleteRecord(ctx, envs.RecordLifetime, a.EnvironmentID)
	} else if err != nil {
		return err
	}
	prj, _ := s.st.GetProject(ctx, e.ProjectID)
	wsID := ""
	if prj != nil {
		wsID = prj.WorkspaceID
	}
	switch l.State {
	case envs.LifeBackingUp:
		bs, err := s.st.GetBackups(ctx, l.Backups)
		if err != nil {
			return err
		}
		done := 0
		for _, id := range l.Backups {
			b := bs[id]
			switch {
			case b == nil:
				return s.blockDelete(ctx, e, l, "final backup "+id+" disappeared")
			case b.State == store.BackupFailed:
				return s.blockDelete(ctx, e, l, "final backup "+id+" failed (kild backup logs "+id+")")
			case b.State == store.BackupSucceeded:
				done++
			}
		}
		if done == len(l.Backups) {
			return s.teardownExpired(ctx, e, l, wsID, "lifetime ended; final backups taken")
		}
		if l.ExpiredAt != nil && time.Since(*l.ExpiredAt) > setLifeBackupWait.Get(s.cfg, config.Instance) {
			return s.blockDelete(ctx, e, l, "the final backups took longer than envs.lifetime.backup_wait")
		}
		return s.bookLifeDelete(ctx, s.st, e.ID, setLifePoll.Get(s.cfg, config.Instance))
	case envs.LifeDeleting:
		if s.isPreview(ctx, e.ID) {
			return nil // core/previews deletes it after its own grace period
		}
		err := s.st.Tx(ctx, func(tx store.Tx) error {
			for _, k := range []string{envs.RecordLifetime, envs.RecordSleep, deploy.RecordOwnCache} {
				if err := tx.DeleteRecord(ctx, k, e.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
			return tx.DeleteEnvironment(ctx, e.ID)
		})
		if err != nil {
			return err
		}
		s.auditQuiet(ctx, audit.Entry{Action: "environment.deleted", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: wsID, ProjectID: e.ProjectID,
			Meta: map[string]any{"reason": "lifetime ended", "lifetime": l}})
		s.lifeNotify(ctx, notify.Notification{Event: "environment.expired", Severity: notify.Info, Title: e.Name + " was deleted",
			Body: "Its lifetime ended. " + map[bool]string{true: "Its final backups are kept in Backups.", false: ""}[len(l.Backups) > 0], ProjectID: e.ProjectID})
	}
	return nil
}
