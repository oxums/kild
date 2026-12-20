// Package local is bc/local: build caches in BuildKit's local cache format
// (an OCI layout per scope) on the build node's disk. Resolve hands out the
// fallback chain of scopes (branch, fallback branches, default branch,
// project) as imports and the build's own scope as the export, so a new
// branch starts warm and writes to its own scope (docs/07, "Scoping"). Caches
// are never shared across workspaces: the workspace is the first directory
// level, and the mount namespace starts with it.
package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lu2000luk/kild/sdk/go/schema"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/buildcache/internal/blobs"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "bc/local"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	CacheDir   string `json:"cacheDir"`
	MaxScopeMB int    `json:"maxScopeMB"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Local build cache",
  "properties": {
    "cacheDir": {"type": "string", "default": "", "title": "Cache directory",
      "description": "Where caches live on the build node. Empty: the component's state directory. The builders must be able to read and write it.",
      "x-ui": {"group": "Storage", "order": 1}},
    "maxScopeMB": {"type": "integer", "default": 5120, "minimum": 1, "maximum": 10485760, "title": "Largest scope",
      "description": "A scope grown past this is cleared before its next build (BuildKit's local cache keeps old layers), which makes that build cold.",
      "x-ui": {"group": "Storage", "order": 2, "unit": "MB"}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	c := &cache{env: env}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "buildcache", Version: "0.1.0", DisplayName: "Local build cache", Icon: "hard-drive",
			Description:    "Keeps BuildKit caches on the build node's disk, per workspace, project, service and branch. Fastest; the default on one node.",
			DocsURL:        "docs/07-build-and-source.md#build-cache-bc",
			Contracts:      map[string][]string{"buildcache": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			raw, err := withDefaults(instanceSchema, raw)
			if err != nil {
				return err
			}
			cfg, err := sdk.Decode[Config](raw)
			if err != nil {
				return err
			}
			dir := cfg.CacheDir
			if dir == "" {
				if env.StateDir == "" {
					return errors.New("cacheDir is empty and the host gave this component no state directory: set cacheDir")
				}
				dir = filepath.Join(env.StateDir, "cache")
			}
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("create the cache directory %s: %w. Check its permissions or choose another cacheDir", dir, err)
			}
			bs, err := blobs.New(filepath.Join(dir, "_tools"))
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.cfg, c.dir, c.blobs = cfg, dir, bs
			c.mu.Unlock()
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(buildcachev1connect.NewBuildCacheServiceHandler(c, opts...))
		},
	}, nil
}

type cache struct {
	buildcachev1connect.UnimplementedBuildCacheServiceHandler
	env   *sdk.Env
	mu    sync.Mutex // serializes changes to the tree
	cfg   Config
	dir   string
	blobs *blobs.Store // tool caches (D206), under <dir>/_tools
}

const metaFile = "kild-scope.json"

// meta is kept in each scope directory.
type meta struct {
	Workspace    string `json:"workspace"`
	Project      string `json:"project"`
	Service      string `json:"service"`
	Branch       string `json:"branch"`
	Architecture string `json:"architecture"`
	LastHitMs    int64  `json:"lastHitMs"`
	Hits         uint64 `json:"hits"`
}

var plain = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,63}$`)

// seg makes a scope value safe as one directory name; odd values are hashed.
func seg(v, empty string) string {
	switch {
	case v == "":
		return empty
	case plain.MatchString(v) && !strings.HasPrefix(v, "_"):
		return v
	}
	sum := sha256.Sum256([]byte(v))
	return "_h" + hex.EncodeToString(sum[:10])
}

func (c *cache) scopeDir(m meta) string {
	return filepath.Join(c.dir, seg(m.Workspace, "_"), seg(m.Project, "_"), seg(m.Service, "_project"), seg(m.Branch, "_"), seg(m.Architecture, "_any"))
}

func (c *cache) GetCapabilities(context.Context, *connect.Request[buildcachev1.GetCapabilitiesRequest]) (*connect.Response[buildcachev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&buildcachev1.GetCapabilitiesResponse{Capabilities: &buildcachev1.Capabilities{SizeLimits: true, ToolCaches: true}}), nil
}

func (c *cache) store() (*blobs.Store, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blobs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("bc/local is not configured yet"))
	}
	return c.blobs, nil
}

func (c *cache) BlobStat(_ context.Context, req *connect.Request[buildcachev1.BlobStatRequest]) (*connect.Response[buildcachev1.BlobStatResponse], error) {
	s, err := c.store()
	if err != nil {
		return nil, err
	}
	return blobs.Stat(s, req)
}

