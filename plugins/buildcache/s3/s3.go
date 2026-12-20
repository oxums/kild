// Package s3 is bc/s3: build caches in an S3-compatible bucket (AWS, R2,
// MinIO, …) in BuildKit's s3 cache format, shared by every build node. Each
// scope has its own key prefix
// (<prefix><workspace>/<project>/<service>/<branch>/<arch>/), handed to
// BuildKit as its `prefix` attribute, so a scope's blobs and manifests live
// under it: usage is the sum of object sizes there, and pruning deletes the
// prefix. The workspace is the first level, so workspaces never share a
// cache (docs/07, "Scoping"). Per-scope hit statistics live in the bucket
// too (kild-scope.json), so every build node and Kild server see the same.
//
// BuildKit attributes follow its s3 cache backend:
// https://docs.docker.com/build/cache/backends/s3/ and
// https://github.com/moby/buildkit#s3-cache-experimental.
package s3

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

const ID = "bc/s3"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Endpoint              string `json:"endpoint"`
	Region                string `json:"region"`
	Bucket                string `json:"bucket"`
	Prefix                string `json:"prefix"`
	AccessKeyID           string `json:"accessKeyId"`
	SecretAccessKey       string `json:"secretAccessKey"`
	SessionToken          string `json:"sessionToken"`
	UsePathStyle          bool   `json:"usePathStyle"`
	Mode                  string `json:"mode"`
	Compression           string `json:"compression"`
	IgnoreError           bool   `json:"ignoreError"`
	UploadParallelism     int    `json:"uploadParallelism"`
	RequestTimeoutSeconds int    `json:"requestTimeoutSeconds"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "S3 build cache",
  "properties": {
    "endpoint": {"type": "string", "default": "", "title": "Endpoint",
      "description": "scheme://host[:port] of the S3 API, as the build nodes see it: http://127.0.0.1:9000 for MinIO, https://<account>.r2.cloudflarestorage.com for R2. Empty: AWS S3 in the region below.",
      "x-ui": {"group": "Bucket", "order": 1}},
    "region": {"type": "string", "default": "us-east-1", "title": "Region",
      "description": "The bucket's region; auto for Cloudflare R2.",
      "x-ui": {"group": "Bucket", "order": 2}},
    "bucket": {"type": "string", "default": "", "title": "Bucket",
      "description": "An existing bucket. Kild and the builders need list, read, write and delete on it.",
      "x-ui": {"group": "Bucket", "order": 3}},
    "prefix": {"type": "string", "default": "kild-cache/", "title": "Key prefix",
      "description": "Every cache object's key starts with this, so the bucket can hold other data too.",
      "x-ui": {"group": "Bucket", "order": 4}},
    "usePathStyle": {"type": "boolean", "default": true, "title": "Path-style URLs",
      "description": "endpoint/bucket/key instead of bucket.endpoint/key. MinIO and most self-hosted stores need it; turn it off for AWS buckets that refuse path-style requests.",
      "x-ui": {"group": "Bucket", "order": 5, "advanced": true}},
    "accessKeyId": {"type": "string", "default": "", "title": "Access key id",
      "x-ui": {"group": "Credentials", "order": 1}},
    "secretAccessKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Secret access key",
      "x-ui": {"group": "Credentials", "order": 2}},
    "sessionToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Session token",
      "description": "Only for temporary credentials (AWS STS).",
      "x-ui": {"group": "Credentials", "order": 3, "advanced": true}},
    "mode": {"type": "string", "default": "max", "enum": ["min", "max"], "title": "Export mode",
      "description": "max caches every build step (warmer builds, larger caches); min only the final image's layers.",
      "x-ui": {"group": "Export", "order": 1}},
    "compression": {"type": "string", "default": "gzip", "enum": ["gzip", "zstd", "estargz", "uncompressed"], "title": "Layer compression",
      "x-ui": {"group": "Export", "order": 2, "advanced": true}},
    "ignoreError": {"type": "boolean", "default": true, "title": "Ignore export errors",
      "description": "A build whose cache cannot be written still succeeds (it only stays cold next time).",
      "x-ui": {"group": "Export", "order": 3, "advanced": true}},
    "uploadParallelism": {"type": "integer", "default": 4, "minimum": 1, "maximum": 64, "title": "Parallel uploads",
      "description": "Cache layers a builder uploads at once.",
      "x-ui": {"group": "Export", "order": 4, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 3600, "title": "Request timeout",
      "description": "Longest a request to S3 may take when Kild measures or cleans caches.",
      "x-ui": {"group": "Advanced", "order": 1, "unit": "s"}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	c := &cache{env: env}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "buildcache", Version: "0.1.0", DisplayName: "S3 build cache", Icon: "cloud",
			Description:    "Keeps BuildKit caches in an S3-compatible bucket (AWS, R2, MinIO…), per workspace, project, service and branch. Shared by every build node.",
			DocsURL:        "docs/07-build-and-source.md#build-cache-bc",
			Contracts:      map[string][]string{"buildcache": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			cfg, cl, err := load(raw)
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.cfg, c.s3 = cfg, cl
			c.mu.Unlock()
			return nil
		},
		Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
			start := time.Now()
			_, cl, err := load(raw)
			if err == nil {
				err = cl.check(ctx)
			}
			step := &componentv1.TestStep{Name: "Reach the bucket", Ok: err == nil, Message: "Listed the bucket", DurationMs: time.Since(start).Milliseconds()}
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

var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// load applies defaults, checks the config without touching the network and
// builds the client.
func load(raw json.RawMessage) (Config, *client, error) {
	raw, err := withDefaults(instanceSchema, raw)
	if err != nil {
		return Config{}, nil, err
	}
	cfg, err := sdk.Decode[Config](raw)
	if err != nil {
		return Config{}, nil, err
	}
	switch {
	case cfg.Bucket == "":
		return cfg, nil, errors.New("bucket is empty: set it to an existing bucket's name (create one with `aws s3 mb s3://<name>` or `mc mb <alias>/<name>`)")
	case !bucketRe.MatchString(cfg.Bucket):
		return cfg, nil, fmt.Errorf("bucket %q is not a valid bucket name: 3 to 63 lowercase letters, digits, dots and hyphens, starting and ending with a letter or digit", cfg.Bucket)
	case cfg.Region == "":
		return cfg, nil, errors.New("region is empty: set the bucket's region (us-east-1 for MinIO's default, auto for R2)")
	case (cfg.AccessKeyID == "") != (cfg.SecretAccessKey == ""):
		return cfg, nil, errors.New("accessKeyId and secretAccessKey go together: set both (Kild needs them to measure and clean caches)")
	case cfg.AccessKeyID == "":
		return cfg, nil, errors.New("accessKeyId and secretAccessKey are empty: set a key that may list, read, write and delete in the bucket")
	case strings.Contains(cfg.Prefix, ","):
		return cfg, nil, fmt.Errorf("prefix %q contains a comma, which BuildKit's cache options cannot carry: remove it", cfg.Prefix)
	}
	if cfg.Prefix != "" && !strings.HasSuffix(cfg.Prefix, "/") {
		cfg.Prefix += "/"
	}
	cfg.Prefix = strings.TrimPrefix(cfg.Prefix, "/")
	u, err := endpointURL(cfg.Endpoint, cfg.Region)
	if err != nil {
		return cfg, nil, err
	}
	return cfg, &client{endpoint: u, region: cfg.Region, bucket: cfg.Bucket, accessKey: cfg.AccessKeyID, secret: cfg.SecretAccessKey,
		session: cfg.SessionToken, pathStyle: cfg.UsePathStyle, hc: &http.Client{Timeout: time.Duration(cfg.RequestTimeoutSeconds) * time.Second},
		stream: &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: time.Duration(cfg.RequestTimeoutSeconds) * time.Second}},
		now:    time.Now}, nil
}

