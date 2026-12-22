// Package automations starts coding tasks on their own (D354): an event of the
// project, a time or a signed incoming request starts a headless coding task
// (core/coding) with a prompt, and the task opens a pull request.
//
// An automation can do two things: read a repository in a sandbox, and open
// pull requests there. It cannot deploy, and nothing here applies a change.
// What keeps it that way, layer by layer:
//
//   - It runs as the person who last decided what it does (RunAs). Their
//     account and permissions are checked again at every start; when they are
//     gone it pauses and the project's admins hear of it.
//   - The event is data. It is redacted, cut to a size, written as JSON between
//     marks that JSON cannot contain, and never appears in the prompt, the
//     branch, the commit message or the pull request's title.
//   - The sandbox holds no credential (core/coding) and reaches only the hosts
//     in coding.egress.allow. Changes to files that run in CI wait for a click.
//   - Pull requests from forks start nothing.
//   - A run leaves its id in the branch and the commit, so events that come from
//     its own pull request are recognised: the same automation never starts on
//     them, and chains of automations end at automations.max_depth.
//   - One run at a time and one waiting; the hourly limit and the monthly
//     budget are checked and counted under one lock.
//
// The package follows the event log with a cursor of its own, as webhooks do.
// A run's id is made from what started it, so an event read twice (a crash
// before the cursor moved) starts one run.
package automations

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks"
)

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject)

