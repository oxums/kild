// Package registry is Kild's embedded OCI registry: it stores the images Kild
// builds and serves them to the container runtime and to other nodes.
//
// It implements the OCI Distribution Specification v1.1
// (https://github.com/opencontainers/distribution-spec/blob/main/spec.md):
//
//   - end-1 GET /v2/ (API version check)
//   - end-2 GET/HEAD blobs (with Range), end-10 DELETE blobs
//   - end-4a/4b POST uploads (session or monolithic ?digest=), end-11 cross-repository mount
//     (falls back to a new session as the spec asks), end-5 PATCH chunks (Content-Range,
//     416 out of order), end-6 PUT ?digest= (optional last chunk), end-13 GET and end-14
//     DELETE upload sessions
//   - end-3 GET/HEAD, end-7a/7b PUT (incl. ?tag=), end-9 DELETE manifests by tag or digest
//   - end-8a/8b tags list with n/last and a Link header, the de-facto GET /v2/_catalog
//   - end-12a/12b referrers (with the artifactType filter) and the OCI-Subject response header
//   - the spec's error body and codes ("Error Codes" section)
//
// Not implemented: digest algorithms other than sha256 (end-4c), Docker schema 1
// manifests, token auth (basic auth only). Pull-through caching of public
// registries is in mirror.go.
//
// Why not Zot or go-containerregistry's registry (decision in docs/01-decisions.md):
// Zot pulls a very large dependency tree, and the go-containerregistry registry
// buffers uploads in memory. This one uses the standard library only and streams
// every upload to disk.
//
// Layout under the data directory:
//
//	blobs/sha256/<hex>                          content (layers, configs, manifests), written via temp file + rename
//	uploads/<id>, uploads/<id>.repo             upload session data and the repository it belongs to
//	repos/<name>/_blobs/sha256/<hex>            a blob is visible in <name> (pushed or mounted there)
//	repos/<name>/_manifests/sha256/<hex>        a manifest revision; the file holds its media type, mtime = last push/tag
//	repos/<name>/_referrers/sha256/<subj>/<hex> referrer descriptor (JSON) of a manifest with a subject
//	repos/<name>/_tags.json                     tag → digest
package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/oxums/kild/core/config"
)

var (
	setEnabled = config.NewBool("registry.enabled", true,
		config.Desc("Embedded registry", "Run the built-in OCI registry that stores built images."),
		config.NeedsRestart())
	setListen = config.NewString("registry.listen", "127.0.0.1:5100",
		config.Desc("Registry listen address", "Host and port of the built-in registry. Keep it on loopback: other nodes pull through the network between nodes (registry.mesh), with their own logins."),
		config.NeedsRestart())
	setDir = config.NewString("registry.dir", "",
		config.Desc("Registry directory", "Where images are stored. Default: <data dir>/registry."),
		config.NeedsRestart(), config.IsAdvanced())
	setUploadExpiry = config.NewDuration("registry.upload.expiry", 24*time.Hour,
		config.Desc("Upload expiry", "An unfinished upload untouched for this long is deleted."),
		config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000), config.IsAdvanced())
	setUploadSweep = config.NewDuration("registry.upload.sweep_interval", 15*time.Minute,
		config.Desc("Upload cleanup interval", "How often expired uploads are looked for."),
		config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), config.IsAdvanced())
	setGCInterval = config.NewDuration("registry.gc.interval", time.Hour,
		config.Desc("Garbage collection interval", "How often old images are pruned (retention) and unreferenced blobs deleted. Runs online."),
		config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000))
	setGCGrace = config.NewDuration("registry.gc.grace", time.Hour,
		config.Desc("Garbage collection grace", "Unreferenced blobs younger than this are kept, so pushes in progress survive a collection."),
		config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), config.IsAdvanced())
	setKeep = config.NewInt("registry.retention.keep", 10,
		config.Desc("Images kept per repository", "The newest N images of each repository are kept, plus any a live or rollback-eligible deployment uses. 0 turns retention off."),
		config.Range(0, 10_000))
	setUser = config.NewString("registry.auth.username", "",
		config.Desc("Registry username", "Turns on HTTP basic auth for the registry when set."),
		config.IsAdvanced())
	setPassword = config.NewString("registry.auth.password", "",
		config.Desc("Registry password", "Password for HTTP basic auth (used with registry.auth.username)."),
		config.IsSecret(), config.IsAdvanced())
	setManifestMax = config.NewInt("registry.manifest.max_size", 4<<20,
		config.Desc("Maximum manifest size", "Larger manifest pushes are refused with 413."),
		config.UnitOf("bytes"), config.Range(4096, 64<<20), config.IsAdvanced())
	setReadHeaderTimeout = config.NewDuration("registry.http.read_header_timeout", 10*time.Second,
		config.Desc("Registry request header timeout", "How long a client may take to send request headers."),
		config.UnitOf("ms"), config.Range(100, 600_000), config.NeedsRestart(), config.IsAdvanced())
	setIdleTimeout = config.NewDuration("registry.http.idle_timeout", 2*time.Minute,
		config.Desc("Registry keep-alive timeout", "How long an idle keep-alive connection stays open."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.NeedsRestart(), config.IsAdvanced())
)

