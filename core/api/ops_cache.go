package api

// Build cache usage, the registry's pull-through cache and image auto-update
// (P2 buildx, OXU-642). Every operation here is also what the cache screen
// (web/src/cache) and `kild cache` use.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/autoupdate"
	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/toolcache"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
)

var (
	setCachePruneInterval = config.NewDuration("cache.prune.interval", 24*time.Hour,
		config.Desc("Build cache prune interval", "How often every build cache is pruned to cache.prune.max_bytes and cache.prune.max_age per project, and the rules for layers are applied."),
		config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000))
	setCachePruneMaxBytes = config.NewInt("cache.prune.max_bytes", 20<<30,
		config.Desc("Build cache size per project", "The scheduled prune removes a project's least recently used cache scopes above this. 0: no size limit."),
		config.UnitOf("bytes"), config.Range(0, 1<<50), config.In(config.ScopeWorkspace, config.ScopeProject))
	setCachePruneMaxAge = config.NewDuration("cache.prune.max_age", 30*24*time.Hour,
		config.Desc("Build cache age limit", "Layers no rule fits, and saved cache scopes, are deleted when no build used them for this long. 0: no age limit."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000), config.In(config.ScopeWorkspace, config.ScopeProject))
	setCacheStatsKeep = config.NewInt("cache.stats.keep_builds", 1000,
		config.Desc("Builds kept for hit rates", "How many recent builds the cache screen's hit rates and time saved are computed from."),
		config.Range(10, 100_000), config.IsAdvanced())
	setCacheUsageTimeout = config.NewDuration("cache.usage.timeout", 15*time.Second,
		config.Desc("Cache usage timeout", "How long the cache screen waits for each build cache component to report usage."),
		config.UnitOf("ms"), config.Range(1000, 300_000), config.IsAdvanced())
)

// cacheState is the buildx area's server state.
type cacheState struct {
	reg     *registry.Registry
	updates *autoupdate.Engine
	statsMu sync.Mutex
	stats   []deploy.BuildStats // oldest first
	path    string
	tc      *toolcache.Service // tool caches (ops_toolcache.go, D206)
}

// SetRegistry hands the embedded registry (nil when it is off) to the cache
// operations and to functions that read their fetched code out of built
// images (D121) or keep WebAssembly components in it (D335); call it before Start.
func (s *Server) SetRegistry(r *registry.Registry) {
	s.cache.reg = r
	if r != nil {
		s.regs.Registry = r
		r.SetLogins(func(ctx context.Context, host, repo string) (registry.Login, error) {
			a, err := s.regs.For(ctx, registry.Project(ctx), host+"/"+repo)
			if err != nil || a == nil {
				return registry.Login{}, err
			}
			return a.Login, nil
		})
	}
	if s.fn != nil && r != nil {
		s.fn.ImageFiles, s.fn.Artifacts, s.fn.Images = r.ImageFiles, r, r
	}
}

func (s *Server) initCache() {
	if s.dataDir != "" {
		s.cache.path = filepath.Join(s.dataDir, "cache", "builds.json")
		if b, err := os.ReadFile(s.cache.path); err == nil {
			_ = json.Unmarshal(b, &s.cache.stats) // lost hit statistics are not worth failing over
		}
	}
	path := ""
	if s.dataDir != "" {
		path = filepath.Join(s.dataDir, "autoupdate", "state.json")
	}
	s.cache.updates = autoupdate.New(updateHost{s}, s.cfg, path, s.log)
	deploy.BuildObserver = s.recordBuild
	deploy.BuildsOf = s.buildsOf
	deploy.LayerCache = s.layerBuild
	deploy.CacheOwner = s.cacheOwner
}

func (s *Server) startCache(ctx context.Context) {
	s.layers.mu.Lock()
	s.layers.ctx = ctx
	s.layers.mu.Unlock()
	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.cache.updates.Run(ctx) }()
	go func() { defer s.wg.Done(); s.cachePruneLoop(ctx) }()
	if s.cache.tc != nil {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.cache.tc.Run(ctx) }()
	}
}

