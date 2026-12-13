// Package registry is bc/registry: build caches as BuildKit cache manifests
// in an OCI registry, Kild's embedded one (core/registry) by default or any
// external registry. Every scope gets its own repository
// (<prefix>/<workspace>/<project>/<service>/<branch>, tagged with the
// architecture), because the embedded registry's retention keeps the newest N
// manifests per repository: one tag per scope in a shared repository would
// let one scope's exports prune another's. The workspace is the first path
// level, so workspaces never share a cache (docs/07, "Scoping").
//
// BuildKit attributes follow its registry cache backend:
// https://docs.docker.com/build/cache/backends/registry/ and
// https://github.com/moby/buildkit#export-cache.
package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

const ID = "bc/registry"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Registry              string `json:"registry"`
	Insecure              bool   `json:"insecure"`
	Username              string `json:"username"`
	Password              string `json:"password"`
	RepositoryPrefix      string `json:"repositoryPrefix"`
	Mode                  string `json:"mode"`
	ImageManifest         bool   `json:"imageManifest"`
	OCIMediaTypes         bool   `json:"ociMediaTypes"`
	Compression           string `json:"compression"`
	IgnoreError           bool   `json:"ignoreError"`
	RequestTimeoutSeconds int    `json:"requestTimeoutSeconds"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Registry build cache",
  "properties": {
    "registry": {"type": "string", "default": "127.0.0.1:5100", "title": "Registry",
      "description": "host:port of the registry, as the build node sees it. The default is Kild's embedded registry on the same machine.",
      "x-ui": {"group": "Registry", "order": 1}},
    "insecure": {"type": "boolean", "default": true, "title": "Plain HTTP",
      "description": "Talk to the registry over plain HTTP instead of HTTPS. Right for the embedded registry on 127.0.0.1; turn off for any registry reached over a network.",
      "x-ui": {"group": "Registry", "order": 2}},
    "username": {"type": "string", "default": "", "title": "Username",
      "description": "Empty: no login. Kild uses it to measure and clean caches; the builders push with their own registry login.",
      "x-ui": {"group": "Registry", "order": 3}},
    "password": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Password or token",
      "x-ui": {"group": "Registry", "order": 4}},
    "repositoryPrefix": {"type": "string", "default": "kild-cache", "title": "Repository prefix",
      "description": "Cache repositories are named <prefix>/<workspace>/<project>/<service>/<branch>. Lowercase letters, digits, . _ - and /.",
      "x-ui": {"group": "Registry", "order": 5}},
    "mode": {"type": "string", "default": "max", "enum": ["min", "max"], "title": "Export mode",
      "description": "max caches every build step (warmer builds, larger caches); min only the final image's layers.",
      "x-ui": {"group": "Export", "order": 1}},
    "imageManifest": {"type": "boolean", "default": true, "title": "Image manifest",
      "description": "Store the cache as an OCI image manifest, which every registry accepts. Off: an OCI index, which some registries reject. Needs OCI media types.",
      "x-ui": {"group": "Export", "order": 2, "advanced": true}},
    "ociMediaTypes": {"type": "boolean", "default": true, "title": "OCI media types",
      "x-ui": {"group": "Export", "order": 3, "advanced": true}},
    "compression": {"type": "string", "default": "gzip", "enum": ["gzip", "zstd", "estargz", "uncompressed"], "title": "Layer compression",
      "description": "zstd is faster to build and pull; gzip works with every registry.",
      "x-ui": {"group": "Export", "order": 4, "advanced": true}},
    "ignoreError": {"type": "boolean", "default": true, "title": "Ignore export errors",
      "description": "A build whose cache cannot be written still succeeds (it only stays cold next time).",
      "x-ui": {"group": "Export", "order": 5, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 3600, "title": "Request timeout",
      "description": "Longest a request to the registry may take when Kild measures or cleans caches.",
      "x-ui": {"group": "Advanced", "order": 1, "unit": "s"}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	c := &cache{env: env}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "buildcache", Version: "0.1.0", DisplayName: "Registry build cache", Icon: "package",
			Description:    "Keeps BuildKit caches in an OCI registry (Kild's embedded one or any other), per workspace, project, service and branch. Shared by every build node that reaches the registry.",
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
			if err := check(cfg); err != nil {
				return err
			}
			if env.StateDir == "" {
				return errors.New("the host gave bc/registry no state directory, where it keeps cache hit statistics; run it under kild, which gives every component one")
			}
			if err := os.MkdirAll(env.StateDir, 0o750); err != nil {
				return fmt.Errorf("create the state directory %s: %w. Check its permissions", env.StateDir, err)
			}
			scopes, err := loadScopes(filepath.Join(env.StateDir, stateFile))
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.cfg, c.scopes = cfg, scopes
			c.reg = newClient(cfg)
			c.mu.Unlock()
			return nil
		},
		Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
			start := time.Now()
			step := &componentv1.TestStep{Name: "Reach the registry"}
			raw, err := withDefaults(instanceSchema, raw)
			var cfg Config
			if err == nil {
				cfg, err = sdk.Decode[Config](raw)
			}
			if err == nil {
				err = check(cfg)
			}
			if err == nil {
				err = newClient(cfg).ping(ctx)
			}
			step.Ok, step.DurationMs = err == nil, time.Since(start).Milliseconds()
			step.Message = "The registry answers"
			if err != nil {
				step.Message = err.Error()
			}
			return &componentv1.TestConfigResponse{Ok: step.Ok, Message: step.Message, Steps: []*componentv1.TestStep{step}}
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(buildcachev1connect.NewBuildCacheServiceHandler(c, opts...))
		},
	}, nil
}

// check rejects configs BuildKit or the registry would fail on later.
func check(cfg Config) error {
	switch {
	case cfg.Registry == "":
		return errors.New("registry is empty: set it to the registry's host:port, for example 127.0.0.1:5100 for Kild's embedded registry")
	case strings.Contains(cfg.Registry, "://") || strings.Contains(cfg.Registry, "/"):
		return fmt.Errorf("registry %q should be only host:port (no scheme or path): use the insecure setting for plain HTTP", cfg.Registry)
	case !nameRe.MatchString(cfg.RepositoryPrefix):
		return fmt.Errorf("repositoryPrefix %q is not a valid repository path: use lowercase letters, digits and . _ - between them, / between levels, for example kild-cache", cfg.RepositoryPrefix)
	case cfg.ImageManifest && !cfg.OCIMediaTypes:
		return errors.New("imageManifest needs ociMediaTypes (BuildKit refuses the combination): turn ociMediaTypes on or imageManifest off")
	case (cfg.Compression == "zstd" || cfg.Compression == "estargz") && !cfg.OCIMediaTypes:
		return fmt.Errorf("compression %s needs ociMediaTypes: turn ociMediaTypes on or use gzip", cfg.Compression)
	}
	return nil
}

type cache struct {
	buildcachev1connect.UnimplementedBuildCacheServiceHandler
	env    *sdk.Env
	mu     sync.Mutex // guards cfg, reg and scopes, and serializes state file writes
	cfg    Config
	reg    *client
	scopes map[string]meta // by repository:tag
}

const stateFile = "kild-scopes.json"

// meta describes one scope: who it belongs to and how often builds used it.
type meta struct {
	Repo         string `json:"repo"`
	Tag          string `json:"tag"`
	Workspace    string `json:"workspace"`
	Project      string `json:"project"`
	Service      string `json:"service"`
	Branch       string `json:"branch"`
	Architecture string `json:"architecture"`
	LastHitMs    int64  `json:"lastHitMs"`
	Hits         uint64 `json:"hits"`
}

func (m meta) key() string { return m.Repo + ":" + m.Tag }

var (
	nameRe  = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	plainRe = regexp.MustCompile(`^[a-z0-9]+((\.|_|-)[a-z0-9]+)*$`)
	tagRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._]{0,63}$`)
)

