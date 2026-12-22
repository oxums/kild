// Package compat is the connection string of a key-value store or a queue
// (P3c, docs/32-kv-queue-compat-plan.md): an adapter in front of the
// resource, so an app keeps the client library it knows. Stores speak the
// Redis protocol (core/compat/resp), queues the SQS API (core/compat/sqs).
// Keys and messages stay in the resource's own store: the dashboard, the data
// API and the adapter all see the same data, and turning it off touches none.
//
// This package holds what both fronts share: the resource's compat config,
// the keys clients sign in with (keys.go), which connections may stay open
// (Check), the traffic counters and access log (traffic.go), and the private
// listeners of each environment (private.go).
package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/store"
)

var (
	group  = config.GroupOf("Connection strings")
	scoped = config.In(config.ScopeInstance, config.ScopeProject)
	inst   = config.In(config.ScopeInstance)
	ms     = config.UnitOf("ms")
)

// Settings shared by both fronts; each front has its own beside its code.
var (
	SetKV = config.NewBool("kv.compat.enabled", true, group, scoped,
		config.Desc("Redis connection strings", "Key-value stores may turn on a connection string that Redis clients use. Off: the switch in their settings is disabled and every such connection closes. No key is touched."))
	SetQueue = config.NewBool("queue.compat.enabled", true, group, scoped,
		config.Desc("SQS connection strings", "Queues may turn on a connection string that SQS clients use. Off: the switch in their settings is disabled and requests are refused. No message is touched."))
	SetKVPort = config.NewInt("kv.compat.port", 7691, config.Range(1, 65535), group, inst, config.IsAdvanced(), config.NeedsRestart(),
		config.Desc("Redis front port", "The port Kild listens on, on each environment network's gateway address only, for Redis clients. Services still connect to port 6379: the network translates it. Change it when another program uses the port."))
	SetQueuePort = config.NewInt("queue.compat.port", 7692, config.Range(1, 65535), group, inst, config.IsAdvanced(), config.NeedsRestart(),
		config.Desc("SQS front port", "The port Kild listens on, on each environment network's gateway address only, for SQS clients. Services still use http://kild-queue.internal: the network translates it. Change it when another program uses the port."))
	SetCheckEvery = config.NewDuration("compat.check_interval", 500*time.Millisecond, ms, config.Range(50, 60_000), group, inst, config.IsAdvanced(),
		config.Desc("Connection check interval", "How often open Redis connections are checked against their key and the store's settings. A revoked key closes its connections at once; this catches a connection string turned off or an address no longer allowed."))
	SetReconcile = config.NewDuration("compat.reconcile_interval", 30*time.Second, ms, config.Range(1000, 3_600_000), group, inst, config.IsAdvanced(),
		config.Desc("Connection string reconcile interval", "How often the private addresses of connection strings are checked against the environments (new revisions are handled at once)."))
	SetNetworkTimeout = config.NewDuration("compat.component_timeout", 10*time.Second, ms, config.Range(100, 600_000), group, inst, config.IsAdvanced(),
		config.Desc("Connection string component timeout", "How long the network component may take to publish an environment's private names, and a network or router to say what it can do. Past it Kild goes on with the next environment and tries again."))
	SetTouch = config.NewDuration("compat.key_touch_interval", time.Minute, ms, config.Range(1000, 24*3_600_000), group, inst, config.IsAdvanced(),
		config.Desc("Key last-used precision", "A connection string key's last-used time is written at most this often."))
	SetLogEvery = config.NewDuration("compat.log_interval", 10*time.Second, ms, config.Range(1000, 3_600_000), group, inst,
		config.Desc("Connection string log interval", "Redis commands and SQS requests are written to the resource's logs as one line per key, command and result this often, with a count, so a busy cache does not flood them."))
	SetPoints = config.NewInt("compat.metrics.points", 240, config.Range(10, 100_000), group, inst, config.IsAdvanced(),
		config.Desc("Connection string metrics kept", "Traffic samples kept in memory per connection string for its Metrics tab, one every kv.metrics.interval."))
	SetMaxKeys = config.NewInt("compat.keys.max", 20, config.Range(1, 1000), group, scoped,
		config.Desc("Keys per connection string", "Most keys one store or queue may have at once. Revoke unused ones to make room."))
	SetRegion = config.NewString("queue.compat.region", "us-east-1", group, scoped,
		config.Desc("SQS region", "Written into AWS_REGION, because AWS SDKs refuse to start without one. Kild accepts any region."))
	SetPublicPort = config.NewInt("kv.compat.public_port", 443, config.Range(1, 65535), group, inst, config.IsAdvanced(),
		config.Desc("Public Redis port", "The port written into public Redis connection strings. They share the router's HTTPS port, so change this only when clients reach that port under another number."))
	SetPublicHost = config.NewString("kv.compat.public_host", "kv-{name}-{id}", group, scoped, config.IsAdvanced(),
		config.Desc("Public Redis host", "The name of a store reachable from outside, before .<ui.forms.domains.base>. {name} is the store's hostname, {id} a short code of its own. Keep it one label so a wildcard DNS record covers it."))
)