// buildsOf are the last builds of a service, the newest first.
func (s *Server) buildsOf(project, service string) (out []deploy.BuildStats) {
	s.cache.statsMu.Lock()
	defer s.cache.statsMu.Unlock()
	for _, b := range slices.Backward(s.cache.stats) {
		if b.ProjectID == project && b.ResourceID == service {
			out = append(out, b)
		}
	}
	return out
}

func (s *Server) recordBuild(b deploy.BuildStats) {
	defer s.layersChanged(context.Background(), false) // what a page reads at the end of a build is from before this
	c := &s.cache
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	c.stats = append(c.stats, b)
	if n := setCacheStatsKeep.Get(s.cfg, config.Instance); len(c.stats) > n {
		c.stats = c.stats[len(c.stats)-n:]
	}
	if c.path == "" {
		return
	}
	raw, _ := json.Marshal(c.stats)
	if err := os.MkdirAll(filepath.Dir(c.path), 0o750); err == nil {
		if err = os.WriteFile(c.path+".tmp", raw, 0o640); err == nil {
			err = os.Rename(c.path+".tmp", c.path)
		}
		if err != nil {
			s.log.Warn("could not save build cache statistics", "err", err)
		}
	}
}

// ---- views ----

// CacheInstanceView is one build cache component instance.
type CacheInstanceView struct {
	ID         string `json:"id"`
	Component  string `json:"component" doc:"bc/local, bc/registry, bc/s3, bc/none…"`
	Name       string `json:"name"`
	Shared     bool   `json:"shared" doc:"Usable from several build nodes."`
	None       bool   `json:"none" doc:"Stores nothing (bc/none)."`
	ToolCaches bool   `json:"toolCaches" doc:"Keeps tool caches (Turborepo, Bazel… D206)."`
	Bytes      uint64 `json:"bytes"`
	Entries    uint64 `json:"entries" doc:"Cache scopes (service, branch and architecture)."`
	LastHitMs  int64  `json:"lastHitMs,omitempty"`
	Error      string `json:"error,omitempty" doc:"Why usage could not be read; the numbers are then zero."`
}

// CacheServiceUsage is one service's cache, summed over every instance.
type CacheServiceUsage struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Bytes       uint64  `json:"bytes"`
	Entries     uint64  `json:"entries"`
	LastHitMs   int64   `json:"lastHitMs,omitempty"`
	Builds      int     `json:"builds" doc:"Recent builds the hit rate is computed from (cache.stats.keep_builds)."`
	Steps       int     `json:"steps"`
	CachedSteps int     `json:"cachedSteps"`
	HitRate     float64 `json:"hitRate" doc:"Cached steps / steps, 0..1. 0 with no builds."`
	AvgBuildMs  int64   `json:"avgBuildMs"`
	LastBuildAt string  `json:"lastBuildAt,omitempty"`
}

// CacheProjectUsage is one project's cache.
type CacheProjectUsage struct {
	ID       string              `json:"id"`
	Name     string              `json:"name"`
	Bytes    uint64              `json:"bytes"`
	Entries  uint64              `json:"entries"`
	HitRate  float64             `json:"hitRate"`
	Builds   int                 `json:"builds"`
	MaxBytes int64               `json:"maxBytes" doc:"cache.prune.max_bytes for this project; 0: no limit."`
	Services []CacheServiceUsage `json:"services"`
}

// CacheUsage is the cache screen's data.
type CacheUsage struct {
	Instances []CacheInstanceView `json:"instances"`
	Projects  []CacheProjectUsage `json:"projects"`
	MaxAgeMs  int64               `json:"maxAgeMs" doc:"cache.prune.max_age."`
	NextPrune string              `json:"nextPrune,omitempty"`
}

