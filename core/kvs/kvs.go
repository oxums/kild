// Package kvs is the key-value resource (D207, D271 to D274): a store on the
// canvas, kept by a kv/* store, reached by services through the data API
// (core/dataapi) with a resource token, and browsed and edited from its panel.
//
// A kv resource's keys live in its store: kv/builtin in the core by default
// (one SQLite file per store in the project's data directory, core/projdb),
// or a kv/* component instance bound to the resource (Bindings["kv"]), the
// environment, or kv.instance (kv/redis). The core talks to both through the
// kv.v1 contract, so the data API and the dashboard do not care which.
//
// Versions follow etcd's mod_revision [etcd-txn]: a counter per store bumped
// by every write, a key's version is the counter at its last write, and
// compare-and-set compares it (If-Match, If-None-Match: *). Limits follow the
// shape of Cloudflare KV's [cf-kv]: keys with a limit in bytes (there 512, here 2048 as in Deno KV [deno-kv]),
// "." and ".." refused, lists of up to 1000 keys in byte order with an opaque cursor.
package kvs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/store"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/gen/kild/kv/v1/kvv1connect"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
)

var group = config.GroupOf("Key-value")

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

// Flag turns key-value resources on.
var Flag = flags.Define("kv", true, flags.Beta, "Key-value stores",
	"Key-value resources on the canvas: services read and write keys through the data API with a scoped token, with versions, compare-and-set, expiry, lists by prefix, watch, and a browser to edit them.")

// Settings. kv.key.max_bytes, kv.value.max_bytes, kv.watch.buffer and the
// built-in store's own settings live in plugins/kv/builtin.
var (
	SetInstance = config.NewString("kv.instance", "", group, scoped,
		config.Desc("Key-value store", "Component instance (kv/redis…) new key-value resources keep their keys in when neither the resource nor its environment binds one. Empty: kv/builtin, inside Kild."))
	SetListMax = config.NewInt("kv.list.max", 1000, config.Range(1, 100_000), group, scoped,
		config.Desc("Keys per list", "Most keys one list returns (limit); larger limits are refused (400)."))
	SetBulkMax = config.NewInt("kv.bulk.max", 100, config.Range(1, 10_000), group, scoped,
		config.Desc("Operations per bulk", "Most keys one bulk read or bulk write may name. Imports write in batches of this size."))
	SetWatchMax = config.NewInt("kv.watch.max", 100, config.Range(1, 100_000), group, scoped,
		config.Desc("Watchers per store", "Most open watch streams one key-value store may have at once. Past it, new watches get 429."))
	SetWatchHeartbeat = config.NewDuration("kv.watch.heartbeat", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), group, config.In(config.ScopeInstance),
		config.Desc("Watch heartbeat", "A quiet watch stream gets a comment line this often, so proxies keep it open and clients notice a dead connection."))
	SetWatchWriteTimeout = config.NewDuration("kv.watch.write_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Watch write timeout", "A watch client that takes longer than this to read one event is disconnected; it resumes with Last-Event-ID."))
	SetSweepEvery = config.NewDuration("kv.sweep.interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), group, config.In(config.ScopeInstance),
		config.Desc("Expiry sweep interval", "How often expired keys are deleted from built-in stores. Reads hide an expired key at once either way; the sweep frees its space and tells watchers."))
	SetImportMax = config.NewInt("kv.import.max_bytes", 256<<20, config.UnitOf("bytes"), config.Range(1<<20, 64<<30), group, config.In(config.ScopeInstance, config.ScopeProject),
		config.Desc("Largest import", "Largest NDJSON file one import reads. Split bigger ones; an import is safe to run again."))
	SetGrace = config.NewDuration("kv.delete_grace", 7*24*time.Hour, config.UnitOf("ms"), config.Range(0, 365*24*3_600_000), group, config.In(config.ScopeInstance),
		config.Desc("Deleted store grace period", "A deleted key-value store's keys are kept this long; undoing the delete (or restoring the resource) brings them back. After it they are erased. 0 erases at the next pass."))
	SetReconcile = config.NewDuration("kv.reconcile_interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Key-value reconcile interval", "How often key-value stores are checked against the documents and deleted ones past their grace are erased (new revisions are handled at once)."))
	SetMetricsEvery = config.NewDuration("kv.metrics.interval", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), group, config.In(config.ScopeInstance),
		config.Desc("Key-value stats interval", "How often each store's key count, size and version are read for its card; a change goes out live."))
	SetOpTimeout = config.NewDuration("kv.op_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Key-value store timeout", "Longest the core waits for a key-value store to create, change, measure or erase a store."))
)