// Config is the "compat" object of a kv or queue resource's config.
type Config struct {
	Enabled bool `json:"enabled,omitempty"`
	Public  bool `json:"public,omitempty"`
	// Addresses are the only client addresses let in from outside; empty: any (a key is needed either way).
	Addresses []string `json:"addresses,omitempty"`
	// FIFO makes a queue an SQS FIFO queue (needs a store with ordering keys).
	FIFO bool `json:"fifo,omitempty"`
}

// ConfigOf reads a resource's compat config.
func ConfigOf(r *domain.Resource) Config {
	var sp struct {
		Config struct {
			Compat Config `json:"compat"`
		} `json:"config"`
	}
	if r != nil {
		_ = json.Unmarshal(r.Spec, &sp)
	}
	return sp.Config.Compat
}

// Resource is a store or queue as the fronts see it.
type Resource struct {
	ID, Env, Project, Name string
	Kind                   domain.ResourceKind
	Config                 Config
}

// Chain is its config chain.
func (r *Resource) Chain() config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: r.Project}, {Scope: config.ScopeEnvironment, ID: r.Env}}
}

// Options wire a Service to the core.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Log    *slog.Logger
	// Head, EnvOf, Envs and Project read the in-memory resource index.
	Head    func(ctx context.Context, envID string) (*domain.Document, error)
	EnvOf   func(ctx context.Context, resID string) (string, error)
	Envs    func(ctx context.Context) []string
	Project func(ctx context.Context, envID string) (string, error)
	// EnvKey is the environment's data API signing key; a resource's first key is derived from it.
	EnvKey func(envID string) (dataapi.Key, bool)
	// Expose publishes an environment's private names (network SetServices) and returns the gateway to listen on.
	Expose func(ctx context.Context, envID string, services []NodeService) (gateway string, err error)
	// Serve runs a front on a private listener until it closes.
	Serve map[domain.ResourceKind]func(ln net.Listener, envID string)
	// Changed is called when Kild itself made a resource's first key; nil: nothing.
	Changed func(ctx context.Context, r *Resource)
	// Line writes an access log line of a resource.
	Line func(resID string, l Line)
	// Kept reports whether a resource gone from its environment is still in its grace period.
	Kept func(ctx context.Context, kind domain.ResourceKind, resID string) bool
	// Revised is called when an environment has a new revision, for the public addresses; nil: nothing.
	Revised func(ctx context.Context, envID string)
	// Listen opens a private listener (tests); nil: net.Listen.
	Listen func(addr string) (net.Listener, error)
	Now    func() time.Time
}

// Service is the state the fronts share.
type Service struct {
	o    Options
	st   store.Store
	cfg  *config.Resolver
	log  *slog.Logger
	kick chan string
	wmu  sync.Mutex // one change of keys at a time; taken before mu

	mu     sync.Mutex
	keys   map[string]*Key     // key id → key
	hashes map[string]*Key     // SHA-256 of a Redis password → key
	byRes  map[string][]*Key   // resource → keys, oldest first, revoked first keys included
	loaded bool                // keys were read from the store
	stats  map[string]*traffic // resource → counters
	agg    map[aggKey]*aggVal  // access log lines not written yet
	priv   map[string]*private // environment → its private listeners
	warned map[string]string   // environment → the last error logged
	sweeps []func()            // closes connections that may not stay open
}

