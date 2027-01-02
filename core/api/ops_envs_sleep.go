package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

// Sleep schedules (docs/17 "Sleep schedules"; design notes in
// core/envs/sleep_schedule.go). The reconciler is level-triggered: every
// tick compares what the schedule wants with what the environment is.
// Asleep → sleep every active deployment not excluded and not yet put to
// sleep in this sleep period (so one woken by a request stays up); awake
// after a sleep period → wake exactly what the schedule put to sleep.

// SleepView is an environment's schedule with what it means right now.
type SleepView struct {
	Schedule   *envs.SleepSchedule `json:"schedule" doc:"The schedule (a disabled default when none is set)."`
	Awake      bool                `json:"awake" doc:"Whether the schedule wants the environment awake now."`
	NextChange *time.Time          `json:"nextChange,omitempty" doc:"When it next sleeps or wakes (within envs.sleep.next_change_horizon)."`
	Sleeping   int                 `json:"sleeping" doc:"Deployments sleeping now (by the schedule, idle sleep or by hand)."`
}

type sleepIn struct {
	ID   string `path:"id"`
	Body struct {
		Enabled       bool          `json:"enabled"`
		TimeZone      string        `json:"timeZone" maxLength:"64" doc:"IANA name, e.g. Europe/Rome. Empty: UTC."`
		Windows       []envs.Window `json:"windows" maxItems:"28" doc:"When the environment is awake."`
		Exclude       []string      `json:"exclude,omitempty" maxItems:"500" doc:"Resource ids never put to sleep."`
		WakeOnRequest []string      `json:"wakeOnRequest,omitempty" maxItems:"500" doc:"Resource ids a request may wake during sleep hours."`
	}
}

