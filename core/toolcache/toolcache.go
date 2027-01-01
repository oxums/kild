// Package toolcache is Kild's remote cache for build tools (D206, D231 to
// D233): one gateway in the core that speaks each tool's own cache protocol
// under /v1/cache/<tool>/ (Turborepo, Nx, Bazel, moon, Gradle, Maven, ccache,
// sccache over WebDAV, and Go through `kild cacheprog`) and keeps the blobs
// in a build cache component (bc/local, bc/s3, bc/fake) through the
// buildcache.v1 Blob calls. Tools without a remote cache keep their folders
// here, as archives (package folders, D470).
//
// Poisoning rule: a token says which scopes it reads (in order) and the one
// it writes. Trusted builds write "shared"; a pull request reads its own
// scope, then shared, and writes only its own; a fork gets no token. Tokens
// are signed, short-lived and checked with the key alone. A cache problem
// is always a miss for the tool, never a failed build.
//
// The projects of a workspace share what trusted builds write (D471, pool in
// gateway.go): "shared" then means one place for all of them. Everything else
// about the rule stays as it is.
package toolcache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Tool is one supported build tool.
type Tool struct {
	ID, Name string
	// Group is the language it belongs to, Keeps what is kept of it.
	Group, Keeps string
	// Remote: the tool has a remote cache of its own that the gateway speaks. The
	// others keep folders (package folders); some do both.
	Remote bool
	// Folders are where a tool has what is kept, as people know it.
	Folders []string
	// SavesTime: the tool reports how long a cached task took (Turborepo).
	SavesTime bool
	// InBuilds: Kild can set it up inside its own builds (Go needs the kild binary).
	InBuilds bool
	enabled  config.BoolSetting
}

func remote(id, name, group string, saves, inBuilds bool) Tool {
	t := Tool{ID: id, Name: name, Group: group, Keeps: "Task results", Remote: true, SavesTime: saves, InBuilds: inBuilds}
	what := "Serve " + name + "'s remote cache at /v1/cache/" + id + "/ and set it up in builds."
	if f, ok := folders.Lookup(id); ok {
		t.Keeps, t.Folders = "Results and downloads", at(f)
		what += " Its folders (" + strings.Join(t.Folders, ", ") + ") are kept for builds that start with empty ones."
	}
	t.enabled = enabledSetting(id, name+" cache", true, what+" Off: its requests are refused (the tool builds without the cache) and nothing is injected or kept.")
	return t
}

func folder(id, name, group, keeps string, on bool) Tool {
	f, ok := folders.Lookup(id)
	if !ok {
		panic("toolcache: package folders does not know " + id)
	}
	t := Tool{ID: id, Name: name, Group: group, Keeps: keeps, Folders: at(f), InBuilds: true}
	what := "Keep " + strings.Join(t.Folders, ", ") + " of a build that mounts it (RUN --mount=type=cache), and fill it where it is empty: on another build machine, in a pull request, on a new branch."
	if !on {
		what += " Off unless you turn it on, as it takes a lot of space."
	}
	t.enabled = enabledSetting(id, name+" cache", on, what+" Off: nothing is kept or filled.")
	return t
}

func enabledSetting(id, title string, on bool, what string) config.BoolSetting {
	return config.NewBool("toolcache."+id+".enabled", on, scoped, config.GroupOf("Tool caches"), config.Desc(title, what))
}

// at is where a tool has its folders when nobody moved them.
func at(t folders.Tool) (out []string) {
	for _, f := range t.Folders {
		if f.Project {
			out = append(out, f.At[0])
		} else {
			out = append(out, "~/"+f.At[0])
		}
	}
	return out
}

const (
	downloads = "Downloads"
	output    = "Build output"
	compiled  = "Downloads and compiled dependencies"
)

