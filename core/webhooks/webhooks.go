// Package webhooks delivers signed outgoing webhooks following the Standard
// Webhooks specification: per-event subscriptions, retries with backoff, a
// delivery log with redelivery, and automatic pause after sustained failure.
//
// Flow: the dispatcher (dispatch.go) follows the outbox with a persisted
// cursor, maps store and notify events to webhook event types (catalog.go)
// and, in one transaction per batch, creates a delivery record per matching
// endpoint, enqueues its first attempt and moves the cursor. Each attempt is
// one job (deliver.go) that schedules the next one itself.
package webhooks

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// Settings (every tunable of this package).
var (
	setAllowHTTP = config.NewBool("webhooks.allow_http", false,
		config.Desc("Allow plain http webhooks", "Accept http:// endpoint URLs. Payloads and signatures then cross the network unencrypted; use only on trusted networks."),
		config.IsDangerous())
	setOverlap = config.NewDuration("webhooks.secret.rotation_overlap", 24*time.Hour,
		config.Desc("Secret rotation overlap", "After a signing secret is rotated, deliveries carry a signature from the previous secret too for this long, so receivers can switch without dropping events."),
		config.UnitOf("ms"), config.Range(0, 30*24*3_600_000))
	setSchedule = config.NewString("webhooks.retry.schedule", "5s,5m,30m,2h,5h,10h,10h",
		config.Desc("Retry schedule", "Delays between attempts after the first one fails, comma-separated Go durations. The default is Svix's: 8 attempts over about 33 hours."))
	setRetryAfterCap = config.NewDuration("webhooks.retry.after_cap", time.Hour,
		config.Desc("Longest Retry-After honoured", "When an endpoint answers 429 or 503 with Retry-After, the next attempt waits that long, up to this cap."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced())
	setBodyLimit = config.NewInt("webhooks.log.body_limit", 4096,
		config.Desc("Logged response size", "How much of each response body the delivery log keeps."),
		config.UnitOf("bytes"), config.Range(0, 1<<20))
	setMaxAttempts = config.NewInt("webhooks.log.max_attempts", 30,
		config.Desc("Attempts kept per delivery", "The newest attempts kept in a delivery's log (retries and redeliveries)."),
		config.Range(1, 1000), config.IsAdvanced())
	setRetention = config.NewDuration("webhooks.log.retention", 90*24*time.Hour,
		config.Desc("Delivery log retention", "Deliveries older than this are deleted."),
		config.UnitOf("ms"), config.Range(3_600_000, 365*24*3_600_000))
	setPauseAfter = config.NewDuration("webhooks.pause.after", 5*24*time.Hour,
		config.Desc("Pause after failing for", "An endpoint whose every attempt has failed for this long is paused and the project is notified (Svix uses 5 days)."),
		config.UnitOf("ms"), config.Range(3_600_000, 90*24*3_600_000))
	setPauseAfterFailures = config.NewInt("webhooks.pause.after_failures", 0,
		config.Desc("Pause after failed deliveries", "Also pause an endpoint after this many deliveries in a row failed every attempt. 0 = only the time rule."),
		config.Range(0, 100_000))
	setPoll = config.NewDuration("webhooks.dispatch.poll", 5*time.Second,
		config.Desc("Event poll interval", "Longest the dispatcher waits between looks at the event log. Commits on this server wake it at once."),
		config.UnitOf("ms"), config.Range(50, 600_000), config.IsAdvanced())
	setBatch = config.NewInt("webhooks.dispatch.batch", 200,
		config.Desc("Events per dispatch batch", "Events read and turned into deliveries in one transaction."),
		config.Range(1, 10_000), config.IsAdvanced())
	setRecent = config.NewInt("webhooks.health.recent", 20,
		config.Desc("Recent deliveries shown", "How many recent delivery outcomes each endpoint keeps for its health dots and success rate."),
		config.Range(1, 200))
	setMaxPerProject = config.NewInt("webhooks.max_per_project", 50,
		config.Desc("Webhooks per project", "The most webhook endpoints one project may have."),
		config.Range(1, 10_000))
	setResendMax = config.NewInt("webhooks.resend.max", 1000,
		config.Desc("Most deliveries resent at once", "The cap on \"resend all failed since…\"."),
		config.Range(1, 100_000), config.IsAdvanced())
	setPruneEvery = config.NewDuration("webhooks.log.prune_interval", time.Hour,
		config.Desc("Delivery log prune interval", "How often old deliveries are deleted."),
		config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), config.IsAdvanced())
)

const jobDeliver = "webhook.deliver"

// Options wire a Service.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Jobs    *jobs.Runner // nil: nothing is delivered
	Logger  *slog.Logger
	Version string
	Notify  notify.Sender // told when an endpoint is paused; nil: nobody is told (see SetNotify)
	Now     func() time.Time
	// Client overrides the outbound client (tests); nil: outbound.Client(Config) per attempt.
	Client *http.Client
}

// Service owns webhook endpoints and their deliveries.
type Service struct {
	st      store.Store
	cfg     *config.Resolver
	jobs    *jobs.Runner
	log     *slog.Logger
	version string
	now     func() time.Time
	client  *http.Client

	notifyMu sync.RWMutex
	notify   notify.Sender

	// mu serialises read-modify-write of endpoint and delivery records.
	// shortcut: in-process lock, fine for one server; a multi-server Kild needs a CAS on records.
	mu sync.Mutex

	wake  chan struct{}
	names nameCache
}

func New(o Options) *Service {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Service{st: o.Store, cfg: o.Config, jobs: o.Jobs, log: o.Logger.With("area", "webhooks"), version: o.Version,
		now: o.Now, client: o.Client, notify: o.Notify, wake: make(chan struct{}, 1)}
	s.names.init()
	if s.jobs != nil {
		s.jobs.Handle(jobDeliver, s.deliverJob)
	}
	if s.st != nil {
		s.st.AfterCommit(func(c store.Commit) {
			for _, ev := range c.Events {
				if mapped(ev.Kind) {
					s.poke()
					return
				}
			}
		})
	}
	return s
}

// SetNotify sets who is told about paused endpoints (core/notify, created after this service).
func (s *Service) SetNotify(n notify.Sender) {
	s.notifyMu.Lock()
	s.notify = n
	s.notifyMu.Unlock()
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Start runs the dispatcher and the delivery-log pruning until ctx ends.
func (s *Service) Start(ctx context.Context) {
	if s.st == nil {
		<-ctx.Done()
		return
	}
	go s.pruneLoop(ctx)
	s.dispatchLoop(ctx)
}

func (s *Service) pruneLoop(ctx context.Context) {
	for {
		before := s.now().Add(-setRetention.Get(s.cfg, config.Instance))
		if n, err := s.st.PruneRecords(ctx, kindDelivery, before); err != nil && ctx.Err() == nil {
			s.log.Warn("pruning the webhook delivery log failed", "err", err)
		} else if n > 0 {
			s.log.Info("pruned webhook deliveries", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(setPruneEvery.Get(s.cfg, config.Instance)):
		}
	}
}

func (s *Service) httpClient() *http.Client {
	if s.client != nil {
		return s.client
	}
	return outbound.Client(s.cfg)
}