// check lists one key to prove endpoint, bucket and credentials work.
func (c *client) check(ctx context.Context) error {
	res, err := c.do(ctx, http.MethodGet, "", map[string][]string{"list-type": {"2"}, "max-keys": {"1"}}, nil, nil)
	if err != nil {
		return c.explain("list the bucket "+c.bucket, err)
	}
	drain(res)
	return nil
}

type cache struct {
	buildcachev1connect.UnimplementedBuildCacheServiceHandler
	env *sdk.Env
	mu  sync.Mutex // guards cfg and s3
	cfg Config
	s3  *client
}

func (c *cache) get() (Config, *client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg, c.s3
}

const metaFile = "kild-scope.json"

// meta is kept under each scope prefix.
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

// seg makes a scope value one key segment; odd values are hashed (as bc/local).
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

// segs are a scope's five key segments, in order.
func segs(m meta) [5]string {
	return [5]string{seg(m.Workspace, "_"), seg(m.Project, "_"), seg(m.Service, "_project"), seg(m.Branch, "_"), seg(m.Architecture, "_any")}
}

func scopePrefix(cfg Config, m meta) string {
	s := segs(m)
	return cfg.Prefix + strings.Join(s[:], "/") + "/"
}

func (c *cache) GetCapabilities(context.Context, *connect.Request[buildcachev1.GetCapabilitiesRequest]) (*connect.Response[buildcachev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&buildcachev1.GetCapabilitiesResponse{Capabilities: &buildcachev1.Capabilities{Shared: true, Remote: true, SizeLimits: true, ToolCaches: true}}), nil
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
	if _, cl := c.get(); cl != nil {
		if err := cl.check(ctx); err != nil {
			d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/bucket", Code: "unreachable", Message: err.Error()})
		}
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

// manifestName is BuildKit's `name`: each scope has its own prefix, so one name is enough.
const manifestName = "cache"

func (c *cache) Resolve(ctx context.Context, req *connect.Request[buildcachev1.ResolveRequest]) (*connect.Response[buildcachev1.ResolveResponse], error) {
	s := req.Msg.Scope
	if err := invalid(validate(s)); err != nil {
		return nil, err
	}
	cfg, cl := c.get()
	scopes := chain(s)
	own := scopes[0]
	if err := c.hit(ctx, cfg, cl, own); err != nil {
		// The build still runs; only the hit statistics miss this build.
		c.env.Logger.Warn("could not record a cache hit", "scope", scopePrefix(cfg, own), "err", err)
	}
	base := map[string]string{"region": cfg.Region, "bucket": cfg.Bucket, "name": manifestName}
	// Env-only: the builder hands these to the build daemon without a command line. Empty keys:
	// the daemon's own AWS credential chain (an instance role, its environment).
	var secret map[string]string
	if cfg.AccessKeyID != "" || cfg.SecretAccessKey != "" {
		secret = map[string]string{"access_key_id": cfg.AccessKeyID, "secret_access_key": cfg.SecretAccessKey}
		if cfg.SessionToken != "" {
			secret["session_token"] = cfg.SessionToken
		}
	}
	if cfg.Endpoint != "" {
		base["endpoint_url"] = strings.TrimSuffix(cfg.Endpoint, "/")
	}
	if cfg.UsePathStyle {
		base["use_path_style"] = "true"
	}
	attrs := func(m meta, export bool) map[string]string {
		a := map[string]string{"prefix": scopePrefix(cfg, m)}
		for k, v := range base {
			a[k] = v
		}
		if export {
			a["mode"], a["compression"] = cfg.Mode, cfg.Compression
			a["ignore-error"], a["upload_parallelism"] = strconv.FormatBool(cfg.IgnoreError), strconv.Itoa(cfg.UploadParallelism)
		}
		return a
	}
	d := &buildcachev1.CacheDescriptors{
		MountNamespace: strings.TrimSuffix(strings.TrimPrefix(scopePrefix(cfg, own), cfg.Prefix), "/"),
		Exports:        []*buildcachev1.CacheRef{{Type: "s3", Attrs: attrs(own, true), SecretAttrs: secret}},
	}
	for _, m := range scopes {
		d.Imports = append(d.Imports, &buildcachev1.CacheRef{Type: "s3", Attrs: attrs(m, false), SecretAttrs: secret})
	}
	return connect.NewResponse(&buildcachev1.ResolveResponse{Descriptors: d}), nil
}

// hit bumps the scope's statistics object. Concurrent builds may lose a
// count, which only affects statistics.
func (c *cache) hit(ctx context.Context, cfg Config, cl *client, m meta) error {
	key := scopePrefix(cfg, m) + metaFile
	b, err := cl.get(ctx, key)
	if err != nil {
		return err
	}
	var old meta
	_ = json.Unmarshal(b, &old) // missing or damaged: start over
	m.Hits, m.LastHitMs = old.Hits+1, time.Now().UnixMilli()
	b, _ = json.Marshal(m)
	return cl.put(ctx, key, b)
}

// group is one scope found in the bucket.
type group struct {
	prefix         string
	keys           []string
	bytes          uint64
	metaMs, newest int64
	lastHit        int64 // the statistics object's time, else the newest object's
}

// matching lists the scopes inside s (empty fields widen it), oldest hit
// first, with one paginated listing: scope fields are read from the key
// segments, which seg makes deterministic.
func (c *cache) matching(ctx context.Context, s *buildcachev1.Scope) ([]*group, *client, error) {
	cfg, cl := c.get()
	want := segs(meta{Workspace: s.GetWorkspaceId(), Project: s.GetProjectId(), Service: s.GetServiceId(), Branch: s.GetBranch(), Architecture: s.GetArchitecture()})
	set := [5]bool{s.GetWorkspaceId() != "", s.GetProjectId() != "", s.GetServiceId() != "", s.GetBranch() != "", s.GetArchitecture() != ""}
	prefix := cfg.Prefix
	for i := range want { // narrow the listing while the leading fields are set
		if !set[i] {
			break
		}
		prefix += want[i] + "/"
	}
	objs, err := cl.list(ctx, prefix)
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeUnavailable, err)
	}
	byPrefix := map[string]*group{}
	var out []*group
	for _, o := range objs {
		parts := strings.SplitN(strings.TrimPrefix(o.Key, cfg.Prefix), "/", 6)
		if len(parts) < 6 {
			continue // not a cache object
		}
		ok := true
		for i := range want {
			ok = ok && (!set[i] || parts[i] == want[i])
		}
		if !ok {
			continue
		}
		p := cfg.Prefix + strings.Join(parts[:5], "/") + "/"
		g := byPrefix[p]
		if g == nil {
			g = &group{prefix: p}
			byPrefix[p] = g
			out = append(out, g)
		}
		g.keys = append(g.keys, o.Key)
		g.bytes += uint64(max(o.Size, 0)) //nolint:gosec // clamped
		if parts[5] == metaFile {
			g.metaMs = o.LastModified.UnixMilli()
		}
		g.newest = max(g.newest, o.LastModified.UnixMilli())
	}
	for _, g := range out {
		g.lastHit = g.newest
		if g.metaMs > 0 {
			g.lastHit = g.metaMs
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].lastHit < out[j].lastHit || out[i].lastHit == out[j].lastHit && out[i].prefix < out[j].prefix
	})
	return out, cl, nil
}

