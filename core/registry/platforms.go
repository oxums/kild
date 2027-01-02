package registry

// Which platforms an image has builds for, read from its index without pulling
// it (OCI image index: https://github.com/opencontainers/image-spec/blob/main/image-index.md).
// The deploy forms, the plan and automatic updates ask it, so that an image
// without a build for this CPU is a sentence before the deploy and not a
// failed pull after it. "Unknown" (no login, no network, a rate limit) is an
// error here and is never taken for "missing".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/singleflight"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/image"
)

var (
	setPlatformsTTL = config.NewDuration("images.platforms.cache_ttl", 24*time.Hour,
		config.Desc("Keep an image's platforms for", "How long the list of CPU architectures an image has builds for is used before the registry is asked again. An image that lacks the wanted one is looked up again every time, so a build that arrives is seen at once."),
		config.GroupOf("images"), config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000), config.IsAdvanced())
	setPlatformsTimeout = config.NewDuration("images.platforms.timeout", 5*time.Second,
		config.Desc("Image platform lookup timeout", "How long to wait for a registry to say which CPU architectures an image has builds for. Without an answer Kild shows no warning."),
		config.GroupOf("images"), config.UnitOf("ms"), config.Range(500, 60_000), config.IsAdvanced())
	setPlatformsRetry = config.NewDuration("images.platforms.retry_after", time.Minute,
		config.Desc("Ask again after a failed platform lookup", "How long an image whose registry did not answer is left alone, so that a server without internet does not wait on every deploy."),
		config.GroupOf("images"), config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setPlatformsKept = config.NewInt("images.platforms.cache_entries", 2000,
		config.Desc("Images whose platforms are kept", "The most images whose platforms are kept in memory. The one looked up longest ago goes first."),
		config.GroupOf("images"), config.Range(10, 100_000), config.IsAdvanced())
)

// Platforms is what an image has builds for.
type Platforms struct {
	Digest    string
	Platforms []string // "linux/amd64", sorted; never an attestation
	Lone      bool     // one manifest without an index: a pull takes it whatever platform its config names
}

// Has reports whether a pull for arch (a GOARCH) finds a linux build. It matches as containerd's does
// (core/image), so a 32-bit build of the same family counts: linux/386 on amd64, linux/arm on arm64.
func (p Platforms) Has(arch string) bool {
	m := platforms.Only(ocispec.Platform{OS: "linux", Architecture: arch})
	return slices.ContainsFunc(p.Platforms, func(s string) bool {
		is, err := platforms.Parse(s)
		return err == nil && m.Match(is)
	})
}

type platformsEntry struct {
	Platforms
	ports  []string // ImagePorts
	err    error    // nothing is known
	at     time.Time
	failed time.Time // the last lookup without an answer
}

type platformCache struct {
	mu   sync.Mutex
	m    map[string]platformsEntry
	asks singleflight.Group // one lookup of a reference at a time, however many services use it
}

func (c *platformCache) get(ref string) (platformsEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[ref]
	return e, ok
}

func (c *platformCache) put(ref string, e platformsEntry, most int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]platformsEntry{}
	}
	if _, ok := c.m[ref]; !ok && len(c.m) >= most {
		oldest := ""
		for k, v := range c.m {
			if oldest == "" || v.at.Before(c.m[oldest].at) {
				oldest = k
			}
		}
		delete(c.m, oldest)
	}
	c.m[ref] = e
}

var (
	errNotAsked    = errors.New("nobody has asked the registry yet")
	errNoReference = errors.New("not an image reference")
	errNoPlatform  = errors.New("it names no platform")
)

// platformsKey keeps answers apart by project: what one project's login may
// read is not for another to hear, and a login that is added helps at once.
func platformsKey(ctx context.Context, ref string) string {
	if _, ok := ctx.Value(asLogin{}).(Login); ok { // ForFork
		return "nobody|" + ref
	}
	return Project(ctx) + "|" + ref
}