func (s *Server) registerEnvsSleep() {
	tags := []string{"Environments"}

	huma.Register(s.api, huma.Operation{OperationID: "get-sleep-schedule", Method: http.MethodGet, Path: "/v1/environments/{id}/sleep-schedule", Tags: tags,
		Summary: "An environment's sleep schedule", Description: "When it is awake, per-service exclusions and wake-on-request, and whether it is asleep now."},
		func(ctx context.Context, in *idPath) (*struct{ Body *SleepView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.sleepView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *SleepView }{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "put-sleep-schedule", Method: http.MethodPut, Path: "/v1/environments/{id}/sleep-schedule", Tags: tags,
		Summary: "Set the sleep schedule",
		Description: "Outside every awake window the environment's services and databases stop (volumes and data stay); databases stop last and start first. " +
			"Takes effect within envs.life.tick. Disable it to wake everything the schedule put to sleep."},
		func(ctx context.Context, in *sleepIn) (*struct{ Body *SleepView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, prj, err := s.Authz.Env(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var before *envs.SleepSchedule
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				sch, err := getRecord[envs.SleepSchedule](ctx, tx, envs.RecordSleep, e.ID)
				if errors.Is(err, store.ErrNotFound) {
					sch = &envs.SleepSchedule{EnvironmentID: e.ID, ProjectID: e.ProjectID}
				} else if err != nil {
					return err
				}
				prev := *sch
				before = &prev
				b := in.Body
				sch.Enabled, sch.TimeZone, sch.Windows = b.Enabled, strings.TrimSpace(b.TimeZone), b.Windows
				sch.Exclude, sch.WakeOnRequest = nonNil(b.Exclude), nonNil(b.WakeOnRequest)
				for i := range sch.Windows {
					for j, d := range sch.Windows[i].Days {
						sch.Windows[i].Days[j] = strings.ToLower(strings.TrimSpace(d))
					}
				}
				if err := sch.Validate(); err != nil {
					return problem(http.StatusUnprocessableEntity, "bad_schedule", "The schedule is not valid", err.Error())
				}
				if err := putEnvRecord(ctx, tx, envs.RecordSleep, e.ID, e.ProjectID, e.ID, sch); err != nil {
					return err
				}
				text := "Turned the sleep schedule off for " + e.Name
				if sch.Enabled {
					text = "Set the sleep schedule of " + e.Name + ": awake " + describeWindows(sch)
				}
				if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.sleep_schedule", EnvironmentID: e.ID, Text: text})); err != nil {
					return err
				}
				// No unique key: a job that runs has read the schedule as it was, and with one this edit would get none of its own.
				_, err = jobs.Enqueue(ctx, tx, s.cfg, jobEnvSleepNow, envArgs{EnvironmentID: e.ID}, jobs.MaxAttempts(3))
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "environment.sleep_schedule_set", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: prj.WorkspaceID, ProjectID: e.ProjectID, Before: before})
			v, err := s.sleepView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *SleepView }{v}, nil
		})

	type wakeIn struct {
		ID   string `path:"id"`
		Body struct {
			Hours int `json:"hours,omitempty" minimum:"0" maximum:"720" doc:"Keep it awake this long despite the schedule. 0 = envs.sleep.wake_hours."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "wake-environment", Method: http.MethodPost, Path: "/v1/environments/{id}/wake", Tags: tags,
		Summary: "Wake an environment now",
		Description: "Wakes every sleeping service and database (databases first) and, when it has a sleep schedule, keeps it awake for hours. " +
			"Returns at once; the services come up within seconds and the environment's live topic shows them."},
		func(ctx context.Context, in *wakeIn) (*struct{ Body *SleepView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			hours := in.Body.Hours
			if hours <= 0 {
				hours = setSleepWakeHours.Get(s.cfg, s.envChain(ctx, e))
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.travelling(ctx, tx, e.ID, ""); err != nil { // D379
					return err
				}
				sch, err := getRecord[envs.SleepSchedule](ctx, tx, envs.RecordSleep, e.ID)
				if err == nil && sch.Enabled {
					until := time.Now().Add(time.Duration(hours) * time.Hour).UTC()
					sch.WakeUntil = &until
					if err := putEnvRecord(ctx, tx, envs.RecordSleep, e.ID, e.ProjectID, e.ID, sch); err != nil {
						return err
					}
				} else if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.woken", EnvironmentID: e.ID,
					Text: fmt.Sprintf("Woke %s", e.Name), Message: fmt.Sprintf("Kept awake for %d h despite its schedule", hours)})); err != nil {
					return err
				}
				_, err = jobs.Enqueue(ctx, tx, s.cfg, jobEnvSleepNow, envArgs{EnvironmentID: e.ID, WakeAll: true, By: store.Actor(ctx)}, jobs.UniqueKey("envs:wake:"+e.ID), jobs.MaxAttempts(3))
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.sleepView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *SleepView }{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "sleep-environment", Method: http.MethodPost, Path: "/v1/environments/{id}/sleep", Tags: tags,
		Summary: "Put an environment to sleep now",
		Description: "Every running service and database stops (dependents first, databases last); volumes, variables and deployments stay. " +
			"Each wakes on its next request, or all at once with POST /wake. A Start override of its schedule ends."},
		func(ctx context.Context, in *idPath) (*struct{ Body *SleepView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.travelling(ctx, tx, e.ID, ""); err != nil { // D379
					return err
				}
				if sch, err := getRecord[envs.SleepSchedule](ctx, tx, envs.RecordSleep, e.ID); err == nil && sch.WakeUntil != nil {
					sch.WakeUntil = nil
					if err := putEnvRecord(ctx, tx, envs.RecordSleep, e.ID, e.ProjectID, e.ID, sch); err != nil {
						return err
					}
				}
				if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.slept", EnvironmentID: e.ID, Text: "Put " + e.Name + " to sleep"})); err != nil {
					return err
				}
				_, err := jobs.Enqueue(ctx, tx, s.cfg, jobEnvSleepNow, envArgs{EnvironmentID: e.ID, SleepAll: true, By: store.Actor(ctx)}, jobs.UniqueKey("envs:sleepall:"+e.ID), jobs.MaxAttempts(3))
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.sleepView(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *SleepView }{v}, nil
		})
}

func (s *Server) sleepView(ctx context.Context, e *domain.Environment) (*SleepView, error) {
	sch, err := getRecord[envs.SleepSchedule](ctx, s.st, envs.RecordSleep, e.ID)
	if errors.Is(err, store.ErrNotFound) {
		sch = &envs.SleepSchedule{EnvironmentID: e.ID, ProjectID: e.ProjectID, TimeZone: "UTC",
			Windows: []envs.Window{{Days: []string{"mon", "tue", "wed", "thu", "fri"}, Wake: "08:00", Sleep: "20:00"}}}
	} else if err != nil {
		return nil, err
	}
	sch.Exclude, sch.WakeOnRequest = nonNil(sch.Exclude), nonNil(sch.WakeOnRequest)
	now := time.Now()
	v := &SleepView{Schedule: sch, Awake: sch.Awake(now)}
	if sch.Enabled {
		if t := sch.NextChange(now, setSleepHorizon.Get(s.cfg, config.Instance)); !t.IsZero() {
			v.NextChange = &t
		}
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range serving {
		if d.State == domain.DeploySleeping {
			v.Sleeping++
		}
	}
	return v, nil
}

func describeWindows(sch *envs.SleepSchedule) string {
	parts := make([]string, 0, len(sch.Windows))
	for _, w := range sch.Windows {
		parts = append(parts, fmt.Sprintf("%s %s–%s", strings.Join(w.Days, ","), w.Wake, w.Sleep))
	}
	return strings.Join(parts, "; ") + " (" + firstNonEmpty(sch.TimeZone, "UTC") + ")"
}

type envArgs struct {
	EnvironmentID string `json:"environmentId"`
	WakeAll       bool   `json:"wakeAll,omitempty"`  // Start: every sleeping deployment, schedule or not
	SleepAll      bool   `json:"sleepAll,omitempty"` // Sleep now
	By            string `json:"by,omitempty"`       // who asked for either
}

func (s *Server) envSleepNowJob(ctx context.Context, job *domain.Job) error {
	var a envArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ctx = store.WithActor(ctx, "system")
	asked := store.WithActor(ctx, firstNonEmpty(a.By, "system"))
	e, err := s.st.GetEnvironment(ctx, a.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	switch {
	case a.SleepAll:
		if err := s.lifeGate(ctx, e, "sleep"); err != nil {
			return err
		}
		if _, failed := s.sleepEnv(asked, e, nil, "Sleeping: the environment was put to sleep. The next request wakes it"); len(failed) > 0 {
			return errors.New(joinFailures(failed))
		}
		return nil
	case a.WakeAll:
		if err := s.lifeGate(ctx, e, "wake"); err != nil {
			return err
		}
		if _, failed := s.wakeEnv(asked, e, nil); len(failed) > 0 {
			return errors.New(joinFailures(failed))
		}
	}
	l, _ := s.sleepTurns.LoadOrStore(e.ID, &sync.Mutex{})
	turn := l.(*sync.Mutex) // the edit before this one goes first: only then is it known what it put to sleep
	_ = jobs.Aside(ctx, func() error { turn.Lock(); return nil })
	defer turn.Unlock()
	return s.reconcileSleep(ctx, time.Now(), e.ID)
}

// reconcileSleep brings every scheduled environment (or only envID) to what its schedule wants at now.
func (s *Server) reconcileSleep(ctx context.Context, now time.Time, envID string) error {
	var list []*envs.SleepSchedule
	if envID != "" {
		sch, err := getRecord[envs.SleepSchedule](ctx, s.st, envs.RecordSleep, envID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		list = []*envs.SleepSchedule{sch}
	} else {
		var err error
		if list, err = listRecords[envs.SleepSchedule](ctx, s.st, envs.RecordSleep); err != nil {
			return err
		}
	}
	var errs []error
	for _, sch := range list {
		if err := s.reconcileOne(ctx, now, sch); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sch.EnvironmentID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) reconcileOne(ctx context.Context, now time.Time, sch *envs.SleepSchedule) error {
	awake := sch.Awake(now)
	if awake && !sch.Asleep {
		return nil // nothing to do: the common case costs no query
	}
	e, err := s.st.GetEnvironment(ctx, sch.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return s.st.DeleteRecord(ctx, envs.RecordSleep, sch.EnvironmentID)
	} else if err != nil {
		return err
	}
	changed := false
	var failed []string
	next := "The schedule retries on every check (envs.life.tick); fix the service, or exclude it from the schedule."
	if !awake {
		if err := s.lifeGate(ctx, e, "sleep"); err != nil {
			return err
		}
		if !sch.Asleep {
			sch.Asleep, sch.Slept, changed = true, nil, true
			t := now.UTC()
			sch.ChangedAt = &t
		}
		slept, f := s.sleepEnv(ctx, e, func(resID string, d *domain.Deployment) bool {
			return slices.Contains(sch.Exclude, resID) || slices.Contains(sch.Slept, d.ID) ||
				s.deploy.IsBusy(d.ID) && s.deploy.PausesNow(ctx, d) // a backup woke it (ThawWhile): once that is over
		}, "Sleeping on the environment's schedule. The schedule or Start wakes it")
		failed = f
		if len(slept) > 0 {
			sch.Slept, changed = append(sch.Slept, slept...), true
		}
	} else {
		if err := s.lifeGate(ctx, e, "wake"); err != nil {
			return err
		}
		_, failed = s.wakeEnv(ctx, e, nonNil(sch.Slept))
		next = "Its deploy logs say why. The next request to it tries again, and so does Try again in its panel."
		t := now.UTC()
		sch.Asleep, sch.Slept, sch.ChangedAt, changed = false, nil, &t, true
	}
	lastErr := ""
	if len(failed) > 0 {
		lastErr = joinFailures(failed) + ". " + next
	}
	if lastErr != sch.LastError {
		if lastErr != "" {
			s.lifeNotify(ctx, notify.Notification{Event: "environment.schedule_failed", Severity: notify.Warning, Title: "Sleep schedule of " + e.Name + " failed",
				Body: lastErr, ProjectID: e.ProjectID, EnvironmentID: e.ID, Link: envPath(e), DedupKey: "envs.sleep:" + e.ID})
		}
		sch.LastError, changed = lastErr, true
	}
	if !changed {
		return nil
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		// Keep edits made meanwhile (windows, WakeUntil): only the reconciler's own fields change.
		cur, err := getRecord[envs.SleepSchedule](ctx, tx, envs.RecordSleep, e.ID)
		if err != nil {
			return err
		}
		cur.Asleep, cur.Slept, cur.ChangedAt, cur.LastError = sch.Asleep, sch.Slept, sch.ChangedAt, sch.LastError
		return putEnvRecord(ctx, tx, envs.RecordSleep, e.ID, e.ProjectID, e.ID, cur)
	})
}

// wakeHint tells a client of a scheduled-asleep service how to get it back.
func wakeHint(sch *envs.SleepSchedule) string {
	return "It wakes on schedule, with Start in the dashboard, or with POST /v1/environments/" + sch.EnvironmentID + "/wake"
}

// sleepWakeGuard refuses a request's wake of a service the schedule keeps
// asleep, unless the schedule allows wake-on-request for it.
func (s *Server) sleepWakeGuard(ctx context.Context, envID, resID string) error {
	sch, err := getRecord[envs.SleepSchedule](ctx, s.st, envs.RecordSleep, envID)
	if err != nil || !sch.Enabled || !sch.Asleep || sch.Awake(time.Now()) || slices.Contains(sch.WakeOnRequest, resID) || slices.Contains(sch.Exclude, resID) {
		return nil // no schedule, or it allows the wake: fail open, a missing record must never strand a service
	}
	return &activator.Failure{Reason: "schedule", Visitor: "It sleeps on a schedule and wakes by itself when that says so.",
		Err: fmt.Errorf("this service is asleep on its environment's sleep schedule and does not wake on requests. %s, or allow wake-on-request for it in the schedule", wakeHint(sch))}
}

// thawForBackup wakes a paused service for a backup. After one in its sleep
// hours it goes back to sleep: the schedule leaves alone what woke up in them,
// so it would stay awake until morning.
func (s *Server) thawForBackup(ctx context.Context, d *domain.Deployment) (*domain.Deployment, error) {
	if !backup.InRun(ctx) {
		return s.deploy.Thaw(ctx, d)
	}
	return s.deploy.ThawWhile(ctx, d, func(ctx context.Context, d *domain.Deployment) {
		sch, err := getRecord[envs.SleepSchedule](ctx, s.st, envs.RecordSleep, d.EnvironmentID)
		if err != nil || !sch.Asleep || sch.Awake(time.Now()) || !slices.Contains(sch.Slept, d.ID) {
			return // the idle check or the schedule puts it to sleep, or nobody
		}
		if err := s.deploy.Sleep(ctx, d, "Sleeping: a backup had woken it. The schedule or Start wakes it"); err != nil {
			s.log.Warn("put a service back to sleep after its backup", "deployment", d.ID, "err", err)
		}
	})
}

// wakeLink is where a visitor whom Kild Access signed in with their Kild account
// reads why a service did not wake (deploy.WakeLink, D373): its deployment's
// logs in the dashboard. Nobody else gets it, nor somebody without access.
func (s *Server) wakeLink(ctx context.Context, userID, projectID, envID, resID, depID string) string {
	base := notify.DashboardURL(s.cfg)
	if base == "" {
		return ""
	}
	u, err := s.st.GetUser(ctx, userID)
	if err != nil || !s.can(ctx, &auth.Principal{User: u}, authz.Read, envID) {
		return ""
	}
	return base + "/p/" + url.PathEscape(projectID) + "/e/" + url.PathEscape(envID) + "?" + url.Values{"sel": {resID}, "dep": {depID + ":runtime"}}.Encode()
}