// Tools in display order: by language, the most used first. What was left out and
// why is in docs/36 (D470).
var Tools = []Tool{
	remote("turbo", "Turborepo", "JavaScript", true, true),
	remote("nx", "Nx", "JavaScript", false, true),
	remote("moon", "moon", "JavaScript", false, true),
	folder("npm", "npm", "JavaScript", downloads, true),
	folder("pnpm", "pnpm", "JavaScript", downloads, true),
	folder("yarn", "Yarn", "JavaScript", downloads, true),
	folder("bun", "Bun", "JavaScript", downloads, true),
	folder("deno", "Deno", "JavaScript", downloads, true),
	folder("next", "Next.js", "JavaScript", output, true),
	folder("webpack", "webpack", "JavaScript", output, true),
	folder("cargo", "Cargo", "Rust", compiled, true),
	remote("sccache", "sccache", "Rust", false, true), // C and C++ as well
	folder("uv", "uv", "Python", downloads, true),
	folder("pip", "pip", "Python", downloads, true),
	folder("poetry", "Poetry", "Python", downloads, true),
	remote("go", "Go", "Go", false, false),
	remote("gradle", "Gradle", "Java", false, true),
	remote("maven", "Maven", "Java", false, true),
	folder("sbt", "sbt", "Java", downloads, true),
	folder("nuget", "NuGet", ".NET", downloads, true),
	folder("composer", "Composer", "PHP", downloads, true),
	folder("bundler", "Bundler", "Ruby", downloads, true),
	folder("hex", "Mix and Hex", "Elixir and Erlang", compiled, true),
	folder("rebar3", "rebar3", "Elixir and Erlang", compiled, true),
	folder("dart", "Dart and Flutter", "Dart", downloads, true),
	remote("bazel", "Bazel", "Any language", false, true),
	remote("ccache", "ccache", "C and C++", false, true),
}

// IDs of the tools, in display order.
func IDs() []string {
	out := make([]string, len(Tools))
	for i, t := range Tools {
		out[i] = t.ID
	}
	return out
}

// Lookup finds a tool by id.
func Lookup(id string) (Tool, bool) {
	for _, t := range Tools {
		if t.ID == id {
			return t, true
		}
	}
	return Tool{}, false
}

var scoped = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject)

