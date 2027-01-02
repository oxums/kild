package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Cron services (docs/20 "Schedule"): the deployment goes Active as
// "scheduled" without a long-running process; each firing is a durable job
// that runs the image to completion. Semantics follow Kubernetes CronJob:
//
//   - the next firing is booked when a firing starts, so a run that outlasts
//     its interval meets the next firing, and cronOverlap decides
//     (concurrencyPolicy): skip (Forbid, the default and Railway's rule),
//     allow (several at once, up to deploy.cron.max_concurrent) or replace
//     (stop the running one, start the new one);
//   - a firing found late (the server was down) still runs once, unless it is
//     later than deploy.cron.starting_deadline (startingDeadlineSeconds): then
//     it is recorded as missed;
//   - each run is stopped after cronTimeout (activeDeadlineSeconds), or
//     deploy.cron.max_runtime;
//   - Run now starts a manual run at once, outside the schedule and the
//     overlap policy (kubectl create job --from=cronjob).
//
// Every run is a "cron.run" event on the environment's topic (started, then
// finished), which is both the live feed and the history (kept for
// events.retention).

var (
	setCronMax = config.NewDuration("deploy.cron.max_runtime", time.Hour,
		config.Desc("Longest scheduled run", "A cron run still going after this long is stopped, unless the service sets its own timeout."), config.UnitOf("ms"), config.Range(1000, 7*24*3_600_000), scoped)
	setCronDeadline = config.NewDuration("deploy.cron.starting_deadline", 0,
		config.Desc("Late run deadline", "A firing found later than this after its time (the server was down) is recorded as missed instead of run. 0: always run it once."),
		config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), scoped)
	setCronConcurrent = config.NewInt("deploy.cron.max_concurrent", 5,
		config.Desc("Concurrent runs", "With overlap set to allow, at most this many runs of one service at once; further firings are skipped."),
		config.Range(1, 100), scoped)
	setCronHistory = config.NewInt("deploy.cron.history", 50,
		config.Desc("Runs shown in history", "How many recent runs a cron service's history lists."), config.Range(1, 1000), scoped)
)

// CronMaxRuntime is deploy.cron.max_runtime for an environment.
func CronMaxRuntime(cfg *config.Resolver, projectID, envID string) time.Duration {
	return setCronMax.Get(cfg, (&Engine{}).chain(projectID, envID))
}

// cronParser reads five-field crontab(5) schedules with names and @hourly…@yearly descriptors, in UTC.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// NextRun parses a schedule and returns its next firing after t (UTC).
func NextRun(schedule string, t time.Time) (time.Time, error) {
	s, err := cronParser.Parse(strings.TrimSpace(schedule))
	if err != nil {
		return time.Time{}, err
	}
	return s.Next(t.UTC()), nil
}

// NextRuns returns the next n firings after t.
func NextRuns(schedule string, t time.Time, n int) ([]time.Time, error) {
	s, err := cronParser.Parse(strings.TrimSpace(schedule))
	if err != nil {
		return nil, err
	}
	out := make([]time.Time, 0, n)
	for t = t.UTC(); len(out) < n; {
		t = s.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out, nil
}

// CronRun is one run of a cron service (the "cron.run" event payload).
type CronRun struct {
	ID            string     `json:"id" doc:"The run's workload id."`
	EnvironmentID string     `json:"environmentId"`
	ResourceID    string     `json:"resourceId"`
	DeploymentID  string     `json:"deploymentId"`
	Trigger       string     `json:"trigger" enum:"schedule,manual"`
	ScheduledAt   time.Time  `json:"scheduledAt"`
	StartedAt     *time.Time `json:"startedAt,omitempty"`
	FinishedAt    *time.Time `json:"finishedAt,omitempty"`
	Status        string     `json:"status" enum:"running,succeeded,failed,timed_out,skipped,missed"`
	ExitCode      *int32     `json:"exitCode,omitempty"`
	DurationMs    int64      `json:"durationMs,omitempty"`
	Message       string     `json:"message,omitempty"`
	Output        []string   `json:"output,omitempty" doc:"The run's last lines of output (finished runs)."`
}

// EventCronRun is the outbox kind of CronRun events (environment topic).
const EventCronRun = "cron.run"

type cronArgs struct {
	DeploymentID string `json:"deploymentId"`
	At           int64  `json:"at,omitempty"`     // the scheduled time, unix seconds
	Manual       bool   `json:"manual,omitempty"` // Run now: no next firing, no overlap policy
	Nonce        string `json:"nonce,omitempty"`  // manual runs: unique per request
}

// schedule makes a cron deployment the serving one and books its first firing.
func (e *Engine) schedule(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	expr := specOf(snap.Resource).Config.CronSchedule
	next, err := NextRun(expr, time.Now())
	if err != nil {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, fmt.Sprintf("The cron schedule %q is not valid (%v). Use five fields (minute hour day month weekday), e.g. \"0 3 * * *\", or @daily.", expr, err))
		return ferr
	}
	d, ok, err := e.preDeploy(ctx, d, snap)
	if err != nil || !ok {
		return err
	}
	msg := "Scheduled: next run " + next.Format("2006-01-02 15:04 UTC")
	e.logs(d.ResourceID, d.ID, "system", msg)
	overlap := e.overlap(snap, d.EnvironmentID)
	return e.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := e.transitionTx(ctx, tx, d, domain.DeployActive, "", msg); err != nil {
			return err
		}
		list, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
			States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused}}, store.Page{Limit: 100})
		if err != nil {
			return err
		}
		for _, o := range list.Items {
			if o.ID != d.ID {
				if err := e.retire(ctx, tx, o, overlap, "Replaced by "+d.ID); err != nil {
					return err
				}
			}
		}
		return e.bookCron(ctx, tx, d.ID, next)
	})
}