// New makes a Service; call Load, then Run.
func New(o Options) *Service {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Listen == nil {
		o.Listen = func(addr string) (net.Listener, error) { return net.Listen("tcp", addr) }
	}
	s := &Service{o: o, st: o.Store, cfg: o.Config, log: o.Log, kick: make(chan string, 64), keys: map[string]*Key{}, hashes: map[string]*Key{}, byRes: map[string][]*Key{},
		stats: map[string]*traffic{}, agg: map[aggKey]*aggVal{}, priv: map[string]*private{}, warned: map[string]string{}}
	if s.st != nil {
		s.st.AfterCommit(func(c store.Commit) {
			for _, ev := range c.Events {
				if ev.Kind == "revision.created" {
					s.Kick(ev.SubjectID)
				}
			}
		})
	}
	return s
}

// Kick reconciles an environment soon.
func (s *Service) Kick(envID string) {
	select {
	case s.kick <- envID:
	default: // the periodic pass catches up
	}
}

// OnSweep adds a front's check of its open connections.
func (s *Service) OnSweep(f func()) { s.sweeps = append(s.sweeps, f) }

// Sweep checks every open connection now.
func (s *Service) Sweep() {
	for _, f := range s.sweeps {
		f()
	}
}

// Run reconciles, checks connections, samples traffic and writes logs until
// ctx ends. Connections are checked apart from the reconciling, so a network
// component that does not answer never keeps a revoked client connected.
func (s *Service) Run(ctx context.Context) {
	defer s.closePrivate()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { s.watch(ctx) })
	rec := time.NewTimer(0)
	defer rec.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case env := <-s.kick:
			if s.o.Revised != nil {
				s.o.Revised(ctx, env)
			}
			s.reconcile(ctx, env)
		case <-rec.C:
			for _, env := range s.reconcilable(ctx) {
				s.reconcile(ctx, env)
			}
			s.prune(ctx)
			rec.Reset(SetReconcile.Get(s.cfg, config.Instance))
		}
	}
}

// watch checks connections, samples traffic and writes logs until ctx ends.
func (s *Service) watch(ctx context.Context) {
	defer s.flushLog()
	check := time.NewTimer(SetCheckEvery.Get(s.cfg, config.Instance))
	sample := time.NewTimer(kvs.SetMetricsEvery.Get(s.cfg, config.Instance))
	defer sample.Stop()
	logT := time.NewTimer(SetLogEvery.Get(s.cfg, config.Instance))
	defer check.Stop()
	defer logT.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-check.C:
			s.Sweep()
			check.Reset(SetCheckEvery.Get(s.cfg, config.Instance))
		case <-sample.C:
			s.Sample()
			sample.Reset(kvs.SetMetricsEvery.Get(s.cfg, config.Instance))
		case <-logT.C:
			s.flushLog()
			s.touchAll(ctx)
			logT.Reset(SetLogEvery.Get(s.cfg, config.Instance))
		}
	}
}

// ErrUnknown: no such resource in a head revision.
var ErrUnknown = errors.New("no such key-value store or queue")

// Resource resolves a store or queue from the head documents in memory.
func (s *Service) Resource(ctx context.Context, id string) (*Resource, error) {
	env, err := s.o.EnvOf(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrUnknown
	}
	if err != nil { // not known now: no reason to close connections or erase keys
		return nil, err
	}
	doc, err := s.o.Head(ctx, env)
	if err != nil {
		return nil, err
	}
	r := doc.Resources[id]
	if r == nil || r.Kind != domain.KindKV && r.Kind != domain.KindQueue {
		return nil, ErrUnknown
	}
	pid, err := s.o.Project(ctx, env)
	if err != nil {
		return nil, err
	}
	return &Resource{ID: id, Env: env, Project: pid, Name: r.Name, Kind: r.Kind, Config: ConfigOf(r)}, nil
}

