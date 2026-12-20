// Package queues is the queue resource (D207, D251 to D254): a queue on the
// canvas, kept by a q/* store, reached by services through the data API
// (core/dataapi) with a resource token and delivered to services and
// functions by push.
//
// A queue resource's messages live in its store: q/builtin in the core by
// default (one SQLite file per queue in the project's data directory,
// core/projdb), or a q/* component instance bound to the resource
// (Bindings["queue"]), the environment, or queue.instance (q/redis). The core
// talks to both through the queue.v1 contract, so the data API, the
// dashboard, push delivery and function triggers do not care which.
//
// Delivery is at least once, after SQS [sqs-vt]: a pull leases a message for
// the visibility timeout; an ack inside it deletes it, otherwise it comes back
// with attempts+1 and a new receipt, so an old receipt is stale (409) and can
// never ack the new delivery. After maxAttempts it moves to the dead letters
// [sqs-dlq]. Messages sharing an ordering key go out one at a time in publish
// order, a stricter form of SQS FIFO message groups [sqs-fifo]; q/redis
// follows RSMQ's sorted-set design [rsmq] and has no ordering key.
package queues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
	"github.com/lu2000luk/kild/gen/kild/queue/v1/queuev1connect"
	"github.com/lu2000luk/kild/plugins/queue/builtin"
)

var group = config.GroupOf("Queues")

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

// Flag turns queue resources and the data API on.
var Flag = flags.Define("queues", true, flags.Beta, "Queues",
	"Queue resources on the canvas: services publish and consume through the data API with a scoped token, Kild pushes messages to services and functions, with retries, dead letters and a dashboard.")