func (e *Engine) bookCron(ctx context.Context, tx store.Tx, depID string, at time.Time) error {
	_, err := jobs.Enqueue(ctx, tx, e.cfg, JobCron, cronArgs{DeploymentID: depID, At: at.Unix()},
		jobs.UniqueKey("cron:"+depID+":"+strconv.FormatInt(at.Unix(), 10)), jobs.At(at))
	return err
}

// ErrNoCron is returned for Run now on a resource without a scheduled deployment.
var ErrNoCron = errors.New("no scheduled deployment")

// cronDeployment is a resource's serving cron deployment.
func (e *Engine) cronDeployment(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID,
		States: []domain.DeploymentState{domain.DeployActive}}, store.Page{Limit: 10})
	if err != nil {
		return nil, err
	}
	for _, d := range list.Items {
		snap := ReadSnapshot(d)
		if strings.TrimSpace(specOf(snap.Resource).Config.CronSchedule) != "" {
			return d, nil
		}
	}
	return nil, fmt.Errorf("%w: %s has no active cron deployment. Set a cron schedule in Settings → Schedule and deploy it first", ErrNoCron, resID)
}

// RunCronNow starts a manual run of a resource's cron deployment (inside tx).
func (e *Engine) RunCronNow(ctx context.Context, tx store.Tx, envID, resID string) (*CronRun, error) {
	d, err := e.cronDeployment(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	nonce := domain.NewID("run")
	if _, err := jobs.Enqueue(ctx, tx, e.cfg, JobCron, cronArgs{DeploymentID: d.ID, At: now.Unix(), Manual: true, Nonce: nonce},
		jobs.UniqueKey("cron-now:"+nonce)); err != nil {
		return nil, err
	}
	return &CronRun{ID: cronWorkloadID(d.ID, now.Unix(), nonce), EnvironmentID: envID, ResourceID: resID, DeploymentID: d.ID,
		Trigger: "manual", ScheduledAt: now.UTC().Truncate(time.Second), Status: "running", Message: "Starting"}, nil
}

// StopCronRun stops a running run of a resource (by run id).
func (e *Engine) StopCronRun(ctx context.Context, envID, resID, runID string) error {
	d, err := e.cronDeployment(ctx, envID, resID)
	if err != nil {
		return err
	}
	snap := ReadSnapshot(d)
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	ws, err := e.cronRuns(ctx, c, d.ID)
	if err != nil {
		return err
	}
	for _, w := range ws {
		if w.WorkloadId == runID {
			e.logs(d.ResourceID, d.ID, "system", logmark.Step("Stopping run "+runID+" (requested)"))
			_, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: uint32(e.stopGrace(d, &snap).Milliseconds())}))
			return err
		}
	}
	return fmt.Errorf("run %s: %w (it already finished)", runID, store.ErrNotFound)
}

func cronWorkloadID(depID string, at int64, nonce string) string {
	id := depID + "-cron-" + strconv.FormatInt(at, 10)
	if nonce != "" {
		id += "-" + strings.TrimPrefix(nonce, "run_")
	}
	return id
}

