package api

// Tool caches (D206, core/toolcache): the per-project figures and switches
// on the cache screen, clearing one tool, tokens for use outside Kild
// (`kild cache env`), the gateway at /v1/cache/<tool>/ and the build seam
// that injects each tool's settings.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/toolcache"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// ToolCacheView is one tool's cache in a project.
type ToolCacheView struct {
	ID            string   `json:"id" doc:"turbo, npm, cargo…"`
	Name          string   `json:"name"`
	Group         string   `json:"group" doc:"The language it belongs to: JavaScript, Rust, Python…"`
	Keeps         string   `json:"keeps" doc:"What is kept: downloads, build output or task results."`
	Remote        bool     `json:"remote" doc:"The tool has a remote cache of its own, which the gateway speaks. The others keep folders."`
	Dockerfile    string   `json:"dockerfile,omitempty" doc:"The instruction that mounts the tool's folder in a Dockerfile."`
	Command       string   `json:"command,omitempty" doc:"How to use the folder outside Kild."`
	Folders       []string `json:"folders" nullable:"false" doc:"The tool's cache folders. A build that mounts one gets it filled where it is empty."`
	Enabled       bool     `json:"enabled" doc:"toolcache.<id>.enabled for this project."`
	InBuilds      bool     `json:"inBuilds" doc:"Kild sets it up in its own builds (for Go only its folders: its remote cache needs the kild CLI)."`
	SavesTime     bool     `json:"savesTime" doc:"The tool reports how long a cached task took, so time saved is known."`
	Bytes         uint64   `json:"bytes" doc:"Of this project alone."`
	Entries       uint64   `json:"entries"`
	SharedBytes   uint64   `json:"sharedBytes" doc:"What all projects of the workspace share of this tool. It counts against no project."`
	SharedEntries uint64   `json:"sharedEntries"`
	LastUsedMs    int64    `json:"lastUsedMs,omitempty"`
	Hits          uint64   `json:"hits"`
	Misses        uint64   `json:"misses"`
	Uploads       uint64   `json:"uploads"`
	Refused       uint64   `json:"refused" doc:"Requests refused: quota, size, scope, rate or token."`
	HitRate       float64  `json:"hitRate" doc:"hits / (hits + misses), 0..1; 0 before any lookup."`
	SavedMs       int64    `json:"savedMs,omitempty" doc:"Task time the hits saved, where the tool reports it (savesTime)."`
	QuotaHitAt    int64    `json:"quotaHitAt,omitempty" doc:"When an upload last found the quota full (unix ms)."`
	URL           string   `json:"url" doc:"The tool's cache URL at the gateway."`
}

// ToolCachesView is a project's tool caches.
type ToolCachesView struct {
	Enabled          bool            `json:"enabled" doc:"toolcache.enabled for this project."`
	Available        bool            `json:"available" doc:"A running build cache component keeps tool caches."`
	Reason           string          `json:"reason,omitempty" doc:"Why not, and how to fix it."`
	InstanceID       string          `json:"instanceId,omitempty"`
	Component        string          `json:"component,omitempty"`
	Bytes            uint64          `json:"bytes" doc:"Of this project alone."`
	Sharing          bool            `json:"sharing" doc:"The project uses one cache with the other projects of its workspace (cache.share_projects)."`
	SharingOff       string          `json:"sharingOff,omitempty" enum:"server,workspace,project" doc:"The first level that turned sharing off. A project can turn it on again only when it was the project."`
	SharedManage     bool            `json:"sharedManage" doc:"You may clear what is shared, as you manage the workspace."`
	SharedBytes      uint64          `json:"sharedBytes" doc:"What the projects of the workspace share, all of them together."`
	SharedQuotaBytes uint64          `json:"sharedQuotaBytes" doc:"cache.share_max_bytes (or as much as one project may have); 0: none."`
	QuotaBytes       uint64          `json:"quotaBytes" doc:"toolcache.quota.max_bytes (or the build cache's limit); 0: none."`
	MaxAgeMs         int64           `json:"maxAgeMs" doc:"toolcache.prune.max_age."`
	MaxBlob          int64           `json:"maxBlobBytes" doc:"toolcache.blob.max_bytes."`
	SharedWrite      string          `json:"sharedWrite" doc:"toolcache.shared_write."`
	Tools            []ToolCacheView `json:"tools"`
}

