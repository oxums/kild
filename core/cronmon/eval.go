package cronmon

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/monitors"
)

// job is what a monitor expects of the job it watches.
type job struct {
	sched      cron.Schedule // nil: every period
	period     time.Duration
	grace      time.Duration
	maxRuntime time.Duration // 0: no limit (timed-out Kild runs still count)
	factor     float64
	minRuns    int
	sample     int
	alertOn    map[string]bool
	since      time.Time // the monitor's creation: due times start here before any run
	kild       bool
}

// maxSteps bounds walking a schedule forward (a minutely job missed for a week is 10080 steps).
const maxSteps = 20_000

func (j job) next(t time.Time) time.Time {
	if j.sched != nil {
		return j.sched.Next(t)
	}
	return t.Add(j.period)
}

// dueBefore returns the latest due time after base that is not after t (zero when none).
func (j job) dueBefore(base, t time.Time) time.Time {
	var last time.Time
	for f, i := j.next(base), 0; !f.IsZero() && !f.After(t) && i < maxSteps; f, i = j.next(f), i+1 {
		last = f
	}
	return last
}

func fmtT(t time.Time) string { return t.UTC().Format("Jan 2 15:04 UTC") }

func fmtD(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return d.Round(time.Minute).String()
	case d >= time.Minute:
		return d.Round(time.Second).String()
	}
	return d.Round(100 * time.Millisecond).String()
}

// annotate fills each run's problems (runs newest first).
func (j job) annotate(runs []Run, now time.Time) {
	for i := range runs {
		r := &runs[i]
		r.Problems = nil
		switch r.Status {
		case "missed", "skipped":
			r.Problems = append(r.Problems, "missed")
			continue
		case "failed":
			r.Problems = append(r.Problems, "failed")
		case "timed_out":
			r.Problems = append(r.Problems, "overrun")
		}
		if r.StartedAt != nil {
			due := r.ScheduledAt
			if due == nil && !j.kild {
				base := j.since
				for _, o := range runs[i+1:] {
					if o.StartedAt != nil {
						base = *o.StartedAt
						break
					}
				}
				if d := j.dueBefore(base, *r.StartedAt); !d.IsZero() {
					due = &d
				}
			}
			if due != nil && r.Trigger != "manual" {
				if late := r.StartedAt.Sub(*due); late > j.grace {
					r.LateMs = late.Milliseconds()
					r.Problems = append(r.Problems, "late")
				}
			}
		}
		took := time.Duration(r.DurationMs) * time.Millisecond
		if r.Status == "running" && r.StartedAt != nil {
			took = now.Sub(*r.StartedAt)
		}
		if j.maxRuntime > 0 && took > j.maxRuntime && !slices.Contains(r.Problems, "overrun") {
			r.Problems = append(r.Problems, "overrun")
		}
		if r.Status == "succeeded" {
			if usual, ok := j.usual(runs[i+1:]); ok && float64(took) > j.factor*float64(usual) {
				r.Problems = append(r.Problems, "unusual")
				if r.Message == "" {
					r.Message = fmt.Sprintf("Took %s, %.1f× the usual %s", fmtD(took), float64(took)/float64(usual), fmtD(usual))
				}
			}
		}
	}
}

// usual is the median duration of the most recent successful runs in older.
func (j job) usual(older []Run) (time.Duration, bool) {
	var ds []int64
	for _, r := range older {
		if r.Status == "succeeded" && r.DurationMs > 0 {
			ds = append(ds, r.DurationMs)
			if len(ds) == j.sample {
				break
			}
		}
	}
	if len(ds) < j.minRuns {
		return 0, false
	}
	sort.Slice(ds, func(a, b int) bool { return ds[a] < ds[b] })
	m := ds[len(ds)/2]
	if len(ds)%2 == 0 {
		m = (ds[len(ds)/2-1] + ds[len(ds)/2]) / 2
	}
	return time.Duration(m) * time.Millisecond, true
}

