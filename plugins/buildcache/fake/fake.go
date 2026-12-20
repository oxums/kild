// Package fake is bc/fake: a build cache that keeps pretend cache entries per
// scope. Resolve hands out the documented fallback chain (branch, default
// branch, project), records a hit and grows the entry, so Usage, Prune and
// Purge have something real to show. Entries persist in the state directory.
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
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
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "bc/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	CacheDir     string    `json:"cacheDir"`
	EntrySizeMiB float64   `json:"entrySizeMiB"`
	Chaos        sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake build cache",
  "properties": {
    "cacheDir": {"type": "string", "default": "/var/lib/kild/buildcache", "minLength": 1, "title": "Cache directory",
      "description": "Reported in the cache descriptors; nothing is written there.", "x-ui": {"group": "Storage", "order": 1}},
    "entrySizeMiB": {"type": "number", "default": 64, "minimum": 0, "maximum": 100000, "title": "Growth per build",
      "description": "About how much a cache scope grows on each build.", "x-ui": {"group": "Simulation", "order": 10, "unit": "MiB"}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	c := &cache{env: env, chaos: sim.NewChaotic(env), entries: map[string]*entry{}}
	if err := c.load(); err != nil {
		return nil, err
	}
	// Tool cache blobs are real files (in the state directory, else a
	// temporary one), so the gateway and a parity build see real hits.
	dir := ""
	if env.StateDir != "" {
		dir = filepath.Join(env.StateDir, "blobs")
	} else {
		d, err := os.MkdirTemp("", "bc-fake-blobs-")
		if err != nil {
			return nil, fmt.Errorf("create a temporary directory for tool cache blobs: %w", err)
		}
		dir = d
	}
	bs, err := blobs.New(dir)
	if err != nil {
		return nil, err
	}
	c.blobs = bs
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "buildcache", Version: "0.1.0", DisplayName: "Fake build cache", Icon: "database",
			Description:    "Tracks pretend build caches per scope. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"buildcache": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			cfg, err := c.cfg.Set(raw)
			if err != nil {
				return err
			}
			c.chaos.Apply(cfg.Chaos)
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(buildcachev1connect.NewBuildCacheServiceHandler(c, opts...))
		},
		Health: c.chaos.Health,
		Close:  c.chaos.Stop,
	}, nil
}

type entry struct {
	Key          string `json:"key"`
	Workspace    string `json:"workspace"`
	Project      string `json:"project"`
	Service      string `json:"service"`
	Branch       string `json:"branch"`
	Architecture string `json:"architecture"`
	Bytes        uint64 `json:"bytes"`
	Entries      uint64 `json:"entries"`
	LastHitMs    int64  `json:"lastHitMs"`
}

type cache struct {
	buildcachev1connect.UnimplementedBuildCacheServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	mu      sync.Mutex
	entries map[string]*entry
	blobs   *blobs.Store // tool caches (D206)
}

func key(ws, project, service, branch, arch string) string {
	return strings.Join([]string{ws, project, service, branch, arch}, "/")
}

func (c *cache) statePath() string {
	if c.env.StateDir == "" {
		return ""
	}
	return filepath.Join(c.env.StateDir, "cache.json")
}

func (c *cache) load() error {
	p := c.statePath()
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []*entry
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("read %s: %w", p, err)
	}
	for _, e := range list {
		c.entries[e.Key] = e
	}
	return nil
}