// Settings.
var (
	SetShare = config.NewBool("cache.share_projects", true, scoped, config.ClientVisible(), config.GroupOf("Tool caches"),
		config.Desc("Share between projects", "The projects of a workspace use one cache for their build tools, so what one has downloaded or built the others need not. It holds what builds of an environment's own branch wrote, never a pull request's. Whoever can deploy in one of them can then read what the builds of the others cached, private packages too, and put something in it: turn it off where projects do not trust each other. Off for the server or the workspace: off for all its projects, whatever they say."))
	SetShareQuota = config.NewInt("cache.share_max_bytes", 0, config.In(config.ScopeInstance, config.ScopeWorkspace), config.GroupOf("Tool caches"),
		config.Desc("Size of the shared cache", "What the projects of a workspace share is kept up to this size, next to what each has of its own. Past it uploads are refused and the oldest entries are pruned. 0: as much as one project may have, cache.prune.max_bytes."),
		config.UnitOf("bytes"), config.Range(0, 1<<50), config.ZeroMeans("Same as one project"))
	SetFolderBytes = config.NewInt("toolcache.folders.max_bytes", 2<<30, scoped, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Largest cache folder", "Of downloads over this only the newest are kept, and build output and compiled dependencies not at all. An archive with more is not unpacked."),
		config.UnitOf("bytes"), config.Range(1<<20, 100<<30))
	SetFolderFiles = config.NewInt("toolcache.folders.max_files", 300_000, scoped, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Most files in a cache folder", "Of downloads with more files only the newest are kept, and build output and compiled dependencies not at all. An archive with more is not unpacked."), config.Range(100, 10_000_000))
	SetFolderOthers = config.NewInt("toolcache.folders.others_max_bytes", 256<<20, scoped, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Largest archive of another project", "A folder with no archive for its lockfile begins with an older one of the project, or else with the newest of another project that is no larger than this: most of it would be unpacked for nothing. 0: never with another project's."),
		config.UnitOf("bytes"), config.Range(0, 100<<30), config.ZeroMeans("Never"))
	SetFolderFill = config.NewDuration("toolcache.folders.fill_timeout", time.Minute, scoped, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Time to fill cache folders", "How long a build may spend on filling its empty cache folders in all. What is not there by then is downloaded as without a cache."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000))
	SetFolderKeep = config.NewDuration("toolcache.folders.keep_timeout", time.Minute, scoped, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Time to keep cache folders", "How long a build may spend on packing and storing its cache folders once the image is there. A folder that takes longer is tried again after toolcache.folders.refresh, and one that had no time left by the next build."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000))
	SetFolderRefresh = config.NewDuration("toolcache.folders.refresh", 24*time.Hour, scoped, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Renew build output after", "Folders such as .next/cache change with every build. The kept one is replaced when it is older than this. Folders of downloads are kept once for each lockfile. One that is too large, or takes too long to store, is tried again after this time as well."),
		config.UnitOf("ms"), config.Range(0, 30*24*3_600_000))
	SetEnabled = config.NewBool("toolcache.enabled", true, scoped, config.GroupOf("Tool caches"),
		config.Desc("Tool caches", "Remote caches for build tools (Turborepo, Nx, Bazel, Gradle and others) behind one gateway, and the folders of tools that have none (npm, Cargo, Hex and others), stored in the build cache component. Off: the gateway refuses every request, and builds get nothing injected or filled."))
	SetMaxBlob = config.NewInt("toolcache.blob.max_bytes", 2<<30, config.GroupOf("Tool caches"),
		config.Desc("Largest cache entry", "An upload larger than this is refused before its body is read (Gradle and Maven treat that as not cacheable, the others as a failed upload, never a failed build)."),
		config.UnitOf("bytes"), config.Range(1<<20, 5<<30))
	SetQuota = config.NewInt("toolcache.quota.max_bytes", 0, config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Tool caches"),
		config.Desc("Tool cache size per project", "Uploads past this are refused (a miss for the tool) and the oldest entries are pruned. 0: the build cache's limit, cache.prune.max_bytes."),
		config.UnitOf("bytes"), config.Range(0, 1<<50), config.ZeroMeans("Same as the build cache"))
	SetMaxAge = config.NewDuration("toolcache.prune.max_age", 14*24*time.Hour, config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Tool caches"),
		config.Desc("Tool cache age limit", "Entries no build read or wrote for this long are pruned. 0: no age limit."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000))
	SetPruneEvery = config.NewDuration("toolcache.prune.interval", time.Hour, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Tool cache prune interval", "How often every project's tool caches are pruned to toolcache.quota.max_bytes and toolcache.prune.max_age."),
		config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000))
	SetBuildGrace = config.NewDuration("toolcache.token.build_grace", 10*time.Minute, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Build token grace", "A build's tool cache token lives for the build timeout (deploy.build.timeout) plus this."),
		config.UnitOf("ms"), config.Range(0, 24*3_600_000))
	SetLifetime = config.NewDuration("toolcache.token.lifetime", 12*time.Hour, config.GroupOf("Tool caches"),
		config.Desc("Tool cache token lifetime", "How long a token from `kild cache env` or POST /v1/cache/token lives when the request names none."),
		config.UnitOf("ms"), config.Range(60_000, 365*24*3_600_000))
	SetMaxLifetime = config.NewDuration("toolcache.token.max_lifetime", 30*24*time.Hour, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Longest tool cache token", "The longest lifetime a token request may ask for."),
		config.UnitOf("ms"), config.Range(60_000, 365*24*3_600_000))
	SetLeeway = config.NewDuration("toolcache.token.leeway", 30*time.Second, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Token clock leeway", "A token is still accepted this long after it expired, for clocks that disagree a little."),
		config.UnitOf("ms"), config.Range(0, 3_600_000))
	SetKey = config.NewString("toolcache.token.key", "", config.IsSecret(), config.IsAdvanced(), config.GroupOf("Tool caches"),
		config.Desc("Tool cache token key", "Signs tool cache tokens. Generated on first use. Changing it revokes every token at once (running builds then build without the cache)."))
	SetRate = config.NewInt("toolcache.rate", 200, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Requests per second per token", "Each token's sustained request rate at the gateway; above it the gateway answers 429 (a miss for the tool)."),
		config.Range(1, 100_000))
	SetBurst = config.NewInt("toolcache.rate_burst", 400, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Request burst per token", "Requests a token may make at once before toolcache.rate applies."),
		config.Range(1, 1_000_000))
	SetEndpoint = config.NewString("toolcache.endpoint", "", config.GroupOf("Tool caches"),
		config.Desc("Gateway address for builds", "The base URL builds and `kild cache env` use to reach the gateway, e.g. http://10.0.0.2:8080. Empty: Kild's public URL. ccache needs an http:// address (it does not speak HTTPS)."))
	SetSharedWrite = config.NewEnum("toolcache.shared_write", "environments", []string{"environments", "protected"}, config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Tool caches"),
		config.Desc("Who writes the shared cache", "environments: builds of every environment's own branch (never pull requests). protected: only builds in protected environments; the others write a scope of their own. Pull requests always read the shared cache and write their own; forks get nothing."))
	SetInstance = config.NewString("toolcache.instance", "", config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Tool cache store", "The build cache component instance that keeps tool cache entries. Empty: the first running one that supports tool caches, shared ones (bc/s3) first."))
	SetUsageTTL = config.NewDuration("toolcache.usage.refresh", 30*time.Second, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Quota check freshness", "How old a project's measured tool cache size may be when an upload is checked against the quota."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000))
	SetMetricsEvery = config.NewDuration("toolcache.metrics.interval", 30*time.Second, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Tool cache metrics interval", "How often toolcache_requests and toolcache_bytes are written to the telemetry store."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000))
	SetBackendTimeout = config.NewDuration("toolcache.backend.timeout", 10*time.Second, config.GroupOf("Tool caches"), config.IsAdvanced(),
		config.Desc("Store call timeout", "How long the gateway waits for the build cache component to start answering a lookup; a slower answer is a miss."),
		config.UnitOf("ms"), config.Range(500, 300_000))
)

// Flag lists toolcache.enabled with the platform flags.
var Flag = flags.Adopt(SetEnabled, flags.Beta)

// Instance is a running build cache component instance.
type Instance struct {
	ID, Component, Name string
	Shared, ToolCaches  bool
}

// Options wire a Service.
type Options struct {
	Config *config.Resolver
	Log    *slog.Logger
	// Instances lists the running build cache instances.
	Instances func(ctx context.Context) []Instance
	// Client reaches one.
	Client func(id string) (buildcachev1connect.BuildCacheServiceClient, error)
	// DefaultQuota is the build cache's per-project limit (cache.prune.max_bytes), for toolcache.quota.max_bytes 0.
	DefaultQuota func(chain config.Chain) int64
	// Projects lists every project (workspace, project), for the prune loop.
	Projects func(ctx context.Context) ([][2]string, error)
	// MainCutAt is when the main instance was last cut off (zero: never). Only asked for a token that was made
	// in a session that came through it: those from before count for nothing.
	MainCutAt func(ctx context.Context) (time.Time, error)
	// Metrics writes points to the telemetry store (nil: none).
	Metrics func(pts ...*telemetryv1.MetricPoint)
	// DataDir keeps hit statistics across restarts ("" : memory only).
	DataDir string
	now     func() time.Time
}

// Service is the gateway, the token minter and the per-tool figures.
type Service struct {
	o Options

	keyMu sync.Mutex
	key   []byte

	rate *limiter

	statsMu sync.Mutex
	stats   map[statKey]*Stat

	usageMu sync.Mutex
	usage   map[string]*usageEntry // project → measured size

	capMu sync.Mutex
	caps  map[string]capEntry // instance → blob calls work

	pruneKick chan [2]string

	localOnce sync.Once
	localURL  string // of the gateway for a builder on this machine
	localErr  error
	localSrv  *http.Server
}

type capEntry struct {
	ok bool
	at time.Time
}

type usageEntry struct {
	mu    sync.Mutex
	bytes uint64
	at    time.Time
}

// New makes a Service.
func New(o Options) *Service {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.now == nil {
		o.now = time.Now
	}
	s := &Service{o: o, rate: newLimiter(), stats: map[statKey]*Stat{}, usage: map[string]*usageEntry{}, caps: map[string]capEntry{}, pruneKick: make(chan [2]string, 16)}
	s.loadStats()
	return s
}

// Chain is the config chain of a project.
func Chain(workspace, project string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: workspace}, {Scope: config.ScopeProject, ID: project}}
}

// Shares says whether a project uses the cache of its workspace's projects. Every
// level has to agree: neither a project nor a workspace turns on what was turned
// off above it.
func Shares(r *config.Resolver, workspace, project string) bool {
	chain := Chain(workspace, project)
	for i := range chain {
		if !SetShare.Get(r, chain[:i+1]) {
			return false
		}
	}
	return true
}

// Local is the gateway's address for a builder on this machine, below /v1/cache/.
// The public one can have a proxy before it that refuses large bodies. The token is
// asked for here as well.
func (s *Service) Local() (string, error) {
	s.localOnce.Do(func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			s.localErr = err
			return
		}
		s.localURL = "http://" + ln.Addr().String() + Base
		s.localSrv = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = s.localSrv.Serve(ln) }() // until Run ends
	})
	if s.localURL == "" {
		return "", fmt.Errorf("the gateway has no local port: %w", s.localErr)
	}
	return s.localURL, nil
}