var (
	SetEnabled = config.NewBool("automations.enabled", false, scoped, config.GroupOf("Automations"),
		config.Desc("Automations", "Let events, schedules and incoming requests start coding tasks that open pull requests. Off until an admin of the project turns it on."))
	SetMaxPerHour = config.NewInt("automations.max_per_hour", 4, scoped, config.Range(1, 1000), config.GroupOf("Automations"),
		config.Desc("Runs per hour", "The most runs one automation starts in any 60 minutes. What comes on top is not run, only counted."))
	SetMaxDepth = config.NewInt("automations.max_depth", 2, scoped, config.Range(0, 20), config.GroupOf("Automations"),
		config.Desc("Longest chain", "How many automations may follow from one another: when the pull request of one sets off another, that is one step. The next one after this many is stopped, and you are told. An automation never starts on its own pull request."))
	SetBudget = config.NewFloat("automations.budget.default_usd", 10, scoped, config.Range(0.01, 1e6), config.StepOf(1), config.UnitOf("USD"), config.GroupOf("Automations"),
		config.Desc("Default monthly budget", "The monthly budget a new automation starts with; each has its own. A run stops at the next step once the month's budget is used."))
	SetRunTimeout = config.NewDuration("automations.run.timeout", 30*time.Minute, scoped, config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.GroupOf("Automations"),
		config.Desc("Run time limit", "A run stops after this long."))
	SetHistory = config.NewDuration("automations.history.keep", 90*24*time.Hour, config.UnitOf("ms"), config.Range(3_600_000, 3*365*24*3_600_000.0), config.GroupOf("Automations"),
		config.Desc("Run history", "Runs older than this are deleted from the list (their pull requests stay)."))
	SetCatchUp = config.NewDuration("automations.schedule.catch_up", time.Hour, config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Late start", "A scheduled run whose time passed while Kild was off still starts, once, when Kild is back within this long. 0: never."))
	SetLogLines = config.NewInt("automations.event.log_lines", 200, scoped, config.Range(0, 5000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Log lines with an event", "How many of a deployment's last log lines the agent gets with a deployment event, secrets masked. 0: none."))
	SetEventBytes = config.NewInt("automations.event.max_bytes", 64<<10, config.Range(1024, 1<<20), config.UnitOf("B"), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Event size", "The most of one event the agent gets; larger ones are cut. An incoming request larger than this is refused."))
	SetTolerance = config.NewDuration("automations.incoming.tolerance", 5*time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Incoming request age", "How far the signed time of an incoming request may be from this server's clock."))
	SetRemember = config.NewDuration("automations.incoming.remember", 7*24*time.Hour, config.UnitOf("ms"), config.Range(7_200_000, 90*24*3_600_000.0), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Incoming ids remembered", "How long the webhook-id of an incoming request is remembered: the same id again starts nothing."))
	SetMaxPerProject = config.NewInt("automations.max_per_project", 50, config.Range(1, 1000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Automations per project", "The most automations one project may have."))
	SetRecent = config.NewInt("automations.recent", 20, config.Range(1, 200), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Recent runs shown", "How many past runs each automation shows as dots."))
	SetTryLookback = config.NewInt("automations.try.lookback", 5000, config.Range(100, 100_000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Try it: events searched", "How many of the project's newest events Try it looks through for the latest one that matches."))
	setPoll = config.NewDuration("automations.poll", 30*time.Second, config.UnitOf("ms"), config.Range(100, 600_000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Check interval", "Longest wait between looks at the event log and the schedules. Changes on this server wake it at once."))
	setAttempts = config.NewInt("automations.event.attempts", 5, config.Range(1, 1000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Tries per event", "How often an event is read again when handling it fails (the database is busy or full), one automations.poll apart at most. After that it is left out and the server's log says so."))
	setBatch = config.NewInt("automations.batch", 200, config.Range(1, 10_000), config.GroupOf("Automations"), config.IsAdvanced(),
		config.Desc("Events per batch", "Events read from the log at once."))
)

// Flag lists SetEnabled on the platform's Flags page (core/flags, D100).
var Flag = flags.Adopt(SetEnabled, flags.Beta)

// The notifications automations send. They are never triggers themselves.
const (
	EventOpened      = "automation.opened"
	EventNeedsReview = "automation.needs_review"
	EventPaused      = "automation.paused"
	EventStopped     = "automation.stopped"
)

func init() {
	for _, t := range []notify.EventType{
		{Name: EventOpened, Title: "Automation opened a pull request", Description: "A run finished and its change is ready to read.", Severity: notify.Info},
		{Name: EventNeedsReview, Title: "Automation waits for you", Description: "A run changed files that need a person's click, or its budget ended before it was done.", Severity: notify.Warning},
		{Name: EventPaused, Title: "Automation paused", Description: "It stopped running: the person it runs as lost access, or its environment was deleted.", Severity: notify.Warning},
		{Name: EventStopped, Title: "Automation chain stopped", Description: "Automations kept setting each other off and reached automations.max_depth.", Severity: notify.Warning},
	} {
		t.Group = "Automations"
		notify.RegisterEvent(t)
	}
}

// Tasks runs coding tasks (*coding.Service).
type Tasks interface {
	Ready(ctx context.Context, env coding.Env, source string) (string, error)
	Submit(ctx context.Context, env coding.Env, actor string, in coding.NewTask) (*coding.CodingTask, error)
	Get(ctx context.Context, id string) (*coding.CodingTask, []ai.LoopEvent, error)
	Cancel(ctx context.Context, id string) (*coding.CodingTask, error)
}

// Options wire a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Logger *slog.Logger
	Now    func() time.Time
	Tasks  Tasks
	Authz  *authz.Authorizer
	Notify notify.Sender
	// Map names events of the log (webhooks.Service.Map).
	Map func(ctx context.Context, ev domain.Event) *webhooks.Mapped
	// MaySource refuses a repository provider p may not use (teams.MayUseSource).
	MaySource func(ctx context.Context, p *auth.Principal, instance string, project *domain.Project) error
	// Priced reports whether the model coding tasks ask has a price (ai.Service.Priced).
	Priced func(ctx context.Context, chain config.Chain) (instance, model string, priced bool, err error)
	// Redact masks a project's secrets in text. Its error means no event text goes out.
	Redact func(ctx context.Context, projectID string) (func(string) string, error)
	// Logs are a deployment's last lines.
	Logs func(ctx context.Context, resourceID, deploymentID string, n int) []string
}

// Service owns automations and their runs.
type Service struct {
	Options

	// mu is held for every read-change-write of automations and runs, so
	// limits and budgets hold when events arrive together.
	// shortcut: one process's lock, fine while one server runs; several servers on one database need a compare-and-set on records.
	mu        sync.Mutex
	wg        sync.WaitGroup
	wake      chan struct{}
	stuck     uint64 // the event DispatchOnce could not handle, and how often it tried
	tries     int
	launching sync.Map        // run ids launch is working on
	base      context.Context // ends with Start's context: what started runs are launched under
}

func New(o Options) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Service{Options: o, wake: make(chan struct{}, 1), base: context.Background()}
	o.Store.AfterCommit(func(c store.Commit) {
		for _, ev := range c.Events {
			if followed(ev.Kind) {
				s.poke()
				return
			}
		}
	})
	return s
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Start follows the event log and the schedules until ctx ends, and waits for
// the runs it is starting. Call it after coding.Service.Start: that marks the
// tasks a restart interrupted, which are tried again here.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	s.base = ctx
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()   // launch adds under it, and no more once ctx ended
		s.mu.Unlock() //nolint:staticcheck // see above
		s.wg.Wait()
	}()
	pruned := time.Time{}
	settled := false
	for {
		n, err := s.DispatchOnce(ctx)
		if err != nil && ctx.Err() == nil {
			s.Logger.Warn("automations: reading the event log failed; trying again", "err", err)
		}
		if err == nil && n >= setBatch.Get(s.Config, config.Instance) {
			continue // more waiting
		}
		if err == nil && !settled { // the log is read up to now: what is still open was cut off
			settled = true
			s.reconcile(ctx)
		}
		next := s.Tick(ctx)
		if now := s.Now(); now.Sub(pruned) > time.Hour {
			pruned = now
			s.prune(ctx, now)
			if settled {
				s.reconcile(ctx)
			}
		}
		wait := setPoll.Get(s.Config, config.Instance)
		if !next.IsZero() {
			wait = min(wait, max(next.Sub(s.Now()), 10*time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(wait):
		}
	}
}

func (s *Service) prune(ctx context.Context, now time.Time) {
	for kind, keep := range map[string]time.Duration{kindRun: SetHistory.Get(s.Config, config.Instance), kindSeen: SetRemember.Get(s.Config, config.Instance)} {
		if _, err := s.Store.PruneRecords(ctx, kind, now.Add(-keep)); err != nil && ctx.Err() == nil {
			s.Logger.Warn("automations: deleting old records", "kind", kind, "err", err)
		}
	}
}

func (s *Service) chain(p *domain.Project) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if p.WorkspaceID != "" {
		c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID})
	}
	return append(c, config.Ref{Scope: config.ScopeProject, ID: p.ID})
}
