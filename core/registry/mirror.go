package registry

// Pull-through cache ("mirror") for public registries, so pulls by the
// container runtime and by BuildKit stop hitting upstream rate limits
// (Docker Hub: 100 anonymous pulls per 6 h per IP).
//
// Proven designs it follows:
//   - CNCF distribution's proxy mode (https://distribution.github.io/distribution/recipes/mirror/):
//     content is fetched on first pull and kept; unused content expires after a TTL (its proxy.ttl, 168 h).
//   - Harbor's proxy cache (https://goharbor.io/docs/main/administration/configure-proxy-cache/):
//     a tag is revalidated with a HEAD request to the upstream (Docker Hub does not count HEAD
//     against the pull limit, https://docs.docker.com/docker-hub/usage/pulls/), the cached copy
//     is served when the digest is unchanged, and also when the upstream is unreachable.
//   - Zot's on-demand sync (https://zotregistry.dev/latest/articles/mirroring/): one path prefix per
//     upstream, so one registry mirrors several upstreams.
//   - containerd hosts.toml (https://github.com/containerd/containerd/blob/main/docs/hosts.md) with
//     override_path, and BuildKit's [registry."docker.io"] mirrors with a path, are how clients use it.
//
// Layout: the upstream "docker.io" is served under the repository prefix
// <registry.mirror.prefix>/docker.io/, so docker.io/library/nginx:1.27 is
// <host>/mirror/docker.io/library/nginx:1.27. Mirror repositories are
// read-only for clients, skipped by per-repository retention, and evicted by
// last use (registry.mirror.ttl) and total size (registry.mirror.max_size).
// The time a tag was last checked upstream is the mtime of
// repos/<name>/_mirror/<tag>; the last use of a manifest is its link's mtime.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"

	"github.com/oxums/kild/core/config"
)

// defaultUpstreams are the public registries mirrored out of the box.
const defaultUpstreams = `[
  {"name": "docker.io", "url": "https://registry-1.docker.io", "enabled": true},
  {"name": "ghcr.io", "url": "https://ghcr.io", "enabled": true},
  {"name": "quay.io", "url": "https://quay.io", "enabled": true},
  {"name": "gcr.io", "url": "https://gcr.io", "enabled": true},
  {"name": "registry.k8s.io", "url": "https://registry.k8s.io", "enabled": true},
  {"name": "mcr.microsoft.com", "url": "https://mcr.microsoft.com", "enabled": true},
  {"name": "public.ecr.aws", "url": "https://public.ecr.aws", "enabled": true},
  {"name": "cr.hf.co", "url": "https://cr.hf.co", "enabled": true}
]`

var (
	setMirrorEnabled = config.NewBool("registry.mirror.enabled", true,
		config.Desc("Pull-through cache", "Serve images of public registries (registry.mirror.upstreams) from the embedded registry, fetching each on first pull, so deploys and builds stop hitting upstream rate limits."))
	setMirrorPrefix = config.NewString("registry.mirror.prefix", "mirror",
		config.Desc("Pull-through path prefix", "Repository prefix the cache answers under: <registry>/<prefix>/docker.io/library/nginx. Pushing to it is refused."),
		config.IsAdvanced())
	setMirrorUpstreams = config.Register(config.Def{Key: "registry.mirror.upstreams", Kind: config.JSON, Default: json.RawMessage(defaultUpstreams),
		Title: "Pull-through upstreams", Group: "registry.mirror",
		Description: `Registries the cache mirrors: [{"name":"docker.io","url":"https://registry-1.docker.io","enabled":true,"tagTtlMs":600000}]. ` +
			"name is the registry host clients use in image references and the path segment after the prefix; tagTtlMs overrides registry.mirror.tag_ttl."})
	setMirrorLogins = config.NewString("registry.mirror.logins", "",
		config.Desc("Pull-through logins", `Credentials for upstreams, as Docker config JSON ({"auths":{"docker.io":{"username":"me","password":"<token>"}}}). `+
			"The old place for them: Settings, Registries is easier, checks each login and wins over this setting. "+
			"A Docker Hub login raises the pull limit; private upstream images are then cached for everyone who can pull from this registry."),
		config.IsSecret())
	setMirrorTagTTL = config.NewDuration("registry.mirror.tag_ttl", 10*time.Minute,
		config.Desc("Tag freshness", "A tag checked upstream less than this ago is served without asking the upstream. After it, one HEAD request revalidates it (free on Docker Hub)."),
		config.UnitOf("ms"), config.Range(0, 30*24*3_600_000))
	setMirrorTTL = config.NewDuration("registry.mirror.ttl", 7*24*time.Hour,
		config.Desc("Evict unused after", "Cached images not pulled for this long are removed (distribution's proxy.ttl). 0 keeps them until the size cap needs the space."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000))
	setMirrorMaxSize = config.NewInt("registry.mirror.max_size", 20<<30,
		config.Desc("Pull-through size cap", "When the cache is larger, the least recently pulled images are removed first. 0: no cap."),
		config.UnitOf("bytes"), config.Range(0, 1<<50))
	setMirrorSweep = config.NewDuration("registry.mirror.sweep_interval", time.Hour,
		config.Desc("Pull-through cleanup interval", "How often expired and over-cap images are evicted."),
		config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), config.IsAdvanced())
	setMirrorTimeout = config.NewDuration("registry.mirror.upstream_timeout", 30*time.Second,
		config.Desc("Upstream timeout", "How long the upstream may take to start answering. Layer downloads themselves are not cut short."),
		config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced())
	setMirrorServeStale = config.NewBool("registry.mirror.serve_stale", true,
		config.Desc("Serve stale when offline", "When the upstream cannot be reached, answer a tag with the copy cached last time instead of failing the pull."))
	setMirrorHostsDir = config.NewString("registry.mirror.containerd_hosts_dir", "",
		config.Desc("containerd hosts directory", "When set (for example /etc/containerd/certs.d, the c/container instance's certsDir), Kild writes a hosts.toml per enabled upstream there at start, "+
			"so containerd pulls through the cache. Empty: write nothing; GET /v1/cache/mirrors/hosts shows the files to install by hand."),
		config.NeedsRestart(), config.IsAdvanced())
)