// Config is a kv resource's config (spec.config, the Settings tab).
type Config struct {
	ValueMaxBytes   int64 `json:"valueMaxBytes,omitempty"`   // 0: kv.value.max_bytes
	DefaultTTL      int64 `json:"defaultTtl,omitempty"`      // ms; 0: keys never expire unless a put says so
	TokenGeneration int64 `json:"tokenGeneration,omitempty"` // bumped by Rotate tokens; older tokens get 401
}

// ConfigOf reads a kv resource's config.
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

// Settings are the store settings of a kv resource: its config over the defaults.
func (s *Service) Settings(projectID, envID string, c Config) *kvv1.Settings {
	ch := chain(projectID, envID)
	v := uint64(max(builtin.SetValueMax.Get(s.cfg, ch), 1)) //nolint:gosec // positive
	if c.ValueMaxBytes > 0 {
		v = uint64(c.ValueMaxBytes)
	}
	return &kvv1.Settings{ValueMaxBytes: v, KeyMaxBytes: uint32(min(max(builtin.SetKeyMax.Get(s.cfg, config.Instance), 1), 1<<20))} //nolint:gosec // bounded
}

// Backend is a key-value store: the core's own kv/builtin engine or a component's client.
type Backend interface {
	GetCapabilities(context.Context, *connect.Request[kvv1.GetCapabilitiesRequest]) (*connect.Response[kvv1.GetCapabilitiesResponse], error)
	Ensure(context.Context, *connect.Request[kvv1.EnsureRequest]) (*connect.Response[kvv1.EnsureResponse], error)
	Drop(context.Context, *connect.Request[kvv1.DropRequest]) (*connect.Response[kvv1.DropResponse], error)
	Stats(context.Context, *connect.Request[kvv1.StatsRequest]) (*connect.Response[kvv1.StatsResponse], error)
	Get(context.Context, *connect.Request[kvv1.GetRequest]) (*connect.Response[kvv1.GetResponse], error)
	BatchGet(context.Context, *connect.Request[kvv1.BatchGetRequest]) (*connect.Response[kvv1.BatchGetResponse], error)
	Put(context.Context, *connect.Request[kvv1.PutRequest]) (*connect.Response[kvv1.PutResponse], error)
	Delete(context.Context, *connect.Request[kvv1.DeleteRequest]) (*connect.Response[kvv1.DeleteResponse], error)
	Bulk(context.Context, *connect.Request[kvv1.BulkRequest]) (*connect.Response[kvv1.BulkResponse], error)
	Incr(context.Context, *connect.Request[kvv1.IncrRequest]) (*connect.Response[kvv1.IncrResponse], error)
	Expire(context.Context, *connect.Request[kvv1.ExpireRequest]) (*connect.Response[kvv1.ExpireResponse], error)
	List(context.Context, *connect.Request[kvv1.ListRequest]) (*connect.Response[kvv1.ListResponse], error)
	Clear(context.Context, *connect.Request[kvv1.ClearRequest]) (*connect.Response[kvv1.ClearResponse], error)
	// Watch sends changes to send until ctx ends, send fails or the store ends the stream.
	Watch(ctx context.Context, m *kvv1.WatchRequest, send func(*kvv1.WatchResponse) error) error
	// Export sends every entry, a page at a time.
	Export(ctx context.Context, m *kvv1.ExportRequest, send func(*kvv1.ExportResponse) error) error
}

// engineBackend is the core's own engine as a Backend (its streams call send directly).
type engineBackend struct{ *builtin.Engine }