// save writes atomically. Callers hold c.mu.
func (c *cache) save() error {
	p := c.statePath()
	if p == "" {
		return nil
	}
	list := make([]*entry, 0, len(c.entries))
	for _, e := range c.entries {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	data, _ := json.Marshal(list)
	if err := os.WriteFile(p+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func (c *cache) GetCapabilities(context.Context, *connect.Request[buildcachev1.GetCapabilitiesRequest]) (*connect.Response[buildcachev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&buildcachev1.GetCapabilitiesResponse{Capabilities: &buildcachev1.Capabilities{SizeLimits: true, ToolCaches: true}}), nil
}

func (c *cache) BlobStat(_ context.Context, req *connect.Request[buildcachev1.BlobStatRequest]) (*connect.Response[buildcachev1.BlobStatResponse], error) {
	return blobs.Stat(c.blobs, req)
}

func (c *cache) BlobGet(ctx context.Context, req *connect.Request[buildcachev1.BlobGetRequest], stream *connect.ServerStream[buildcachev1.BlobGetResponse]) error {
	return blobs.Get(ctx, c.blobs, req, stream)
}

func (c *cache) BlobPut(_ context.Context, stream *connect.ClientStream[buildcachev1.BlobPutRequest]) (*connect.Response[buildcachev1.BlobPutResponse], error) {
	return blobs.Put(c.blobs, stream, 0)
}

func (c *cache) BlobDelete(_ context.Context, req *connect.Request[buildcachev1.BlobDeleteRequest]) (*connect.Response[buildcachev1.BlobDeleteResponse], error) {
	return blobs.Delete(c.blobs, req)
}

func validate(s *buildcachev1.Scope) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if s.GetWorkspaceId() == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/workspaceId", Code: "required", Message: "caches are scoped to a workspace; workspace id is required"})
	}
	if s.GetBranch() == "" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/branch", Code: "missing", Message: "no branch: the build shares the default branch's cache"})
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
	keys := []string{}
	add := func(k string) {
		for _, x := range keys {
			if x == k {
				return
			}
		}
		keys = append(keys, k)
	}
	if branch != "" {
		add(key(s.WorkspaceId, s.ProjectId, s.ServiceId, branch, s.Architecture))
	}
	for _, b := range s.FallbackBranches {
		add(key(s.WorkspaceId, s.ProjectId, s.ServiceId, b, s.Architecture))
	}
	if s.DefaultBranch != "" {
		add(key(s.WorkspaceId, s.ProjectId, s.ServiceId, s.DefaultBranch, s.Architecture))
	}
	add(key(s.WorkspaceId, s.ProjectId, "", "", s.Architecture))
	cfg := c.cfg.Get()
	ref := func(k, attr string) *buildcachev1.CacheRef {
		return &buildcachev1.CacheRef{Type: "local", Attrs: map[string]string{attr: path.Join(cfg.CacheDir, k)}}
	}
	d := &buildcachev1.CacheDescriptors{MountNamespace: keys[0], Exports: []*buildcachev1.CacheRef{ref(keys[0], "dest")}}
	for _, k := range keys {
		d.Imports = append(d.Imports, ref(k, "src"))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[keys[0]]
	if !ok {
		e = &entry{Key: keys[0], Workspace: s.WorkspaceId, Project: s.ProjectId, Service: s.ServiceId, Branch: branch, Architecture: s.Architecture}
		if branch == "" {
			e.Service = ""
		}
		c.entries[keys[0]] = e
	}
	e.Entries++
	// Deterministic growth between half and one and a half times the configured size.
	factor := 0.5 + float64(sim.Seed(fmt.Sprintf("%s/%d", e.Key, e.Entries))%100)/100
	e.Bytes += uint64(cfg.EntrySizeMiB * factor * (1 << 20))
	e.LastHitMs = time.Now().UnixMilli()
	if err := c.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&buildcachev1.ResolveResponse{Descriptors: d}), nil
}

// matching returns entries inside s; empty fields widen it. Callers hold c.mu.
func (c *cache) matching(s *buildcachev1.Scope) []*entry {
	var out []*entry
	for _, e := range c.entries {
		if (s.GetWorkspaceId() == "" || e.Workspace == s.WorkspaceId) && (s.GetProjectId() == "" || e.Project == s.ProjectId) &&
			(s.GetServiceId() == "" || e.Service == s.ServiceId) && (s.GetBranch() == "" || e.Branch == s.Branch) &&
			(s.GetArchitecture() == "" || e.Architecture == s.Architecture) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastHitMs < out[j].LastHitMs || out[i].LastHitMs == out[j].LastHitMs && out[i].Key < out[j].Key
	})
	return out
}

func (c *cache) Usage(_ context.Context, req *connect.Request[buildcachev1.UsageRequest]) (*connect.Response[buildcachev1.UsageResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := &buildcachev1.UsageResponse{}
	for _, e := range c.matching(req.Msg.Scope) {
		res.Bytes += e.Bytes
		res.Entries += e.Entries
		res.LastHitMs = max(res.LastHitMs, e.LastHitMs)
	}
	return connect.NewResponse(res), nil
}

func (c *cache) Prune(_ context.Context, req *connect.Request[buildcachev1.PruneRequest]) (*connect.Response[buildcachev1.PruneResponse], error) {
	r := req.Msg
	c.mu.Lock()
	defer c.mu.Unlock()
	res := &buildcachev1.PruneResponse{}
	remove := func(e *entry) {
		res.FreedBytes += e.Bytes
		res.RemovedEntries += e.Entries
		delete(c.entries, e.Key)
	}
	var kept []*entry
	var total uint64
	now := time.Now().UnixMilli()
	for _, e := range c.matching(r.Scope) {
		if r.MaxAgeMs > 0 && now-e.LastHitMs > r.MaxAgeMs {
			remove(e)
			continue
		}
		kept = append(kept, e)
		total += e.Bytes
	}
	for _, e := range kept { // oldest first
		if r.MaxBytes == 0 || total <= r.MaxBytes {
			break
		}
		total -= e.Bytes
		remove(e)
	}
	if err := c.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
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
	for _, e := range c.matching(req.Msg.Scope) {
		res.FreedBytes += e.Bytes
		delete(c.entries, e.Key)
	}
	if err := c.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(res), nil
}