func (c *cache) Usage(ctx context.Context, req *connect.Request[buildcachev1.UsageRequest]) (*connect.Response[buildcachev1.UsageResponse], error) {
	groups, _, err := c.matching(ctx, req.Msg.Scope)
	if err != nil {
		return nil, err
	}
	res := &buildcachev1.UsageResponse{}
	for _, g := range groups {
		res.Bytes += g.bytes
		res.Entries++
		res.LastHitMs = max(res.LastHitMs, g.lastHit)
	}
	return connect.NewResponse(res), nil
}

func (c *cache) Prune(ctx context.Context, req *connect.Request[buildcachev1.PruneRequest]) (*connect.Response[buildcachev1.PruneResponse], error) {
	r := req.Msg
	groups, cl, err := c.matching(ctx, r.Scope)
	if err != nil {
		return nil, err
	}
	res := &buildcachev1.PruneResponse{}
	var kept []*group
	var total uint64
	now := time.Now().UnixMilli()
	for _, g := range groups {
		if r.MaxAgeMs > 0 && now-g.lastHit > r.MaxAgeMs {
			if err := cl.deleteKeys(ctx, g.keys); err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, err)
			}
			res.FreedBytes += g.bytes
			res.RemovedEntries++
			continue
		}
		kept = append(kept, g)
		total += g.bytes
	}
	for _, g := range kept { // oldest first
		if r.MaxBytes == 0 || total <= r.MaxBytes {
			break
		}
		if err := cl.deleteKeys(ctx, g.keys); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		total -= g.bytes
		res.FreedBytes += g.bytes
		res.RemovedEntries++
	}
	return connect.NewResponse(res), nil
}

func (c *cache) Purge(ctx context.Context, req *connect.Request[buildcachev1.PurgeRequest]) (*connect.Response[buildcachev1.PurgeResponse], error) {
	if req.Msg.Scope.GetWorkspaceId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/workspaceId: purge needs a workspace, so one call cannot wipe every cache"))
	}
	groups, cl, err := c.matching(ctx, req.Msg.Scope)
	if err != nil {
		return nil, err
	}
	res := &buildcachev1.PurgeResponse{}
	var keys []string
	for _, g := range groups {
		keys = append(keys, g.keys...)
		res.FreedBytes += g.bytes
	}
	if err := cl.deleteKeys(ctx, keys); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(res), nil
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