func (c *cache) BlobGet(ctx context.Context, req *connect.Request[buildcachev1.BlobGetRequest], stream *connect.ServerStream[buildcachev1.BlobGetResponse]) error {
	s, err := c.store()
	if err != nil {
		return err
	}
	return blobs.Get(ctx, s, req, stream)
}

func (c *cache) BlobPut(_ context.Context, stream *connect.ClientStream[buildcachev1.BlobPutRequest]) (*connect.Response[buildcachev1.BlobPutResponse], error) {
	s, err := c.store()
	if err != nil {
		return nil, err
	}
	return blobs.Put(s, stream, 0)
}

func (c *cache) BlobDelete(_ context.Context, req *connect.Request[buildcachev1.BlobDeleteRequest]) (*connect.Response[buildcachev1.BlobDeleteResponse], error) {
	s, err := c.store()
	if err != nil {
		return nil, err
	}
	return blobs.Delete(s, req)
}

func validate(s *buildcachev1.Scope) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if s.GetWorkspaceId() == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/workspaceId", Code: "required", Message: "caches are scoped to a workspace (they are never shared across workspaces): the workspace id is required"})
	}
	if s.GetProjectId() == "" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/projectId", Code: "missing", Message: "no project: the cache is shared across the workspace's projects"})
	}
	if s.GetBranch() == "" && s.GetDefaultBranch() == "" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/branch", Code: "missing", Message: "no branch: every branch of this service shares one cache"})
	}
	return d
}

func invalid(d *componentv1.Diagnostics) error {
	if len(d.Errors) == 0 {
		return nil
	}
	return connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
}

func (c *cache) Validate(_ context.Context, req *connect.Request[buildcachev1.ValidateRequest]) (*connect.Response[buildcachev1.ValidateResponse], error) {
	return connect.NewResponse(&buildcachev1.ValidateResponse{Diagnostics: validate(req.Msg.Scope)}), nil
}

func (c *cache) Resolve(_ context.Context, req *connect.Request[buildcachev1.ResolveRequest]) (*connect.Response[buildcachev1.ResolveResponse], error) {
	s := req.Msg.Scope
	if err := invalid(validate(s)); err != nil {
		return nil, err
	}
	branch := s.Branch
	if branch == "" {
		branch = s.DefaultBranch
	}
	base := meta{Workspace: s.WorkspaceId, Project: s.ProjectId, Service: s.ServiceId, Architecture: s.Architecture}
	var chain []meta
	add := func(m meta) {
		for _, x := range chain {
			if x == m {
				return
			}
		}
		chain = append(chain, m)
	}
	for _, b := range append(append([]string{branch}, s.FallbackBranches...), s.DefaultBranch) {
		if b != "" || len(chain) == 0 {
			m := base
			m.Branch = b
			add(m)
		}
	}
	add(meta{Workspace: s.WorkspaceId, Project: s.ProjectId, Architecture: s.Architecture}) // the project scope

	c.mu.Lock()
	defer c.mu.Unlock()
	own := c.scopeDir(chain[0])
	if c.cfg.MaxScopeMB > 0 && dirSize(own) > uint64(c.cfg.MaxScopeMB)<<20 { //nolint:gosec // positive
		c.env.Logger.Info("cache scope over its limit: cleared", "dir", own, "limitMB", c.cfg.MaxScopeMB)
		if err := os.RemoveAll(own); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("clear the oversized cache scope %s: %w", own, err))
		}
	}
	if err := os.MkdirAll(own, 0o750); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create the cache scope %s: %w. Check the disk and cacheDir's permissions", own, err))
	}
	m := readMeta(own)
	m.Workspace, m.Project, m.Service, m.Branch, m.Architecture = chain[0].Workspace, chain[0].Project, chain[0].Service, chain[0].Branch, chain[0].Architecture
	m.Hits++
	m.LastHitMs = time.Now().UnixMilli()
	if err := writeMeta(own, m); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	d := &buildcachev1.CacheDescriptors{MountNamespace: strings.TrimPrefix(own, c.dir+string(filepath.Separator)),
		Exports: []*buildcachev1.CacheRef{{Type: "local", Attrs: map[string]string{"dest": own, "mode": "max"}}}}
	d.MountNamespace = filepath.ToSlash(d.MountNamespace)
	for _, x := range chain {
		d.Imports = append(d.Imports, &buildcachev1.CacheRef{Type: "local", Attrs: map[string]string{"src": c.scopeDir(x)}})
	}
	return connect.NewResponse(&buildcachev1.ResolveResponse{Descriptors: d}), nil
}

type found struct {
	dir string
	m   meta
}