type cacheClient struct {
	v CacheInstanceView
	c buildcachev1connect.BuildCacheServiceClient
}

func (s *Server) cacheClients(ctx context.Context, only string) []cacheClient {
	if s.host == nil {
		return nil
	}
	var out []cacheClient
	for _, snap := range build.Instances(s.host, "buildcache") {
		if only != "" && snap.ID != only {
			continue
		}
		conn, err := s.host.Conn(snap.ID)
		if err != nil {
			continue
		}
		cc := cacheClient{v: CacheInstanceView{ID: snap.ID, Component: snap.Component, Name: snap.Name},
			c: buildcachev1connect.NewBuildCacheServiceClient(conn.HTTPClient, conn.BaseURL)}
		if caps, err := cc.c.GetCapabilities(ctx, connect.NewRequest(&buildcachev1.GetCapabilitiesRequest{})); err == nil {
			cc.v.Shared, cc.v.None = caps.Msg.Capabilities.GetShared(), caps.Msg.Capabilities.GetNone()
			cc.v.ToolCaches = caps.Msg.Capabilities.GetToolCaches()
		}
		out = append(out, cc)
	}
	return out
}

// projectsFor lists the projects p may read (one, when id is set) and their services, in three queries.
func (s *Server) cacheProjects(ctx context.Context, id string) ([]*domain.Project, map[string][]CacheServiceUsage, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, err
	}
	var projects []*domain.Project
	if id != "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, id)
		if err != nil {
			return nil, nil, err
		}
		projects = []*domain.Project{pr}
	} else {
		list, err := s.st.ListProjects(ctx, store.ProjectFilter{UserID: p.User.ID}, store.Page{Limit: 10_000})
		if err != nil {
			return nil, nil, err
		}
		projects = list.Items
	}
	ids := make([]string, len(projects))
	for i, pr := range projects {
		ids[i] = pr.ID
	}
	envs, err := s.st.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, nil, err
	}
	envIDs := make([]string, len(envs))
	for i, e := range envs {
		envIDs[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, nil, err
	}
	svcs := map[string][]CacheServiceUsage{}
	seen := map[string]bool{}
	for _, e := range envs {
		rev := heads[e.ID]
		if rev == nil || rev.Document == nil {
			continue
		}
		for rid, r := range rev.Document.Resources {
			if r.Kind != domain.KindService || seen[e.ProjectID+"/"+rid] {
				continue
			}
			seen[e.ProjectID+"/"+rid] = true // a service keeps its id across environments
			svcs[e.ProjectID] = append(svcs[e.ProjectID], CacheServiceUsage{ID: rid, Name: r.Name})
		}
	}
	return projects, svcs, nil
}

