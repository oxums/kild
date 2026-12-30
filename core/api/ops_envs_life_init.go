package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

// envlife (P2b, docs/26-p2b-build.md): database branching
// (ops_envs_branch.go), environment history (ops_envs_history.go),
// lifetimes (ops_envs_lifetime.go) and sleep schedules (ops_envs_sleep.go).
// This file holds what they share: settings, the reconciler tick, record
// helpers, whole-environment sleep and wake, and the deploy gates seam.

var (
	lifeGroup   = config.GroupOf("Environment lifetimes and sleep")
	branchGroup = config.GroupOf("Database branching")
	lifeScoped  = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)
	lifeProject = config.In(config.ScopeWorkspace, config.ScopeProject)
)

var (
	setLifeTick = config.NewDuration("envs.life.tick", time.Minute, lifeGroup, config.UnitOf("ms"), config.Range(5_000, 3_600_000), config.IsAdvanced(),
		config.Desc("Schedule and lifetime check interval", "How often sleep schedules and lifetimes are checked. A schedule acts within this long of its time."))
	setLifeWarn = config.NewDuration("envs.lifetime.warn_before", 24*time.Hour, lifeScoped, lifeGroup, config.UnitOf("ms"), config.Range(0, 30*24*3_600_000),
		config.Desc("Expiry warning", "How long before an environment expires its people are notified, with an Extend action. 0 = no warning."))
	setLifeGrace = config.NewDuration("envs.lifetime.delete_grace", 10*time.Minute, lifeGroup, config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("Deletion grace period", "Between stopping an expired environment's services and deleting it; extending in this time is refused, so it is the last chance to look at its logs."))
	setLifeBackupWait = config.NewDuration("envs.lifetime.backup_wait", 6*time.Hour, lifeGroup, config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000),
		config.Desc("Final backup wait", "How long deletion waits for the final backups. Past it, deletion stops and the environment stays."))
	setLifePoll = config.NewDuration("envs.life.poll", 30*time.Second, lifeGroup, config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced(),
		config.Desc("Progress check interval", "How often waiting steps (final backups, a branched database coming up) are checked."))
	setLifePRDays = config.NewInt("envs.lifetime.pr_idle_days", 7, lifeProject, lifeGroup, config.Range(0, 3650), config.UnitOf("days"),
		config.Desc("PR environments: expire after idle days", "A PR environment with no lifetime of its own expires after this many days without deploys or traffic (Heroku's stale review apps). 0 = never."))
	setLifePRAction = config.NewEnum("envs.lifetime.pr_action", envs.ExpireSleep, []string{envs.ExpireSleep, envs.ExpireDelete}, lifeProject, lifeGroup,
		config.Desc("PR environments: on expiry", "sleep keeps everything and wakes on request; delete removes the environment (the pull request can open a new one)."))
	setLifeExtendDays = config.NewInt("envs.lifetime.extend_days", 7, lifeScoped, lifeGroup, config.Range(1, 3650), config.UnitOf("days"), config.ClientVisible(),
		config.Desc("Extend by", "Days the Extend action adds when no number is given (the warning's button)."))
	setSleepWakeHours = config.NewInt("envs.sleep.wake_hours", 2, lifeScoped, lifeGroup, config.Range(1, 720), config.UnitOf("hours"), config.ClientVisible(),
		config.Desc("Start keeps it awake for", "Hours Start keeps a scheduled environment awake when no number is given."))
	setSleepHorizon = config.NewDuration("envs.sleep.next_change_horizon", 8*24*time.Hour, lifeGroup, config.UnitOf("ms"), config.Range(3_600_000, 62*24*3_600_000), config.IsAdvanced(),
		config.Desc("Next change look-ahead", "How far ahead the next sleep or wake time is searched for display."))
	setHistoryDeployScan = config.NewInt("envs.history.deployment_scan", 500, config.Range(10, 100_000), config.IsAdvanced(),
		config.Desc("History: deployments read", "How many of an environment's newest deployments the history view reads to show what ran at a past revision."))
)

