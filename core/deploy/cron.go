package deploy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Cron services (docs/20 "Schedule"): the deployment goes Active as
// "scheduled" without a long-running process; each firing is a durable job
// that runs the image to completion. Firings are sequential per deployment:
// the next one is computed when a run ends, so a run that outlasts its
// interval skips the missed firings instead of piling up (Railway's rule),
// and a server that was down runs a missed firing once when it is back.

var setCronMax = config.NewDuration("deploy.cron.max_runtime", time.Hour,
	config.Desc("Longest scheduled run", "A cron run still going after this long is stopped."), config.UnitOf("ms"), config.Range(1000, 7*24*3_600_000), scoped)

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

// schedule makes a cron deployment the serving one and books its first firing.
func (e *Engine) schedule(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	expr := specOf(snap.Resource).Config.CronSchedule
	next, err := NextRun(expr, time.Now())
	if err != nil {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, fmt.Sprintf("The cron schedule %q is not valid (%v). Use five fields (minute hour day month weekday), e.g. \"0 3 * * *\", or @daily.", expr, err))
		return ferr
	}
	msg := "Scheduled: next run " + next.Format("2006-01-02 15:04 UTC")
	e.logs(d.ResourceID, d.ID, "system", msg)
	overlap := e.overlap(snap, d.EnvironmentID)
	return e.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := e.transitionTx(ctx, tx, d, domain.DeployActive, "", msg); err != nil {
			return err
		}
		list, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
			States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping}}, store.Page{Limit: 100})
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
	_, err := jobs.Enqueue(ctx, tx, e.cfg, JobCron, jobArgs{DeploymentID: depID, At: at.Unix()},
		jobs.UniqueKey("cron:"+depID+":"+strconv.FormatInt(at.Unix(), 10)), jobs.At(at))
	return err
}

// cronJob runs one firing to completion and books the next.
func (e *Engine) cronJob(ctx context.Context, job *domain.Job) error {
	a, err := parseArgs(job)
	if err != nil {
		return err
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
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		e.logs(d.ResourceID, d.ID, "stderr", err.Error())
		return jobs.Permanent(err)
	}
	wid := d.ID + "-cron-" + strconv.FormatInt(a.At, 10)
	net, attID, err := e.attach(ctx, d, &snap, wid, -1)
	if err != nil {
		return err // retried by the job runner
	}
	if attID != "" {
		defer e.detachOne(context.WithoutCancel(ctx), &snap, attID)
	}
	spec := e.workloadSpec(d, &snap, firstOf(d.ImageDigest, snap.Image), env, 0, net)
	spec.WorkloadId = wid
	spec.Labels[LabelCron] = "1"
	spec.Health = nil
	if err := e.leaseMounts(ctx, d, &snap, spec); err != nil {
		e.logs(d.ResourceID, d.ID, "stderr", err.Error())
		return err // retried by the job runner
	}
	started := time.Now()
	e.logs(d.ResourceID, d.ID, "system", "Scheduled run started ("+time.Unix(a.At, 0).UTC().Format("15:04 UTC")+")")
	res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	if err != nil {
		return err // retried by the job runner
	}
	handle := res.Msg.Workload.GetHandle()
	limit := setCronMax.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	var last *containerv1.Workload
	for {
		lr, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID, LabelCron: "1"}}))
		if err != nil && !unavailable(err) {
			return err
		}
		if err == nil {
			for _, w := range lr.Msg.Workloads {
				if w.Handle == handle {
					last = w
				}
			}
		}
		if last != nil && stopped(last) {
			break
		}
		if time.Since(started) > limit {
			e.logs(d.ResourceID, d.ID, "stderr", fmt.Sprintf("Scheduled run still going after %s: stopping it (deploy.cron.max_runtime)", limit))
			_, _ = c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: handle}))
			limit += e.stopGrace(&snap) + time.Minute // then wait for it to exit
		}
		if !sleep(ctx, e.poll(&snap)) {
			return ctx.Err()
		}
	}
	_, _ = c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: handle}))
	text := fmt.Sprintf("Scheduled run finished with exit code %d in %s", last.ExitCode, time.Since(started).Round(time.Second))
	if last.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
		text = "Scheduled run could not start: " + last.Message
	}
	stream := "system"
	if last.ExitCode != 0 || last.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
		stream = "stderr"
	}
	e.logs(d.ResourceID, d.ID, stream, text)
	next, err := NextRun(specOf(snap.Resource).Config.CronSchedule, time.Now())
	if err != nil {
		return jobs.Permanent(err)
	}
	return e.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetDeployment(ctx, d.ID)
		if err != nil || cur.State != domain.DeployActive {
			return err
		}
		cur.Message = text + "; next run " + next.Format("2006-01-02 15:04 UTC")
		if err := tx.UpdateDeploymentProgress(ctx, cur); err != nil {
			return err
		}
		if err := e.bookCron(ctx, tx, d.ID, next); err != nil {
			return err
		}
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", cur)
		if err != nil {
			return err
		}
		evs = append(evs, activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.CronRan, EnvironmentID: d.EnvironmentID,
			ResourceID: d.ResourceID, DeploymentID: d.ID, Revision: d.Revision, ActorID: "system", Text: resName(&snap) + ": " + text}))
		return tx.Emit(evs...)
	})
}