// Settings. The defaults of a queue's own config (visibility, attempts,
// retry) are the existing queue.* entries of core/queue.
var (
	SetInstance = config.NewString("queue.instance", "", group, scoped,
		config.Desc("Queue store", "Component instance (q/redis…) new queue resources keep their messages in when neither the queue nor its environment binds one. Empty: q/builtin, inside Kild."))
	SetMaxWait = config.NewDuration("queue.pull.max_wait", 20*time.Second, config.UnitOf("ms"), config.Range(0, 300_000), group, scoped,
		config.Desc("Longest pull wait", "How long one pull may wait for a message (long polling, waitMs). Longer waits are cut to this."))
	SetMaxWaiters = config.NewInt("queue.pull.max_waiters", 1000, config.Range(1, 1_000_000), group, config.In(config.ScopeInstance),
		config.Desc("Waiting pulls", "Most pulls that may wait for messages at once on this server. Past it, new waiting pulls get 429 and retry; pulls that do not wait are never refused."))
	SetMaxPull = config.NewInt("queue.pull.max_messages", 100, config.Range(1, 10_000), group, scoped,
		config.Desc("Messages per pull", "Most messages one pull returns."))
	SetDedup = config.NewDuration("queue.dedup.window", 5*time.Minute, config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), group, scoped,
		config.Desc("Deduplication window", "How long a deduplication id is remembered: a message with the same id inside it is not stored again. Queues may set their own."))
	SetGrace = config.NewDuration("queue.delete_grace", 7*24*time.Hour, config.UnitOf("ms"), config.Range(0, 365*24*3_600_000), group, config.In(config.ScopeInstance),
		config.Desc("Deleted queue grace period", "A deleted queue's messages are kept this long; undoing the delete (or restoring the resource) brings them back. After it they are erased. 0 erases at the next pass."))
	SetReconcile = config.NewDuration("queue.reconcile_interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Queue reconcile interval", "How often queue stores are checked against the documents and deleted queues past their grace are erased (new revisions are handled at once)."))
	SetMetricsEvery = config.NewDuration("queue.metrics.interval", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), group, config.In(config.ScopeInstance),
		config.Desc("Queue metrics interval", "How often each queue's depth, oldest message and rates are sampled for its card and Metrics tab."))
	SetMetricsPoints = config.NewInt("queue.metrics.points", 240, config.Range(10, 100_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Queue metrics kept", "Samples kept in memory per queue for the sparkline and the Metrics tab (240 at 15 s: one hour)."))
	SetOpTimeout = config.NewDuration("queue.op_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Queue store timeout", "Longest the core waits for a queue store to create, change, measure or erase a queue."))
	SetConsumerWindow = config.NewDuration("queue.consumers.window", time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Consumer seen window", "A client that pulled within this long is listed as a consumer on the Consumers tab."))
	SetPushIdle = config.NewDuration("queue.push.retry", 5*time.Second, config.UnitOf("ms"), config.Range(100, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Push target retry", "How long push delivery waits before trying a target again that is not running or could not be reached (no message is pulled meanwhile)."))
	SetPushPoll = config.NewDuration("queue.push.poll", time.Second, config.UnitOf("ms"), config.Range(10, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Push idle check", "How often push delivery looks for due messages when nothing woke it (q/builtin wakes it at once on a publish; other stores rely on this)."))
	SetMoveBatch = config.NewInt("queue.legacy.move_batch", 100, config.Range(1, 10_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Function queue move batch", "Messages moved per step from a function queue (the older, table-backed queue) into the queue resource of the same name."))
)

// Push is one push delivery target of a queue.
type Push struct {
	Target      string  `json:"target"`                // a service or function resource id
	Path        string  `json:"path,omitempty"`        // HTTP path on the target; "" = "/"
	Port        int     `json:"port,omitempty"`        // a service's port; 0 = its HTTP port
	Concurrency int     `json:"concurrency,omitempty"` // messages in flight at once; 0 = 1
	Rate        float64 `json:"rate,omitempty"`        // most messages a second; 0 = no limit
}

// Retry is a queue's backoff after a failed delivery.
type Retry struct {
	Base int64 `json:"base,omitempty"` // ms
	Max  int64 `json:"max,omitempty"`  // ms
}

// Config is a queue resource's config (spec.config, the Settings tab).
// Durations are milliseconds; 0 means the setting's default.
type Config struct {
	Visibility      int64  `json:"visibility,omitempty"`
	MaxAttempts     int    `json:"maxAttempts,omitempty"`
	Retry           Retry  `json:"retry"`
	Delay           int64  `json:"delay,omitempty"`
	DedupWindow     int64  `json:"dedupWindow,omitempty"`
	MaxBytes        int64  `json:"maxBytes,omitempty"` // largest message
	Push            []Push `json:"push,omitempty"`
	TokenGeneration int64  `json:"tokenGeneration,omitempty"` // bumped by Rotate tokens; older tokens get 401
}

// ConfigOf reads a queue resource's config.
func ConfigOf(r *domain.Resource) Config {
	var sp struct {
		Config Config `json:"config"`
	}
	if r != nil {
		_ = json.Unmarshal(r.Spec, &sp)
	}
	return sp.Config
}

func chain(projectID, envID string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}, {Scope: config.ScopeEnvironment, ID: envID}}
}

// Settings are the store settings of a queue: its config over the defaults.
func (s *Service) Settings(projectID, envID string, c Config) *queuev1.Settings {
	ch := chain(projectID, envID)
	pick := func(v, def int64) int64 {
		if v > 0 {
			return v
		}
		return def
	}
	out := &queuev1.Settings{
		VisibilityMs:  u32(pick(c.Visibility, queue.SetVisibility.Get(s.cfg, ch).Milliseconds())),
		MaxAttempts:   u32(pick(int64(c.MaxAttempts), int64(queue.SetMaxAttempts.Get(s.cfg, ch)))),
		RetryBaseMs:   u32(pick(c.Retry.Base, queue.SetRetryBase.Get(s.cfg, ch).Milliseconds())),
		RetryMaxMs:    u32(pick(c.Retry.Max, queue.SetRetryMax.Get(s.cfg, ch).Milliseconds())),
		DelayMs:       u32(c.Delay),
		DedupWindowMs: u32(pick(c.DedupWindow, SetDedup.Get(s.cfg, ch).Milliseconds())),
		MaxBodyBytes:  uint64(max(pick(c.MaxBytes, int64(queue.SetMaxBytes.Get(s.cfg, ch))), 0)),
	}
	out.RetryMaxMs = max(out.RetryMaxMs, out.RetryBaseMs)
	return out
}

// Backend is a queue store: the core's own q/builtin engine or a component's client.
type Backend = queuev1connect.QueueServiceClient

// Options wire a Service to the core.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Log    *slog.Logger
	// DB holds the core's q/builtin queue files (one per queue, per project).
	DB *projdb.Manager
	// Conn reaches a q/* component instance (component.Host.Conn); nil: builtin only.
	Conn func(id string) (component.Conn, error)
	// Head returns an environment's head document from memory (the API's resource index).
	Head func(ctx context.Context, envID string) (*domain.Document, error)
	// EnvOf returns the environment of a resource from memory.
	EnvOf func(ctx context.Context, resID string) (string, error)
	// Envs lists the environments that have resources, from memory (the sweep finds new queues in them).
	Envs func(ctx context.Context) []string
	// Live publishes an ephemeral event on the environment's topic (queue.stats, queue.push).
	Live func(ctx context.Context, envID, kind, id string, data any)
	// Target opens a push target (deploy and functions seams, core/api); nil: push is off.
	Target func(ctx context.Context, envID, resID string, p Push) (Sender, error)
	// Now is the clock (tests); nil: time.Now.
	Now func() time.Time
}

// Service runs queue resources.
type Service struct {
	o   Options
	st  store.Store
	cfg *config.Resolver
	log *slog.Logger

	eng  *builtin.Engine
	kick chan string

	mu       sync.Mutex
	base     context.Context // Run's context, for push dispatchers; nil until Run
	clients  map[string]Backend
	projects map[string]string // environment → project
	recs     map[string]*Record
	envMu    map[string]*sync.Mutex
	samples  map[string]*ring                   // queue → recent stats
	seen     map[string]map[string]consumerSeen // queue → client → last pull
	pushers  map[string]*pusher                 // queue/target → its dispatcher
	pushView map[string]map[string]PushState    // queue → target → state
	warned   map[string]string                  // queue → the last error logged
	waiters  int
}

// New makes a Service; call Run to start it.
func New(o Options) *Service {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	s := &Service{o: o, st: o.Store, cfg: o.Config, log: o.Log, kick: make(chan string, 64),
		clients: map[string]Backend{}, projects: map[string]string{}, recs: map[string]*Record{}, envMu: map[string]*sync.Mutex{},
		samples: map[string]*ring{}, seen: map[string]map[string]consumerSeen{}, pushers: map[string]*pusher{}, pushView: map[string]map[string]PushState{}, warned: map[string]string{}}
	if o.DB != nil {
		s.eng = builtin.NewEngine(o.DB, o.Config, "builtin")
		s.eng.Now = o.Now
	}
	if s.st != nil {
		s.st.AfterCommit(func(c store.Commit) {
			for _, ev := range c.Events {
				if ev.Kind == "revision.created" {
					select {
					case s.kick <- ev.SubjectID:
					default: // the periodic pass catches up
					}
				}
			}
		})
	}
	return s
}

func (s *Service) now() time.Time {
	if s.o.Now != nil {
		return s.o.Now()
	}
	return time.Now()
}

// Engine is the core's q/builtin engine (nil without a data directory).
func (s *Service) Engine() *builtin.Engine { return s.eng }

// Name is a queue's name in its store: "<project id>/<resource id>".
func Name(projectID, resID string) string { return projectID + "/" + resID }

// ErrNoStore: the queue's store is not running or not set up.
var ErrNoStore = errors.New("queue store unavailable")

// Backend returns the store of an instance id ("" = the core's q/builtin).
func (s *Service) Backend(instance string) (Backend, error) {
	if instance == "" || instance == "builtin" {
		if s.eng == nil {
			return nil, fmt.Errorf("%w: this server has no data directory for built-in queues; start kild serve with --data-dir", ErrNoStore)
		}
		return s.eng, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.clients[instance]; ok {
		return c, nil
	}
	if s.o.Conn == nil {
		return nil, fmt.Errorf("%w: queue store %s needs the component host, which this server runs without", ErrNoStore, instance)
	}
	conn, err := s.o.Conn(instance)
	if err != nil {
		return nil, fmt.Errorf("%w: queue store %s is not running (%v): start it in Settings → Components", ErrNoStore, instance, err)
	}
	c := queuev1connect.NewQueueServiceClient(conn.HTTPClient, conn.BaseURL)
	s.clients[instance] = c
	return c, nil
}

// instanceFor picks a queue resource's store: the resource's binding, the
// environment's, queue.instance, else q/builtin ("").
func (s *Service) instanceFor(projectID, envID string, doc *domain.Document, r *domain.Resource) string {
	if id := r.Bindings["queue"]; id != "" {
		return id
	}
	if doc != nil {
		if id := doc.Bindings["queue"]; id != "" {
			return id
		}
	}
	return SetInstance.Get(s.cfg, chain(projectID, envID))
}

// Queue is a queue resource as the data API and the dashboard see it.
type Queue struct {
	ID, Env, Project, Name string
	Instance               string
	Config                 Config
	Settings               *queuev1.Settings
	Backend                Backend
}

// StoreName is the queue's name in its store.
func (q *Queue) StoreName() string { return Name(q.Project, q.ID) }

// ErrNotQueue: the id is not a queue resource of a head revision.
var ErrNotQueue = errors.New("not a queue")

// Get resolves a queue resource from the in-memory head documents.
func (s *Service) Get(ctx context.Context, resID string) (*Queue, error) {
	envID, err := s.o.EnvOf(ctx, resID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrNotQueue, resID)
	}
	doc, err := s.o.Head(ctx, envID)
	if err != nil {
		return nil, err
	}
	r := doc.Resources[resID]
	if r == nil || r.Kind != domain.KindQueue {
		return nil, fmt.Errorf("%w: %s", ErrNotQueue, resID)
	}
	pid, err := s.ProjectOf(ctx, envID)
	if err != nil {
		return nil, err
	}
	return s.queueOf(pid, envID, doc, resID, r)
}

func (s *Service) queueOf(pid, envID string, doc *domain.Document, resID string, r *domain.Resource) (*Queue, error) {
	c := ConfigOf(r)
	q := &Queue{ID: resID, Env: envID, Project: pid, Name: r.Name, Instance: s.instanceFor(pid, envID, doc, r), Config: c, Settings: s.Settings(pid, envID, c)}
	b, err := s.Backend(q.Instance)
	if err != nil {
		return q, err
	}
	q.Backend = b
	return q, nil
}

// ProjectOf returns an environment's project, cached (an environment never moves).
func (s *Service) ProjectOf(ctx context.Context, envID string) (string, error) {
	s.mu.Lock()
	pid, ok := s.projects[envID]
	s.mu.Unlock()
	if ok {
		return pid, nil
	}
	e, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if len(s.projects) > 100_000 {
		clear(s.projects)
	}
	s.projects[envID] = e.ProjectID
	s.mu.Unlock()
	return e.ProjectID, nil
}

// Code is the connect code of a store error (connect.CodeUnknown for others).
func Code(err error) connect.Code { return connect.CodeOf(err) }

// Message is the readable part of a store error, without the code prefix.
func Message(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// u32 clamps v into a uint32 (proto fields).
func u32(v int64) uint32 { return uint32(min(max(v, 0), 1<<32-1)) } //nolint:gosec // clamped

// lower is the first letter lowered, for errors built into sentences.
func lower(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}
