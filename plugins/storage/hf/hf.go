// Package hf is s/hf: Hugging Face models and datasets as Kild buckets. It is
// the s/local bucket store with a mirror on top: every bucket on an instance
// holds the instance's Hugging Face repositories, each under its own prefix
// (<org>/<model>/… and datasets/<org>/<dataset>/…, the Hub's URL paths), kept
// in step with the chosen revision. Services read them through the S3 gateway
// like any bucket (presigned URLs, ranges), so a model is downloaded from the
// Hub once per instance instead of once per container start, and survives the
// Hub being slow or down. Buckets stay writable ("read-mostly"): fine-tuned
// outputs can live next to the mirror; a sync only rewrites files whose
// Hub object id changed.
//
// Research: the Hub's tree and resolve endpoints
// (https://huggingface.co/.well-known/openapi.md: GET /api/{models|datasets}/
// {repo}/tree/{rev}?recursive=true, Link-header pagination; GET /{repo}/resolve/
// {rev}/{path}, which redirects to the CDN), huggingface_hub's snapshot_download
// (allow_patterns/ignore_patterns, revision pinning, HF_ENDPOINT mirrors, file
// identity by blob or LFS sha256 oid, https://huggingface.co/docs/huggingface_hub/
// guides/download) and its cache layout (blobs by etag, so unchanged files are
// never fetched again).
package hf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
	"github.com/lu2000luk/kild/plugins/internal/forge"
	"github.com/lu2000luk/kild/plugins/storage/local"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "s/hf"

func init() { sdk.Register(ID, New) }

// Config is s/hf's own part of the instance config (the rest is s/local's).
type Config struct {
	Endpoint              string   `json:"hfEndpoint"`
	Token                 string   `json:"hfToken"`
	Repos                 []string `json:"hfRepos"`
	Revision              string   `json:"hfRevision"`
	Include               []string `json:"hfInclude"`
	Exclude               []string `json:"hfExclude"`
	SyncIntervalMinutes   int      `json:"hfSyncIntervalMinutes"`
	MaxRepoGiB            float64  `json:"hfMaxRepoGiB"`
	RequestTimeoutSeconds int      `json:"hfRequestTimeoutSeconds"`
	ChunkKiB              int      `json:"hfChunkKiB"`
}

const hfProps = `{
    "hfEndpoint": {"type": "string", "default": "https://huggingface.co", "pattern": "^https?://", "title": "Hub URL",
      "description": "The Hugging Face Hub, or a mirror that speaks its API (what HF_ENDPOINT points at).", "x-ui": {"group": "Hugging Face", "order": 1, "widget": "url"}},
    "hfToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Access token",
      "description": "A read token (huggingface.co/settings/tokens) for private and gated repositories. Gated ones also need their terms accepted on the model page.",
      "x-ui": {"group": "Hugging Face", "order": 2, "widget": "password"}},
    "hfRepos": {"type": "array", "items": {"type": "string", "pattern": "^(datasets/)?[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)?$"}, "default": [], "uniqueItems": true,
      "title": "Repositories", "description": "Models as org/name (meta-llama/Llama-3.2-1B), datasets as datasets/org/name. Each appears in every bucket under that prefix.",
      "x-ui": {"group": "Hugging Face", "order": 3, "widget": "tags"}},
    "hfRevision": {"type": "string", "default": "main", "minLength": 1, "title": "Revision",
      "description": "Branch, tag or commit to mirror. A commit pins the files for reproducible deploys.", "x-ui": {"group": "Hugging Face", "order": 4}},
    "hfInclude": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "title": "Only these files",
      "description": "Glob patterns (*.safetensors, tokenizer*, onnx/*). Empty: every file. Like huggingface-cli's --include.", "x-ui": {"group": "Hugging Face", "order": 5, "widget": "tags"}},
    "hfExclude": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "title": "Skip these files",
      "description": "Glob patterns to leave out (*.bin, *.pt, original/*).", "x-ui": {"group": "Hugging Face", "order": 6, "widget": "tags"}},
    "hfSyncIntervalMinutes": {"type": "integer", "default": 360, "minimum": 0, "maximum": 100000, "title": "Sync interval",
      "description": "How often the mirror checks the Hub for changed files. 0: only when buckets are created, the config changes, or Sync now is pressed.",
      "x-ui": {"group": "Hugging Face", "order": 7, "unit": "min"}},
    "hfMaxRepoGiB": {"type": "number", "default": 200, "minimum": 0, "maximum": 1048576, "title": "Largest repository",
      "description": "A repository whose selected files are larger is skipped with an error, so one big model never fills the disk. 0: no limit.",
      "x-ui": {"group": "Hugging Face", "order": 8, "unit": "GiB"}},
    "hfRequestTimeoutSeconds": {"type": "integer", "default": 60, "minimum": 1, "maximum": 3600, "title": "Hub request timeout",
      "description": "For listing calls; downloads run as long as they keep receiving data.", "x-ui": {"group": "Hugging Face", "order": 9, "unit": "s", "advanced": true}},
    "hfChunkKiB": {"type": "integer", "default": 1024, "minimum": 64, "maximum": 16384, "title": "Upload chunk",
      "x-ui": {"group": "Hugging Face", "order": 10, "unit": "KiB", "advanced": true}}
}`