// Switch is the setting that allows a kind's connection strings.
func Switch(kind domain.ResourceKind) config.BoolSetting {
	if kind == domain.KindQueue {
		return SetQueue
	}
	return SetKV
}

// Forbidden says which setting keeps a kind's connection strings off for a project ("" when allowed).
func (s *Service) Forbidden(kind domain.ResourceKind, ch config.Chain) string {
	set := Switch(kind)
	if set.Get(s.cfg, ch) {
		return ""
	}
	return fmt.Sprintf("an admin turned connection strings off with setting %s. Turn it on: kild config set %s true", set.Key, set.Key)
}

// Refusal is why a client may not use a resource.
type Refusal struct {
	Code string // "key", "off", "private", "address", "unavailable"
	Msg  string
}

func (r *Refusal) Error() string { return r.Msg }

// Via is where a client came in.
type Via struct {
	Env    string     // the private network's environment; "" from outside
	Client netip.Addr // the client's address (from outside)
}

// Public reports whether the client came from outside.
func (v Via) Public() bool { return v.Env == "" }

// Check resolves the resource of a key for a client, or says why it may not
// use it now. Both fronts call it when a client signs in, and the Redis front
// again for every open connection.
func (s *Service) Check(ctx context.Context, keyID string, kind domain.ResourceKind, v Via) (*Resource, *Key, *Refusal) {
	s.mu.Lock()
	k := s.keys[keyID]
	if k != nil {
		k = k.clone()
	}
	s.mu.Unlock()
	if k == nil || k.RevokedAt != nil {
		return nil, nil, &Refusal{"key", "this key was revoked. Copy the current connection string from the resource's settings, or redeploy the service so it gets the new one"}
	}
	res, err := s.Resource(ctx, k.ResourceID)
	if errors.Is(err, ErrUnknown) || err == nil && res.Kind != kind {
		return nil, k, &Refusal{"key", "the resource this key was made for no longer exists. Connect the service to the one it should use and redeploy it"}
	}
	if err != nil {
		return nil, k, &Refusal{"unavailable", "Kild could not read the resource's settings just now. Retry in a moment"}
	}
	if why := s.Forbidden(kind, res.Chain()); why != "" {
		return res, k, &Refusal{"off", why}
	}
	if !res.Config.Enabled {
		return res, k, &Refusal{"off", "the connection string of " + res.Name + " is turned off. Turn it on in its Settings, under Connection string, and deploy the change"}
	}
	if !v.Public() {
		if v.Env != res.Env {
			return res, k, &Refusal{"key", "this key belongs to another environment. Every environment (a preview too) has its own keys: use the variables of this one"}
		}
		return res, k, nil
	}
	if !res.Config.Public {
		return res, k, &Refusal{"private", res.Name + " is only reachable inside its environment. Turn on Reachable from outside in its Settings, under Connection string, and deploy the change"}
	}
	if !allowed(res.Config.Addresses, v.Client) {
		return res, k, &Refusal{"address", fmt.Sprintf("the address %s is not allowed. Add it to the connection string's allowed addresses in the settings of %s", v.Client, res.Name)}
	}
	return res, k, nil
}

func allowed(list []string, a netip.Addr) bool {
	if len(list) == 0 {
		return true
	}
	return slices.ContainsFunc(list, func(s string) bool {
		p, err := ParseAddress(s)
		return err == nil && p.Contains(a.Unmap())
	})
}

// ParseAddress reads an address or a CIDR range.
func ParseAddress(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an IP address or a range like 203.0.113.0/24", s)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// reconcilable are the environments with resources, and those gone since
// whose listeners are still open or whose error is still kept.
func (s *Service) reconcilable(ctx context.Context) []string {
	var out []string
	if s.o.Envs != nil {
		out = s.o.Envs(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out = slices.AppendSeq(slices.Clone(out), maps.Keys(s.priv))
	out = slices.AppendSeq(out, maps.Keys(s.warned))
	slices.Sort(out)
	return slices.Compact(out)
}