func (b engineBackend) Watch(ctx context.Context, m *kvv1.WatchRequest, send func(*kvv1.WatchResponse) error) error {
	return b.WatchTo(ctx, m, send)
}

func (b engineBackend) Export(ctx context.Context, m *kvv1.ExportRequest, send func(*kvv1.ExportResponse) error) error {
	return b.ExportTo(ctx, m, send)
}

// clientBackend is a kv/* component as a Backend.
type clientBackend struct{ kvv1connect.KVServiceClient }

func (b clientBackend) Watch(ctx context.Context, m *kvv1.WatchRequest, send func(*kvv1.WatchResponse) error) error {
	st, err := b.KVServiceClient.Watch(ctx, connect.NewRequest(m))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	for st.Receive() {
		if err := send(st.Msg()); err != nil {
			return err
		}
	}
	return st.Err()
}

func (b clientBackend) Export(ctx context.Context, m *kvv1.ExportRequest, send func(*kvv1.ExportResponse) error) error {
	st, err := b.KVServiceClient.Export(ctx, connect.NewRequest(m))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	for st.Receive() {
		if err := send(st.Msg()); err != nil {
			return err
		}
	}
	return st.Err()
}

// Options wire a Service to the core.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Log    *slog.Logger
	// DB holds the core's kv/builtin files (one per store, per project).
	DB *projdb.Manager
	// Conn reaches a kv/* component instance (component.Host.Conn); nil: builtin only.
	Conn func(id string) (component.Conn, error)
	// Head returns an environment's head document from memory (the API's resource index).
	Head func(ctx context.Context, envID string) (*domain.Document, error)
	// EnvOf returns the environment of a resource from memory.
	EnvOf func(ctx context.Context, resID string) (string, error)
	// Envs lists the environments that have resources, from memory.
	Envs func(ctx context.Context) []string
	// Live publishes an ephemeral event on the environment's topic (kv.stats).
	Live func(ctx context.Context, envID, kind, id string, data any)
	// Held says that a deleted store's keys must stay after its grace period:
	// going back in time can still be undone (core/timetravel). nil: never.
	Held func(ctx context.Context, resID string) (bool, error)
	// Now is the clock (tests); nil: time.Now.
	Now func() time.Time
}

// Service runs key-value resources.
type Service struct {
	o   Options
	st  store.Store
	cfg *config.Resolver
	log *slog.Logger

	eng  *builtin.Engine
	kick chan string

	mu       sync.Mutex
	clients  map[string]Backend
	projects map[string]string // environment → project
	recs     map[string]*Record
	envMu    map[string]*sync.Mutex
	warned   map[string]string // store → the last error logged
	stats    map[string]Stats  // store → the last sample
	watchers map[string]int    // store → open watch streams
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
		warned: map[string]string{}, stats: map[string]Stats{}, watchers: map[string]int{}}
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

// Name is a store's name in its kv/* store: "<project id>/<resource id>".
func Name(projectID, resID string) string { return projectID + "/" + resID }

// ErrNoStore: the resource's store is not running or not set up.
var ErrNoStore = errors.New("key-value store unavailable")