// mergeSchema adds hfProps to s/local's instance schema.
func mergeSchema(base []byte) ([]byte, error) {
	var s map[string]any
	if err := json.Unmarshal(base, &s); err != nil {
		return nil, err
	}
	var extra map[string]any
	if err := json.Unmarshal([]byte(hfProps), &extra); err != nil {
		return nil, err
	}
	props, _ := s["properties"].(map[string]any)
	for k, v := range extra {
		props[k] = v
	}
	s["title"] = "Hugging Face"
	return json.Marshal(s)
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	p, err := local.NewWith(local.Options{ID: ID, DisplayName: "Hugging Face",
		Description: "Hugging Face models and datasets mirrored into buckets on this node: downloaded once, served to services through the S3 gateway."})(env)
	if err != nil {
		return nil, err
	}
	sch, err := mergeSchema(p.Info.InstanceSchema)
	if err != nil {
		return nil, err
	}
	inner := http.NewServeMux()
	p.Mount(inner)
	m := &mirror{env: env, wake: make(chan struct{}, 1), status: map[string]*RepoStatus{}}
	m.store = storagev1connect.NewStorageServiceClient(&http.Client{Transport: inProc{inner}}, "http://local")
	stop := make(chan struct{})
	go m.loop(stop)
	localConfigure, localHealth := p.Configure, p.Health
	p.Info.InstanceSchema = sch
	p.Info.Icon = "svgl:huggingface"
	p.Info.DocsURL = "docs/29-p3-sources.md#hugging-face"
	p.Configure = func(ctx context.Context, raw json.RawMessage) error {
		c, err := forge.Decode[Config](sch, raw)
		if err != nil {
			return err
		}
		if err := localConfigure(ctx, raw); err != nil {
			return err
		}
		c.Endpoint = strings.TrimRight(c.Endpoint, "/")
		m.mu.Lock()
		m.cfg, m.configured = c, true
		m.mu.Unlock()
		m.kick()
		return nil
	}
	p.Mount = func(mux *http.ServeMux, opts ...connect.HandlerOption) {
		// Creating a bucket fills it at once; everything else is s/local's.
		create := storagev1connect.StorageServiceCreateBucketProcedure
		mux.HandleFunc(create, func(w http.ResponseWriter, r *http.Request) {
			inner.ServeHTTP(w, r)
			m.kick()
		})
		mux.Handle("/"+storagev1connect.StorageServiceName+"/", inner)
		mux.HandleFunc("POST /hf/sync", func(w http.ResponseWriter, r *http.Request) {
			m.kick()
			w.WriteHeader(http.StatusAccepted)
		})
		mux.HandleFunc("GET /hf/status", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(m.snapshot())
		})
	}
	p.Validate = func(_ context.Context, raw json.RawMessage, binding bool) *componentv1.Diagnostics {
		d := &componentv1.Diagnostics{}
		if binding {
			return d
		}
		c, err := forge.Decode[Config](sch, raw)
		if err != nil {
			d.Errors = append(d.Errors, &componentv1.FieldError{Message: err.Error(), Code: "type"})
			return d
		}
		for i, pat := range append(append([]string{}, c.Include...), c.Exclude...) {
			if _, err := path.Match(pat, "x"); err != nil {
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: fmt.Sprintf("/hfInclude/%d", i), Code: "format", Message: fmt.Sprintf("%q is not a glob pattern (%v)", pat, err)})
			}
		}
		return d
	}
	p.Test = func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
		c, err := forge.Decode[Config](sch, raw)
		t := forge.NewTester()
		if !t.Step("Read the settings", func() (string, error) { return fmt.Sprintf("%d repositories at %s.", len(c.Repos), c.Revision), err }) {
			return t.Res
		}
		c.Endpoint = strings.TrimRight(c.Endpoint, "/")
		for _, repo := range c.Repos {
			t.Step("List "+repo, func() (string, error) {
				files, err := listTree(ctx, c, repo)
				if err != nil {
					return "", err
				}
				n, size := selected(c, files)
				return fmt.Sprintf("%d files selected, %s.", n, human(size)), nil
			})
		}
		if t.Res.Ok {
			t.Res.Message = "Every repository is readable."
		}
		return t.Res
	}
	p.Health = func(ctx context.Context) error {
		if localHealth != nil {
			if err := localHealth(ctx); err != nil {
				return err
			}
		}
		return m.healthErr()
	}
	p.Close = func() { close(stop) }
	return p, nil
}