// Key loads (or generates and stores) the token key.
func (s *Service) Key() []byte {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.key != nil {
		return s.key
	}
	k := SetKey.Reveal(s.o.Config, config.Instance)
	if k == "" {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		k = hex.EncodeToString(b)
		if err := s.o.Config.Set(config.Ref{Scope: config.ScopeInstance}, SetKey.Key, k, "system"); err != nil {
			s.o.Log.Warn("could not store the tool cache token key; tokens change at the next restart", "err", err)
		}
	}
	s.key = []byte(k)
	return s.key
}

// Mint signs claims with the service key.
func (s *Service) Mint(c Claims) string { return Mint(s.Key(), c) }

// ErrUnavailable explains why a project has no tool cache store.
var ErrUnavailable = errors.New("no running build cache component keeps tool caches: bc/none and bc/registry cannot, and a component built before tool caches existed does not. Add bc/local (one node) or bc/s3 (shared) in Settings > Components, or set toolcache.instance")

// Pick returns the store for a project: toolcache.instance when set, else
// the first running instance whose blob calls work, shared ones first.
func (s *Service) Pick(ctx context.Context, chain config.Chain) (Instance, error) {
	want := SetInstance.Get(s.o.Config, chain)
	list := s.o.Instances(ctx)
	sort.SliceStable(list, func(i, j int) bool { return list[i].Shared && !list[j].Shared })
	for _, in := range list {
		if want != "" && in.ID != want {
			continue
		}
		if in.ToolCaches && s.works(ctx, in.ID) {
			return in, nil
		}
		if want != "" {
			return in, fmt.Errorf("%w (toolcache.instance is %s, %s, which does not)", ErrUnavailable, in.ID, in.Component)
		}
	}
	if want != "" {
		return Instance{}, fmt.Errorf("%w (toolcache.instance is %s, which is not running)", ErrUnavailable, want)
	}
	return Instance{}, ErrUnavailable
}