// seg makes a scope value one repository path component. Values that fit the
// OCI name grammar pass (lowercase, no "--"); others are hashed. Markers for
// empty and hashed values contain "--", which plain values cannot, so they
// never collide with a real value.
func seg(v, empty string) string {
	switch {
	case v == "":
		return "0--" + empty
	case len(v) <= 64 && plainRe.MatchString(v):
		return v
	}
	sum := sha256.Sum256([]byte(v))
	return "h--" + hex.EncodeToString(sum[:10])
}

// tag makes the architecture a tag ("-" only appears in markers).
func tag(arch string) string {
	switch {
	case arch == "":
		return "any-arch"
	case tagRe.MatchString(arch):
		return arch
	}
	sum := sha256.Sum256([]byte(arch))
	return "h-" + hex.EncodeToString(sum[:10])
}

func (c *cache) locate(m meta) meta {
	m.Repo = strings.Join([]string{c.cfg.RepositoryPrefix, seg(m.Workspace, "none"), seg(m.Project, "none"), seg(m.Service, "project"), seg(m.Branch, "none")}, "/")
	m.Tag = tag(m.Architecture)
	return m
}

func (c *cache) ref(m meta) string { return c.cfg.Registry + "/" + m.Repo + ":" + m.Tag }

func (c *cache) GetCapabilities(context.Context, *connect.Request[buildcachev1.GetCapabilitiesRequest]) (*connect.Response[buildcachev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&buildcachev1.GetCapabilitiesResponse{Capabilities: &buildcachev1.Capabilities{Shared: true, Remote: true, SizeLimits: true}}), nil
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

func (c *cache) Validate(ctx context.Context, req *connect.Request[buildcachev1.ValidateRequest]) (*connect.Response[buildcachev1.ValidateResponse], error) {
	d := validate(req.Msg.Scope)
	c.mu.Lock()
	reg := c.reg
	c.mu.Unlock()
	if err := reg.ping(ctx); err != nil {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/registry", Code: "unreachable", Message: err.Error()})
	}
	return connect.NewResponse(&buildcachev1.ValidateResponse{Diagnostics: d}), nil
}

// chain is the scope fallback chain: branch, fallback branches, default
// branch, then the project scope.
// shortcut: copied from bc/local; move into a shared buildcache helper when a third remote cache appears.
func chain(s *buildcachev1.Scope) []meta {
	branch := s.Branch
	if branch == "" {
		branch = s.DefaultBranch
	}
	base := meta{Workspace: s.WorkspaceId, Project: s.ProjectId, Service: s.ServiceId, Architecture: s.Architecture}
	var out []meta
	add := func(m meta) {
		for _, x := range out {
			if x == m {
				return
			}
		}
		out = append(out, m)
	}
	for _, b := range append(append([]string{branch}, s.FallbackBranches...), s.DefaultBranch) {
		if b != "" || len(out) == 0 {
			m := base
			m.Branch = b
			add(m)
		}
	}
	add(meta{Workspace: s.WorkspaceId, Project: s.ProjectId, Architecture: s.Architecture})
	return out
}

func (c *cache) Resolve(_ context.Context, req *connect.Request[buildcachev1.ResolveRequest]) (*connect.Response[buildcachev1.ResolveResponse], error) {
	s := req.Msg.Scope
	if err := invalid(validate(s)); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	scopes := chain(s)
	for i := range scopes {
		scopes[i] = c.locate(scopes[i])
	}
	own := scopes[0]
	m := c.scopes[own.key()]
	own.Hits, own.LastHitMs = m.Hits+1, time.Now().UnixMilli()
	c.scopes[own.key()] = own
	if err := c.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	insecure := map[string]string{}
	if c.cfg.Insecure {
		insecure["registry.insecure"] = "true"
	}
	export := map[string]string{"ref": c.ref(own), "mode": c.cfg.Mode, "image-manifest": strconv.FormatBool(c.cfg.ImageManifest),
		"oci-mediatypes": strconv.FormatBool(c.cfg.OCIMediaTypes), "compression": c.cfg.Compression, "ignore-error": strconv.FormatBool(c.cfg.IgnoreError)}
	for k, v := range insecure {
		export[k] = v
	}
	// Env-only: the builder logs BuildKit in through a per-build docker config, never a command line.
	var secret map[string]string
	if c.cfg.Username != "" {
		secret = map[string]string{"username": c.cfg.Username, "password": c.cfg.Password}
	}
	d := &buildcachev1.CacheDescriptors{
		MountNamespace: strings.TrimPrefix(own.Repo, c.cfg.RepositoryPrefix+"/") + "/" + own.Tag,
		Exports:        []*buildcachev1.CacheRef{{Type: "registry", Attrs: export, SecretAttrs: secret}},
	}
	for _, x := range scopes {
		attrs := map[string]string{"ref": c.ref(x)}
		for k, v := range insecure {
			attrs[k] = v
		}
		d.Imports = append(d.Imports, &buildcachev1.CacheRef{Type: "registry", Attrs: attrs, SecretAttrs: secret})
	}
	return connect.NewResponse(&buildcachev1.ResolveResponse{Descriptors: d}), nil
}

// matching lists known scopes inside s (empty fields widen it), oldest hit
// first, with the client to reach them.
func (c *cache) matching(s *buildcachev1.Scope) ([]meta, *client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []meta
	for _, m := range c.scopes {
		if (s.GetWorkspaceId() == "" || m.Workspace == s.WorkspaceId) && (s.GetProjectId() == "" || m.Project == s.ProjectId) &&
			(s.GetServiceId() == "" || m.Service == s.ServiceId) && (s.GetBranch() == "" || m.Branch == s.Branch) &&
			(s.GetArchitecture() == "" || m.Architecture == s.Architecture) {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastHitMs < out[j].LastHitMs || out[i].LastHitMs == out[j].LastHitMs && out[i].key() < out[j].key()
	})
	return out, c.reg
}

func (c *cache) Usage(ctx context.Context, req *connect.Request[buildcachev1.UsageRequest]) (*connect.Response[buildcachev1.UsageResponse], error) {
	scopes, reg := c.matching(req.Msg.Scope)
	res := &buildcachev1.UsageResponse{}
	for _, m := range scopes {
		n, _, err := reg.manifest(ctx, m.Repo, m.Tag)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		res.Bytes += n
		res.Entries++
		res.LastHitMs = max(res.LastHitMs, m.LastHitMs)
	}
	return connect.NewResponse(res), nil
}

// remove deletes a scope's cache manifest and forgets the scope; it returns
// the bytes the manifest referenced (the registry's GC frees the blobs).
func (c *cache) remove(ctx context.Context, reg *client, m meta) (uint64, error) {
	n, dg, err := reg.manifest(ctx, m.Repo, m.Tag)
	if err != nil {
		return 0, connect.NewError(connect.CodeUnavailable, err)
	}
	if dg != "" {
		if err := reg.deleteManifest(ctx, m.Repo, dg); err != nil {
			return 0, connect.NewError(connect.CodeUnavailable, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.scopes, m.key())
	if err := c.save(); err != nil {
		return 0, connect.NewError(connect.CodeInternal, err)
	}
	return n, nil
}

func (c *cache) Prune(ctx context.Context, req *connect.Request[buildcachev1.PruneRequest]) (*connect.Response[buildcachev1.PruneResponse], error) {
	r := req.Msg
	scopes, reg := c.matching(r.Scope)
	res := &buildcachev1.PruneResponse{}
	type sized struct {
		meta
		n uint64
	}
	var kept []sized
	var total uint64
	now := time.Now().UnixMilli()
	for _, m := range scopes {
		if r.MaxAgeMs > 0 && now-m.LastHitMs > r.MaxAgeMs {
			n, err := c.remove(ctx, reg, m)
			if err != nil {
				return nil, err
			}
			res.FreedBytes += n
			res.RemovedEntries++
			continue
		}
		n, _, err := reg.manifest(ctx, m.Repo, m.Tag)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		kept = append(kept, sized{m, n})
		total += n
	}
	for _, s := range kept { // oldest first
		if r.MaxBytes == 0 || total <= r.MaxBytes {
			break
		}
		n, err := c.remove(ctx, reg, s.meta)
		if err != nil {
			return nil, err
		}
		total -= s.n
		res.FreedBytes += n
		res.RemovedEntries++
	}
	return connect.NewResponse(res), nil
}

func (c *cache) Purge(ctx context.Context, req *connect.Request[buildcachev1.PurgeRequest]) (*connect.Response[buildcachev1.PurgeResponse], error) {
	if req.Msg.Scope.GetWorkspaceId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/workspaceId: purge needs a workspace, so one call cannot wipe every cache"))
	}
	scopes, reg := c.matching(req.Msg.Scope)
	res := &buildcachev1.PurgeResponse{}
	for _, m := range scopes {
		n, err := c.remove(ctx, reg, m)
		if err != nil {
			return nil, err
		}
		res.FreedBytes += n
	}
	return connect.NewResponse(res), nil
}

func loadScopes(path string) (map[string]meta, error) {
	scopes := map[string]meta{}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return scopes, nil
	case err != nil:
		return nil, fmt.Errorf("read the cache scope list %s: %w. Check its permissions", path, err)
	}
	var list []meta
	if err := json.Unmarshal(b, &list); err != nil {
		// A damaged file loses hit statistics and the list of scopes to measure;
		// the registry still holds the caches, and builds still use them.
		return scopes, nil
	}
	for _, m := range list {
		scopes[m.key()] = m
	}
	return scopes, nil
}

// save writes the scope list (caller holds mu).
func (c *cache) save() error {
	list := make([]meta, 0, len(c.scopes))
	for _, m := range c.scopes {
		list = append(list, m)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].key() < list[j].key() })
	b, _ := json.Marshal(list)
	path := filepath.Join(c.env.StateDir, stateFile)
	if err := os.WriteFile(path+".tmp", b, 0o640); err != nil {
		return fmt.Errorf("write the cache scope list %s: %w. Check the disk and the state directory's permissions", path, err)
	}
	return os.Rename(path+".tmp", path)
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