func (s *Server) cacheUsage(ctx context.Context, projectID string) (*CacheUsage, error) {
	projects, svcs, err := s.cacheProjects(ctx, projectID)
	if err != nil {
		return nil, err
	}
	clients := s.cacheClients(ctx, "")
	out := &CacheUsage{Instances: []CacheInstanceView{}, Projects: []CacheProjectUsage{}, MaxAgeMs: setCachePruneMaxAge.Get(s.cfg, config.Instance).Milliseconds()}
	s.layers.mu.Lock()
	out.NextPrune = rfc(s.layers.next)
	s.layers.mu.Unlock()
	s.cache.statsMu.Lock()
	stats := append([]deploy.BuildStats(nil), s.cache.stats...)
	s.cache.statsMu.Unlock()
	timeout := setCacheUsageTimeout.Get(s.cfg, config.Instance)
	usage := func(c cacheClient, sc *buildcachev1.Scope) (*buildcachev1.UsageResponse, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		res, err := c.c.Usage(cctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: sc}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	instTotals := make([]CacheInstanceView, len(clients))
	for i, c := range clients {
		instTotals[i] = c.v
	}
	for _, pr := range projects {
		pu := CacheProjectUsage{ID: pr.ID, Name: pr.Name, Services: []CacheServiceUsage{},
			MaxBytes: int64(setCachePruneMaxBytes.Get(s.cfg, s.chainProject(pr)))}
		for _, sv := range svcs[pr.ID] {
			for i, c := range clients {
				u, err := usage(c, &buildcachev1.Scope{WorkspaceId: pr.WorkspaceID, ProjectId: pr.ID, ServiceId: sv.ID})
				if err != nil {
					instTotals[i].Error = cacheErr(err)
					continue
				}
				sv.Bytes += u.Bytes
				sv.Entries += u.Entries
				sv.LastHitMs = max(sv.LastHitMs, u.LastHitMs)
				instTotals[i].Bytes += u.Bytes
				instTotals[i].Entries += u.Entries
				instTotals[i].LastHitMs = max(instTotals[i].LastHitMs, u.LastHitMs)
			}
			var total time.Duration
			for _, b := range stats {
				if b.ProjectID == pr.ID && b.ResourceID == sv.ID {
					sv.Builds++
					sv.Steps += b.Steps
					sv.CachedSteps += b.Cached
					total += b.Duration
					sv.LastBuildAt = b.Started.UTC().Format(time.RFC3339)
				}
			}
			if sv.Steps > 0 {
				sv.HitRate = float64(sv.CachedSteps) / float64(sv.Steps)
			}
			if sv.Builds > 0 {
				sv.AvgBuildMs = (total / time.Duration(sv.Builds)).Milliseconds()
			}
			pu.Bytes += sv.Bytes
			pu.Entries += sv.Entries
			pu.Builds += sv.Builds
			pu.Services = append(pu.Services, sv)
		}
		var steps, cached int
		for _, sv := range pu.Services {
			steps, cached = steps+sv.Steps, cached+sv.CachedSteps
		}
		if steps > 0 {
			pu.HitRate = float64(cached) / float64(steps)
		}
		sort.Slice(pu.Services, func(i, j int) bool { return pu.Services[i].Bytes > pu.Services[j].Bytes })
		out.Projects = append(out.Projects, pu)
	}
	sort.Slice(out.Projects, func(i, j int) bool { return out.Projects[i].Bytes > out.Projects[j].Bytes })
	out.Instances = append(out.Instances, instTotals...)
	return out, nil
}

func (s *Server) chainProject(pr *domain.Project) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: pr.WorkspaceID}, {Scope: config.ScopeProject, ID: pr.ID}}
}

// CacheFreed is what a prune or purge removed.
type CacheFreed struct {
	FreedBytes     uint64   `json:"freedBytes"`
	RemovedEntries uint64   `json:"removedEntries"`
	Errors         []string `json:"errors,omitempty" doc:"Instances that failed, with why; the others were still pruned."`
}

func (s *Server) cachePrune(ctx context.Context, instance string, scope *buildcachev1.Scope, maxBytes uint64, maxAge time.Duration) CacheFreed {
	var out CacheFreed
	for _, c := range s.cacheClients(ctx, instance) {
		res, err := c.c.Prune(ctx, connect.NewRequest(&buildcachev1.PruneRequest{Scope: scope, MaxBytes: maxBytes, MaxAgeMs: maxAge.Milliseconds()}))
		if err != nil {
			out.Errors = append(out.Errors, c.v.Name+": "+cacheErr(err))
			continue
		}
		out.FreedBytes += res.Msg.FreedBytes
		out.RemovedEntries += res.Msg.RemovedEntries
	}
	return out
}