// Upstream is one mirrored registry.
type Upstream struct {
	Name     string `json:"name" doc:"Registry host clients use (docker.io); also the path segment after the prefix."`
	URL      string `json:"url" doc:"Base URL of its API (https://registry-1.docker.io)."`
	Enabled  bool   `json:"enabled"`
	TagTTLMs int64  `json:"tagTtlMs,omitempty" doc:"Overrides registry.mirror.tag_ttl for this upstream; 0: the setting."`

	client *http.Client // what requests to it go through; nil: the mirror's own (PullWasm sets a guarded one)
}

// Upstreams is registry.mirror.upstreams, parsed. Invalid entries are skipped
// with the reason in errs.
func Upstreams(cfg *config.Resolver) (ups []Upstream, errs []string) {
	raw, _ := json.Marshal(cfg.Resolve(setMirrorUpstreams.Key, config.Instance).Value)
	if err := json.Unmarshal(raw, &ups); err != nil {
		return nil, []string{"registry.mirror.upstreams is not a list of {name, url, enabled}: " + err.Error()}
	}
	out := ups[:0]
	for _, u := range ups {
		pu, err := url.Parse(u.URL)
		switch {
		case !validName(u.Name) || strings.Contains(u.Name, "/"):
			errs = append(errs, fmt.Sprintf("upstream %q: name must be a lowercase registry host such as docker.io", u.Name))
		case err != nil || (pu.Scheme != "https" && pu.Scheme != "http") || pu.Host == "":
			errs = append(errs, fmt.Sprintf("upstream %s: url %q must be http(s)://host", u.Name, u.URL))
		default:
			u.URL = strings.TrimSuffix(u.URL, "/")
			out = append(out, u)
		}
	}
	return out, errs
}

// MirrorPrefix is registry.mirror.prefix (no slashes around it).
func MirrorPrefix(cfg *config.Resolver) string {
	return strings.Trim(setMirrorPrefix.Get(cfg, config.Instance), "/")
}

// MirrorEnabled reports registry.mirror.enabled.
func MirrorEnabled(cfg *config.Resolver) bool { return setMirrorEnabled.Get(cfg, config.Instance) }

// MirrorStats counts what the cache did for one upstream since the registry's data was created.
type MirrorStats struct {
	Hits          uint64    `json:"hits" doc:"Requests answered from the cache without fetching content upstream."`
	Misses        uint64    `json:"misses" doc:"Manifests and layers fetched from the upstream."`
	Revalidations uint64    `json:"revalidations" doc:"Tags checked upstream with a HEAD request and found unchanged."`
	Stale         uint64    `json:"stale" doc:"Tags served from the cache because the upstream could not be reached."`
	Errors        uint64    `json:"errors"`
	BytesServed   int64     `json:"bytesServed" doc:"Layer bytes served from the cache."`
	BytesFetched  int64     `json:"bytesFetched" doc:"Layer bytes downloaded from the upstream."`
	LastError     string    `json:"lastError,omitempty"`
	LastErrorAt   time.Time `json:"lastErrorAt,omitzero"`
	LastUsed      time.Time `json:"lastUsed,omitzero"`
}

type token struct {
	value string
	until time.Time
}

type mirror struct {
	client *http.Client
	tokMu  sync.Mutex
	tokens map[string]token // upstream name + "|" + repository
	statMu sync.Mutex
	stats  map[string]*MirrorStats
}

func (r *Registry) mirror() *mirror {
	r.mirOnce.Do(func() {
		m := &mirror{tokens: map[string]token{}, stats: map[string]*MirrorStats{}}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = setMirrorTimeout.Get(r.cfg, config.Instance)
		m.client = &http.Client{Transport: tr, CheckRedirect: redirectWithoutLogin}
		r.mir = m
		if r.dir == "" { // Asker: it keeps nothing
			return
		}
		if b, err := os.ReadFile(filepath.Join(r.dir, "mirror-stats.json")); err == nil {
			_ = json.Unmarshal(b, &m.stats) // lost statistics are not worth failing over
		}
		_ = os.RemoveAll(filepath.Join(r.dir, "mirror-tmp")) // downloads a crash cut short
	})
	return r.mir
}

func (m *mirror) stat(up string, f func(s *MirrorStats)) {
	m.statMu.Lock()
	defer m.statMu.Unlock()
	s := m.stats[up]
	if s == nil {
		s = &MirrorStats{}
		m.stats[up] = s
	}
	f(s)
}

func (r *Registry) saveMirrorStats() {
	m := r.mirror()
	m.statMu.Lock()
	b, _ := json.Marshal(m.stats)
	m.statMu.Unlock()
	if err := writeAtomic(filepath.Join(r.dir, "mirror-stats.json"), b); err != nil {
		r.log.Warn("could not save pull-through statistics", "err", err)
	}
}

// mirrorFor reports whether repository name is in the pull-through cache, and
// for which upstream and upstream repository.
func (r *Registry) mirrorFor(name string) (up Upstream, upstreamRepo string, ok bool) {
	prefix := MirrorPrefix(r.cfg)
	rest, found := strings.CutPrefix(name, prefix+"/")
	if prefix == "" || !found {
		return Upstream{}, "", false
	}
	host, repo, _ := strings.Cut(rest, "/")
	ups, _ := Upstreams(r.cfg)
	for _, u := range ups {
		if u.Name == host {
			if u.Name == "docker.io" && repo != "" && !strings.Contains(repo, "/") {
				repo = "library/" + repo // docker.io/nginx is docker.io/library/nginx
			}
			return u, repo, true
		}
	}
	return Upstream{Name: host}, repo, true // under the prefix but not configured: answered with an explanation
}

func (r *Registry) isMirrorRepo(name string) bool {
	p := MirrorPrefix(r.cfg)
	return p != "" && strings.HasPrefix(name, p+"/")
}