// cronRuns lists a deployment's cron runs that have not stopped.
func (e *Engine) cronRuns(ctx context.Context, c interface {
	List(context.Context, *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error)
}, depID string) ([]*containerv1.Workload, error) {
	lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: depID, LabelCron: "1"}}))
	if err != nil {
		return nil, err
	}
	var out []*containerv1.Workload
	for _, w := range lr.Msg.Workloads {
		if t := w.Spec.GetLabels()[LabelTask]; (t == "" || t == "cron") && !stopped(w) {
			out = append(out, w)
		}
	}
	return out, nil
}

// begun reports whether a run has a container already: Kild stopped while it ran.
// When it stopped just before that, the run's place is forgotten, and with it its GPU.
func (e *Engine) begun(ctx context.Context, d *domain.Deployment, snap *Snapshot, id string) (bool, error) {
	if _, ok := e.placeOf(id); !ok {
		return false, nil
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return false, err
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID, LabelCron: "1"}}))
	if err != nil || slices.ContainsFunc(res.Msg.Workloads, func(w *containerv1.Workload) bool { return w.WorkloadId == id }) {
		return err == nil, err
	}
	return false, e.forgetPlaces(ctx, d.ID, func(wid string) bool { return wid != id })
}

// cronJob runs one firing to completion (booking the next one first).
func (e *Engine) cronJob(ctx context.Context, job *domain.Job) error {
	var a cronArgs
	if err := json.Unmarshal(job.Args, &a); err != nil || a.DeploymentID == "" {
		return jobs.Permanent(fmt.Errorf("bad cron job args %s: %v", job.Args, err))
	}
	ctx = store.WithActor(ctx, "system")
	d, err := e.st.GetDeployment(ctx, a.DeploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if d.State != domain.DeployActive {
		return nil // replaced or removed since: its schedule ends
	}
	snap := ReadSnapshot(d)
	cfg := specOf(snap.Resource).Config
	chain := e.chain(snap.ProjectID, d.EnvironmentID)
	at := time.Unix(a.At, 0).UTC()
	run := CronRun{ID: cronWorkloadID(d.ID, a.At, a.Nonce), EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, DeploymentID: d.ID,
		Trigger: "schedule", ScheduledAt: at}
	if a.Manual {
		run.Trigger = "manual"
	} else {
		// Book the next firing first: a long run must not delay the schedule.
		next, err := NextRun(cfg.CronSchedule, time.Now())
		if err != nil {
			return jobs.Permanent(err)
		}
		if err := e.st.Tx(ctx, func(tx store.Tx) error { return e.bookCron(ctx, tx, d.ID, next) }); err != nil {
			return err
		}
		begun, err := e.begun(ctx, d, &snap, run.ID)
		if err != nil {
			return err
		}
		if !begun { // else runTask goes on with it, and gives its GPU back in the end
			if dl := setCronDeadline.Get(e.cfg, chain); dl > 0 && time.Since(at) > dl {
				run.Status, run.Message = "missed", fmt.Sprintf("Not run: found %s after its time, past the late run deadline (deploy.cron.starting_deadline %s)", time.Since(at).Round(time.Second), dl)
				e.logs(d.ResourceID, d.ID, "stderr", "Scheduled run "+at.Format("15:04 UTC")+" missed: "+run.Message)
				return e.recordRun(ctx, d, &snap, run, true)
			}
			if skip, err := e.applyOverlap(ctx, d, &snap, cfg, &run); err != nil || skip {
				return err
			}
		}
	}
	limit := setCronMax.Get(e.cfg, chain)
	if cfg.CronTimeout > 0 {
		limit = seconds(cfg.CronTimeout)
	}
	what := "Scheduled run"
	if a.Manual {
		what = "Manual run"
	}
	r, err := e.runTask(ctx, d, &snap, task{ID: run.ID, Kind: "cron", Limit: limit, Started: func(string) {
		now := time.Now().UTC()
		run.StartedAt, run.Status = &now, "running"
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(what+" started ("+at.Format("15:04 UTC")+")"))
		if err := e.recordRun(ctx, d, &snap, run, false); err != nil {
			e.log.Warn("record cron run start", "run", run.ID, "err", err)
		}
	}})
	if errors.Is(err, errTaskOver) {
		return nil
	}
	if errors.Is(err, errTaskSetup) {
		e.logs(d.ResourceID, d.ID, "stderr", err.Error())
		now := time.Now().UTC()
		run.FinishedAt, run.Status, run.Message = &now, "failed", strings.TrimPrefix(err.Error(), errTaskSetup.Error()+": ")
		_ = e.recordRun(ctx, d, &snap, run, true)
		return jobs.Permanent(err)
	}
	if err != nil {
		return err // retried by the job runner, which adopts the run
	}
	now := time.Now().UTC()
	run.FinishedAt, run.DurationMs, run.Output = &now, r.Took.Milliseconds(), r.Tail
	code := r.ExitCode
	run.ExitCode = &code
	switch {
	case r.TimedOut:
		run.Status = "timed_out"
	case r.ok():
		run.Status = "succeeded"
	default:
		run.Status = "failed"
	}
	run.Message = strings.Replace(r.describe("cron"), "The scheduled run", what, 1)
	stream := "system"
	if !r.ok() {
		stream = "stderr"
	}
	e.logs(d.ResourceID, d.ID, stream, run.Message)
	return e.recordRun(ctx, d, &snap, run, true)
}