// works checks once a minute that an instance answers the blob calls: one
// that declares tool_caches but predates them answers Unimplemented.
func (s *Service) works(ctx context.Context, id string) bool {
	s.capMu.Lock()
	c, ok := s.caps[id]
	s.capMu.Unlock()
	if ok && s.o.now().Sub(c.at) < time.Minute {
		return c.ok
	}
	cl, err := s.o.Client(id)
	works := err == nil
	if works {
		cctx, cancel := context.WithTimeout(ctx, SetBackendTimeout.Get(s.o.Config, config.Instance))
		_, err = cl.BlobStat(cctx, connect.NewRequest(&buildcachev1.BlobStatRequest{Key: &buildcachev1.BlobKey{WorkspaceId: "_probe", Tool: "probe", Key: "probe"}}))
		cancel()
		works = connect.CodeOf(err) != connect.CodeUnimplemented
	}
	s.capMu.Lock()
	s.caps[id] = capEntry{ok: works, at: s.o.now()}
	s.capMu.Unlock()
	return works
}

// ---- statistics ----

type statKey struct{ Project, Tool string }

// Stat is one project's figures for one tool since the statistics began.
type Stat struct {
	Hits     uint64 `json:"hits"`
	Misses   uint64 `json:"misses"`
	Puts     uint64 `json:"puts"`
	Refused  uint64 `json:"refused"` // quota, size, scope, rate
	Errors   uint64 `json:"errors"`
	BytesIn  uint64 `json:"bytesIn"`
	BytesOut uint64 `json:"bytesOut"`
	SavedMs  int64  `json:"savedMs"` // from the tool's own durations (Turborepo)
	LastUse  int64  `json:"lastUse"` // unix ms
	QuotaHit int64  `json:"quotaHit,omitempty"`
}