// mirrorRoute serves a request for a repository under the mirror prefix.
func (r *Registry) mirrorRoute(w http.ResponseWriter, req *http.Request, kind, name, arg string) error {
	up, urepo, _ := r.mirrorFor(name)
	switch {
	case !setMirrorEnabled.Get(r.cfg, config.Instance):
		return errf(404, "NAME_UNKNOWN", "the pull-through cache is off (registry.mirror.enabled=false); pull %s from its registry directly, or turn the cache on", urepo)
	case up.URL == "":
		return errf(404, "NAME_UNKNOWN", "%s is not a configured pull-through upstream; add {\"name\":%q,\"url\":\"https://%s\",\"enabled\":true} to registry.mirror.upstreams", up.Name, up.Name, up.Name)
	case !up.Enabled:
		return errf(404, "NAME_UNKNOWN", "the pull-through upstream %s is disabled; enable it in registry.mirror.upstreams", up.Name)
	case urepo == "":
		return errf(400, "NAME_INVALID", "name an image after the upstream: <prefix>/%s/<repository>", up.Name)
	case req.Method != http.MethodGet && req.Method != http.MethodHead:
		return errf(405, "DENIED", "%s is a read-only pull-through cache of %s; push to a repository outside %s/", name, up.Name, MirrorPrefix(r.cfg))
	}
	switch kind {
	case "manifest":
		return r.mirrorManifest(w, req, up, name, urepo, arg)
	case "blob":
		return r.mirrorBlob(w, req, up, name, urepo, arg)
	case "tags":
		return r.mirrorPassthrough(w, req, up, urepo, "/tags/list")
	}
	return errf(405, "DENIED", "%s is a read-only pull-through cache of %s", name, up.Name)
}

const manifestAccept = mtOCIIndex + ", " + mtDockerList + ", " + mtOCIManifest + ", " + mtDockerManifest

func (r *Registry) mirrorManifest(w http.ResponseWriter, req *http.Request, up Upstream, name, urepo, ref string) error {
	m := r.mirror()
	ctx := req.Context()
	byDigest := strings.Contains(ref, ":")
	if !byDigest && !tagRe.MatchString(ref) {
		return errf(400, "TAG_INVALID", "%q is not a valid tag", ref)
	}
	local, lerr := r.resolve(name, ref)
	checked := filepath.Join(r.repoDir(name), "_mirror", ref)
	ttl := setMirrorTagTTL.Get(r.cfg, config.Instance)
	if up.TagTTLMs > 0 {
		ttl = time.Duration(up.TagTTLMs) * time.Millisecond
	}
	fresh := false
	if lerr == nil {
		if byDigest {
			fresh = true // content-addressed: never changes
		} else if st, err := os.Stat(checked); err == nil && time.Since(st.ModTime()) < ttl {
			fresh = true
		}
	}
	if !fresh {
		dg, body, ct, err := r.fetchManifest(ctx, up, urepo, ref, local.Digest)
		switch {
		case err != nil && lerr == nil && !isUpstreamNotFound(err) && setMirrorServeStale.Get(r.cfg, config.Instance):
			m.stat(up.Name, func(s *MirrorStats) { s.Stale++; s.Errors++; s.LastError, s.LastErrorAt = err.Error(), time.Now() })
			r.log.Warn("pull-through upstream unreachable: serving the cached copy", "upstream", up.Name, "repo", urepo, "ref", ref, "err", err)
		case err != nil:
			m.stat(up.Name, func(s *MirrorStats) { s.Errors++; s.LastError, s.LastErrorAt = err.Error(), time.Now() })
			return err
		case body == nil: // unchanged upstream
			m.stat(up.Name, func(s *MirrorStats) { s.Revalidations++ })
			_ = writeAtomic(checked, nil)
		default:
			if err := r.storeMirrorManifest(name, dg, ct, body, byDigest, ref); err != nil {
				return err
			}
			if !byDigest {
				_ = writeAtomic(checked, nil)
			}
			m.stat(up.Name, func(s *MirrorStats) { s.Misses++ })
			if local, lerr = r.resolve(name, ref); lerr != nil {
				return lerr
			}
		}
	} else {
		m.stat(up.Name, func(s *MirrorStats) { s.Hits++ })
	}
	m.stat(up.Name, func(s *MirrorStats) { s.LastUsed = time.Now() })
	hx, _ := parseDigest(local.Digest)
	touch(r.linkPath(name, kManifests, hx)) // last use, for eviction
	if !accepts(req.Header.Values("Accept"), local.MediaType) {
		return errf(404, "MANIFEST_UNKNOWN", "manifest %s is %s, which the request's Accept header does not list; add it to Accept", ref, local.MediaType)
	}
	var body []byte
	if req.Method == http.MethodGet {
		var err error
		if body, err = os.ReadFile(r.blobPath(hx)); err != nil {
			return r.diskErr("read manifest", err)
		}
	}
	w.Header().Set("Content-Type", local.MediaType)
	w.Header().Set("Docker-Content-Digest", local.Digest)
	w.Header().Set("ETag", `"`+local.Digest+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(local.Size, 10))
	_, _ = w.Write(body) // client gone: nothing to do
	return nil
}

