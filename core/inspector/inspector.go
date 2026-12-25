// Package inspector is the inbound webhook inspector (D210, D275 to D278):
// it records requests that reach a service on chosen paths, shows them with
// their answer, replays them, and gives standalone capture URLs that store a
// request and forward it with retries.
//
// Recording (D275). A capture rule on a service (spec.config.capture) becomes
// a managed router rule (core/router/edge Captures) that routes matching
// paths to a recording listener in the core, one per route, as the
// activator does (core/activator): whatever connects to a listener is traffic
// for that route, so no header contract is needed. The listener streams the
// request on to the service untouched and records beside it. The service's
// own endpoints ride behind the listener as draining (backup) endpoints, so a
// router that honours backups falls through to the service when the core
// cannot be reached (n/caddy and n/nginx; see the decision for the others).
//
// Storage (D276). Rows go through a bounded queue to one per-project SQLite
// file (core/projdb, "inspector"); when the queue is full the request is
// still proxied and the drop is counted. Headers, the query and bodies are
// sealed with the project's key. Bodies are kept up to inspector.body.max_bytes
// with their full length and SHA-256; a cut body cannot be replayed.
// Secret headers and query values (inspector.redact.*) are masked for anyone
// without the reveal permission (Edit on the environment).
//
// Replay (D277). The original method, path, headers (hop-by-hop removed) and
// body, plus X-Kild-Replay with a hop count so a loop stops. Signature and
// credential headers are stripped unless the caller asks to keep them (reveal
// permission) or to sign again with a secret it gives (Stripe, GitHub, Slack,
// Standard Webhooks). Rate-limited per user and audited.
//
// Capture URLs (D278). A path on Kild's own address, /v1/capture/<token>,
// with a 256-bit random token: unguessable, revocable (delete or rotate).
// The answer is immediate once the request is stored; forwards run from the
// file with retries, outside targets through the outbound guard.
//
// Sources: the Stripe CLI's listen and events resend, Hookdeck's requests,
// replay and retention, GitHub's "Recent deliveries" and redelivery
// (docs.github.com/en/webhooks/testing-and-troubleshooting-webhooks/redelivering-webhooks),
// webhook.site, ngrok's inspector, the Standard Webhooks spec
// (github.com/standard-webhooks/standard-webhooks), Slack's request signing
// (docs.slack.dev/authentication/verifying-requests-from-slack), OWASP's
// Webhook Security Cheat Sheet, and Go's net/http/httputil.ReverseProxy.
package inspector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

var (
	group    = config.GroupOf("Webhook inspector")
	scoped   = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)
	instance = config.In(config.ScopeInstance)
)

// Flag turns the webhook inspector on (features.inspector in the plan).
var Flag = flags.Define("inspector", true, flags.Beta, "Webhook inspector",
	"Record requests that reach a service on chosen paths, replay them, and create capture URLs that store and forward webhooks.")