// ForgetPlatforms drops what is remembered of a registry's images, after its logins changed.
func (r *Registry) ForgetPlatforms(host string) {
	for _, c := range []*platformCache{&r.platforms, &r.ports} {
		c.mu.Lock()
		maps.DeleteFunc(c.m, func(k string, _ platformsEntry) bool {
			_, ref, _ := strings.Cut(k, "|")
			h, _, _ := SplitImageRef(ref)
			return image.LoginHost(h) == image.LoginHost(host)
		})
		c.mu.Unlock()
	}
}

// KnownPlatforms is Platforms for callers that must not wait: only what is remembered, and not too old.
func (r *Registry) KnownPlatforms(ctx context.Context, ref string) (Platforms, error) {
	e, ok := r.platforms.get(platformsKey(ctx, ref))
	if !ok || time.Since(e.at) >= setPlatformsTTL.Get(r.cfg, config.Instance) {
		return Platforms{}, errNotAsked
	}
	return e.Platforms, e.err
}

// Platforms lists what ref has builds for. arch is the one the caller needs
// ("" = none in particular): a remembered answer that lacks it is checked
// against the registry's digest first, and stays when that check gets no
// answer. An error means nobody knows.
func (r *Registry) Platforms(ctx context.Context, ref, arch string) (Platforms, error) {
	if _, err := reference.ParseNormalizedNamed(ref); err != nil { // also a reference with a ${{variable}} in it
		return Platforms{}, fmt.Errorf("%q: %w (%w)", ref, errNoReference, err)
	}
	now := time.Now()
	key := platformsKey(ctx, ref)
	old, ok := r.platforms.get(key)
	known := ok && old.err == nil && now.Sub(old.at) < setPlatformsTTL.Get(r.cfg, config.Instance)
	silent := ok && now.Sub(old.failed) < setPlatformsRetry.Get(r.cfg, config.Instance)
	if known && (silent || arch == "" || old.Has(arch)) || silent && old.err != nil {
		return old.Platforms, old.err
	}
	asked := r.platforms.asks.DoChan(key, func() (any, error) {
		// Not ended when the first caller leaves: others may wait for the same answer.
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setPlatformsTimeout.Get(r.cfg, config.Instance))
		defer cancel()
		p, err := r.readPlatforms(lctx, ref, old.Platforms)
		e := platformsEntry{Platforms: p, at: now}
		switch {
		case err != nil && known:
			e, e.failed = old, now
		case err != nil:
			e.err, e.failed = err, now
		}
		r.platforms.put(key, e, setPlatformsKept.Get(r.cfg, config.Instance))
		return e.Platforms, e.err
	})
	select {
	case <-ctx.Done():
		return Platforms{}, ctx.Err()
	case a := <-asked:
		p, _ := a.Val.(Platforms)
		return p, a.Err
	}
}

// guardedUpstream is the registry of a ref that comes from a project member, so
// like PullWasm it is neither Kild's own registry nor at an address only this
// server reaches, except the registries the admin listed.
func (r *Registry) guardedUpstream(ref string) (up Upstream, repo, tag string, done func(), err error) {
	up, repo, tag = r.remoteUpstream(ref)
	if !refHostRe.MatchString(up.Name) || !validName(repo) {
		return up, "", "", nil, fmt.Errorf("%q: %w", ref, errNoReference)
	}
	if h := hostPort(up.URL); h == RefHost(r.cfg) || h == r.Addr() {
		return up, "", "", nil, refusal(up.Name + " is Kild's own registry, which holds other projects' images")
	}
	up.client, done = r.guardedClient()
	return up, repo, tagOrDigest(ref, tag), done, nil
}