// assess is the job's status now (runs newest first, annotated).
func (j job) assess(runs []Run, now time.Time) Status {
	// The newest scheduled (not manual) run sets when the next one is due.
	base := j.since
	for _, r := range runs {
		if r.Trigger == "manual" {
			continue
		}
		if r.ScheduledAt != nil {
			base = *r.ScheduledAt
		} else if r.StartedAt != nil {
			base = *r.StartedAt
		}
		break
	}
	due := j.next(base)
	st := Status{State: "new", Message: "No run seen yet."}
	if !due.IsZero() {
		if next := j.next(now); !next.IsZero() {
			st.NextAt = &next
		}
	}
	if len(runs) > 0 {
		last := runs[0]
		st.LastRun = &last
		st.State, st.Message = "up", "The last run was fine."
	}
	switch {
	case !due.IsZero() && now.After(due.Add(j.grace)):
		st.State, st.Problem = "down", "missed"
		st.Message = fmt.Sprintf("Missed: the run due %s has not started (%s overdue, grace %s).", fmtT(due), fmtD(now.Sub(due)), fmtD(j.grace))
		if j.kild {
			st.Message += " Check the service's deploy logs, or use Run now."
		} else {
			st.Message += " Check that the job still runs and calls its ping URL."
		}
		return st
	case len(runs) > 0 && runs[0].Status == "running" && slices.Contains(runs[0].Problems, "overrun"):
		st.State, st.Problem = "down", "overrun"
		st.Message = fmt.Sprintf("Running for %s, longer than its %s limit.", fmtD(now.Sub(*runs[0].StartedAt)), fmtD(j.maxRuntime))
		return st
	case len(runs) > 0 && runs[0].Status == "running":
		st.State, st.Message = "running", "Running since "+fmtT(*runs[0].StartedAt)+"."
	case !due.IsZero() && now.After(due):
		st.State = "late"
		st.Message = fmt.Sprintf("Late: due %s; alerts as missed after the %s grace time.", fmtT(due), fmtD(j.grace))
	}
	// A problem of the newest finished run holds until a later run finishes
	// fine (a new run starting, or the next one being late, does not clear it).
	i := slices.IndexFunc(runs, func(r Run) bool { return r.Status != "running" })
	if i < 0 {
		return st
	}
	last := runs[i]
	for _, p := range []string{"missed", "failed", "overrun", "unusual", "late"} {
		if !slices.Contains(last.Problems, p) {
			continue
		}
		st.State, st.Problem = "down", p
		switch p {
		case "missed":
			st.Message = "Missed: " + strings.TrimPrefix(firstOf(last.Message, "the run did not start"), "Skipped: ")
		case "failed":
			st.Message = "Failed: " + strings.TrimSuffix(firstOf(last.Message, "the last run reported a failure"), ".") + "."
		case "overrun":
			st.Message = fmt.Sprintf("Too long: the last run took %s", fmtD(time.Duration(last.DurationMs)*time.Millisecond))
			if j.maxRuntime > 0 {
				st.Message += ", over its " + fmtD(j.maxRuntime) + " limit"
			}
			if last.Status == "timed_out" {
				st.Message += " and was stopped at its timeout"
			}
			st.Message += "."
		case "unusual":
			st.Message = "Unusually long: " + last.Message + "."
		case "late":
			st.Message = fmt.Sprintf("Late: the last run started %s after its time (grace %s).", fmtD(time.Duration(last.LateMs)*time.Millisecond), fmtD(j.grace))
		}
		break
	}
	return st
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// load builds the job and its runs for a monitor.
func (s *Service) load(ctx context.Context, m *monitors.Monitor) (job, []Run, error) {
	c := m.Cron
	ch := chain(m.ProjectID)
	j := job{grace: SetDefaultGrace.Get(s.Config, ch), factor: setUnusual.Get(s.Config, ch), minRuns: setUnusualMin.Get(s.Config, ch),
		sample: setUnusualSample.Get(s.Config, ch), since: m.CreatedAt, alertOn: map[string]bool{}}
	if j.since.IsZero() {
		j.since = time.Now() // an unsaved monitor (Test): nothing is due before now
	}
	if c.GraceSeconds > 0 {
		j.grace = time.Duration(c.GraceSeconds) * time.Second
	}
	if c.UnusualFactor > 0 {
		j.factor = c.UnusualFactor
	}
	j.maxRuntime = time.Duration(c.MaxRuntimeSeconds) * time.Second
	for _, p := range firstList(c.AlertOn, monitors.CronProblems) {
		j.alertOn[p] = true
	}
	var runs []Run
	switch c.Source {
	case "service":
		if s.Source == nil {
			return j, nil, fmt.Errorf("kild cron services cannot be read here (no deploy engine); restart Kild")
		}
		envID, expr, _, err := s.Source.CronJob(ctx, m.ServiceID)
		if err != nil {
			return j, nil, err
		}
		if j.sched, err = parser.Parse(expr); err != nil {
			return j, nil, fmt.Errorf("the service's cron schedule %q is not valid (%v); fix it in Settings → Schedule", expr, err)
		}
		j.kild = true
		if runs, err = s.Source.CronRuns(ctx, m.ProjectID, envID, m.ServiceID); err != nil {
			return j, nil, err
		}
	default:
		if c.Schedule != "" {
			sc, err := parser.Parse(c.Schedule)
			if err != nil {
				return j, nil, fmt.Errorf("schedule %q is not valid (%v); edit the monitor", c.Schedule, err)
			}
			j.sched = sc
		} else {
			j.period = time.Duration(c.PeriodSeconds) * time.Second
		}
		ps, err := s.pings(ctx, m.ID, 4*setHistory.Get(s.Config, ch))
		if err != nil {
			return j, nil, err
		}
		runs = runsFromPings(ps)
	}
	if max := setHistory.Get(s.Config, ch); len(runs) > max {
		runs = runs[:max]
	}
	j.annotate(runs, time.Now())
	return j, runs, nil
}

func firstList(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

// CheckCron implements monitors.CronChecker: breach while the job's status
// is down for a problem the monitor alerts on. The value is how far past
// due (missed), or the run's duration, in seconds.
func (s *Service) CheckCron(ctx context.Context, m *monitors.Monitor, _ bool) (monitors.CheckResult, error) {
	j, runs, err := s.load(ctx, m)
	if err != nil {
		return monitors.CheckResult{}, err
	}
	st := j.assess(runs, time.Now())
	r := monitors.CheckResult{Message: st.Message, HasValue: true}
	if st.LastRun != nil {
		r.Value = float64(st.LastRun.DurationMs) / 1000
	}
	if st.State == "down" {
		r.Breach = j.alertOn[st.Problem]
		if !r.Breach {
			r.Message += " (not alerting: " + st.Problem + " is off for this monitor)"
		}
	}
	return r, nil
}

// History returns a cron monitor's status and recent runs (newest first).
func (s *Service) History(ctx context.Context, m *monitors.Monitor) (Status, []Run, error) {
	j, runs, err := s.load(ctx, m)
	if err != nil {
		return Status{}, nil, err
	}
	if runs == nil {
		runs = []Run{}
	}
	return j.assess(runs, time.Now()), runs, nil
}
