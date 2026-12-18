package component

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/sdk/go/require"
)

var (
	setReqTTL = config.NewDuration("component.requirements.cache_ttl", 30*time.Second, config.UnitOf("ms"), config.Range(0, 3_600_000),
		config.Desc("Requirement check cache", "How long a check of the programs components need (PATH lookups, os-release, versions) is reused. "+
			"Check again in the add form always looks afresh. 0: never cached."))
	setReqVersionTimeout = config.NewDuration("component.requirements.version_timeout", 5*time.Second, config.UnitOf("ms"), config.Range(100, 120_000), config.IsAdvanced(),
		config.Desc("Version check timeout", "How long `<program> --version` may take when a requirement declares a minimum version."))
)

// reqCache remembers requirement checks on this host for component.requirements.cache_ttl.
type reqCache struct {
	mu      sync.Mutex
	facts   require.HostFacts
	factsAt time.Time
	found   map[string]reqEntry
}

type reqEntry struct {
	f  require.Found
	at time.Time
}

func reqKey(r require.Requirement) string {
	return strings.Join([]string{r.Name, strings.Join(r.Binaries, ","), strings.Join(r.Paths, ","), strings.Join(r.VersionArgs, " "), r.MinVersion}, "|")
}

// HostFacts are this host's facts (os-release, installers on PATH), cached like the checks.
func (h *Host) HostFacts(fresh bool) require.HostFacts {
	ttl := setReqTTL.Get(h.cfg, config.Instance)
	c := &h.reqs
	c.mu.Lock()
	defer c.mu.Unlock()
	if fresh || c.factsAt.IsZero() || time.Since(c.factsAt) >= ttl {
		c.facts, c.factsAt = require.ReadFacts(exec.LookPath), time.Now()
	}
	return c.facts
}

// CheckRequirements finds out whether this host has what componentID declares, in declaration order.
// fresh skips the cache.
func (h *Host) CheckRequirements(ctx context.Context, componentID string, fresh bool) ([]require.Requirement, []require.Found, error) {
	info, err := h.Describe(ctx, componentID)
	if err != nil {
		return nil, nil, err
	}
	return info.Requirements, h.Detect(ctx, info.Requirements, fresh), nil
}

// Detect checks requirements on this host, through the cache unless fresh.
func (h *Host) Detect(ctx context.Context, reqs []require.Requirement, fresh bool) []require.Found {
	ttl := setReqTTL.Get(h.cfg, config.Instance)
	vt := setReqVersionTimeout.Get(h.cfg, config.Instance)
	version := func(ctx context.Context, path string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, vt)
		defer cancel()
		return require.RunVersion(ctx, path, args...)
	}
	out := make([]require.Found, len(reqs))
	c := &h.reqs
	for i, r := range reqs {
		k := reqKey(r)
		c.mu.Lock()
		e, ok := c.found[k]
		c.mu.Unlock()
		if ok && !fresh && time.Since(e.at) < ttl {
			out[i] = e.f
			continue
		}
		out[i] = require.Detect(ctx, r, exec.LookPath, version)
		c.mu.Lock()
		if c.found == nil {
			c.found = map[string]reqEntry{}
		}
		c.found[k] = reqEntry{out[i], time.Now()}
		c.mu.Unlock()
	}
	return out
}