// applyOverlap enforces cronOverlap against runs still going. skip: this
// firing is recorded as skipped and does not run.
func (e *Engine) applyOverlap(ctx context.Context, d *domain.Deployment, snap *Snapshot, cfg settings, run *CronRun) (bool, error) {
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return false, err
	}
	ws, err := e.cronRuns(ctx, c, d.ID)
	if err != nil {
		return false, err
	}
	var others []*containerv1.Workload
	for _, w := range ws {
		if w.WorkloadId != run.ID {
			others = append(others, w)
		}
	}
	if len(others) == 0 {
		return false, nil
	}
	policy := cfg.CronOverlap
	switch policy {
	case "allow":
		if max := setCronConcurrent.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)); len(others) < max {
			return false, nil
		}
		run.Message = fmt.Sprintf("Skipped: %d runs are already going (deploy.cron.max_concurrent)", len(others))
	case "replace":
		for _, w := range others {
			e.logs(d.ResourceID, d.ID, "system", logmark.Step("Stopping run "+w.WorkloadId+": a new firing replaces it (overlap: replace)"))
			if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: uint32(e.stopGrace(d, snap).Milliseconds())})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
				return false, err
			}
		}
		return false, nil
	default:
		run.Message = "Skipped: the previous run is still going (overlap: skip). Set cronOverlap to allow or replace in Settings → Schedule to change this"
	}
	run.Status = "skipped"
	e.logs(d.ResourceID, d.ID, "system", "Scheduled run "+run.ScheduledAt.Format("15:04 UTC")+" "+strings.ToLower(run.Message[:1])+run.Message[1:])
	return true, e.recordRun(ctx, d, snap, *run, true)
}

// recordRun emits a run's event; finished runs also update the deployment's
// message and the activity feed.
func (e *Engine) recordRun(ctx context.Context, d *domain.Deployment, snap *Snapshot, run CronRun, finished bool) error {
	return e.st.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		evs := []domain.Event{store.NewEvent(ctx, domain.TopicEnv(d.EnvironmentID), EventCronRun, run.ID, run)}
		if finished && run.Status != "running" {
			cur, err := tx.GetDeployment(ctx, d.ID)
			if err != nil {
				return err
			}
			if cur.State == domain.DeployActive {
				cur.Message = run.Message
				if next, err := NextRun(specOf(snap.Resource).Config.CronSchedule, time.Now()); err == nil {
					cur.Message += "; next run " + next.Format("2006-01-02 15:04 UTC")
				}
				if err := tx.UpdateDeploymentProgress(ctx, cur); err != nil {
					return err
				}
				more, err := e.eventsFor(ctx, tx, "deployment.updated", cur)
				if err != nil {
					return err
				}
				evs = append(evs, more...)
			}
			evs = append(evs, activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.CronRan, EnvironmentID: d.EnvironmentID,
				ResourceID: d.ResourceID, DeploymentID: d.ID, Revision: d.Revision, ActorID: "system", Text: resName(snap) + ": " + run.Message}))
		}
		return tx.Emit(evs...)
	})
}

// CronHistory returns a resource's recent runs, newest first (one query over
// the environment's cron.run events; each run's latest event wins).
func (e *Engine) CronHistory(ctx context.Context, projectID, envID, resID string) ([]CronRun, error) {
	limit := setCronHistory.Get(e.cfg, e.chain(projectID, envID))
	seen := map[string]bool{}
	out := []CronRun{}
	var before uint64
	for page := 0; page < 20 && len(out) < limit; page++ {
		evs, err := e.st.EventsBefore(ctx, before, []string{domain.TopicEnv(envID)}, EventCronRun, 500)
		if err != nil {
			return nil, err
		}
		for _, ev := range evs {
			before = ev.Seq
			var r CronRun
			if json.Unmarshal(ev.Payload, &r) != nil || r.ResourceID != resID || seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			out = append(out, r)
		}
		if len(evs) < 500 {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ScheduledAt.After(out[j].ScheduledAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