// Backend returns the store of an instance id ("" = the core's kv/builtin).
func (s *Service) Backend(instance string) (Backend, error) {
	if instance == "" || instance == "builtin" {
		if s.eng == nil {
			return nil, fmt.Errorf("%w: this server has no data directory for built-in key-value stores; start kild serve with --data-dir", ErrNoStore)
		}
		return engineBackend{s.eng}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.clients[instance]; ok {
		return c, nil
	}
	if s.o.Conn == nil {
		return nil, fmt.Errorf("%w: key-value store %s needs the component host, which this server runs without", ErrNoStore, instance)
	}
	conn, err := s.o.Conn(instance)
	if err != nil {
		return nil, fmt.Errorf("%w: key-value store %s is not running (%v): start it in Settings › Components", ErrNoStore, instance, err)
	}
	c := clientBackend{kvv1connect.NewKVServiceClient(conn.HTTPClient, conn.BaseURL)}
	s.clients[instance] = c
	return c, nil
}

// instanceFor picks a kv resource's store: the resource's binding, the
// environment's, kv.instance, else kv/builtin ("").
func (s *Service) instanceFor(projectID, envID string, doc *domain.Document, r *domain.Resource) string {
	if id := r.Bindings["kv"]; id != "" {
		return id
	}
	if doc != nil {
		if id := doc.Bindings["kv"]; id != "" {
			return id
		}
	}
	return SetInstance.Get(s.cfg, chain(projectID, envID))
}

// KV is a kv resource as the data API and the dashboard see it.
type KV struct {
	ID, Env, Project, Name string
	Instance               string
	Config                 Config
	Settings               *kvv1.Settings
	Backend                Backend
	data                   string // Record.Data
}

// StoreName is the resource's name in its store.
func (k *KV) StoreName() string { return Name(k.Project, cmp.Or(k.data, k.ID)) }

// Chain is the config chain of the resource.
func (k *KV) Chain() config.Chain { return chain(k.Project, k.Env) }

// ErrNotKV: the id is not a kv resource of a head revision.
var ErrNotKV = errors.New("not a key-value store")

// Get resolves a kv resource from the in-memory head documents.
func (s *Service) Get(ctx context.Context, resID string) (*KV, error) {
	envID, err := s.o.EnvOf(ctx, resID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrNotKV, resID)
	}
	doc, err := s.o.Head(ctx, envID)
	if err != nil {
		return nil, err
	}
	r := doc.Resources[resID]
	if r == nil || r.Kind != domain.KindKV {
		return nil, fmt.Errorf("%w: %s", ErrNotKV, resID)
	}
	pid, err := s.ProjectOf(ctx, envID)
	if err != nil {
		return nil, err
	}
	return s.kvOf(ctx, pid, envID, doc, resID, r)
}