// readPlatforms asks the registry.
func (r *Registry) readPlatforms(ctx context.Context, ref string, old Platforms) (Platforms, error) {
	up, repo, tag, done, err := r.guardedUpstream(ref)
	if err != nil {
		return Platforms{}, err
	}
	defer done()
	dg, body, _, err := r.fetchManifest(ctx, up, repo, tag, old.Digest)
	if err != nil {
		return Platforms{}, err
	}
	if body == nil { // unchanged
		return old, nil
	}
	list, cfgDigest, err := platformsOf(body)
	if err != nil {
		return Platforms{}, fmt.Errorf("reading the manifest of %s: %w", ref, err)
	}
	if cfgDigest != "" { // one manifest without an index: its config names the platform
		res, err := r.upstream(ctx, up, http.MethodGet, repo, "/blobs/"+cfgDigest, nil)
		if err != nil {
			return Platforms{}, err
		}
		defer func() { _ = res.Body.Close() }() // read below
		if res.StatusCode != http.StatusOK {
			return Platforms{}, upstreamErr(up, repo, cfgDigest, res)
		}
		var c platform
		if err := json.NewDecoder(io.LimitReader(res.Body, int64(setManifestMax.Get(r.cfg, config.Instance)))).Decode(&c); err != nil {
			return Platforms{}, fmt.Errorf("reading the config of %s: %w", ref, err)
		}
		if c.OS == "" || c.Architecture == "" { // a Helm chart or another artifact
			return Platforms{}, fmt.Errorf("the config of %s: %w", ref, errNoPlatform)
		}
		list = []string{c.OS + "/" + c.Architecture}
	}
	return Platforms{Digest: dg, Platforms: list, Lone: cfgDigest != ""}, nil
}

type platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

// platformsOf reads an index's platforms, or the digest of a single manifest's config.
func platformsOf(body []byte) (list []string, config string, err error) {
	var m struct {
		Config    *struct{ Digest string } `json:"config"`
		Manifests []struct {
			Platform *platform `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, "", err
	}
	if len(m.Manifests) == 0 {
		if m.Config == nil || m.Config.Digest == "" {
			return nil, "", fmt.Errorf("%w: it is neither an image index nor an image manifest", errNoPlatform)
		}
		return nil, m.Config.Digest, nil
	}
	for _, c := range m.Manifests {
		if c.Platform == nil || c.Platform.OS == "" || c.Platform.Architecture == "" { // allowed by the spec: that build may be the wanted one
			return nil, "", fmt.Errorf("%w for one of the builds in its index", errNoPlatform)
		}
		// BuildKit lists attestations as unknown/unknown (https://docs.docker.com/build/metadata/attestations/attestation-storage/).
		if c.Platform.OS == "unknown" || c.Platform.Architecture == "unknown" {
			continue
		}
		list = append(list, c.Platform.OS+"/"+c.Platform.Architecture)
	}
	if len(list) == 0 {
		return nil, "", errNoPlatform
	}
	slices.Sort(list)
	return slices.Compact(list), "", nil
}

// UnknownWhy says in a few words why Platforms had no answer, without the
// registry's address or what the network said.
func UnknownWhy(err error) string {
	var e *regErr
	var no refusal
	switch {
	case errors.Is(err, errNoReference):
		return "It is not the name of an image, such as postgres:17 or ghcr.io/owner/app:1.2"
	case errors.Is(err, errNoPlatform):
		return "The registry has it, but it does not say which CPU it is for. It may be a Helm chart or another artifact"
	case errors.As(err, &no):
		return "Kild asks no registry on a private address, and not its own: an admin can allow one by adding it to registry.mirror.upstreams"
	case errors.Is(err, ErrNotFound):
		return "The registry has no such image or tag"
	case errors.Is(err, ErrLogin):
		return "The registry asks for a login, or has no such image: check the name, or add a login in Settings, Registries"
	case errors.As(err, &e) && e.status == http.StatusTooManyRequests:
		return "The registry's request limit is used up for now"
	}
	return "The registry did not answer"
}
