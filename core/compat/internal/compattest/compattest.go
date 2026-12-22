// Package compattest is the fixture of the connection string tests: real
// key-value and queue services over a temporary data directory, environments
// kept in memory, and private listeners on 127.0.0.1.
package compattest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/queues"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/gen/kild/kv/v1/kvv1connect"
	"github.com/lu2000luk/kild/gen/kild/queue/v1/queuev1connect"
	kvbuiltin "github.com/lu2000luk/kild/plugins/kv/builtin"
	queuebuiltin "github.com/lu2000luk/kild/plugins/queue/builtin"
)

// Remote is the instance id of a store that runs as a component: setting
// kv.instance or queue.instance to it puts new resources there, and Down
// stops it from answering.
const Remote = "remote"

// Rig is one Kild with one project.
type Rig struct {
	T       testing.TB
	Ctx     context.Context
	Store   store.Store
	Cfg     *config.Resolver
	KV      *kvs.Service
	Queues  *queues.Service
	Compat  *compat.Service
	Project string
	// Serve runs the fronts; fill it before Start.
	Serve map[domain.ResourceKind]func(net.Listener, string)
	// Down makes the Remote store unreachable.
	Down atomic.Bool
	// Kept is what compat.Options.Kept answers.
	Kept atomic.Bool

	mu      sync.Mutex
	docs    map[string]*domain.Document
	fail    error             // what reading a document answers
	refuse  error             // what listening answers
	real    map[string]string // address asked for → address listened on
	lines   []compat.Line
	exposed map[string][]compat.NodeService
	offset  time.Duration
}

// New makes a Rig; Start runs its compat.Service.
func New(t testing.TB) *Rig {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_t")
	cfg := config.NewResolver(config.NewMemStore(), nil)
	dir := t.TempDir()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	r := &Rig{T: t, Ctx: ctx, Store: st, Cfg: cfg, Project: p.ID, Serve: map[domain.ResourceKind]func(net.Listener, string){},
		docs: map[string]*domain.Document{}, real: map[string]string{}, exposed: map[string][]compat.NodeService{}}
	r.Kept.Store(true)
	files := func(name string) *projdb.Manager {
		db := projdb.New(projdb.Options{Dir: filepath.Join(dir, name), Config: cfg})
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	conn := r.component(files("remote"))
	db, log := files("appdata"), slog.New(slog.DiscardHandler)
	r.KV = kvs.New(kvs.Options{Store: st, Config: cfg, Log: log, DB: db, Now: r.Now, Head: r.head, EnvOf: r.envOf, Envs: r.envs, Conn: conn})
	r.Queues = queues.New(queues.Options{Store: st, Config: cfg, Log: log, DB: db, Now: r.Now, Head: r.head, EnvOf: r.envOf, Envs: r.envs, Conn: conn})
	r.Reopen()
	return r
}

// Reopen replaces Compat by a new one over the same store, as a restart does.
func (r *Rig) Reopen() {
	root := dataapi.Key{ID: "r1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	r.Compat = compat.New(compat.Options{Store: r.Store, Config: r.Cfg, Log: slog.New(slog.DiscardHandler), Now: r.Now, Head: r.head, EnvOf: r.envOf, Envs: r.envs, Serve: r.Serve,
		Project: func(_ context.Context, env string) (string, error) { return r.Project, nil },
		EnvKey:  func(env string) (dataapi.Key, bool) { return dataapi.EnvKey(root, env), true },
		Kept:    func(context.Context, domain.ResourceKind, string) bool { return r.Kept.Load() },
		Expose: func(_ context.Context, env string, s []compat.NodeService) (string, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.exposed[env] = s
			return gateway(env), nil
		},
		Line: func(_ string, l compat.Line) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.lines = append(r.lines, l)
		},
		Listen: func(addr string) (net.Listener, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.refuse != nil {
				return nil, r.refuse
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				r.real[addr] = ln.Addr().String()
			}
			return ln, err
		},
	})
}

func gateway(env string) string { return "gw-" + env }

// component serves a second pair of stores over HTTP, as the component host does.
func (r *Rig) component(db *projdb.Manager) func(string) (component.Conn, error) {
	kv, q := kvbuiltin.NewEngine(db, r.Cfg, Remote), queuebuiltin.NewEngine(db, r.Cfg, Remote)
	kv.Now, q.Now = r.Now, r.Now
	mux := http.NewServeMux()
	mux.Handle(kvv1connect.NewKVServiceHandler(kv))
	mux.Handle(queuev1connect.NewQueueServiceHandler(q))
	srv := httptest.NewServer(mux)
	r.T.Cleanup(srv.Close)
	return func(id string) (component.Conn, error) {
		if id != Remote {
			return component.Conn{}, fmt.Errorf("no component %s", id)
		}
		return component.Conn{BaseURL: srv.URL, HTTPClient: &http.Client{Transport: tripper(func(q *http.Request) (*http.Response, error) {
			if r.Down.Load() {
				return nil, errors.New("connection refused")
			}
			return http.DefaultTransport.RoundTrip(q)
		})}}, nil
	}
}

type tripper func(*http.Request) (*http.Response, error)

func (f tripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Start loads the keys and runs Compat until the test ends, checking open
// connections every 50 ms.
func (r *Rig) Start() {
	r.T.Helper()
	r.Set(compat.SetCheckEvery.Key, 50)
	if err := r.Compat.Load(r.Ctx); err != nil {
		r.T.Fatal(err)
	}
	ctx, cancel := context.WithCancel(r.Ctx)
	done := make(chan struct{})
	go func() { defer close(done); r.Compat.Run(ctx) }()
	r.T.Cleanup(func() { cancel(); <-done })
}

// Now is the real time plus what Advance added.
func (r *Rig) Now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Add(r.offset)
}