// ToolCacheToken is a token with each tool's settings.
type ToolCacheToken struct {
	Token     string            `json:"token" doc:"Send as a bearer token, or as the password with any user name."`
	ExpiresAt time.Time         `json:"expiresAt"`
	Read      []string          `json:"read" doc:"Scopes read, in order."`
	Write     string            `json:"write,omitempty" doc:"The scope written; empty: read-only."`
	Setups    []toolcache.Setup `json:"setups"`
	Folders   ToolFolderLimits  `json:"folders" doc:"What kild cache run keeps to."`
}

// ToolFolderLimits are the project's toolcache.folders settings.
type ToolFolderLimits struct {
	MaxBytes      int64 `json:"maxBytes"`
	MaxFiles      int64 `json:"maxFiles"`
	RefreshMs     int64 `json:"refreshMs"`
	FillTimeoutMs int64 `json:"fillTimeoutMs"`
	KeepTimeoutMs int64 `json:"keepTimeoutMs"`
}

func (s *Server) initToolCache() {
	var metrics func(pts ...*telemetryv1.MetricPoint)
	if s.obs.pipe != nil {
		metrics = s.obs.pipe.Metrics
	}
	s.cache.tc = toolcache.New(toolcache.Options{
		Config: s.cfg, Log: s.log, DataDir: s.dataDir, Metrics: metrics,
		MainCutAt: func(ctx context.Context) (time.Time, error) { return sso.MainCutAt(ctx, s.st) },
		Instances: func(ctx context.Context) []toolcache.Instance {
			var out []toolcache.Instance
			for _, c := range s.cacheClients(ctx, "") {
				out = append(out, toolcache.Instance{ID: c.v.ID, Component: c.v.Component, Name: c.v.Name, Shared: c.v.Shared, ToolCaches: c.v.ToolCaches})
			}
			return out
		},
		Client: func(id string) (buildcachev1connect.BuildCacheServiceClient, error) {
			if s.host == nil {
				return nil, errors.New("no component host")
			}
			conn, err := s.host.Conn(id)
			if err != nil {
				return nil, err
			}
			return buildcachev1connect.NewBuildCacheServiceClient(conn.HTTPClient, conn.BaseURL), nil
		},
		DefaultQuota: func(chain config.Chain) int64 { return int64(setCachePruneMaxBytes.Get(s.cfg, chain)) },
		Projects: func(ctx context.Context) ([][2]string, error) {
			list, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 100_000})
			if err != nil {
				return nil, err
			}
			spaces, err := s.st.ListWorkspaces(ctx, store.WorkspaceFilter{}, store.Page{Limit: 100_000})
			if err != nil {
				return nil, err
			}
			out := make([][2]string, 0, len(list.Items)+len(spaces.Items))
			for _, w := range spaces.Items { // first: what projects shared that are gone ages away too
				out = append(out, [2]string{w.ID, toolcache.SharedProject})
			}
			for _, p := range list.Items {
				out = append(out, [2]string{p.WorkspaceID, p.ID})
			}
			return out, nil
		},
	})
	deploy.ToolCacheSecrets = s.toolCacheSecrets
}

// gatewayBase is where builds and tools reach the gateway.
func (s *Server) gatewayBase(ctx context.Context) string {
	if ep := strings.TrimRight(toolcache.SetEndpoint.Get(s.cfg, config.Instance), "/"); ep != "" {
		return ep
	}
	return strings.TrimRight(firstNonEmpty(s.publicURL(), s.publicBase(ctx)), "/")
}

// toolCacheSecrets is deploy.ToolCacheSecrets.
func (s *Server) toolCacheSecrets(ctx context.Context, d *domain.Deployment, projectID, pr string, timeout time.Duration) (map[string]string, *builderv1.FolderCaches, []string) {
	p, err := s.st.GetProject(ctx, projectID)
	if err != nil {
		return nil, nil, []string{"Tool caches skipped: cannot read the project (" + err.Error() + ")."}
	}
	b := toolcache.Build{Workspace: p.WorkspaceID, Project: p.ID, Environment: d.EnvironmentID, Service: d.ResourceID, Deployment: d.ID, PR: pr, Timeout: timeout, Own: deploy.OwnKey(ctx)}
	switch pv, err := previews.Get(ctx, s.st, d.EnvironmentID); {
	case err == nil:
		b.Fork = pv.Fork
		if b.PR == "" {
			b.PR = fmt.Sprint(pv.Number)
		}
	case !errors.Is(err, previews.ErrNotPreview): // it could be a fork's
		return nil, nil, []string{"Tool caches skipped: cannot see whether this is a pull request (" + err.Error() + ")."}
	}
	if e, err := s.st.GetEnvironment(ctx, d.EnvironmentID); err == nil {
		b.Protected = e.Protected
	}
	return s.cache.tc.ForBuild(ctx, b, s.gatewayBase(ctx))
}