// fetchManifest asks the upstream for ref. With have set (the cached digest of
// a tag) it first sends HEAD and returns a nil body when the digest is unchanged.
func (r *Registry) fetchManifest(ctx context.Context, up Upstream, urepo, ref, have string) (dg string, body []byte, ct string, err error) {
	hdr := http.Header{"Accept": {manifestAccept}}
	if have != "" {
		res, err := r.upstream(ctx, up, http.MethodHead, urepo, "/manifests/"+ref, hdr)
		if err != nil {
			return "", nil, "", err
		}
		_ = res.Body.Close() // HEAD has no body
		if res.StatusCode == http.StatusOK && res.Header.Get("Docker-Content-Digest") == have {
			return have, nil, "", nil
		}
		if res.StatusCode == http.StatusNotFound {
			return "", nil, "", upstreamErr(up, urepo, ref, res)
		}
	}
	res, err := r.upstream(ctx, up, http.MethodGet, urepo, "/manifests/"+ref, hdr)
	if err != nil {
		return "", nil, "", err
	}
	defer func() { _ = res.Body.Close() }() // read fully below
	if res.StatusCode != http.StatusOK {
		return "", nil, "", upstreamErr(up, urepo, ref, res)
	}
	max := int64(setManifestMax.Get(r.cfg, config.Instance))
	body, err = io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return "", nil, "", errf(502, "UNKNOWN", "reading the manifest of %s/%s:%s from the upstream failed: %v; pull again", up.Name, urepo, ref, err)
	}
	if int64(len(body)) > max {
		return "", nil, "", errf(502, "SIZE_INVALID", "the upstream manifest of %s/%s is larger than registry.manifest.max_size (%d bytes); raise it to cache this image", up.Name, urepo, max)
	}
	sum := sha256.Sum256(body)
	dg = "sha256:" + hex.EncodeToString(sum[:])
	if strings.Contains(ref, ":") && ref != dg {
		return "", nil, "", errf(502, "DIGEST_INVALID", "the upstream %s sent a manifest with digest %s for %s; refusing to cache it", up.Name, dg, ref)
	}
	ct, _, _ = strings.Cut(res.Header.Get("Content-Type"), ";")
	return dg, body, strings.TrimSpace(ct), nil
}

// storeMirrorManifest stores an upstream manifest without requiring its blobs
// to be present (they arrive when a client pulls them).
func (r *Registry) storeMirrorManifest(name, dg, ct string, body []byte, byDigest bool, tag string) error {
	var mf manifest
	if err := json.Unmarshal(body, &mf); err != nil {
		return errf(502, "MANIFEST_INVALID", "the upstream sent a manifest that is not JSON: %v", err)
	}
	if ct == "" || ct == "application/json" || ct == "text/plain" {
		ct = mf.MediaType
	}
	switch ct {
	case mtOCIManifest, mtDockerManifest, mtOCIIndex, mtDockerList:
	default:
		return errf(502, "MANIFEST_INVALID", "the upstream sent a %q manifest, which the cache cannot store (Docker schema 1 images are not supported); use a newer tag", ct)
	}
	hx, _ := parseDigest(dg)
	r.content.RLock()
	defer r.content.RUnlock()
	if err := writeOnce(r.blobPath(hx), body); err != nil {
		return r.diskErr("store manifest", err)
	}
	if err := writeOnce(r.linkPath(name, kManifests, hx), []byte(ct)); err != nil {
		return r.diskErr("link manifest", err)
	}
	if byDigest {
		return nil
	}
	if err := r.updateTags(name, func(t map[string]string) bool { t[tag] = dg; return true }); err != nil {
		return r.diskErr("write tags", err)
	}
	return nil
}

func (r *Registry) mirrorBlob(w http.ResponseWriter, req *http.Request, up Upstream, name, urepo, dg string) error {
	hx, err := parseDigest(dg)
	if err != nil {
		return err
	}
	m := r.mirror()
	m.stat(up.Name, func(s *MirrorStats) { s.LastUsed = time.Now() })
	if r.hasBlob(name, hx) || exists(r.blobPath(hx)) {
		r.content.RLock()
		_ = r.linkBlob(name, hx) // already stored for another repository: share it
		r.content.RUnlock()
		if st, err := os.Stat(r.blobPath(hx)); err == nil {
			m.stat(up.Name, func(s *MirrorStats) {
				s.Hits++
				if req.Method == http.MethodGet {
					s.BytesServed += st.Size()
				}
			})
		}
		return r.blobRoute(w, req, name, dg)
	}
	if req.Method == http.MethodHead {
		res, err := r.upstream(req.Context(), up, http.MethodHead, urepo, "/blobs/"+dg, nil)
		if err != nil {
			return err
		}
		_ = res.Body.Close() // HEAD has no body
		if res.StatusCode != http.StatusOK {
			return upstreamErr(up, urepo, dg, res)
		}
		w.Header().Set("Docker-Content-Digest", dg)
		w.Header().Set("Content-Type", "application/octet-stream")
		if n := res.Header.Get("Content-Length"); n != "" {
			w.Header().Set("Content-Length", n)
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}
	// The download finishes and is cached even if this client goes away, so a retried pull is instant.
	ctx := context.WithoutCancel(req.Context())
	res, err := r.upstream(ctx, up, http.MethodGet, urepo, "/blobs/"+dg, nil)
	if err != nil {
		m.stat(up.Name, func(s *MirrorStats) { s.Errors++; s.LastError, s.LastErrorAt = err.Error(), time.Now() })
		return err
	}
	defer func() { _ = res.Body.Close() }() // drained below
	if res.StatusCode != http.StatusOK {
		return upstreamErr(up, urepo, dg, res)
	}
	tmpDir := filepath.Join(r.dir, "mirror-tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return r.diskErr("create download directory", err)
	}
	f, err := os.CreateTemp(tmpDir, "blob-")
	if err != nil {
		return r.diskErr("start download", err)
	}
	defer func() { _ = os.Remove(f.Name()) }() // gone after the rename; otherwise discarded
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Type", "application/octet-stream")
	if res.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(res.ContentLength, 10))
	}
	w.WriteHeader(http.StatusOK)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h, &lenient{w: w}), res.Body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		m.stat(up.Name, func(s *MirrorStats) { s.Errors++; s.LastError, s.LastErrorAt = err.Error(), time.Now() })
		r.log.Warn("pull-through download failed; the next pull retries it", "upstream", up.Name, "repo", urepo, "blob", dg, "err", err)
		return nil // headers are sent: the client sees a short body and retries
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hx {
		m.stat(up.Name, func(s *MirrorStats) { s.Errors++; s.LastError, s.LastErrorAt = "digest mismatch for "+dg, time.Now() })
		r.log.Error("pull-through upstream sent content with the wrong digest; not cached", "upstream", up.Name, "repo", urepo, "want", dg, "got", "sha256:"+got)
		return nil
	}
	r.content.RLock()
	defer r.content.RUnlock()
	if !exists(r.blobPath(hx)) {
		if err := os.Rename(f.Name(), r.blobPath(hx)); err != nil && !exists(r.blobPath(hx)) {
			r.log.Warn("could not store a pulled-through layer", "blob", dg, "err", r.diskErr("store blob", err))
			return nil
		}
	}
	_ = r.linkBlob(name, hx) // a missing link only costs a re-link next pull
	m.stat(up.Name, func(s *MirrorStats) { s.Misses++; s.BytesFetched += n })
	return nil
}