// Enabled reports whether the registry should run (registry.enabled).
func Enabled(cfg *config.Resolver) bool { return setEnabled.Get(cfg, config.Instance) }

// RefHost is registry.listen as a host:port for image refs (an unspecified
// host becomes 127.0.0.1): builders push there and the node's containerd pulls
// from it (loopback registries are plain HTTP).
func RefHost(cfg *config.Resolver) string {
	l := setListen.Get(cfg, config.Instance)
	host, port, err := net.SplitHostPort(l)
	if err != nil {
		return l
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// Options configures Open.
type Options struct {
	Dir    string           // default storage directory; registry.dir overrides it when set
	Logger *slog.Logger     // nil: discard
	Config *config.Resolver // nil: defaults only
}

// Descriptor names one piece of content.
type Descriptor struct {
	Digest    string
	MediaType string
	Size      int64
}

// ErrNotFound is returned (wrapped) when a repository, tag or digest is unknown.
var ErrNotFound = errors.New("not found")

// Registry is an open registry. Safe for concurrent use.
type Registry struct {
	dir  string
	log  *slog.Logger
	cfg  *config.Resolver
	self string // random per process: how PullWasm notices it reached this server (wasm.go)

	// content: shared by writers that link content (commits, manifest puts, deletes),
	// exclusive for GC so it never deletes a blob being linked.
	content sync.RWMutex
	tagMu   sync.Mutex // _tags.json read-modify-write

	upMu    sync.Mutex // of the next two
	uploads map[string]*upload
	grants  map[*Grant]time.Time // open rights to upload, and since when (grant.go)

	protMu  sync.RWMutex
	protect ProtectFunc

	mirOnce sync.Once // pull-through cache state (mirror.go), made on first use
	mir     *mirror

	logins    LookupLogin   // who knows the login for an image (login.go); nil: nobody
	platforms platformCache // what images have builds for (platforms.go)
	ports     platformCache // what images say they listen on (ports.go)

	srvMu  sync.Mutex
	srv    *http.Server
	addr   string
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open opens (creating if needed) the registry storage. It does not listen;
// call Start, or mount Handler on your own server.
func Open(o Options) (*Registry, error) {
	cfg := o.Config
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	dir := setDir.Get(cfg, config.Instance)
	if dir == "" {
		dir = o.Dir
	}
	if dir == "" {
		return nil, errors.New("registry: no storage directory: set registry.dir (env KILD_REGISTRY_DIR) or pass Options.Dir")
	}
	for _, d := range []string{"blobs/sha256", "uploads", "repos"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(d)), 0o750); err != nil {
			return nil, fmt.Errorf("registry: create %s: %w (check that the Kild user may write there, or set registry.dir / KILD_REGISTRY_DIR to another directory)", filepath.Join(dir, d), err)
		}
	}
	r := &Registry{dir: dir, log: log.With("component", "registry"), cfg: cfg, self: newID(), uploads: map[string]*upload{}}
	r.dropOrphans() // half uploads of builds on other machines (grant.go)
	return r, nil
}

// Dir is the storage directory in use.
func (r *Registry) Dir() string { return r.dir }

// ProtectFunc loads, once per retention pass, which images must be kept
// whatever their age (those live deployments run).
type ProtectFunc func(ctx context.Context) (func(repo, digest string) bool, error)

// SetProtect installs the hook retention asks before deleting an image
// (live and rollback-eligible deployments). Until one is set, the background
// loop only collects garbage and never prunes images.
func (r *Registry) SetProtect(f ProtectFunc) {
	r.protMu.Lock()
	r.protect = f
	r.protMu.Unlock()
}

// Start listens on registry.listen, serves the registry and starts the
// background jobs (upload expiry, retention, GC). They stop with ctx or Close.
func (r *Registry) Start(ctx context.Context) error {
	r.srvMu.Lock()
	defer r.srvMu.Unlock()
	if r.srv != nil {
		return errors.New("registry: already started")
	}
	addr := setListen.Get(r.cfg, config.Instance)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("registry: cannot listen on %s: %w. Another program (a second kild, or a local Docker registry) may use the port, or the host is not an address of this machine. Set registry.listen (env KILD_REGISTRY_LISTEN, e.g. 127.0.0.1:5101), or turn the registry off with registry.enabled=false (KILD_REGISTRY_ENABLED=false)", addr, err)
	}
	r.addr = boundAddr(ln.Addr())
	r.srv = &http.Server{Handler: r.Handler(), ReadHeaderTimeout: setReadHeaderTimeout.Get(r.cfg, config.Instance),
		IdleTimeout: setIdleTimeout.Get(r.cfg, config.Instance), ErrorLog: slog.NewLogLogger(r.log.Handler(), slog.LevelWarn)}
	ctx, r.cancel = context.WithCancel(ctx)
	r.wg.Add(3)
	go func() {
		defer r.wg.Done()
		if err := r.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.log.Error("registry server stopped", "err", err)
		}
	}()
	go r.every(ctx, setUploadSweep, "upload cleanup", func(ctx context.Context) error {
		_, err := r.ExpireUploads(ctx)
		return err
	})
	go r.every(ctx, setGCInterval, "garbage collection", r.maintain)
	r.wg.Add(1)
	go r.every(ctx, setMirrorSweep, "pull-through cache eviction", r.mirrorSweep)
	r.writeMirrorHosts()
	r.log.Info("registry listening", "addr", r.addr, "dir", r.dir)
	return nil
}