// cachePruneLoop is the scheduled prune: every project's caches to its limits.
func (s *Server) cachePruneLoop(ctx context.Context) {
	for {
		every := setCachePruneInterval.Get(s.cfg, config.Instance)
		s.layers.mu.Lock()
		s.layers.next = time.Now().Add(every)
		s.layers.mu.Unlock()
		t := time.NewTimer(every)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		s.sweepLayers(ctx, true)
		s.sweepImages(ctx, int64(setImagesMax.Get(s.cfg, config.Instance)), false)
		list, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 100_000})
		if err != nil {
			s.log.Warn("scheduled build cache prune skipped", "err", err)
			continue
		}
		for _, pr := range list.Items {
			ch := s.chainProject(pr)
			f := s.cachePrune(ctx, "", &buildcachev1.Scope{WorkspaceId: pr.WorkspaceID, ProjectId: pr.ID},
				uint64(max(0, setCachePruneMaxBytes.Get(s.cfg, ch))), setCachePruneMaxAge.Get(s.cfg, ch))
			if f.FreedBytes > 0 || len(f.Errors) > 0 {
				s.log.Info("scheduled build cache prune", "project", pr.ID, "freed_bytes", f.FreedBytes, "scopes", f.RemovedEntries, "errors", f.Errors)
			}
		}
	}
}

// ---- operations ----

func (s *Server) mirrorAdmin(ctx context.Context) error {
	p, err := me(ctx)
	if err != nil {
		return err
	}
	return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
}

func (s *Server) needRegistry() error {
	if s.cache.reg == nil {
		return problem(http.StatusServiceUnavailable, "registry_off", "Registry is off",
			"The embedded registry is not running (registry.enabled=false, or it failed to start: see the server log). Set registry.enabled=true and restart kild.")
	}
	return nil
}

// MirrorsView is the pull-through cache's state.
type MirrorsView struct {
	Enabled   bool                            `json:"enabled"`
	Registry  string                          `json:"registry" doc:"host:port clients pull from."`
	Prefix    string                          `json:"prefix"`
	Upstreams []registry.MirrorUpstreamStatus `json:"upstreams"`
	Problems  []string                        `json:"problems,omitempty" doc:"Upstream entries in registry.mirror.upstreams that were skipped, with why."`
}