// lenient forwards writes until the first failure (the client left) and then
// swallows them, so the copy to the cache file goes on.
type lenient struct {
	w      io.Writer
	failed bool
}

func (l *lenient) Write(p []byte) (int, error) {
	if !l.failed {
		if _, err := l.w.Write(p); err != nil {
			l.failed = true
		}
	}
	return len(p), nil
}

func (r *Registry) mirrorPassthrough(w http.ResponseWriter, req *http.Request, up Upstream, urepo, suffix string) error {
	path := suffix
	if req.URL.RawQuery != "" {
		path += "?" + req.URL.RawQuery
	}
	res, err := r.upstream(req.Context(), up, req.Method, urepo, path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }() // copied below
	if res.StatusCode != http.StatusOK {
		return upstreamErr(up, urepo, suffix, res)
	}
	w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, res.Body) // client gone: nothing to do
	return nil
}

// upstream sends a request to /v2/<urepo><path> of up, answering Basic and
// Bearer (token) challenges with the login for it (login.go) or anonymously.
func (r *Registry) upstream(ctx context.Context, up Upstream, method, urepo, path string, hdr http.Header) (*http.Response, error) {
	m := r.mirror()
	client := cmp.Or(up.client, m.client)
	login, err := r.loginFor(ctx, up, urepo)
	if err != nil {
		return nil, err
	}
	key := up.Name + "|" + urepo + "|" + login.key() // a token got with one login is never used for who has another
	u := up.URL + "/v2/" + urepo + path
	send := func(auth string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range hdr {
			req.Header[k] = v
		}
		req.Header.Set("User-Agent", "kild-registry-mirror")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, unreachable(up, err)
		}
		return res, nil
	}
	m.tokMu.Lock()
	tok := m.tokens[key]
	m.tokMu.Unlock()
	auth := ""
	if tok.value != "" && time.Now().Before(tok.until) {
		auth = tok.value
	}
	res, err := send(auth)
	if err != nil || res.StatusCode != http.StatusUnauthorized {
		return res, err
	}
	challenge := res.Header.Get("WWW-Authenticate")
	_ = res.Body.Close() // replaced by the authenticated retry
	if asked, err := url.Parse(u); err != nil || res.Request.URL.Host != asked.Host {
		login = Login{} // the host of a redirect asks: the login is not for it, nor for the realm it names
	}
	scheme, params := parseChallenge(challenge)
	switch scheme {
	case "basic":
		if login.Password == "" {
			return nil, errf(502, "UNAUTHORIZED", "the upstream %s wants a login for %s; add one in Settings → Registries", up.Name, urepo)
		}
		auth = basicAuth(login)
	case "bearer":
		t, err := r.fetchToken(ctx, up, params, "repository:"+urepo+":pull", login)
		if err != nil {
			return nil, err
		}
		auth = "Bearer " + t.value
		m.tokMu.Lock()
		maps.DeleteFunc(m.tokens, func(_ string, t token) bool { return time.Now().After(t.until) }) // one per repository: they would only grow
		m.tokens[key] = token{value: auth, until: t.until}
		m.tokMu.Unlock()
	default:
		return nil, errf(502, "UNAUTHORIZED", "the upstream %s refused the request with an unsupported challenge %q", up.Name, challenge)
	}
	return send(auth)
}