// inProc sends requests straight to a handler, for s/hf to call its own
// s/local store through the storage contract.
type inProc struct{ h http.Handler }

func (t inProc) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

// RepoStatus is what the last sync of one repository did.
type RepoStatus struct {
	Repo       string    `json:"repo"`
	Revision   string    `json:"revision"`
	Files      int       `json:"files"`
	Bytes      int64     `json:"bytes"`
	Downloaded int       `json:"downloaded"`
	Error      string    `json:"error,omitempty"`
	SyncedAt   time.Time `json:"syncedAt"`
}

type mirror struct {
	env   *sdk.Env
	store storagev1connect.StorageServiceClient
	wake  chan struct{}

	mu         sync.Mutex
	cfg        Config
	configured bool
	status     map[string]*RepoStatus
}

func (m *mirror) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *mirror) log() *slog.Logger {
	if m.env.Logger != nil {
		return m.env.Logger
	}
	return slog.Default()
}

func (m *mirror) snapshot() []RepoStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []RepoStatus{}
	for _, r := range m.cfg.Repos {
		if s := m.status[r]; s != nil {
			out = append(out, *s)
		} else {
			out = append(out, RepoStatus{Repo: r, Revision: m.cfg.Revision})
		}
	}
	return out
}

func (m *mirror) healthErr() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.status {
		if s.Error != "" {
			return fmt.Errorf("mirroring %s: %s", s.Repo, s.Error)
		}
	}
	return nil
}

func (m *mirror) loop(stop chan struct{}) {
	for {
		m.mu.Lock()
		every := time.Duration(m.cfg.SyncIntervalMinutes) * time.Minute
		m.mu.Unlock()
		var tick <-chan time.Time
		var t *time.Timer
		if every > 0 {
			t = time.NewTimer(every)
			tick = t.C
		}
		select {
		case <-stop:
			return
		case <-m.wake:
		case <-tick:
		}
		if t != nil {
			t.Stop()
		}
		m.Sync(context.Background())
	}
}

// Sync mirrors every configured repository into every bucket.
func (m *mirror) Sync(ctx context.Context) {
	m.mu.Lock()
	c, ok := m.cfg, m.configured
	m.mu.Unlock()
	if !ok || len(c.Repos) == 0 {
		return
	}
	bl, err := m.store.ListBuckets(ctx, connect.NewRequest(&storagev1.ListBucketsRequest{}))
	if err != nil {
		m.log().Warn("listing buckets to mirror into failed", "err", err)
		return
	}
	for _, repo := range c.Repos {
		st := &RepoStatus{Repo: repo, Revision: c.Revision, SyncedAt: time.Now()}
		files, err := listTree(ctx, c, repo)
		if err == nil {
			var size int64
			st.Files, size = selected(c, files)
			st.Bytes = size
			if lim := int64(c.MaxRepoGiB * (1 << 30)); lim > 0 && size > lim {
				err = fmt.Errorf("the selected files are %s, over the %.0f GiB limit (hfMaxRepoGiB). Narrow them with hfInclude/hfExclude (e.g. *.safetensors) or raise the limit", human(size), c.MaxRepoGiB)
			}
		}
		for _, b := range bl.Msg.Buckets {
			if err != nil {
				break
			}
			var n int
			n, err = m.syncBucket(ctx, c, repo, b.Bucket, files)
			st.Downloaded += n
		}
		if err != nil {
			st.Error = forge.ConnectMessage(err)
			m.log().Warn("mirroring a Hugging Face repository failed", "repo", repo, "err", err)
		}
		m.mu.Lock()
		m.status[repo] = st
		m.mu.Unlock()
	}
}