func (s *Server) toolCaches(ctx context.Context, p *auth.Principal, pr *domain.Project) ToolCachesView {
	tc := s.cache.tc
	chain := toolcache.Chain(pr.WorkspaceID, pr.ID)
	out := ToolCachesView{Enabled: toolcache.SetEnabled.Get(s.cfg, chain), QuotaBytes: tc.Quota(pr.WorkspaceID, pr.ID), MaxAgeMs: toolcache.SetMaxAge.Get(s.cfg, chain).Milliseconds(),
		MaxBlob: int64(toolcache.SetMaxBlob.Get(s.cfg, chain)), SharedWrite: toolcache.SetSharedWrite.Get(s.cfg, chain), Tools: []ToolCacheView{},
		Sharing: toolcache.Shares(s.cfg, pr.WorkspaceID, pr.ID), SharedQuotaBytes: tc.Quota(pr.WorkspaceID, toolcache.SharedProject)}
	_, err := s.Authz.Workspace(ctx, p, authz.Manage, pr.WorkspaceID)
	out.SharedManage = err == nil
	for i, level := range []string{"server", "workspace", "project"} {
		if out.SharingOff == "" && !toolcache.SetShare.Get(s.cfg, chain[:i+1]) {
			out.SharingOff = level
		}
	}
	in, err := tc.Pick(ctx, chain)
	var cl buildcachev1connect.BuildCacheServiceClient
	if err == nil {
		cl, err = tc.Client(in.ID)
	}
	if err != nil {
		out.Reason = err.Error()
	} else {
		out.Available, out.InstanceID, out.Component = true, in.ID, in.Component
		out.Sharing = tc.Merges(ctx, pr.WorkspaceID, pr.ID, in.ID) // not with a store of its own
	}
	stats := tc.Stats(pr.ID)
	base := s.gatewayBase(ctx)
	for _, t := range toolcache.Tools {
		st := stats[t.ID]
		v := ToolCacheView{ID: t.ID, Name: t.Name, Group: t.Group, Keeps: t.Keeps, Remote: t.Remote, Folders: append([]string{}, t.Folders...), Enabled: toolcache.ToolEnabled(s.cfg, chain, t.ID), InBuilds: t.InBuilds, SavesTime: t.SavesTime,
			Hits: st.Hits, Misses: st.Misses, Uploads: st.Puts, Refused: st.Refused, SavedMs: st.SavedMs, QuotaHitAt: st.QuotaHit, LastUsedMs: st.LastUse,
			URL: base + toolcache.Base + t.ID}
		setup := toolcache.SetupFor(t.ID, base, "", false, pr.ID)
		v.Dockerfile, v.Command = setup.Dockerfile, setup.Command
		if st.Hits+st.Misses > 0 {
			v.HitRate = float64(st.Hits) / float64(st.Hits+st.Misses)
		}
		out.Tools = append(out.Tools, v)
	}
	if cl != nil { // the project's part and the shared one, at once
		cctx, cancel := context.WithTimeout(ctx, setCacheUsageTimeout.Get(s.cfg, config.Instance))
		defer cancel()
		var own, shared map[string]*buildcachev1.ToolUsage
		var wg sync.WaitGroup
		wg.Go(func() { own = usageOf(cctx, cl, pr.WorkspaceID, pr.ID) })
		if _, err := s.Authz.Project(ctx, p, authz.Deploy, pr.ID); err == nil { // it says something of the other projects: for those who can read it
			wg.Go(func() { shared = usageOf(cctx, cl, pr.WorkspaceID, toolcache.SharedProject) })
		}
		wg.Wait()
		for i := range out.Tools {
			v := &out.Tools[i]
			o, sh := own[v.ID], shared[v.ID]
			v.Bytes, v.Entries, v.LastUsedMs = o.GetBytes(), o.GetEntries(), max(v.LastUsedMs, o.GetLastUsedMs())
			v.SharedBytes, v.SharedEntries = sh.GetBytes(), sh.GetEntries()
			out.Bytes += v.Bytes
			out.SharedBytes += v.SharedBytes
		}
	}
	return out
}