const (
	jobEnvTick      = "envs.tick"            // self-rebooking: schedules and lifetimes
	jobEnvSleepNow  = "envs.sleep.reconcile" // one environment's schedule, now (after an edit or Start)
	jobLifeDelete   = "envs.lifetime.delete" // final backups, teardown, deletion
	jobBranchFinish = "envs.branch.finish"   // rotate credentials and run the hook once a copy is up
)

func init() {
	for _, t := range []notify.EventType{
		{Name: "environment.expiring", Group: "Environments", Title: "Environment expiring", Description: "An environment's lifetime ends soon; extend it to keep it.", Severity: notify.Warning},
		{Name: "environment.expired", Group: "Environments", Title: "Environment expired", Description: "An environment's lifetime ended: it was put to sleep or is being deleted.", Severity: notify.Info},
		{Name: "environment.delete_blocked", Group: "Environments", Title: "Expired environment kept", Description: "Deleting an expired environment stopped, e.g. a final backup failed.", Severity: notify.Critical},
		{Name: "environment.schedule_failed", Group: "Environments", Title: "Sleep schedule failed", Description: "A sleep schedule could not put an environment to sleep or wake it.", Severity: notify.Warning},
		{Name: "database.branched", Group: "Environments", Title: "Database branched", Description: "A database was copied into another environment.", Severity: notify.Info},
		{Name: "database.branch_failed", Group: "Environments", Title: "Database branch failed", Description: "A database copy, credential rotation or post-copy hook failed.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(t)
	}
}

// registerEnvLife registers envlife's operations, jobs and seams.
func (s *Server) registerEnvLife() {
	if s.jobs != nil {
		s.jobs.Handle(jobEnvTick, s.envTickJob)
		s.jobs.Handle(jobEnvSleepNow, s.envSleepNowJob)
		s.jobs.Handle(jobLifeDelete, s.lifeDeleteJob)
		s.jobs.Handle(jobBranchFinish, s.branchFinishJob)
	}
	s.deploy.SetWakeGuard(s.sleepWakeGuard)
	s.registerEnvsHistory()
	s.registerEnvsLifetime()
	s.registerEnvsSleep()
	s.registerEnvsBranch()
}

// startEnvLife books the first tick (later ticks book each other; an unfinished one is reused).
func (s *Server) startEnvLife(ctx context.Context) {
	if s.jobs == nil {
		return
	}
	if err := s.bookEnvTick(ctx, time.Now()); err != nil {
		s.log.Warn("envlife: first schedule tick not booked; schedules and lifetimes wait for the next restart", "err", err)
	}
}

func (s *Server) bookEnvTick(ctx context.Context, now time.Time) error {
	every := setLifeTick.Get(s.cfg, config.Instance)
	next := now.Truncate(every).Add(every)
	_, err := jobs.Enqueue(ctx, s.st, s.cfg, jobEnvTick, nil, jobs.UniqueKey("envs:tick:"+strconv.FormatInt(next.Unix(), 10)), jobs.At(next), jobs.MaxAttempts(1))
	return err
}

func (s *Server) envTickJob(ctx context.Context, _ *domain.Job) error {
	now := time.Now()
	defer func() { // the chain must not break, whatever this tick did
		if err := s.bookEnvTick(context.WithoutCancel(ctx), now); err != nil {
			s.log.Error("envlife: booking the next tick failed", "err", err)
		}
	}()
	ctx = store.WithActor(ctx, "system")
	return errors.Join(s.reconcileSleep(ctx, now, ""), s.reconcileLifetimes(ctx, now))
}

// ---- records ----

func getRecord[T any](ctx context.Context, ops store.Ops, kind, id string) (*T, error) {
	r, err := ops.GetRecord(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	v := new(T)
	if err := json.Unmarshal(r.Data, v); err != nil {
		return nil, fmt.Errorf("record %s/%s is not readable (%v); delete and set it again", kind, id, err)
	}
	return v, nil
}

func listRecords[T any](ctx context.Context, ops store.Ops, kind string) ([]*T, error) {
	var out []*T
	after := ""
	for {
		page, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kind}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, r := range page.Items {
			v := new(T)
			if json.Unmarshal(r.Data, v) == nil {
				out = append(out, v)
			}
		}
		if page.Next == "" {
			return out, nil
		}
		after = page.Next
	}
}

// putEnvRecord stores v and tells the environment's live topic (event "<kind>.updated").
func putEnvRecord(ctx context.Context, tx store.Tx, kind, id, projectID, envID string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: kind, ID: id, Scope: "project", ScopeID: projectID, Data: raw}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(envID), kind+".updated", envID, v))
}

