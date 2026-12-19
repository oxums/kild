// Package cronmon is Kild's cron monitoring (docs/17 "Cron monitoring"): it
// tells when a scheduled job missed a run, started late, failed, ran too long
// or unusually long, for Kild cron services (from their run history) and for
// jobs running anywhere else (heartbeat pings to a URL).
//
// Alerts are monitors of kind "cron" (core/monitors), so they go through the
// normal alert pipeline: pending/firing, acknowledgements, silences, repeats
// and notifications (core/notify). This package is the check behind them
// (monitors.CronChecker) and the heartbeat receiver.
//
// Designs followed:
//   - Healthchecks.io (healthchecks.io/docs/configuring_checks/,
//     /docs/measuring_script_run_time/, /docs/http_api/): a check is expected
//     by its schedule (cron with a time zone, or a period) plus a grace time;
//     /start, success, /fail and /<exit-status> pings; the run time is the
//     time between a start ping and the next success or fail; an optional
//     run id (?rid=) pairs pings of overlapping runs; a ping body is kept as
//     the run's log excerpt.
//   - Cronitor (cronitor.io/docs/cron-job-monitoring, "assertions"): a
//     missed run, a late start, a failure, a duration over a limit, and a
//     duration that is unusual against the job's own recent runs, each its
//     own alert reason.
package cronmon

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
)

var (
	scopes          = config.In(config.ScopeInstance, config.ScopeProject)
	SetDefaultGrace = config.NewDuration("cronmon.default_grace", 5*time.Minute, scopes, config.GroupOf("Cron monitoring"),
		config.Desc("Grace time", "How long after its scheduled time a run may start before it counts as late, and with no run at all, as missed (Healthchecks.io's grace time). A monitor can set its own."),
		config.UnitOf("ms"), config.Range(0, 7*86_400_000))
	setUnusual = config.NewFloat("cronmon.unusual_factor", 2, scopes, config.GroupOf("Cron monitoring"),
		config.Desc("Unusual duration", "A successful run taking more than this many times the median of the job's recent successful runs is unusual."),
		config.Range(1.1, 100))
	setUnusualMin = config.NewInt("cronmon.unusual_min_runs", 5, scopes, config.GroupOf("Cron monitoring"), config.IsAdvanced(),
		config.Desc("Runs before unusual durations count", "A job needs this many successful runs before a duration can be called unusual."),
		config.Range(2, 1000))
	setUnusualSample = config.NewInt("cronmon.unusual_sample", 20, scopes, config.GroupOf("Cron monitoring"), config.IsAdvanced(),
		config.Desc("Runs compared for unusual durations", "How many recent successful runs make up the usual duration (their median)."),
		config.Range(2, 1000))
	setPingRetention = config.NewDuration("cronmon.ping.retention", 90*24*time.Hour, config.GroupOf("Cron monitoring"),
		config.Desc("Heartbeat pings kept", "Pings older than this are deleted (their runs leave the history)."),
		config.UnitOf("ms"), config.Range(3_600_000, 3650*86_400_000))
	setPingBody = config.NewInt("cronmon.ping.max_body", 10<<10, config.GroupOf("Cron monitoring"),
		config.Desc("Ping body kept", "Bytes of a ping's request body kept as the run's output (e.g. the last lines of the job's log)."),
		config.UnitOf("bytes"), config.Range(0, 1<<20))
	setPingRate = config.NewInt("cronmon.ping.max_per_minute", 60, config.GroupOf("Cron monitoring"), config.IsAdvanced(),
		config.Desc("Pings per minute", "Pings one monitor may send in a minute; more are answered 429 and not stored."),
		config.Range(1, 100_000))
	setPruneEvery = config.NewDuration("cronmon.ping.prune_interval", time.Hour, config.GroupOf("Cron monitoring"), config.IsAdvanced(),
		config.Desc("Ping cleanup interval", "How often pings older than cronmon.ping.retention are deleted."),
		config.UnitOf("ms"), config.Range(60_000, 86_400_000))
	setHistory = config.NewInt("cronmon.history", 100, scopes, config.GroupOf("Cron monitoring"),
		config.Desc("Runs shown", "How many recent runs a cron monitor's history lists."), config.Range(1, 2000))
)

// Run is one run of a watched job, as the history shows it.
type Run struct {
	ID          string     `json:"id"`
	Trigger     string     `json:"trigger" enum:"schedule,manual,ping"`
	ScheduledAt *time.Time `json:"scheduledAt,omitempty" doc:"When it was due (Kild runs; heartbeat runs of a schedule or period)."`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	Status      string     `json:"status" enum:"running,succeeded,failed,timed_out,skipped,missed"`
	ExitCode    *int32     `json:"exitCode,omitempty"`
	DurationMs  int64      `json:"durationMs,omitempty"`
	Message     string     `json:"message,omitempty"`
	Output      string     `json:"output,omitempty" doc:"Heartbeat: the body of the finishing ping. Kild runs: the last lines of output."`
	// Problems are what monitoring found wrong with this run.
	Problems []string `json:"problems,omitempty" doc:"Any of late, failed, overrun, unusual, missed."`
	LateMs   int64    `json:"lateMs,omitempty" doc:"How long after its time it started."`
}

// Status is a monitor's job health in one word, for lists and cards.
type Status struct {
	State   string     `json:"state" enum:"new,up,running,late,down" doc:"new: no run seen yet. up: the last run was fine. running: a run is going. late: past its time, inside the grace time. down: a problem the monitor alerts on."`
	Problem string     `json:"problem,omitempty" enum:",missed,late,failed,overrun,unusual"`
	Message string     `json:"message"`
	NextAt  *time.Time `json:"nextAt,omitempty" doc:"When the next run is due."`
	LastRun *Run       `json:"lastRun,omitempty"`
}

// Source reads Kild cron services (the deploy engine through core/api).
type Source interface {
	// CronJob returns a cron service's environment, schedule and run timeout.
	CronJob(ctx context.Context, serviceID string) (envID, schedule string, timeout time.Duration, err error)
	// CronRuns returns its recent runs, newest first.
	CronRuns(ctx context.Context, projectID, envID, serviceID string) ([]Run, error)
}

// Service checks cron monitors and receives heartbeat pings. Fill the fields.
type Service struct {
	Records  monitors.Records
	Monitors *monitors.Service
	Source   Source
	Config   *config.Resolver
	Logger   *slog.Logger
	Publish  func(ctx context.Context, evs ...domain.Event) error

	rate rateLimit
}

var _ monitors.CronChecker = (*Service)(nil)

func (s *Service) log() *slog.Logger {
	if s.Logger == nil {
		return slog.Default()
	}
	return s.Logger
}

func chain(projectID string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}
}

// parser reads five-field schedules, descriptors and a CRON_TZ= prefix (as deploy.NextRun, plus time zones).
var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ValidSchedule implements monitors.CronChecker.
func (s *Service) ValidSchedule(expr string) string {
	if _, err := parser.Parse(strings.TrimSpace(expr)); err != nil {
		return err.Error()
	}
	return ""
}

// Start prunes old pings until ctx ends.
func (s *Service) Start(ctx context.Context) {
	for {
		if n, err := s.Records.PruneRecords(ctx, KindPing, time.Now().Add(-setPingRetention.Get(s.Config, config.Instance))); err != nil && ctx.Err() == nil {
			s.log().Warn("pruning heartbeat pings failed; retrying at the next cleanup (cronmon.ping.prune_interval)", "err", err)
		} else if n > 0 {
			s.log().Info("pruned heartbeat pings", "pings", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(setPruneEvery.Get(s.Config, config.Instance)):
		}
	}
}