// Settings (every number in the brief is one).
var (
	SetBodyMax = config.NewInt("inspector.body.max_bytes", 256<<10, config.UnitOf("bytes"), config.Range(0, 64<<20), group, scoped,
		config.Desc("Recorded body size", "Largest request or response body kept per recording. A longer body is still proxied whole; it is kept cut with its full length and hash, and cannot be replayed."))
	SetKeepCount = config.NewInt("inspector.keep.count", 500, config.Range(1, 1_000_000), group, scoped,
		config.Desc("Recordings kept", "Recordings kept per capture rule or capture URL when the rule sets no count of its own; the oldest go first."))
	SetKeepAge = config.NewDuration("inspector.keep.age", 7*24*time.Hour, config.UnitOf("ms"), config.Range(60_000, 365*24*3_600_000), group, scoped,
		config.Desc("Recordings kept for", "How long a recording is kept when its rule sets no age of its own."))
	SetQueue = config.NewInt("inspector.queue", 1000, config.Range(1, 1_000_000), group, instance, config.IsAdvanced(),
		config.Desc("Recording queue", "Recordings waiting to be written. When it is full a request is still proxied and the drop is counted on the Webhooks tab. Read at start."))
	SetMaxHops = config.NewInt("inspector.replay.max_hops", 3, config.Range(1, 20), group, instance,
		config.Desc("Replay hop limit", "A request carrying X-Kild-Replay with this many hops is refused (508), so a replay or forward that comes back to a capture stops."))
	SetURLMax = config.NewInt("inspector.capture_urls.max", 20, config.Range(0, 10_000), group, scoped,
		config.Desc("Capture URLs per environment", "Most capture URLs one environment may have."))
	SetURLBodyMax = config.NewInt("inspector.capture_urls.body.max_bytes", 1<<20, config.UnitOf("bytes"), config.Range(1024, 64<<20), group, scoped,
		config.Desc("Capture URL body size", "Largest request a capture URL accepts (413 above it). It is stored whole so it can be forwarded."))
	SetForwardAttempts = config.NewInt("inspector.forward.attempts", 5, config.Range(1, 100), group, scoped,
		config.Desc("Forward attempts", "Tries per capture URL target before a forward is marked failed. A 2xx answer ends it."))
	SetForwardBackoff = config.NewDuration("inspector.forward.backoff", 10*time.Second, config.UnitOf("ms"), config.Range(100, 3_600_000), group, instance,
		config.Desc("Forward retry wait", "Wait after the first failed forward; it doubles each attempt, up to one hour."))
	SetForwardTimeout = config.NewDuration("inspector.forward.timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), group, instance,
		config.Desc("Forward and replay timeout", "Longest one forward or replay may take, the answer included."))
	SetRedactHeaders = config.NewString("inspector.redact.headers",
		"Authorization,Proxy-Authorization,Cookie,Set-Cookie,X-Api-Key,Stripe-Signature,X-Hub-Signature,X-Hub-Signature-256,X-Slack-Signature,Webhook-Signature,Svix-Signature,X-Twilio-Signature,X-Shopify-Hmac-Sha256,X-Gitlab-Token,X-Signature,X-Webhook-Signature,Paddle-Signature,Linear-Signature",
		group, scoped,
		config.Desc("Masked headers", "Comma-separated header names shown masked to anyone without the reveal permission, and left out of replays unless kept on purpose."))
	SetRedactQuery = config.NewString("inspector.redact.query", "token,access_token,api_key,apikey,key,secret,signature,sig,password,code",
		group, scoped,
		config.Desc("Masked query parameters", "Comma-separated query parameter names shown masked to anyone without the reveal permission."))
	SetReplayRate = config.NewInt("inspector.replay.per_minute", 30, config.Range(1, 10_000), group, instance,
		config.Desc("Replays per minute", "Most replays one user may send in a minute (429 above it)."))
	SetPruneEvery = config.NewDuration("inspector.prune.interval", 24*time.Hour, config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), group, instance, config.IsAdvanced(),
		config.Desc("Recording cleanup interval", "How often recordings past their age are deleted in every project (they are also pruned on insert)."))
	SetFileMax = config.NewInt("inspector.file.max_bytes", 512<<20, config.UnitOf("bytes"), config.Range(1<<20, 1<<40), group, instance,
		config.Desc("Inspector file size limit", "Largest one project's recordings file may grow. When it is full recording stops with an alert and requests are still proxied; shorten retention or raise this."))
	SetMaxRules = config.NewInt("inspector.rules.max", 10, config.Range(1, 100), group, instance, config.IsAdvanced(),
		config.Desc("Capture rules per service", "Most capture rules one service may have."))
)

// File is the projdb file name of a project's recordings.
const File = "inspector"

// Errors with what, why and how to fix.
var (
	ErrNotFound  = errors.New("recording not found")
	ErrTruncated = errors.New("this recording's body was cut at inspector.body.max_bytes, so a replay would send something else; raise the setting to keep whole bodies of future requests")
)