func (s *Server) lifeNotify(ctx context.Context, n notify.Notification) {
	if s.p2.notify == nil {
		return
	}
	if err := s.p2.notify.Send(context.WithoutCancel(ctx), n); err != nil {
		s.log.Warn("envlife notification not sent", "event", n.Event, "err", err)
	}
}

func envPath(e *domain.Environment) string { return "/p/" + e.ProjectID + "/e/" + e.ID }

// lifeGate asks the deploy gates whether a schedule or lifetime may sleep,
// wake or tear down env now (docs/26 "Deploy gates": one function, no
// re-implemented gate). action: sleep | wake | teardown.
func (s *Server) lifeGate(ctx context.Context, env *domain.Environment, action string) error {
	if err := s.travelling(ctx, s.st, env.ID, ""); err != nil { // D379
		return err
	}
	_ = action // sleep, wake and teardown are scheduled automation: windows can exempt "schedule"
	return s.gates.MayStart(ctx, env.ID, deploy.TriggerSchedule)
}

// ---- whole-environment sleep and wake ----

// sleepEnv puts the environment's active deployments to sleep, dependents
// first and databases last; skip (may be nil) keeps a resource awake. It
// returns the deployments it put to sleep and one line per failure.
func (s *Server) sleepEnv(ctx context.Context, env *domain.Environment, skip func(resID string, d *domain.Deployment) bool, msg string) (slept, failed []string) {
	head, err := s.st.GetRevision(ctx, env.ID, 0)
	if err != nil {
		return nil, []string{err.Error()}
	}
	serving, err := s.st.ServingDeployments(ctx, env.ID)
	if err != nil {
		return nil, []string{err.Error()}
	}
	order := envs.StartOrder(head.Document)
	slices.Reverse(order)
	for _, id := range order {
		d, r := serving[id], head.Document.Resources[id]
		if d == nil || d.State != domain.DeployActive || envs.HasCron(r) || (skip != nil && skip(id, d)) {
			continue
		}
		if err := s.deploy.Sleep(ctx, d, msg); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", r.Name, err))
			continue
		}
		slept = append(slept, d.ID)
	}
	return slept, failed
}

// wakeEnv wakes sleeping deployments of the environment (only those in ids,
// when given), databases first, each waiting until it serves. One that needs
// longer than deploy.sleep.wake_timeout did not fail: it goes on starting.
func (s *Server) wakeEnv(ctx context.Context, env *domain.Environment, ids []string) (starting, failed []string) {
	head, err := s.st.GetRevision(ctx, env.ID, 0)
	if err != nil {
		return nil, []string{err.Error()}
	}
	serving, err := s.st.ServingDeployments(ctx, env.ID)
	if err != nil {
		return nil, []string{err.Error()}
	}
	for _, id := range envs.StartOrder(head.Document) {
		d := serving[id]
		if d == nil || d.State != domain.DeploySleeping || (ids != nil && !slices.Contains(ids, d.ID)) {
			continue
		}
		_, err := s.deploy.WakeNow(ctx, env.ID, id)
		if err == nil {
			continue
		}
		line := fmt.Sprintf("%s: %v", head.Document.Resources[id].Name, err)
		if errors.Is(err, deploy.ErrStillWaking) {
			starting = append(starting, line)
		} else {
			failed = append(failed, line)
		}
	}
	return starting, failed
}

func joinFailures(failed []string) string {
	if len(failed) == 0 {
		return ""
	}
	return strings.Join(failed, "; ")
}