// fetchToken asks the token service a registry names in its challenge
// (https://distribution.github.io/distribution/spec/auth/token/). The login
// goes to that service only: not on over plain HTTP when the registry itself
// has TLS, and not to where the service redirects.
func (r *Registry) fetchToken(ctx context.Context, up Upstream, p map[string]string, scope string, login Login) (token, error) {
	realm, err := url.Parse(p["realm"])
	if err != nil || realm.Host == "" {
		return token{}, errf(502, "UNAUTHORIZED", "the upstream %s sent a token challenge without a usable realm (%q)", up.Name, p["realm"])
	}
	q := realm.Query()
	if s := p["service"]; s != "" {
		q.Set("service", s)
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if login.Password != "" && login.Username == "" { // an identity token: https://distribution.github.io/distribution/spec/auth/oauth/
		q.Set("grant_type", "refresh_token")
		q.Set("refresh_token", login.Password)
		q.Set("client_id", "kild")
		realm.RawQuery = ""
		if req, err = http.NewRequestWithContext(ctx, http.MethodPost, realm.String(), strings.NewReader(q.Encode())); err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	if err != nil {
		return token{}, err
	}
	client := *cmp.Or(up.client, r.mirror().client)
	if login.Password != "" {
		if realm.Scheme != "https" && strings.HasPrefix(up.URL, "https:") {
			return token{}, errf(502, "UNAUTHORIZED", "the upstream %s wants its login sent to %s without encryption, so Kild did not send it; ask whoever runs that registry to give its token service an https address", up.Name, realm.Host)
		}
		if login.Username != "" {
			req.Header.Set("Authorization", basicAuth(login))
		}
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	res, err := client.Do(req)
	if err != nil {
		return token{}, unreachable(up, err)
	}
	defer func() { _ = res.Body.Close() }() // read below
	if res.StatusCode != http.StatusOK {
		hint := "the image may be private: add a login for " + up.Name + " in Settings → Registries"
		if login.Password != "" {
			hint = "check the login for " + up.Name + " in Settings → Registries"
		}
		e := errf(502, "UNAUTHORIZED", "the upstream %s refused a pull token for %s (HTTP %d); %s", up.Name, cmp.Or(strings.TrimSuffix(strings.TrimPrefix(scope, "repository:"), ":pull"), "this login"), res.StatusCode, hint)
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		e.cause = &tokenRefused{status: res.StatusCode, scope: scopeWords.Match(b)}
		return token{}, e
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
		return token{}, errf(502, "UNAUTHORIZED", "the upstream %s sent an unreadable token: %v", up.Name, err)
	}
	if body.Token == "" && body.AccessToken == "" {
		return token{}, errf(502, "UNAUTHORIZED", "the token service of %s answered without a token", up.Name)
	}
	t := token{value: body.Token, until: time.Now().Add(time.Duration(max(60, body.ExpiresIn)-30) * time.Second)}
	if t.value == "" {
		t.value = body.AccessToken
	}
	return t, nil
}

// parseChallenge splits `Bearer realm="…",service="…"` into its scheme (lowercase) and parameters.
func parseChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	p := map[string]string{}
	for rest != "" {
		k, v, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		k = strings.ToLower(strings.TrimSpace(strings.TrimLeft(k, ", ")))
		v = strings.TrimSpace(v)
		if strings.HasPrefix(v, `"`) {
			end := strings.Index(v[1:], `"`)
			if end < 0 {
				p[k] = v[1:]
				break
			}
			p[k], rest = v[1:end+1], v[end+2:]
		} else {
			val, after, _ := strings.Cut(v, ",")
			p[k], rest = val, after
		}
	}
	return strings.ToLower(scheme), p
}

// isUpstreamNotFound: the upstream says the image does not exist (no stale copy is served then).
func isUpstreamNotFound(err error) bool {
	var re *regErr
	return errors.As(err, &re) && re.status == http.StatusNotFound
}

func upstreamErr(up Upstream, urepo, ref string, res *http.Response) error {
	switch res.StatusCode {
	case http.StatusNotFound:
		return errf(404, "MANIFEST_UNKNOWN", "%s/%s:%s does not exist on the upstream %s; check the image name and tag", up.Name, urepo, ref, up.Name)
	case http.StatusTooManyRequests:
		return errf(429, "TOOMANYREQUESTS", "the upstream %s rate-limited this pull of %s; add a login for it in Settings → Registries to raise the limit, or wait. Cached tags keep being served", up.Name, urepo)
	case http.StatusUnauthorized, http.StatusForbidden:
		return errf(502, "UNAUTHORIZED", "the upstream %s refused %s (HTTP %d); for a private image add a login in Settings → Registries", up.Name, urepo, res.StatusCode)
	}
	return errf(502, "UNKNOWN", "the upstream %s answered HTTP %d for %s:%s; try again later or check %s", up.Name, res.StatusCode, urepo, ref, up.URL)
}

func unreachable(up Upstream, err error) error {
	var dns *net.DNSError
	hint := "check this host's internet connection, proxy and firewall"
	if errors.As(err, &dns) {
		hint = "the name " + dns.Name + " does not resolve: check DNS, or the url in registry.mirror.upstreams"
	} else if errors.Is(err, http.ErrSchemeMismatch) {
		hint = "it speaks plain HTTP: add it to registry.mirror.upstreams with its http:// url and use that entry's name in the reference"
	}
	said := err
	if u := (*url.Error)(nil); errors.As(err, &u) { // its address may be the one of a redirect, which is signed
		said = u.Err
	}
	e := errf(502, "UNAVAILABLE", "cannot reach the upstream %s at %s: %v; %s", up.Name, up.URL, said, hint)
	e.cause = err
	return e
}

// ---- status, eviction ----

// MirrorImage is one cached image (manifest revision).
type MirrorImage struct {
	Repository string    `json:"repository" doc:"Upstream repository (library/nginx)."`
	Tags       []string  `json:"tags"`
	Digest     string    `json:"digest"`
	MediaType  string    `json:"mediaType"`
	Bytes      int64     `json:"bytes" doc:"Bytes of this image's layers that are cached."`
	LastUsed   time.Time `json:"lastUsed"`
}

// MirrorUpstreamStatus is what one upstream's cache holds and did.
type MirrorUpstreamStatus struct {
	Upstream
	Path   string        `json:"path" doc:"Where clients pull it: <registry>/<prefix>/<name>."`
	Images int           `json:"images"`
	Bytes  int64         `json:"bytes" doc:"Cached bytes (layers shared between images counted once)."`
	Stats  MirrorStats   `json:"stats"`
	Items  []MirrorImage `json:"items,omitempty"`
}

type mirrorRev struct {
	repo, hx string
	img      MirrorImage
	blobs    []string
}

// mirrorRevs lists every cached manifest revision of one upstream ("" = all), newest use first.
func (r *Registry) mirrorRevs(upstream string) ([]mirrorRev, error) {
	repos, err := r.repositories()
	if err != nil {
		return nil, r.diskErr("list repositories", err)
	}
	prefix := MirrorPrefix(r.cfg) + "/"
	var out []mirrorRev
	for _, repo := range repos {
		rest, ok := strings.CutPrefix(repo, prefix)
		if !ok {
			continue
		}
		host, urepo, _ := strings.Cut(rest, "/")
		if upstream != "" && host != upstream {
			continue
		}
		tags, _ := r.readTags(repo)
		revs, err := listHex(filepath.Join(r.repoDir(repo), kManifests, "sha256"))
		if err != nil {
			return nil, r.diskErr("list manifests", err)
		}
		for _, hx := range revs {
			st, err := os.Stat(r.linkPath(repo, kManifests, hx))
			if err != nil {
				continue
			}
			mt, _ := os.ReadFile(r.linkPath(repo, kManifests, hx))
			v := mirrorRev{repo: repo, hx: hx, img: MirrorImage{Repository: host + "/" + urepo, Digest: "sha256:" + hx, MediaType: string(mt), LastUsed: st.ModTime(), Tags: []string{}}}
			for t, d := range tags {
				if d == v.img.Digest {
					v.img.Tags = append(v.img.Tags, t)
				}
			}
			sort.Strings(v.img.Tags)
			v.blobs = append(v.blobs, hx)
			if m, err := r.readManifest(hx); err == nil {
				for _, d := range m.refs() {
					if dhx, err := parseDigest(d.Digest); err == nil && !isIndex(string(mt)) {
						v.blobs = append(v.blobs, dhx)
					}
				}
			}
			for _, b := range v.blobs {
				if st, err := os.Stat(r.blobPath(b)); err == nil {
					v.img.Bytes += st.Size()
				}
			}
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].img.LastUsed.After(out[j].img.LastUsed) })
	return out, nil
}

// MirrorStatus reports every configured upstream with what its cache holds;
// withItems also lists the cached images.
func (r *Registry) MirrorStatus(_ context.Context, withItems bool) ([]MirrorUpstreamStatus, error) {
	ups, _ := Upstreams(r.cfg)
	revs, err := r.mirrorRevs("")
	if err != nil {
		return nil, err
	}
	prefix := MirrorPrefix(r.cfg)
	m := r.mirror()
	out := make([]MirrorUpstreamStatus, 0, len(ups))
	for _, u := range ups {
		s := MirrorUpstreamStatus{Upstream: u, Path: prefix + "/" + u.Name}
		seen := map[string]bool{}
		for _, v := range revs {
			if !strings.HasPrefix(v.img.Repository, u.Name+"/") {
				continue
			}
			s.Images++
			if withItems {
				s.Items = append(s.Items, v.img)
			}
			for _, b := range v.blobs {
				if !seen[b] {
					seen[b] = true
					if st, err := os.Stat(r.blobPath(b)); err == nil {
						s.Bytes += st.Size()
					}
				}
			}
		}
		m.statMu.Lock()
		if st := m.stats[u.Name]; st != nil {
			s.Stats = *st
		}
		m.statMu.Unlock()
		out = append(out, s)
	}
	return out, nil
}

// MirrorPrune evicts cached images unused for registry.mirror.ttl, then the
// least recently used until the cache fits registry.mirror.max_size, and
// collects the freed blobs. upstream "" covers every upstream; all evicts
// everything of it (a purge).
func (r *Registry) MirrorPrune(ctx context.Context, upstream string, all bool) (removed int, freed int64, err error) {
	revs, err := r.mirrorRevs(upstream)
	if err != nil {
		return 0, 0, err
	}
	ttl := setMirrorTTL.Get(r.cfg, config.Instance)
	capBytes := int64(setMirrorMaxSize.Get(r.cfg, config.Instance))
	var total int64
	refs := map[string]int{}
	for _, v := range revs {
		for _, b := range v.blobs {
			if refs[b]++; refs[b] == 1 {
				if st, err := os.Stat(r.blobPath(b)); err == nil {
					total += st.Size()
				}
			}
		}
	}
	drop := func(v mirrorRev) error {
		if err := r.deleteRevision(v.repo, v.hx); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		_ = os.Remove(filepath.Join(r.repoDir(v.repo), "_mirror")) // only if empty; stale check marks are harmless
		for _, t := range v.img.Tags {
			_ = os.Remove(filepath.Join(r.repoDir(v.repo), "_mirror", t))
		}
		removed++
		for _, b := range v.blobs {
			if refs[b]--; refs[b] == 0 {
				if st, err := os.Stat(r.blobPath(b)); err == nil {
					total -= st.Size()
				}
				_ = os.Remove(r.linkPath(v.repo, kBlobs, b)) // unlinked, so GC may free it
			}
		}
		return nil
	}
	r.content.RLock()
	for i := len(revs) - 1; i >= 0; i-- { // least recently used first
		if ctx.Err() != nil {
			r.content.RUnlock()
			return removed, 0, ctx.Err()
		}
		v := revs[i]
		if all || (ttl > 0 && time.Since(v.img.LastUsed) > ttl) || (capBytes > 0 && total > capBytes && upstream == "") {
			if err := drop(v); err != nil {
				r.content.RUnlock()
				return removed, 0, err
			}
		}
	}
	r.content.RUnlock()
	if removed == 0 {
		return 0, 0, nil
	}
	freed, _, err = r.collectMirror(ctx)
	return removed, freed, err
}

// collectMirror runs GC. Blobs downloaded less than registry.gc.grace ago
// are freed by a later collection, like every other blob.
func (r *Registry) collectMirror(ctx context.Context) (int64, int, error) { return r.GC(ctx) }

// mirrorSweep is the periodic eviction job.
func (r *Registry) mirrorSweep(ctx context.Context) error {
	defer r.saveMirrorStats()
	if !setMirrorEnabled.Get(r.cfg, config.Instance) {
		return nil
	}
	n, freed, err := r.MirrorPrune(ctx, "", false)
	if n > 0 {
		r.log.Info("pull-through cache evicted images", "images", n, "freed_bytes", freed)
	}
	return err
}

// ---- client configuration ----

// MirrorHost is how a client uses one upstream's cache.
type MirrorHost struct {
	Upstream  string `json:"upstream"`
	Mirror    string `json:"mirror" doc:"host:port/path of the cache for this upstream."`
	HostsTOML string `json:"hostsToml" doc:"containerd /etc/containerd/certs.d/<upstream>/hosts.toml."`
	Buildkit  string `json:"buildkitToml" doc:"buildkitd.toml section."`
}

// MirrorHosts renders the client configuration for every enabled upstream,
// for a registry reachable at host (host:port, plain HTTP on loopback).
func MirrorHosts(cfg *config.Resolver, host string) []MirrorHost {
	ups, _ := Upstreams(cfg)
	prefix := MirrorPrefix(cfg)
	var out []MirrorHost
	for _, u := range ups {
		if !u.Enabled {
			continue
		}
		path := "/v2/" + prefix + "/" + u.Name
		server := u.URL
		if u.Name == "docker.io" {
			server = "https://registry-1.docker.io"
		}
		out = append(out, MirrorHost{Upstream: u.Name, Mirror: host + "/" + prefix + "/" + u.Name,
			HostsTOML: fmt.Sprintf("# Written by Kild: pull %s through the embedded registry's cache.\nserver = %q\n\n[host.\"http://%s%s\"]\n  capabilities = [\"pull\", \"resolve\"]\n  override_path = true\n",
				u.Name, server, host, path),
			Buildkit: fmt.Sprintf("[registry.%q]\n  mirrors = [%q]\n", u.Name, host+"/"+prefix+"/"+u.Name)})
	}
	return out
}

// BuildkitTOML is a whole buildkitd.toml that pulls every enabled upstream
// through the cache at host. insecure: the registry speaks plain HTTP (each
// [registry] table may appear once, so it is added here and not per upstream).
func BuildkitTOML(cfg *config.Resolver, host string, insecure bool) string {
	var b strings.Builder
	b.WriteString("# Written by Kild: pull base images through the embedded registry's cache.\n")
	for _, h := range MirrorHosts(cfg, host) {
		if h.Upstream == host {
			continue // the registry itself
		}
		b.WriteString("\n" + h.Buildkit)
	}
	if insecure {
		fmt.Fprintf(&b, "\n[registry.%q]\n  http = true\n", host)
	}
	return b.String()
}

// writeMirrorHosts writes hosts.toml files into registry.mirror.containerd_hosts_dir, if set.
func (r *Registry) writeMirrorHosts() {
	dir := setMirrorHostsDir.Get(r.cfg, config.Instance)
	if dir == "" || !setMirrorEnabled.Get(r.cfg, config.Instance) {
		return
	}
	for _, h := range MirrorHosts(r.cfg, r.addr) {
		p := filepath.Join(dir, h.Upstream, "hosts.toml")
		if b, err := os.ReadFile(p); err == nil && !strings.HasPrefix(string(b), "# Written by Kild") {
			r.log.Warn("not overwriting a hosts.toml Kild did not write; add the mirror to it by hand (GET /v1/cache/mirrors/hosts)", "file", p)
			continue
		}
		if err := writeAtomic(p, []byte(h.HostsTOML)); err != nil {
			r.log.Warn("could not write containerd mirror config; pulls bypass the cache until it is fixed", "file", p,
				"err", r.diskErr("write "+p, err), "fix", "give the Kild user write access to "+dir+", or clear registry.mirror.containerd_hosts_dir and install the files by hand")
		}
	}
}

// MirrorCheck pings an upstream's /v2/ endpoint (401 counts as reachable).
func (r *Registry) MirrorCheck(ctx context.Context, name string) (status int, latency time.Duration, err error) {
	ups, _ := Upstreams(r.cfg)
	for _, u := range ups {
		if u.Name != name {
			continue
		}
		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.URL+"/v2/", nil)
		if err != nil {
			return 0, 0, err
		}
		res, err := r.mirror().client.Do(req)
		if err != nil {
			return 0, time.Since(start), unreachable(u, err)
		}
		_ = res.Body.Close() // status only
		return res.StatusCode, time.Since(start), nil
	}
	return 0, 0, fmt.Errorf("%s is not in registry.mirror.upstreams: %w", name, ErrNotFound)
}