// usageOf is what each tool has in a project, in one call. A component from before
// sizes came per tool is asked for one after the other.
func usageOf(ctx context.Context, cl buildcachev1connect.BuildCacheServiceClient, ws, project string) map[string]*buildcachev1.ToolUsage {
	out := map[string]*buildcachev1.ToolUsage{}
	stat := func(tool string) *buildcachev1.BlobStatResponse {
		res, err := cl.BlobStat(ctx, connect.NewRequest(&buildcachev1.BlobStatRequest{Key: &buildcachev1.BlobKey{WorkspaceId: ws, ProjectId: project, Tool: tool}}))
		if err != nil {
			return nil
		}
		return res.Msg
	}
	all := stat("")
	for _, t := range all.GetTools() {
		out[t.Tool] = t
	}
	if len(out) == 0 && all.GetEntries() > 0 {
		for _, id := range toolcache.IDs() {
			r := stat(id)
			out[id] = &buildcachev1.ToolUsage{Bytes: r.GetBytes(), Entries: r.GetEntries(), LastUsedMs: r.GetLastUsedMs()}
		}
	}
	return out
}

func unknownTool(id string) error {
	return problem(http.StatusUnprocessableEntity, "unknown_tool", "Unknown tool", fmt.Sprintf("%q is not a tool cache. Use one of: %s.", id, strings.Join(toolcache.IDs(), ", ")))
}

func (s *Server) toolCacheAudit(ctx context.Context, pr *domain.Project, action, tool string, meta any) {
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, audit.Entry{Action: action, TargetKind: "tool_cache", TargetID: pr.ID + "/" + tool,
		TargetName: tool, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: meta}); err != nil && !errors.Is(err, audit.ErrUnsupported) {
		s.log.Warn("audit", "action", action, "err", err)
	}
}

