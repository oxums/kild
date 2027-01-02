package autoupdate

// The base source (D204): a service built from a Dockerfile follows the
// images its stages start FROM. Each build records them with the digests
// they had (core/scan, from BuildResult.base_images); a check asks the
// registry for each reference's digest now with one HEAD (Diun's and
// Renovate's digest check; HEADs do not count against Docker Hub's pull
// limit), at most once per updates.base.interval per reference, jittered.
// A moved base follows the service's update policy: notify, stage (applied
// by a person) or auto, which rebuilds the service with the same safety
// steps as any update (window, gates, backup, soak, rollback).
//
// The version is the bases' digests in build order, joined by commas, so the
// existing skip list, history and soak logic apply unchanged: a rebuild
// that fails puts that version on the skip list and is not retried.

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
)

var (
	SetBaseEnabled = config.NewBool("updates.base.enabled", true,
		config.Desc("Base image watch", "Services built from a Dockerfile follow the images it starts FROM: when one moves (a rebuilt tag), the service's update policy applies (notify by default). Off: never checked."))
	setBaseInterval = config.NewDuration("updates.base.interval", 6*time.Hour,
		config.Desc("Base image check interval", "How often each base image reference is checked (one HEAD request; Docker Hub does not count it as a pull). Spread by ±10% so checks do not bunch up."),
		config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000))
)

// BaseImage is one image a build started FROM.
type BaseImage struct {
	Ref    string `json:"ref"`
	Digest string `json:"digest" doc:"The digest it had at the build."`
	Pinned bool   `json:"pinned,omitempty" doc:"Pinned by digest in the Dockerfile: never reported as moved."`
	Node   string `json:"node,omitempty" doc:"The machine that built the service and named this image. Kild asks for such an image only on the internet and at the registries in registry.mirror.upstreams."`
}

// Asking is ctx for a question about b at its registry.
func (b BaseImage) Asking(ctx context.Context) context.Context {
	if b.Node != "" {
		return registry.OnInternet(ctx)
	}
	return ctx
}

func baseInterval(cfg *config.Resolver) time.Duration {
	d := setBaseInterval.Get(cfg, config.Instance)
	return d + time.Duration((rand.Float64()*0.2-0.1)*float64(d)) //nolint:gosec // jitter, not security
}

func baseFollowKey(bases []BaseImage) string {
	refs := make([]string, len(bases))
	for i, b := range bases {
		refs[i] = b.Ref
	}
	return "base: " + strings.Join(refs, ", ")
}

// baseVersion is the recorded digests, in build order.
func baseVersion(bases []BaseImage) string {
	d := make([]string, len(bases))
	for i, b := range bases {
		d[i] = b.Digest
	}
	return strings.Join(d, ",")
}

// baseCache answers repeated digest checks of one reference within one
// check round (one Tick: services due together share its time), so ten
// services of a project on golang:1.26 cost one HEAD and a manual check always
// asks. Projects do not share answers: each has its own registry logins.
type baseCache struct {
	mu sync.Mutex
	m  map[string]baseHit
}

type baseHit struct {
	digest string
	at     time.Time
}

var baseCaches sync.Map // *Engine → *baseCache

func (e *Engine) bases() *baseCache {
	c, _ := baseCaches.LoadOrStore(e, &baseCache{m: map[string]baseHit{}})
	return c.(*baseCache)
}

// baseLatest asks for every unpinned base's digest now.
func (e *Engine) baseLatest(ctx context.Context, s Service, now time.Time) (string, string, error) {
	c := e.bases()
	out := make([]string, len(s.Bases))
	for i, b := range s.Bases {
		if b.Pinned {
			out[i] = b.Digest
			continue
		}
		key, ask := s.ProjectID+"|"+b.Ref, b.Asking(ctx)
		if s.Fork { // no answer is shared: the others ask with the project's logins
			key, ask = "fork|"+key, registry.ForFork(ctx)
		}
		c.mu.Lock()
		hit, ok := c.m[key]
		c.mu.Unlock()
		if ok && hit.at.Equal(now) {
			out[i] = hit.digest
			continue
		}
		dg, err := e.host.Digest(ask, b.Ref)
		if err != nil {
			return "", "", err // the check backs off (autoupdate.retry_after_error); nothing is announced
		}
		c.mu.Lock()
		c.m[key] = baseHit{dg, now}
		c.mu.Unlock()
		out[i] = dg
	}
	return strings.Join(out, ","), "", nil
}

// baseCurrent sets what runs from the last build. When an update to ver was
// applied and went live but the build still started from the old bases (skip
// builds reused the image, or a cache pinned the old base), ver is skipped so
// the service is not rebuilt again and again; it reports that it handled the check.
func (e *Engine) baseCurrent(s Service, st *UpdateState, ver string, now time.Time) bool {
	cur := baseVersion(s.Bases)
	prev := st.Current
	st.Bases = slices.Clone(s.Bases)
	st.Current = cur
	if prev == "" || prev == cur || prev != ver || slices.Contains(st.Skipped, ver) {
		return false
	}
	st.Skipped = append(st.Skipped, ver)
	st.Latest, st.LatestImage, st.Status = ver, "", StatusSkipped
	e.record(st, UpdateEvent{At: now, Action: "skipped", From: cur, To: ver,
		Message: "The rebuild did not start from the new base image (the service reuses images built for the same commit, or the build cache kept the old base), so it is not rebuilt for it again. Turn off Skip builds, or rebuild without cache, then check again"})
	return true
}

// baseAnnounce reports whether ver moves a base to a digest not announced
// yet (one notice per reference and digest, however often a tag flips), and
// remembers the ones it announces. Other sources always announce.
func (e *Engine) baseAnnounce(s Service, st *UpdateState, ver string) bool {
	if s.Policy.source() != SourceBase {
		return true
	}
	parts := strings.Split(ver, ",")
	fresh := false
	for i, b := range s.Bases {
		if i >= len(parts) || b.Pinned || parts[i] == b.Digest {
			continue
		}
		key := b.Ref + "@" + parts[i]
		if !slices.Contains(st.BaseNotified, key) {
			st.BaseNotified = append(st.BaseNotified, key)
			fresh = true
		}
	}
	if n := len(st.BaseNotified); n > 200 {
		st.BaseNotified = st.BaseNotified[n-200:]
	}
	return fresh
}