// hfFile is one entry of the Hub's tree listing.
type hfFile struct {
	Type string `json:"type"`
	OID  string `json:"oid"`
	Size int64  `json:"size"`
	Path string `json:"path"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// id is the file's identity: the LFS sha256 for large files, else the git blob id.
func (f hfFile) id() string {
	if f.LFS != nil && f.LFS.OID != "" {
		return f.LFS.OID
	}
	return f.OID
}

func (f hfFile) size() int64 {
	if f.LFS != nil && f.LFS.Size > 0 {
		return f.LFS.Size
	}
	return f.Size
}

var repoRe = regexp.MustCompile(`^(datasets/)?[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)?$`)

// split turns "datasets/org/name" into ("datasets", "org/name") and "org/name" into ("models", "org/name").
func split(repo string) (kind, id string, err error) {
	if !repoRe.MatchString(repo) {
		return "", "", fmt.Errorf("%q is not a Hugging Face repository: write org/name for a model or datasets/org/name for a dataset", repo)
	}
	if rest, ok := strings.CutPrefix(repo, "datasets/"); ok {
		return "datasets", rest, nil
	}
	return "models", repo, nil
}

func hubClient(c Config) *http.Client {
	return &http.Client{Timeout: time.Duration(c.RequestTimeoutSeconds) * time.Second}
}

func authed(c Config, r *http.Request) {
	r.Header.Set("User-Agent", "kild")
	if c.Token != "" {
		r.Header.Set("Authorization", "Bearer "+c.Token)
	}
}

// hubError explains a Hub answer.
func hubError(what string, status int, body []byte, c Config) error {
	msg := strings.TrimSpace(string(body))
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	msg = forge.Truncate(msg, 300)
	switch {
	case status == http.StatusUnauthorized && c.Token == "":
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("%s: the Hub wants a token (401: %s). Why: the repository is private or gated. Fix: make a read token at https://huggingface.co/settings/tokens and set hfToken", what, msg))
	case status == http.StatusUnauthorized:
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("%s: the Hub refused the token (401: %s). Fix: make a new read token at https://huggingface.co/settings/tokens", what, msg))
	case status == http.StatusForbidden:
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: access denied (403: %s). Why: a gated model whose terms the token's account has not accepted. Fix: open the model page while signed in and accept them", what, msg))
	case status == http.StatusNotFound:
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s: not found (404: %s). Check the name (models: org/name, datasets: datasets/org/name) and the revision %q", what, msg, c.Revision))
	case status == http.StatusTooManyRequests:
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s: the Hub's rate limit is reached (429). Set hfToken (signed-in limits are higher) or sync less often (hfSyncIntervalMinutes)", what))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: the Hub answered %d: %s. Retry later; see https://status.huggingface.co", what, status, msg))
}

// listTree lists a repository's files at the configured revision.
func listTree(ctx context.Context, c Config, repo string) ([]hfFile, error) {
	kind, id, err := split(repo)
	if err != nil {
		return nil, err
	}
	next := fmt.Sprintf("%s/api/%s/%s/tree/%s?recursive=true&expand=false", c.Endpoint, kind, id, url.PathEscape(c.Revision))
	var out []hfFile
	for pages := 0; next != "" && pages < 10000; pages++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, err
		}
		authed(c, req)
		res, err := hubClient(c).Do(req)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("list %s: could not reach %s (%v). Check this machine's internet access, or point hfEndpoint at a reachable mirror", repo, c.Endpoint, err))
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<20))
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, hubError("list "+repo, res.StatusCode, body, c)
		}
		var page []hfFile
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("list %s: the Hub's answer is not a file list (%v). Is hfEndpoint the Hub?", repo, err)
		}
		for _, f := range page {
			if f.Type == "file" {
				out = append(out, f)
			}
		}
		next = forge.NextLink(res.Header.Get("Link"))
		if next != "" && !strings.HasPrefix(next, c.Endpoint+"/") {
			return nil, fmt.Errorf("list %s: the Hub sent a page link outside %s; refusing to follow it", repo, c.Endpoint)
		}
	}
	return out, nil
}

// Wanted reports whether a file is selected by include and exclude globs
// (matched against the whole path and the base name).
func Wanted(p string, include, exclude []string) bool {
	match := func(pats []string) bool {
		for _, pat := range pats {
			if ok, _ := path.Match(pat, p); ok {
				return true
			}
			if ok, _ := path.Match(pat, path.Base(p)); ok && !strings.Contains(pat, "/") {
				return true
			}
			if strings.HasSuffix(pat, "/*") && strings.HasPrefix(p, strings.TrimSuffix(pat, "*")) {
				return true
			}
		}
		return false
	}
	if len(include) > 0 && !match(include) {
		return false
	}
	return !match(exclude)
}

func selected(c Config, files []hfFile) (int, int64) {
	n, size := 0, int64(0)
	for _, f := range files {
		if Wanted(f.Path, c.Include, c.Exclude) {
			n++
			size += f.size()
		}
	}
	return n, size
}

// syncBucket downloads the files of repo whose id changed into one bucket.
func (m *mirror) syncBucket(ctx context.Context, c Config, repo, bucket string, files []hfFile) (int, error) {
	kind, id, _ := split(repo)
	prefix := map[string]string{"models": "", "datasets": "datasets/"}[kind]
	downloaded := 0
	for _, f := range files {
		if !Wanted(f.Path, c.Include, c.Exclude) {
			continue
		}
		key := repo + "/" + f.Path
		head, err := m.store.HeadObject(ctx, connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: bucket, Key: key}))
		if err == nil && head.Msg.GetObject().GetMetadata()["hf-oid"] == f.id() {
			continue
		}
		u := fmt.Sprintf("%s/%s%s/resolve/%s/%s", c.Endpoint, prefix, id, url.PathEscape(c.Revision), forge.EscapePath(f.Path))
		if err := m.download(ctx, c, u, bucket, key, f); err != nil {
			return downloaded, err
		}
		downloaded++
	}
	return downloaded, nil
}

func (m *mirror) download(ctx context.Context, c Config, u, bucket, key string, f hfFile) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	authed(c, req)
	// No overall timeout: large files take as long as they take (Go drops Authorization on the CDN redirect).
	res, err := (&http.Client{}).Do(req)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("download %s: %v. Check this machine's internet access", f.Path, err))
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return hubError("download "+f.Path, res.StatusCode, body, c)
	}
	stream := m.store.PutObject(ctx)
	hdr := &storagev1.PutObjectHeader{Bucket: bucket, Key: key, Size: f.size(),
		Headers: &storagev1.ObjectHeaders{ContentType: "application/octet-stream", Metadata: map[string]string{"hf-oid": f.id(), "hf-revision": c.Revision}}}
	if err := stream.Send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Header{Header: hdr}}); err != nil {
		return err
	}
	buf := make([]byte, c.ChunkKiB<<10)
	var n int64
	for {
		k, rerr := io.ReadFull(res.Body, buf)
		if k > 0 {
			n += int64(k)
			if err := stream.Send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Chunk{Chunk: bytes.Clone(buf[:k])}}); err != nil {
				return err
			}
		}
		if rerr == io.EOF || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("download %s: %w", f.Path, rerr)
		}
	}
	if _, err := stream.CloseAndReceive(); err != nil {
		return fmt.Errorf("store %s in bucket %s: %w", f.Path, bucket, err)
	}
	if n != f.size() {
		return fmt.Errorf("download %s: got %d bytes, the Hub lists %d; the transfer was cut. The next sync retries", f.Path, n, f.size())
	}
	return nil
}

func human(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%d KiB", b>>10)
}