func (s *Server) registerCache() {
	s.initCache()
	tags := []string{"Build cache"}
	type usageIn struct {
		ProjectID string `query:"projectId" doc:"Only this project. Empty: every project you can read."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "cache-usage", Method: http.MethodGet, Path: "/v1/cache/usage", Tags: tags,
		Summary:     "Build cache usage per project and service",
		Description: "Bytes and scopes per build cache instance, project and service, with hit rates (cached steps / steps) and average build time from recent builds."},
		func(ctx context.Context, in *usageIn) (*struct{ Body CacheUsage }, error) {
			u, err := s.cacheUsage(ctx, in.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body CacheUsage }{*u}, nil
		})

	type pruneIn struct {
		Body struct {
			ProjectID  string `json:"projectId" required:"true"`
			ServiceID  string `json:"serviceId,omitempty" doc:"Only this service's scopes."`
			InstanceID string `json:"instanceId,omitempty" doc:"Only this build cache instance."`
			MaxBytes   *int64 `json:"maxBytes,omitempty" minimum:"0" doc:"Keep at most this many bytes (least recently used scopes go first). Default: cache.prune.max_bytes."`
			MaxAgeMs   *int64 `json:"maxAgeMs,omitempty" minimum:"0" doc:"Remove scopes unused for longer. Default: cache.prune.max_age."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "cache-prune", Method: http.MethodPost, Path: "/v1/cache/prune", Tags: tags,
		Summary: "Prune build caches to a size and age", Description: "Needs deploy rights on the project. The next build of a pruned scope starts colder."},
		func(ctx context.Context, in *pruneIn) (*struct{ Body CacheFreed }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Deploy, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			ch := s.chainProject(pr)
			maxBytes, maxAge := int64(setCachePruneMaxBytes.Get(s.cfg, ch)), setCachePruneMaxAge.Get(s.cfg, ch)
			if in.Body.MaxBytes != nil {
				maxBytes = *in.Body.MaxBytes
			}
			if in.Body.MaxAgeMs != nil {
				maxAge = time.Duration(*in.Body.MaxAgeMs) * time.Millisecond
			}
			f := s.cachePrune(ctx, in.Body.InstanceID, &buildcachev1.Scope{WorkspaceId: pr.WorkspaceID, ProjectId: pr.ID, ServiceId: in.Body.ServiceID}, uint64(max(0, maxBytes)), maxAge)
			return &struct{ Body CacheFreed }{f}, nil
		})

	type purgeIn struct {
		Body struct {
			ProjectID string `json:"projectId" required:"true"`
			ServiceID string `json:"serviceId,omitempty" doc:"Only this service. Empty: the whole project."`
			Confirm   string `json:"confirm" required:"true" doc:"The service's name (or the project's, for a whole project), typed by the user."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "cache-purge", Method: http.MethodPost, Path: "/v1/cache/purge", Tags: tags,
		Summary: "Clear a service's or project's build cache", Description: "Removes every scope (all branches and architectures) in every build cache instance. The next build is cold. Needs deploy rights; confirm with the name."},
		func(ctx context.Context, in *purgeIn) (*struct{ Body CacheFreed }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Deploy, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			want := pr.Name
			if in.Body.ServiceID != "" {
				_, svcs, err := s.cacheProjects(ctx, pr.ID)
				if err != nil {
					return nil, s.fail(err)
				}
				want = ""
				for _, sv := range svcs[pr.ID] {
					if sv.ID == in.Body.ServiceID {
						want = sv.Name
					}
				}
				if want == "" {
					want = in.Body.ServiceID // a deleted service: confirm with its id
				}
			}
			if strings.TrimSpace(in.Body.Confirm) != want {
				return nil, problem(http.StatusUnprocessableEntity, "confirm_mismatch", "Name does not match",
					fmt.Sprintf("Type %q exactly to clear this cache.", want))
			}
			var out CacheFreed
			for _, c := range s.cacheClients(ctx, "") {
				res, err := c.c.Purge(ctx, connect.NewRequest(&buildcachev1.PurgeRequest{Scope: &buildcachev1.Scope{WorkspaceId: pr.WorkspaceID, ProjectId: pr.ID, ServiceId: in.Body.ServiceID}}))
				if err != nil {
					out.Errors = append(out.Errors, c.v.Name+": "+cacheErr(err))
					continue
				}
				out.FreedBytes += res.Msg.FreedBytes
			}
			return &struct{ Body CacheFreed }{out}, nil
		})

	mtags := []string{"Registry cache"}
	type mirrorsIn struct {
		Items bool `query:"items" doc:"Also list the cached images."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-mirrors", Method: http.MethodGet, Path: "/v1/cache/mirrors", Tags: mtags,
		Summary:     "Pull-through cache of public registries",
		Description: "Each upstream (registry.mirror.upstreams) with what is cached, hits, misses and bytes saved. Pull docker.io/library/nginx as <registry>/<prefix>/docker.io/library/nginx."},
		func(ctx context.Context, in *mirrorsIn) (*struct{ Body MirrorsView }, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.needRegistry(); err != nil {
				return nil, err
			}
			st, err := s.cache.reg.MirrorStatus(ctx, in.Items)
			if err != nil {
				return nil, s.fail(err)
			}
			_, problems := registry.Upstreams(s.cfg)
			return &struct{ Body MirrorsView }{MirrorsView{Enabled: registry.MirrorEnabled(s.cfg), Registry: s.cache.reg.Addr(),
				Prefix: registry.MirrorPrefix(s.cfg), Upstreams: st, Problems: problems}}, nil
		})

	type mirrorFreed struct {
		Body struct {
			Removed    int   `json:"removed" doc:"Images evicted."`
			FreedBytes int64 `json:"freedBytes" doc:"Bytes freed now; layers downloaded within registry.gc.grace are freed by a later collection."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "prune-mirrors", Method: http.MethodPost, Path: "/v1/cache/mirrors/prune", Tags: mtags,
		Summary: "Evict expired and over-cap images now", Description: "What the scheduled eviction does (registry.mirror.ttl, registry.mirror.max_size), run now."},
		func(ctx context.Context, _ *struct{}) (*mirrorFreed, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.needRegistry(); err != nil {
				return nil, err
			}
			n, freed, err := s.cache.reg.MirrorPrune(ctx, "", false)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &mirrorFreed{}
			out.Body.Removed, out.Body.FreedBytes = n, freed
			return out, nil
		})

	type upstreamIn struct {
		Upstream string `path:"upstream" doc:"Upstream name, e.g. docker.io."`
		Body     struct {
			Confirm string `json:"confirm" required:"true" doc:"The upstream's name, typed by the user."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "purge-mirror", Method: http.MethodPost, Path: "/v1/cache/mirrors/{upstream}/purge", Tags: mtags,
		Summary: "Remove everything cached from one upstream", Description: "The next pulls go to the upstream again (and count against its rate limit)."},
		func(ctx context.Context, in *upstreamIn) (*mirrorFreed, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.needRegistry(); err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Body.Confirm) != in.Upstream {
				return nil, problem(http.StatusUnprocessableEntity, "confirm_mismatch", "Name does not match", fmt.Sprintf("Type %q exactly to empty its cache.", in.Upstream))
			}
			n, freed, err := s.cache.reg.MirrorPrune(ctx, in.Upstream, true)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &mirrorFreed{}
			out.Body.Removed, out.Body.FreedBytes = n, freed
			return out, nil
		})

	type checkIn struct {
		Upstream string `path:"upstream"`
	}
	type checkOut struct {
		Body struct {
			Reachable bool   `json:"reachable"`
			Status    int    `json:"status,omitempty" doc:"HTTP status of GET /v2/ (401 is normal: it asks for a token)."`
			LatencyMs int64  `json:"latencyMs"`
			Error     string `json:"error,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-mirror", Method: http.MethodPost, Path: "/v1/cache/mirrors/{upstream}/check", Tags: mtags,
		Summary: "Test the connection to an upstream"},
		func(ctx context.Context, in *checkIn) (*checkOut, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.needRegistry(); err != nil {
				return nil, err
			}
			code, lat, err := s.cache.reg.MirrorCheck(ctx, in.Upstream)
			if errors.Is(err, registry.ErrNotFound) {
				return nil, s.fail(fmt.Errorf("%w: %v", store.ErrNotFound, err))
			}
			out := &checkOut{}
			out.Body.Status, out.Body.LatencyMs = code, lat.Milliseconds()
			out.Body.Reachable = err == nil && code > 0 && code < 500
			if err != nil {
				out.Body.Error = err.Error()
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "mirror-hosts", Method: http.MethodGet, Path: "/v1/cache/mirrors/hosts", Tags: mtags,
		Summary:     "Client configuration for the pull-through cache",
		Description: "containerd hosts.toml (install as /etc/containerd/certs.d/<upstream>/hosts.toml, or set registry.mirror.containerd_hosts_dir) and buildkitd.toml sections per enabled upstream."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body []registry.MirrorHost }, error) {
			if err := s.mirrorAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			host := registry.RefHost(s.cfg)
			if s.cache.reg != nil && s.cache.reg.Addr() != "" {
				host = s.cache.reg.Addr()
			}
			hs := registry.MirrorHosts(s.cfg, host)
			if hs == nil {
				hs = []registry.MirrorHost{}
			}
			return &struct{ Body []registry.MirrorHost }{hs}, nil
		})

	s.registerLayers()
	s.registerUpdates()
	s.registerToolCache() // tool caches and their gateway (ops_toolcache.go)
}

// cacheErr is a component error's message without the connect code prefix.
func cacheErr(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