func (s *Server) registerToolCache() {
	s.initToolCache()
	tags := []string{"Tool caches"}
	type projIn struct {
		ID string `path:"id" doc:"Project id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-tool-caches", Method: http.MethodGet, Path: "/v1/projects/{id}/tool-caches", Tags: tags,
		Summary:     "A project's tool caches",
		Description: "Per tool (Turborepo, npm, Cargo, Gradle and others): on or off, size, entries, hits, misses and time saved where the tool reports it, and how much of it the projects of the workspace share. available is false, with the reason, when no running build cache component keeps tool caches."},
		func(ctx context.Context, in *projIn) (*struct{ Body ToolCachesView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ToolCachesView }{s.toolCaches(ctx, p, pr)}, nil
		})

	type toolIn struct {
		ID   string `path:"id" doc:"Project id."`
		Tool string `path:"tool" doc:"The tool's id, as in the list."`
		Body struct {
			Enabled bool `json:"enabled"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-tool-cache", Method: http.MethodPut, Path: "/v1/projects/{id}/tool-caches/{tool}", Tags: tags,
		Summary: "Turn one tool's cache on or off for a project", Description: "Sets toolcache.<tool>.enabled for the project. Off: the gateway refuses the tool's requests (it builds without the cache) and builds get nothing injected for it. Needs manage rights."},
		func(ctx context.Context, in *toolIn) (*struct{ Body ToolCachesView }, error) {
			if _, ok := toolcache.Lookup(in.Tool); !ok {
				return nil, unknownTool(in.Tool)
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: pr.ID}, "toolcache."+in.Tool+".enabled", in.Body.Enabled, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			s.toolCacheAudit(ctx, pr, "tool_cache.toggled", in.Tool, map[string]any{"enabled": in.Body.Enabled})
			return &struct{ Body ToolCachesView }{s.toolCaches(ctx, p, pr)}, nil
		})

	type clearIn struct {
		ID      string `path:"id" doc:"Project id."`
		Tool    string `path:"tool" doc:"The tool's id, as in the list."`
		Shared  bool   `query:"shared" doc:"Clear what the projects of the workspace share of the tool, not what this project has of its own. Needs to manage the workspace."`
		Confirm string `query:"confirm" required:"true" doc:"The tool's id (turbo, nx…), typed by the user."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "clear-tool-cache", Method: http.MethodDelete, Path: "/v1/projects/{id}/tool-caches/{tool}", Tags: tags,
		Summary: "Clear one tool's cache", Description: "Removes every entry of the tool in the project (all scopes: shared, pull requests, people). What it shares with other projects stays, unless shared is set: then only that goes, for all of them. The next builds are cold for that tool. Needs deploy rights; confirm with the tool's id."},
		func(ctx context.Context, in *clearIn) (*struct{ Body CacheFreed }, error) {
			if _, ok := toolcache.Lookup(in.Tool); !ok {
				return nil, unknownTool(in.Tool)
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if strings.TrimSpace(in.Confirm) != in.Tool {
				return nil, problem(http.StatusUnprocessableEntity, "confirm_mismatch", "Name does not match", fmt.Sprintf("Type %q exactly to clear its cache.", in.Tool))
			}
			whose := pr.ID
			if in.Shared {
				if _, err := s.Authz.Workspace(ctx, p, authz.Manage, pr.WorkspaceID); err != nil {
					return nil, problem(http.StatusForbidden, "shared_cache", "Not yours to clear", "What the projects of the workspace share belongs to all of them, so it takes somebody who manages the workspace. Ask them, or clear this project's own part without shared.")
				}
				whose = toolcache.SharedProject
			}
			res, err := s.cache.tc.Clear(ctx, pr.WorkspaceID, whose, in.Tool)
			if err != nil {
				return nil, problem(http.StatusServiceUnavailable, "tool_cache_unavailable", "Tool cache unavailable", err.Error())
			}
			s.toolCacheAudit(ctx, pr, "tool_cache.cleared", in.Tool, map[string]any{"freedBytes": res.FreedBytes, "entries": res.Removed, "shared": in.Shared})
			return &struct{ Body CacheFreed }{CacheFreed{FreedBytes: res.FreedBytes, RemovedEntries: res.Removed}}, nil
		})

	type tokenIn struct {
		Body struct {
			ProjectID   string   `json:"projectId" required:"true"`
			Tools       []string `json:"tools,omitempty" doc:"The tools it is for. Empty: every tool."`
			TTLMs       int64    `json:"ttlMs,omitempty" minimum:"0" doc:"Lifetime. Default toolcache.token.lifetime, at most toolcache.token.max_lifetime."`
			WriteShared bool     `json:"writeShared,omitempty" doc:"Write the shared scope builds read (a trusted CI runner of the default branch). Needs deploy rights. Default: write your own scope and read yours, then shared."`
			ReadOnly    bool     `json:"readOnly,omitempty" doc:"Read only, write nothing."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-tool-cache-token", Method: http.MethodPost, Path: "/v1/cache/token", Tags: tags,
		Summary:     "A tool cache token for use outside Kild",
		Description: "A signed, expiring token for the gateway at /v1/cache/<tool>/, with each tool's settings (variables and files). By default it reads your own scope, then the shared one, and writes your own, so a laptop never changes what builds read. Who can deploy also reads what the projects of the workspace share. What `kild cache env` prints."},
		func(ctx context.Context, in *tokenIn) (*struct{ Body ToolCacheToken }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			act := authz.Read
			if in.Body.WriteShared {
				act = authz.Deploy
			}
			pr, err := s.Authz.Project(ctx, p, act, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := toolcache.Chain(pr.WorkspaceID, pr.ID)
			if !toolcache.SetEnabled.Get(s.cfg, chain) {
				return nil, problem(http.StatusConflict, "tool_cache_off", "Tool caches are off", "toolcache.enabled is off for this project. Turn on Tool caches in the project's Settings > Build cache.")
			}
			if in.Body.WriteShared && !in.Body.ReadOnly && toolcache.SetSharedWrite.Get(s.cfg, chain) == "protected" {
				return nil, problem(http.StatusConflict, "shared_cache_protected", "Only protected environments write it", "toolcache.shared_write is protected for this project: its shared cache takes only what builds of protected environments made. Leave writeShared (--write-shared) out to write a part of your own, or set toolcache.shared_write to environments in the project's Settings > Build cache.")
			}
			for _, t := range in.Body.Tools {
				if _, ok := toolcache.Lookup(t); !ok {
					return nil, unknownTool(t)
				}
			}
			inst, err := s.cache.tc.Pick(ctx, chain)
			if err != nil {
				return nil, problem(http.StatusServiceUnavailable, "tool_cache_unavailable", "No tool cache store", err.Error())
			}
			ttl := toolcache.SetLifetime.Get(s.cfg, config.Instance)
			if in.Body.TTLMs > 0 {
				ttl = time.Duration(in.Body.TTLMs) * time.Millisecond
			}
			if limit := toolcache.SetMaxLifetime.Get(s.cfg, config.Instance); ttl > limit {
				return nil, problem(http.StatusUnprocessableEntity, "ttl_too_long", "Lifetime too long", fmt.Sprintf("At most %s (toolcache.token.max_lifetime).", limit))
			}
			own := toolcache.UserScope(p.User.ID)
			c := toolcache.Claims{Workspace: pr.WorkspaceID, Project: pr.ID, Instance: inst.ID, Read: []string{own, toolcache.ScopeShared}, Write: own,
				Tools: in.Body.Tools, Subject: p.User.ID, Expires: time.Now().Add(ttl).Unix()}
			if deploys, err := s.Authz.Project(ctx, p, authz.Deploy, pr.ID); err == nil && deploys != nil { // as with a build they can start
				c.Merged = s.cache.tc.Merges(ctx, pr.WorkspaceID, pr.ID, inst.ID)
			}
			switch {
			case in.Body.ReadOnly:
				c.Write = ""
			case in.Body.WriteShared:
				c.Read, c.Write = []string{toolcache.ScopeShared}, toolcache.ScopeShared
			}
			if p.ThroughMain() {
				c.Main = time.Now().Unix()
			}
			tok := s.cache.tc.Mint(c)
			out := ToolCacheToken{Token: tok, ExpiresAt: time.Unix(c.Expires, 0).UTC(), Read: c.Read, Write: c.Write, Setups: []toolcache.Setup{}, Folders: ToolFolderLimits{
				MaxBytes: int64(toolcache.SetFolderBytes.Get(s.cfg, chain)), MaxFiles: int64(toolcache.SetFolderFiles.Get(s.cfg, chain)), RefreshMs: toolcache.SetFolderRefresh.Get(s.cfg, chain).Milliseconds(),
				FillTimeoutMs: toolcache.SetFolderFill.Get(s.cfg, chain).Milliseconds(), KeepTimeoutMs: toolcache.SetFolderKeep.Get(s.cfg, chain).Milliseconds()}}
			base := s.gatewayBase(ctx)
			for _, t := range toolcache.Tools {
				if c.Allows(t.ID) {
					out.Setups = append(out.Setups, toolcache.SetupFor(t.ID, base, tok, c.Write != "", pr.ID))
				}
			}
			s.toolCacheAudit(ctx, pr, "tool_cache.token_created", strings.Join(in.Body.Tools, ","), map[string]any{"write": c.Write, "expires": out.ExpiresAt, "fingerprint": toolcache.Fingerprint(tok)})
			return &struct{ Body ToolCacheToken }{out}, nil
		})

	var ids []any
	for _, id := range toolcache.IDs() {
		ids = append(ids, id)
	}
	oapi := s.api.OpenAPI()
	oapi.AddOperation(&huma.Operation{OperationID: "tool-cache-gateway", Method: http.MethodGet, Path: "/v1/cache/{tool}/{key}", Tags: tags,
		Summary: "The tool cache gateway",
		Description: "Each tool's own cache protocol, authenticated with a tool cache token (POST /v1/cache/token; bearer, or the basic auth password): " +
			"turbo (Turborepo's /v8/artifacts API), nx (/v1/cache/{hash}), bazel and moon (/ac/ and /cas/, the CAS body checked against its hash), gradle and maven (GET, HEAD, PUT), " +
			"ccache (GET, HEAD, PUT, DELETE), sccache (WebDAV), go (kild cacheprog: the output id in X-Kild-Output-Id). The folders of tools (npm, cargo and the others) are archives at _folders/<folder>/<processor>/<lockfiles>, which `kild cache run` uses. A miss is 404; an expired token 401; " +
			"a write outside the token's scope 403; an entry over toolcache.blob.max_bytes 413, refused before its body is read; a full quota 507 (413 for Gradle and Maven).",
		Parameters: []*huma.Param{
			{Name: "tool", In: "path", Required: true, Schema: &huma.Schema{Type: "string", Enum: ids}},
			{Name: "key", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
		},
		Responses: map[string]*huma.Response{"200": {Description: "The entry", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}},
			"401": {Description: "Missing, invalid or expired token"}, "404": {Description: "Not cached"}}})
}

// gatewayHandler serves the tool cache gateway, or nil when the path is not its.
func (s *Server) gatewayHandler(path string) http.Handler {
	if s.cache.tc == nil || !toolcache.IsGatewayPath(path) {
		return nil
	}
	return s.cache.tc
}