// Results counted per request, the toolcache_requests label.
const (
	ResHit     = "hit"
	ResMiss    = "miss"
	ResPut     = "put"
	ResRefused = "refused"
	ResDenied  = "denied"
	ResError   = "error"
)

func (s *Service) count(project, tool, result string, in, out uint64, saved int64) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	k := statKey{project, tool}
	st := s.stats[k]
	if st == nil {
		st = &Stat{}
		s.stats[k] = st
	}
	switch result {
	case ResHit:
		st.Hits++
	case ResMiss:
		st.Misses++
	case ResPut:
		st.Puts++
	case ResRefused, ResDenied:
		st.Refused++
	case ResError:
		st.Errors++
	}
	st.BytesIn += in
	st.BytesOut += out
	st.SavedMs += saved
	st.LastUse = s.o.now().UnixMilli()
}

func (s *Service) quotaHit(project, tool string) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if st := s.stats[statKey{project, tool}]; st != nil {
		st.QuotaHit = s.o.now().UnixMilli()
	}
}

// Stats returns a copy of a project's figures per tool.
func (s *Service) Stats(project string) map[string]Stat {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	out := map[string]Stat{}
	for k, v := range s.stats {
		if k.Project == project {
			out[k.Tool] = *v
		}
	}
	return out
}

// ResetStats forgets a project's figures for a tool (after a clear).
func (s *Service) ResetStats(project, tool string) {
	s.statsMu.Lock()
	delete(s.stats, statKey{project, tool})
	s.statsMu.Unlock()
}

func (s *Service) statsPath() string {
	if s.o.DataDir == "" {
		return ""
	}
	return filepath.Join(s.o.DataDir, "toolcache", "stats.json")
}

type savedStat struct {
	Project string `json:"project"`
	Tool    string `json:"tool"`
	Stat
}

func (s *Service) loadStats() {
	p := s.statsPath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p) //nolint:gosec // under the data directory
	if err != nil {
		return
	}
	var list []savedStat
	if json.Unmarshal(raw, &list) != nil {
		return // lost hit figures are not worth failing over
	}
	for _, x := range list {
		st := x.Stat
		s.stats[statKey{x.Project, x.Tool}] = &st
	}
}

func (s *Service) saveStats() {
	p := s.statsPath()
	if p == "" {
		return
	}
	s.statsMu.Lock()
	list := make([]savedStat, 0, len(s.stats))
	for k, v := range s.stats {
		list = append(list, savedStat{k.Project, k.Tool, *v})
	}
	s.statsMu.Unlock()
	raw, _ := json.Marshal(list)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err == nil {
		if err = os.WriteFile(p+".tmp", raw, 0o640); err == nil {
			err = os.Rename(p+".tmp", p)
		}
		if err != nil {
			s.o.Log.Warn("could not save tool cache statistics", "err", err)
		}
	}
}

// Client reaches a build cache instance.
func (s *Service) Client(id string) (buildcachev1connect.BuildCacheServiceClient, error) {
	return s.o.Client(id)
}

// ToolEnabled is toolcache.<id>.enabled under chain.
func ToolEnabled(r *config.Resolver, chain config.Chain, id string) bool {
	t, ok := Lookup(id)
	return ok && t.enabled.Get(r, chain)
}

// Clear removes every entry of one tool in a project, in every scope. With project
// SharedProject it clears what the projects of the workspace share.
func (s *Service) Clear(ctx context.Context, ws, project, tool string) (*buildcachev1.BlobDeleteResponse, error) {
	in, err := s.Pick(ctx, Chain(ws, project))
	if err != nil {
		return nil, err
	}
	cl, err := s.o.Client(in.ID)
	if err != nil {
		return nil, err
	}
	res, err := cl.BlobDelete(ctx, connect.NewRequest(&buildcachev1.BlobDeleteRequest{Key: &buildcachev1.BlobKey{WorkspaceId: ws, ProjectId: project, Tool: tool}}))
	s.forget(ws, project)
	if err != nil {
		return nil, fmt.Errorf("the build cache component %s could not clear it: %s", in.Name, cacheMsg(err))
	}
	if project != SharedProject {
		s.ResetStats(project, tool)
	}
	return res.Msg, nil
}