// boundAddr turns a listener address into host:port usable in image refs
// (an unspecified host becomes 127.0.0.1).
func boundAddr(a net.Addr) string {
	host, port, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// Addr is the host:port the registry is bound to (empty before Start).
func (r *Registry) Addr() string {
	r.srvMu.Lock()
	defer r.srvMu.Unlock()
	return r.addr
}

// Close stops the server and the background jobs, waiting up to ctx.
func (r *Registry) Close(ctx context.Context) error {
	r.srvMu.Lock()
	srv, cancel := r.srv, r.cancel
	r.srvMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if r.mir != nil {
		r.saveMirrorStats()
	}
	var err error
	if srv != nil {
		err = srv.Shutdown(ctx)
	}
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	return err
}

// every runs fn after each interval (re-read every time, so changes apply live)
// until ctx ends. A failure or panic is logged, never fatal.
func (r *Registry) every(ctx context.Context, interval config.DurationSetting, what string, fn func(context.Context) error) {
	defer r.wg.Done()
	for {
		t := time.NewTimer(interval.Get(r.cfg, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		func() {
			defer func() {
				if p := recover(); p != nil {
					r.log.Error("registry "+what+" panicked; it will retry next interval", "panic", p)
				}
			}()
			if err := fn(ctx); err != nil && ctx.Err() == nil {
				r.log.Error("registry "+what+" failed; it will retry next interval", "err", err)
			}
		}()
	}
}

// maintain is the periodic job: retention for every repository (only once a
// protect hook is set), then GC.
func (r *Registry) maintain(ctx context.Context) error {
	r.protMu.RLock()
	load := r.protect
	r.protMu.RUnlock()
	if keep := setKeep.Get(r.cfg, config.Instance); keep > 0 && load != nil {
		protect, err := load(ctx)
		if err != nil {
			return fmt.Errorf("retention skipped, nothing pruned: cannot tell which images deployments use: %w", err)
		}
		repos, err := r.Repositories(ctx)
		if err != nil {
			return err
		}
		for _, repo := range repos {
			if r.isMirrorRepo(repo) {
				continue // the pull-through cache evicts by last use and size instead (mirror.go)
			}
			n, err := r.Retain(ctx, repo, keep, func(d string) bool { return protect(repo, d) })
			if err != nil {
				return err
			}
			if n > 0 {
				r.log.Info("registry retention removed images", "repo", repo, "removed", n, "kept", keep)
			}
		}
	}
	freed, n, err := r.GC(ctx)
	if n > 0 {
		r.log.Info("registry garbage collection", "blobs", n, "freed_bytes", freed)
	}
	return err
}