type onInternet struct{}

// OnInternet has RemoteDigest ask nobody but registries on the internet and the
// ones the admin listed (guardedClient): a build machine that names an image
// must not send this server into its own network.
func OnInternet(ctx context.Context) context.Context {
	return context.WithValue(ctx, onInternet{}, true)
}

// ForFork is ctx for an image that the code of a fork names. A stranger wrote
// that: it is asked for on the internet only, and with no login at all, neither
// the project's nor one of the whole instance. Its builds get none either.
func ForFork(ctx context.Context) context.Context {
	return context.WithValue(InProject(OnInternet(ctx), ""), asLogin{}, Login{})
}

// RemoteDigest asks an image's registry which manifest digest tag ref points
// to now (one HEAD request; free on Docker Hub), authenticating like the
// pull-through cache (registry.mirror.logins). ref is a normal image
// reference: nginx:1.27, ghcr.io/org/app:main. A digest already in ref is ignored.
func (r *Registry) RemoteDigest(ctx context.Context, ref string) (string, error) {
	up, repo, tag := r.remoteUpstream(ref)
	if ctx.Value(onInternet{}) != nil {
		if _, err := reference.ParseNormalizedNamed(ref); err != nil { // it becomes a part of the address
			return "", fmt.Errorf("%q: %w (%w)", ref, errNoReference, err)
		}
		client, done := r.guardedClient()
		defer done()
		up.client = client
	}
	hdr := http.Header{"Accept": {manifestAccept}}
	res, err := r.upstream(ctx, up, http.MethodHead, repo, "/manifests/"+tag, hdr)
	if err != nil {
		return "", err
	}
	_ = res.Body.Close() // HEAD has no body
	if res.StatusCode == http.StatusOK && digestRe.MatchString(res.Header.Get("Docker-Content-Digest")) {
		return res.Header.Get("Docker-Content-Digest"), nil
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusMethodNotAllowed {
		return "", upstreamErr(up, repo, tag, res)
	}
	dg, _, _, err := r.fetchManifest(ctx, up, repo, tag, "") // no digest header on HEAD: hash the manifest
	return dg, err
}

// SplitImageRef splits a Docker image reference into registry host,
// repository and tag, with Docker's defaults (docker.io, library/, latest).
func SplitImageRef(ref string) (host, repo, tag string) {
	ref, _, _ = strings.Cut(ref, "@")
	host, rest, ok := strings.Cut(ref, "/")
	if !ok || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		host, rest = "docker.io", ref
	}
	if host == "index.docker.io" || host == "registry-1.docker.io" {
		host = "docker.io"
	}
	repo, tag = rest, "latest"
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		repo, tag = rest[:i], rest[i+1:]
	}
	if host == "docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	return host, repo, tag
}