// matching lists scopes inside s (empty fields widen it), oldest hit first.
func (c *cache) matching(s *buildcachev1.Scope) []found {
	files, _ := filepath.Glob(filepath.Join(c.dir, "*", "*", "*", "*", "*", metaFile))
	var out []found
	for _, f := range files {
		dir := filepath.Dir(f)
		m := readMeta(dir)
		if (s.GetWorkspaceId() == "" || m.Workspace == s.WorkspaceId) && (s.GetProjectId() == "" || m.Project == s.ProjectId) &&
			(s.GetServiceId() == "" || m.Service == s.ServiceId) && (s.GetBranch() == "" || m.Branch == s.Branch) &&
			(s.GetArchitecture() == "" || m.Architecture == s.Architecture) {
			out = append(out, found{dir, m})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].m.LastHitMs < out[j].m.LastHitMs || out[i].m.LastHitMs == out[j].m.LastHitMs && out[i].dir < out[j].dir
	})
	return out
}

func (c *cache) Usage(_ context.Context, req *connect.Request[buildcachev1.UsageRequest]) (*connect.Response[buildcachev1.UsageResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := &buildcachev1.UsageResponse{}
	for _, f := range c.matching(req.Msg.Scope) {
		res.Bytes += dirSize(f.dir)
		res.Entries++
		res.LastHitMs = max(res.LastHitMs, f.m.LastHitMs)
	}
	return connect.NewResponse(res), nil
}

func (c *cache) Prune(_ context.Context, req *connect.Request[buildcachev1.PruneRequest]) (*connect.Response[buildcachev1.PruneResponse], error) {
	r := req.Msg
	c.mu.Lock()
	defer c.mu.Unlock()
	res := &buildcachev1.PruneResponse{}
	remove := func(f found, n uint64) error {
		if err := os.RemoveAll(f.dir); err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("remove cache scope %s: %w", f.dir, err))
		}
		res.FreedBytes += n
		res.RemovedEntries++
		return nil
	}
	type sized struct {
		found
		n uint64
	}
	var kept []sized
	var total uint64
	now := time.Now().UnixMilli()
	for _, f := range c.matching(r.Scope) {
		n := dirSize(f.dir)
		if r.MaxAgeMs > 0 && now-f.m.LastHitMs > r.MaxAgeMs {
			if err := remove(f, n); err != nil {
				return nil, err
			}
			continue
		}
		kept = append(kept, sized{f, n})
		total += n
	}
	for _, f := range kept { // oldest first
		if r.MaxBytes == 0 || total <= r.MaxBytes {
			break
		}
		total -= f.n
		if err := remove(f.found, f.n); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(res), nil
}

func (c *cache) Purge(_ context.Context, req *connect.Request[buildcachev1.PurgeRequest]) (*connect.Response[buildcachev1.PurgeResponse], error) {
	if req.Msg.Scope.GetWorkspaceId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/workspaceId: purge needs a workspace, so one call cannot wipe every cache"))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	res := &buildcachev1.PurgeResponse{}
	for _, f := range c.matching(req.Msg.Scope) {
		n := dirSize(f.dir)
		if err := os.RemoveAll(f.dir); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("remove cache scope %s: %w", f.dir, err))
		}
		res.FreedBytes += n
	}
	return connect.NewResponse(res), nil
}

func readMeta(dir string) meta {
	var m meta
	b, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err == nil {
		_ = json.Unmarshal(b, &m) // a damaged file only loses hit statistics
	}
	return m
}

func writeMeta(dir string, m meta) error {
	b, _ := json.Marshal(m)
	tmp := filepath.Join(dir, metaFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return fmt.Errorf("write cache metadata in %s: %w", dir, err)
	}
	return os.Rename(tmp, filepath.Join(dir, metaFile))
}

func dirSize(dir string) uint64 {
	var n uint64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += uint64(info.Size()) //nolint:gosec // sizes are non-negative
			}
		}
		return nil
	})
	return n
}

// withDefaults lays raw over the schema's defaults (top level), so a partial
// config never leaves a field at its zero value.
// shortcut: copied in each build plugin; move into sdk.Config.Set once the SDK applies defaults itself.
func withDefaults(schemaJSON []byte, raw json.RawMessage) (json.RawMessage, error) {
	s, err := schema.Compile(schemaJSON)
	if err != nil {
		return nil, err
	}
	m := s.Defaults()
	if m == nil {
		m = map[string]any{}
	}
	if len(raw) > 0 && string(raw) != "null" {
		var over map[string]any
		if err := json.Unmarshal(raw, &over); err != nil {
			return nil, fmt.Errorf("config is not a JSON object: %w", err)
		}
		for k, v := range over {
			m[k] = v
		}
	}
	return json.Marshal(m)
}