func (s *Service) kvOf(ctx context.Context, pid, envID string, doc *domain.Document, resID string, r *domain.Resource) (*KV, error) {
	c := ConfigOf(r)
	k := &KV{ID: resID, Env: envID, Project: pid, Name: r.Name, Instance: s.instanceFor(pid, envID, doc, r), Config: c, Settings: s.Settings(pid, envID, c)}
	rec, err := s.Record(ctx, resID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err // its keys may be in another store than its own name says
	}
	if rec != nil {
		k.data = rec.Data
	}
	b, err := s.Backend(k.Instance)
	if err != nil {
		return k, err
	}
	k.Backend = b
	return k, nil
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

// Message is the readable part of a store error, without the code prefix.
func Message(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// Call runs a store call; a store whose storage is not made yet (its
// revision's reconcile has not run) is made once and the call retried.
func Call[T any](ctx context.Context, s *Service, k *KV, f func() (*connect.Response[T], error)) (*connect.Response[T], error) {
	res, err := f()
	if connect.CodeOf(err) == connect.CodeNotFound && !isKeyMissing(err) {
		if rerr := s.Reconcile(ctx, k.Env); rerr == nil {
			res, err = f()
		}
	}
	return res, err
}

// isKeyMissing tells a missing key (Get, Expire) from a missing store, both CodeNotFound.
func isKeyMissing(err error) bool {
	m := Message(err)
	return len(m) > 7 && m[:7] == "no key "
}

// ---- records and reconcile ----

// KindRecord is the record kind of a kv resource's store state ("kv.resource", id = resource id).
const KindRecord = "kv.resource"

// Record is what the core knows about a kv resource's storage: which store
// holds it, the settings last applied, and when it was deleted (its keys are
// kept until the grace period ends, so undoing the delete brings them back).
type Record struct {
	ResourceID    string          `json:"resourceId"`
	EnvironmentID string          `json:"environmentId"`
	ProjectID     string          `json:"projectId"`
	Name          string          `json:"name"`
	Instance      string          `json:"instance"`
	Data          string          `json:"data,omitempty"` // the id its keys are kept under after going back in time (core/timetravel); empty: its own
	Settings      json.RawMessage `json:"settings,omitempty"`
	CreatedAt     time.Time       `json:"createdAt"`
	DeletedAt     *time.Time      `json:"deletedAt,omitempty"`
}

// store is the name its keys are kept under.
func (r *Record) store() string { return Name(r.ProjectID, cmp.Or(r.Data, r.ResourceID)) }

func putRecord(ctx context.Context, ops store.Ops, r *Record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return ops.PutRecord(ctx, &store.Record{Kind: KindRecord, ID: r.ResourceID, Scope: "environment", ScopeID: r.EnvironmentID, Data: data})
}

func (s *Service) list(ctx context.Context, f store.RecordFilter) ([]*Record, error) {
	f.Kind = KindRecord
	l, err := s.st.ListRecords(ctx, f, store.Page{Limit: 100_000})
	if err != nil {
		return nil, err
	}
	out := make([]*Record, 0, len(l.Items))
	for _, raw := range l.Items {
		var r Record
		if json.Unmarshal(raw.Data, &r) == nil {
			out = append(out, &r)
		}
	}
	return out, nil
}

// GraceEnd is when a deleted store's keys are erased.
func (s *Service) GraceEnd(r *Record) time.Time {
	if r.DeletedAt == nil {
		return time.Time{}
	}
	return r.DeletedAt.Add(SetGrace.Get(s.cfg, nil))
}

func (s *Service) lockEnv(id string) func() {
	s.mu.Lock()
	m := s.envMu[id]
	if m == nil {
		m = new(sync.Mutex)
		s.envMu[id] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// Reconcile brings an environment's kv stores in line with its head
// document: a new resource gets its storage (Ensure, idempotent), a changed
// config is applied, a removed one starts its grace period, and one past it
// is erased. Per-store failures are logged once and retried on the next pass.
func (s *Service) Reconcile(ctx context.Context, envID string) error {
	defer s.lockEnv(envID)()
	recs, err := s.list(ctx, store.RecordFilter{Scope: "environment", ScopeIDs: []string{envID}})
	if err != nil {
		return err
	}
	doc := domain.NewDocument()
	if rev, err := s.st.GetRevision(ctx, envID, 0); err == nil {
		doc = rev.Document
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	pid, err := s.ProjectOf(ctx, envID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		pid = "" // the environment is gone: erase what is past its grace below
	}
	byRes := map[string]*Record{}
	for _, r := range recs {
		byRes[r.ResourceID] = r
		s.remember(r)
	}
	now := s.now().UTC()
	opCtx, cancel := context.WithTimeout(ctx, SetOpTimeout.Get(s.cfg, nil))
	defer cancel()
	var firstErr error
	live := map[string]bool{}
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindKV || pid == "" {
			continue
		}
		live[id] = true
		k, err := s.kvOf(ctx, pid, envID, doc, id, r)
		if err == nil {
			err = s.ensure(opCtx, k, byRes[id], now)
		}
		if err != nil {
			if s.warnOnce(id, Message(err)) {
				s.log.Warn("key-value storage", "environment", envID, "store", r.Name, "err", err)
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("key-value store “%s”: %w", r.Name, err)
			}
			continue
		}
		s.warnOnce(id, "")
	}
	for _, rec := range recs {
		if live[rec.ResourceID] {
			continue
		}
		if rec.DeletedAt == nil {
			rec.DeletedAt = &now
			if err := putRecord(ctx, s.st, rec); err != nil {
				return err
			}
			s.remember(rec)
			s.log.Info("key-value store deleted; keys kept for the grace period", "store", rec.Name, "until", s.GraceEnd(rec))
		}
		if !now.Before(s.GraceEnd(rec)) {
			if s.o.Held != nil {
				if held, err := s.o.Held(ctx, rec.ResourceID); held || err != nil {
					continue
				}
			}
			if err := s.erase(opCtx, rec); err != nil {
				s.log.Warn("erasing a deleted key-value store", "store", rec.Name, "err", err)
			}
		}
	}
	return firstErr
}

// ensure creates or updates a store when its record says it must.
func (s *Service) ensure(ctx context.Context, k *KV, rec *Record, now time.Time) error {
	want, _ := json.Marshal(k.Settings)
	if rec != nil && rec.DeletedAt == nil && rec.Instance == k.Instance && sameSettings(rec.Settings, k.Settings) && rec.Name == k.Name {
		s.remember(rec)
		return nil
	}
	if rec != nil && rec.Instance != k.Instance && rec.DeletedAt == nil {
		// shortcut: changing a store's backend starts it empty on the new one; the old one keeps its keys until erased by hand. Export and import move them.
		s.log.Warn("key-value store moved to another backend; its keys stay on the old one", "store", k.Name, "from", rec.Instance, "to", k.Instance)
	}
	if _, err := k.Backend.Ensure(ctx, connect.NewRequest(&kvv1.EnsureRequest{Store: k.StoreName(), Settings: k.Settings})); err != nil {
		return err
	}
	if rec == nil {
		rec = &Record{ResourceID: k.ID, EnvironmentID: k.Env, ProjectID: k.Project, CreatedAt: now}
	}
	rec.Name, rec.Instance, rec.Settings, rec.DeletedAt = k.Name, k.Instance, want, nil
	if err := putRecord(ctx, s.st, rec); err != nil {
		return err
	}
	s.remember(rec)
	return nil
}

func sameSettings(raw json.RawMessage, want *kvv1.Settings) bool {
	if len(raw) == 0 {
		return false
	}
	var have kvv1.Settings
	if json.Unmarshal(raw, &have) != nil {
		return false
	}
	return proto.Equal(&have, want)
}

// Record returns a store's record, from memory once reconciled.
func (s *Service) Record(ctx context.Context, resID string) (*Record, error) {
	s.mu.Lock()
	r := s.recs[resID]
	s.mu.Unlock()
	if r != nil {
		c := *r
		return &c, nil
	}
	raw, err := s.st.GetRecord(ctx, KindRecord, resID)
	if err != nil {
		return nil, err
	}
	var out Record
	if err := json.Unmarshal(raw.Data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Service) remember(r *Record) {
	c := *r
	s.mu.Lock()
	s.recs[r.ResourceID] = &c
	s.mu.Unlock()
}

// erase deletes a store's keys and forgets it.
func (s *Service) erase(ctx context.Context, rec *Record) error {
	b, err := s.Backend(rec.Instance)
	if err != nil {
		return err
	}
	if _, err := b.Drop(ctx, connect.NewRequest(&kvv1.DropRequest{Store: rec.store()})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return err
	}
	if err := s.st.DeleteRecord(ctx, KindRecord, rec.ResourceID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	s.mu.Lock()
	delete(s.recs, rec.ResourceID)
	delete(s.stats, rec.ResourceID)
	s.mu.Unlock()
	return nil
}

// warnOnce records msg as a store's current error and reports whether it is new ("" clears).
func (s *Service) warnOnce(id, msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warned[id] == msg {
		return false
	}
	if msg == "" {
		delete(s.warned, id)
	} else {
		s.warned[id] = msg
	}
	return true
}

// Problem is a store's current storage error ("" when fine), for the dashboard.
func (s *Service) Problem(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.warned[id]
}

// Kick asks for an environment's reconcile (after an apply, a rotation).
func (s *Service) Kick(envID string) {
	select {
	case s.kick <- envID:
	default:
	}
}

// Run reconciles after new revisions and on an interval, samples stats and
// sweeps expired keys of built-in stores, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTimer(0)
	defer t.Stop()
	m := time.NewTimer(SetMetricsEvery.Get(s.cfg, nil))
	defer m.Stop()
	w := time.NewTimer(SetSweepEvery.Get(s.cfg, nil))
	defer w.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case env := <-s.kick:
			if err := s.Reconcile(ctx, env); err != nil && ctx.Err() == nil {
				s.log.Debug("key-value reconcile", "environment", env, "err", err)
			}
		case <-t.C:
			s.sweepRecords(ctx)
			t.Reset(SetReconcile.Get(s.cfg, nil))
		case <-m.C:
			s.sample(ctx)
			m.Reset(SetMetricsEvery.Get(s.cfg, nil))
		case <-w.C:
			s.SweepExpired(ctx)
			w.Reset(SetSweepEvery.Get(s.cfg, nil))
		}
	}
}

// sweepRecords reconciles every environment with kv records or kv resources.
func (s *Service) sweepRecords(ctx context.Context) {
	recs, err := s.list(ctx, store.RecordFilter{})
	if err != nil {
		s.log.Warn("key-value sweep", "err", err)
		return
	}
	envs := map[string]bool{}
	for _, r := range recs {
		envs[r.EnvironmentID] = true
	}
	if s.o.Envs != nil { // stores created while this server was down, or whose kick was dropped
		for _, env := range s.o.Envs(ctx) {
			if envs[env] {
				continue
			}
			doc, err := s.o.Head(ctx, env)
			if err != nil {
				continue
			}
			for _, r := range doc.Resources {
				if r != nil && r.Kind == domain.KindKV {
					envs[env] = true
					break
				}
			}
		}
	}
	for env := range envs {
		if ctx.Err() != nil {
			return
		}
		if err := s.Reconcile(ctx, env); err != nil {
			s.log.Debug("key-value reconcile", "environment", env, "err", err)
		}
	}
}

// SweepExpired deletes expired keys from every live built-in store.
func (s *Service) SweepExpired(ctx context.Context) {
	if s.eng == nil {
		return
	}
	s.mu.Lock()
	var names []string
	for _, r := range s.recs {
		if r.DeletedAt == nil && (r.Instance == "" || r.Instance == "builtin") {
			names = append(names, r.store())
		}
	}
	s.mu.Unlock()
	for _, n := range names {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.eng.Sweep(ctx, n); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			s.log.Debug("key-value expiry sweep", "store", n, "err", err) // reads hide expired keys meanwhile; the next pass retries
		}
	}
}

// Stats is a store's last sample, for its card (the kv.stats live event).
type Stats struct {
	Keys      uint64    `json:"keys"`
	SizeBytes uint64    `json:"sizeBytes"`
	Version   uint64    `json:"version"`
	KeysKnown bool      `json:"keysKnown"`
	At        time.Time `json:"at"`
}

// StatsOf converts a store's answer.
func StatsOf(now time.Time, r *kvv1.StatsResponse) Stats {
	return Stats{Keys: r.Keys, SizeBytes: r.SizeBytes, Version: r.Version, KeysKnown: r.KeysKnown, At: now.UTC()}
}

// sample reads every live store's stats and publishes the ones that changed.
func (s *Service) sample(ctx context.Context) {
	s.mu.Lock()
	recs := make([]Record, 0, len(s.recs))
	for _, r := range s.recs {
		if r.DeletedAt == nil {
			recs = append(recs, *r)
		}
	}
	s.mu.Unlock()
	for _, r := range recs {
		if ctx.Err() != nil {
			return
		}
		b, err := s.Backend(r.Instance)
		if err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, SetOpTimeout.Get(s.cfg, nil))
		res, err := b.Stats(cctx, connect.NewRequest(&kvv1.StatsRequest{Store: r.store()}))
		cancel()
		if err != nil {
			continue
		}
		st := StatsOf(s.now(), res.Msg)
		s.mu.Lock()
		prev, seen := s.stats[r.ResourceID]
		s.stats[r.ResourceID] = st
		s.mu.Unlock()
		if (!seen || prev.Version != st.Version || prev.SizeBytes != st.SizeBytes) && s.o.Live != nil {
			s.o.Live(ctx, r.EnvironmentID, "kv.stats", r.ResourceID, st)
		}
	}
}

// LastStats is a store's last sample (zero before the first).
func (s *Service) LastStats(id string) (Stats, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.stats[id]
	return st, ok
}

// watcher takes one of kv.watch.max slots of a store.
func (s *Service) watcher(k *KV) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watchers[k.ID] >= SetWatchMax.Get(s.cfg, k.Chain()) {
		return nil, false
	}
	s.watchers[k.ID]++
	return func() {
		s.mu.Lock()
		if s.watchers[k.ID]--; s.watchers[k.ID] <= 0 {
			delete(s.watchers, k.ID)
		}
		s.mu.Unlock()
	}, true
}