// CaptureRule is one capture rule of a service (spec.config.capture).
type CaptureRule struct {
	Path      string `json:"path" doc:"The path to record: /stripe (exactly), /hooks/* (everything under it) or a glob such as /hooks/*/events."`
	KeepCount int    `json:"keepCount,omitempty" doc:"Recordings kept; 0: inspector.keep.count. After a lower number, those over it stay until they reach their age."`
	KeepAge   int64  `json:"keepAge,omitempty" doc:"Milliseconds a recording is kept; 0: inspector.keep.age."`
}

// RulesOf reads a service's capture rules.
func RulesOf(r *domain.Resource) []CaptureRule {
	var sp struct {
		Config struct {
			Capture []CaptureRule `json:"capture"`
		} `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &sp)
	}
	return sp.Config.Capture
}

// ValidateRules lists what is wrong with rules, each with how to fix it.
func ValidateRules(rs []CaptureRule, maxRules int) []string {
	var errs []string
	if len(rs) > maxRules {
		errs = append(errs, fmt.Sprintf("config.capture: %d rules, over the %d allowed (inspector.rules.max); merge paths with a glob such as /hooks/*", len(rs), maxRules))
	}
	seen := map[string]int{}
	for i, r := range rs {
		at := fmt.Sprintf("config.capture.%d", i)
		switch {
		case r.Path == "" || r.Path[0] != '/':
			errs = append(errs, at+".path: must start with / (for example /webhooks/stripe or /hooks/*)")
		case len(r.Path) > 512:
			errs = append(errs, at+".path: longer than 512 characters")
		case strings.ContainsAny(r.Path, "?# \t\r\n"):
			errs = append(errs, at+".path: a path only, without a query, fragment or spaces")
		}
		if j, dup := seen[r.Path]; dup {
			errs = append(errs, fmt.Sprintf("%s.path: %s is also config.capture.%d; remove one", at, r.Path, j))
		}
		seen[r.Path] = i
		if r.KeepCount < 0 || r.KeepCount > 1_000_000 {
			errs = append(errs, at+".keepCount: between 0 (the setting) and 1000000")
		}
		if r.KeepAge < 0 || r.KeepAge > 365*24*3_600_000 {
			errs = append(errs, at+".keepAge: between 0 (the setting) and one year, in milliseconds")
		}
	}
	return errs
}

// Chain is the settings chain of an environment.
func Chain(projectID, envID string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}, {Scope: config.ScopeEnvironment, ID: envID}}
}

// Event kinds published on the environment's topic (env.<id>).
const (
	EventRecorded = "capture.recorded" // id: the service or the capture URL; data: a Summary
	EventDropped  = "capture.dropped"  // id: the service; data: {"dropped": n}
	EventURL      = "capture_url.changed"
)

// Options wire a Service to the core.
type Options struct {
	DB     *projdb.Manager
	Store  store.Store // capture URL records and the project keys (sealing)
	Sealer secrets.Sealer
	Config *config.Resolver
	Log    *slog.Logger
	// Live publishes an event on an environment's topic. Must not block.
	Live func(envID, kind, id string, data any)
	// Alert tells the project's owners recording stopped (a full or corrupt file). Must not block.
	Alert func(projectID, title, body string)
	// ServiceAddr answers a service's private address ("ip:port") for a
	// replay to a service or a capture URL forward to one.
	ServiceAddr func(ctx context.Context, envID, serviceID string) (string, error)
	Now         func() time.Time
}

// Service is the inspector. Safe for concurrent use.
type Service struct {
	o     Options
	queue chan *Record
	poke  chan struct{}

	lmu  sync.Mutex
	lis  map[string]*listener // by route id
	drop sync.Map             // env/service → *atomic.Int64 (requests proxied but not recorded)

	pmu    sync.Mutex
	paused map[string]time.Time // project → no recording until (after a full or corrupt file)

	umu     sync.RWMutex
	urls    map[string]urlEntry // token hash → capture URL
	uver    uint64              // bumped by every setURL, so LoadURLs can tell its read went stale
	pending sync.Map            // project id → true: has forwards to run

	rmu     sync.Mutex
	replays map[string][]time.Time // user → recent replays
}

// New makes a Service; Run starts its writer, forwarder and cleanup.
func New(o Options) *Service {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Live == nil {
		o.Live = func(string, string, string, any) {}
	}
	if o.Alert == nil {
		o.Alert = func(string, string, string) {}
	}
	return &Service{o: o, queue: make(chan *Record, max(1, SetQueue.Get(o.Config, config.Instance))), poke: make(chan struct{}, 1),
		lis: map[string]*listener{}, paused: map[string]time.Time{}, urls: map[string]urlEntry{}, replays: map[string][]time.Time{}}
}

// Run writes recordings, runs forwards and prunes until ctx ends, then closes the listeners.
func (s *Service) Run(ctx context.Context) {
	if err := s.LoadURLs(ctx); err != nil {
		s.o.Log.Warn("inspector: capture URLs not loaded; they answer 404 until the next change", "err", err)
	}
	for _, p := range s.o.DB.Projects(File) { // forwards left by a restart
		s.pending.Store(p, true)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.writeLoop(ctx) }()
	go func() { defer wg.Done(); s.forwardLoop(ctx) }()
	prune := time.NewTimer(time.Minute)
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			s.closeAll()
			wg.Wait()
			return
		case <-prune.C:
			s.PruneAll(ctx)
			prune.Reset(SetPruneEvery.Get(s.o.Config, config.Instance))
		}
	}
}

// Dropped is how many requests to a service of an environment were proxied but not recorded since start.
func (s *Service) Dropped(envID, serviceID string) int64 {
	if v, ok := s.drop.Load(envID + "/" + serviceID); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

func (s *Service) countDrop(envID, serviceID string) int64 {
	v, _ := s.drop.LoadOrStore(envID+"/"+serviceID, new(atomic.Int64))
	return v.(*atomic.Int64).Add(1)
}

// pausedFor reports whether recording is paused for a project (its file was full or corrupt).
func (s *Service) pausedFor(project string) bool {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	return s.o.Now().Before(s.paused[project])
}

// storeFailed pauses a project's recording for a minute and alerts once per pause.
func (s *Service) storeFailed(project string, err error) {
	s.pmu.Lock()
	already := s.o.Now().Before(s.paused[project])
	s.paused[project] = s.o.Now().Add(time.Minute)
	s.pmu.Unlock()
	if already {
		return
	}
	s.o.Log.Warn("inspector: recording paused", "project", project, "err", err)
	s.o.Alert(project, "Webhook recording paused", StoreErrorText(err))
}

// StoreErrorText says what happened to the recordings file, why and how to fix it.
func StoreErrorText(err error) string {
	switch {
	case errors.Is(err, projdb.ErrFull):
		return "Kild could not save webhook recordings because this project's inspector file is full (" + err.Error() + "). Requests still reach the service; only recording stopped. " +
			"Fix: lower the capture rules' keepCount or keepAge (or inspector.keep.count and inspector.keep.age), delete recordings on the Webhooks tab, or raise inspector.file.max_bytes " +
			"(kild config set inspector.file.max_bytes 1073741824). Recording tries again after a minute."
	case errors.Is(err, projdb.ErrCorrupt):
		return "Kild could not save webhook recordings because this project's inspector file is damaged; it was moved aside and a new one is made. Requests still reach the service. " +
			"Older recordings are in the .corrupt file next to it in the data directory; nothing else to do."
	}
	return "Kild could not save webhook recordings: " + err.Error() + ". Requests still reach the service; recording tries again after a minute. Check the server's disk (kild doctor)."
}

func (s *Service) chain(project, env string) config.Chain { return Chain(project, env) }