// Advance moves the clock.
func (r *Rig) Advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offset += d
}

// Set changes an instance setting.
func (r *Rig) Set(key string, v any) {
	r.T.Helper()
	if err := r.Cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		r.T.Fatal(err)
	}
}

// SetProject changes a setting of the project.
func (r *Rig) SetProject(key string, v any) {
	r.T.Helper()
	if err := r.Cfg.Set(config.Ref{Scope: config.ScopeProject, ID: r.Project}, key, v, "test"); err != nil {
		r.T.Fatal(err)
	}
}

// Res is a resource with a config.
func Res(kind domain.ResourceKind, name string, cfg map[string]any) *domain.Resource {
	sp, _ := json.Marshal(map[string]any{"config": cfg})
	return &domain.Resource{Kind: kind, Name: name, Spec: sp}
}

// On is a config with its connection string turned on; more goes into "compat".
func On(more map[string]any) map[string]any {
	c := map[string]any{"enabled": true}
	maps.Copy(c, more)
	return map[string]any{"compat": c}
}

// Env makes an environment with resources and their storage.
func (r *Rig) Env(name string, res map[string]*domain.Resource) string {
	r.T.Helper()
	doc := domain.NewDocument()
	maps.Copy(doc.Resources, res)
	e := &domain.Environment{ProjectID: r.Project, Name: name}
	if err := r.Store.CreateEnvironment(r.Ctx, e, doc); err != nil {
		r.T.Fatal(err)
	}
	r.mu.Lock()
	r.docs[e.ID] = doc
	r.mu.Unlock()
	r.applied(e.ID)
	return e.ID
}

// Apply changes an environment's resources with a new revision; a nil resource is removed.
func (r *Rig) Apply(env string, res map[string]*domain.Resource) {
	r.T.Helper()
	rev, err := r.Store.GetRevision(r.Ctx, env, 0)
	if err != nil {
		r.T.Fatal(err)
	}
	doc := rev.Document
	for id, x := range res {
		if x == nil {
			delete(doc.Resources, id)
		} else {
			doc.Resources[id] = x
		}
	}
	if _, err := r.Store.AppendRevision(r.Ctx, env, rev.Number, doc, "test"); err != nil {
		r.T.Fatal(err)
	}
	r.mu.Lock()
	r.docs[env] = doc
	r.mu.Unlock()
	r.applied(env)
}

func (r *Rig) applied(env string) {
	r.T.Helper()
	if err := errors.Join(r.KV.Reconcile(r.Ctx, env), r.Queues.Reconcile(r.Ctx, env)); err != nil {
		r.T.Fatal(err)
	}
	r.Compat.Kick(env)
}

// DropEnv forgets an environment, as deleting it does.
func (r *Rig) DropEnv(env string) {
	r.mu.Lock()
	delete(r.docs, env)
	r.mu.Unlock()
	r.Compat.Kick(env)
}

// Fail makes reading documents fail with err (nil: works again).
func (r *Rig) Fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = err
}

// Refuse makes listening fail with err (nil: works again).
func (r *Rig) Refuse(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refuse = err
}

func (r *Rig) head(_ context.Context, env string) (*domain.Document, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return nil, r.fail
	}
	if d := r.docs[env]; d != nil {
		return d, nil
	}
	return nil, store.ErrNotFound
}

func (r *Rig) envOf(_ context.Context, id string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return "", r.fail
	}
	for env, d := range r.docs {
		if d.Resources[id] != nil {
			return env, nil
		}
	}
	return "", store.ErrNotFound
}

func (r *Rig) envs(context.Context) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Collect(maps.Keys(r.docs))
}

// Lines are the access log lines so far.
func (r *Rig) Lines() []compat.Line {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

// Exposed are the private names an environment published last.
func (r *Rig) Exposed(env string) []compat.NodeService {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exposed[env]
}

// Listening is the address an environment's front of a kind listened on last ("" never).
func (r *Rig) Listening(env string, kind domain.ResourceKind) string {
	port := compat.SetKVPort
	if kind == domain.KindQueue {
		port = compat.SetQueuePort
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.real[net.JoinHostPort(gateway(env), fmt.Sprint(port.Get(r.Cfg, config.Instance)))]
}

// Addr waits for an environment's front and returns its address.
func (r *Rig) Addr(env string, kind domain.ResourceKind) string {
	r.T.Helper()
	addr := ""
	r.Until("the listener of "+env, func() bool { addr = r.Listening(env, kind); return addr != "" })
	return addr
}

// Resource resolves a resource as the fronts do.
func (r *Rig) Resource(id string) *compat.Resource {
	r.T.Helper()
	res, err := r.Compat.Resource(r.Ctx, id)
	if err != nil {
		r.T.Fatal(err)
	}
	return res
}

// Key is a resource's primary key.
func (r *Rig) Key(id string) *compat.Key {
	r.T.Helper()
	res := r.Resource(id)
	k := r.Compat.Primary(res.Kind, res.Project, res.Env, id)
	if k == nil {
		r.T.Fatalf("%s has no primary key", id)
	}
	return k
}

// StoredKey is Key once it is stored: clients cannot sign in before.
func (r *Rig) StoredKey(id string) *compat.Key {
	r.T.Helper()
	r.Until("the first key of "+id, func() bool { return len(r.Compat.Keys(id)) > 0 })
	return r.Key(id)
}

// Until waits up to 15 seconds for ok.
func (r *Rig) Until(what string, ok func() bool) {
	r.T.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.T.Fatalf("waited 15 s for %s", what)
		}
	}
}

// Has fails the test when s lacks one of parts.
func Has(t testing.TB, what, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%s: %q does not say %q", what, s, p)
		}
	}
}
