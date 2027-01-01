package toolcache

import (
	"context"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// limiter is a token bucket per token fingerprint (GCRA-style: one time
// per key, no goroutines). Idle keys are swept by the metrics loop.
type limiter struct {
	mu   sync.Mutex
	next map[string]time.Time // when the bucket is full again (theoretical arrival time)
}

func newLimiter() *limiter { return &limiter{next: map[string]time.Time{}} }

// allow reports whether key may make a request now at rate per second with
// burst; when not, how long to wait.
func (l *limiter) allow(key string, now time.Time, rate, burst int) (bool, time.Duration) {
	every := time.Second / time.Duration(max(rate, 1))
	window := every * time.Duration(max(burst, 1))
	l.mu.Lock()
	defer l.mu.Unlock()
	tat := l.next[key]
	if tat.Before(now) {
		tat = now
	}
	if tat.Sub(now) >= window {
		return false, tat.Sub(now) - window + every
	}
	l.next[key] = tat.Add(every)
	return true, 0
}

func (l *limiter) sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, t := range l.next {
		if t.Before(now) {
			delete(l.next, k)
		}
	}
}

// Quota is a project's limit in bytes (0: none), or that of what the projects of a
// workspace share.
func (s *Service) Quota(ws, project string) uint64 {
	chain := Chain(ws, project)
	var q int64
	if project == SharedProject {
		chain = chain[:2]
		q = int64(SetShareQuota.Get(s.o.Config, chain))
	} else {
		q = int64(SetQuota.Get(s.o.Config, chain))
	}
	if q == 0 && s.o.DefaultQuota != nil {
		q = s.o.DefaultQuota(chain)
	}
	return uint64(max(q, 0))
}

func (s *Service) usageOf(ws, project string) *usageEntry {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	k := usageKey(ws, project)
	u := s.usage[k]
	if u == nil {
		u = &usageEntry{}
		s.usage[k] = u
	}
	return u
}

func usageKey(ws, project string) string {
	if project == SharedProject {
		return ws + "/" + project
	}
	return project
}

// measured is a project's tool cache size, measured again when older than
// toolcache.usage.refresh (one prefix BlobStat), plus what was put since.
func (s *Service) measured(ctx context.Context, cl blobClient, ws, project string) (uint64, error) {
	u := s.usageOf(ws, project)
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.at.IsZero() && s.o.now().Sub(u.at) < SetUsageTTL.Get(s.o.Config, config.Instance) {
		return u.bytes, nil
	}
	res, err := cl.BlobStat(ctx, connect.NewRequest(&buildcachev1.BlobStatRequest{Key: &buildcachev1.BlobKey{WorkspaceId: ws, ProjectId: project}}))
	if err != nil {
		return 0, err
	}
	u.bytes, u.at = res.Msg.Bytes, s.o.now()
	return u.bytes, nil
}

func (s *Service) grew(ws, project string, n uint64) {
	u := s.usageOf(ws, project)
	u.mu.Lock()
	u.bytes += n
	u.mu.Unlock()
}

func (s *Service) forget(ws, project string) {
	s.usageMu.Lock()
	delete(s.usage, usageKey(ws, project))
	s.usageMu.Unlock()
}

// kick asks the prune loop to prune one project soon (a full quota).
func (s *Service) kick(ws, project string) {
	select {
	case s.pruneKick <- [2]string{ws, project}:
	default:
	}
}

// Prune prunes one project's tool caches to its quota and age limit.
func (s *Service) Prune(ctx context.Context, ws, project string) (*buildcachev1.BlobDeleteResponse, error) {
	chain := Chain(ws, project)
	in, err := s.Pick(ctx, chain)
	if err != nil {
		return nil, err
	}
	cl, err := s.o.Client(in.ID)
	if err != nil {
		return nil, err
	}
	q := s.Quota(ws, project)
	if q > 0 {
		q = q / 10 * 9 // leave room, so a full cache does not refuse the very next upload
	}
	res, err := cl.BlobDelete(ctx, connect.NewRequest(&buildcachev1.BlobDeleteRequest{Key: &buildcachev1.BlobKey{WorkspaceId: ws, ProjectId: project},
		MaxBytes: q, MaxAgeMs: SetMaxAge.Get(s.o.Config, chain).Milliseconds()}))
	s.forget(ws, project)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// Run prunes, writes metrics and saves statistics until ctx ends.
func (s *Service) Run(ctx context.Context) {
	defer s.saveStats()
	defer func() {
		s.localOnce.Do(func() {}) // none is opened from now on
		if s.localSrv != nil {
			_ = s.localSrv.Close()
		}
	}()
	prune := time.NewTimer(SetPruneEvery.Get(s.o.Config, config.Instance))
	metrics := time.NewTimer(SetMetricsEvery.Get(s.o.Config, config.Instance))
	defer prune.Stop()
	defer metrics.Stop()
	last := map[[2]string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-s.pruneKick:
			if s.o.now().Sub(last[p]) < time.Minute {
				continue // a full quota kicks once a minute at most
			}
			last[p] = s.o.now()
			if res, err := s.Prune(ctx, p[0], p[1]); err != nil {
				s.o.Log.Warn("tool cache prune after a full quota failed", "project", p[1], "err", err)
			} else if res.Removed > 0 {
				s.o.Log.Info("tool cache pruned after a full quota", "project", p[1], "freed_bytes", res.FreedBytes, "entries", res.Removed)
			}
		case <-prune.C:
			s.pruneAll(ctx)
			s.saveStats()
			prune.Reset(SetPruneEvery.Get(s.o.Config, config.Instance))
		case <-metrics.C:
			s.writeMetrics()
			s.rate.sweep(s.o.now())
			metrics.Reset(SetMetricsEvery.Get(s.o.Config, config.Instance))
		}
	}
}

func (s *Service) pruneAll(ctx context.Context) {
	if s.o.Projects == nil {
		return
	}
	list, err := s.o.Projects(ctx)
	if err != nil {
		s.o.Log.Warn("scheduled tool cache prune skipped", "err", err)
		return
	}
	seen := map[string]bool{}
	for _, p := range list { // what they share as well, also after it was turned off: it ages away then
		if p[1] == SharedProject { // of a workspace that may have no project left
			seen[p[0]] = true
		} else if !seen[p[0]] {
			seen[p[0]] = true
			list = append(list, [2]string{p[0], SharedProject})
		}
	}
	for _, p := range list {
		if !SetEnabled.Get(s.o.Config, Chain(p[0], p[1])) {
			continue
		}
		res, err := s.Prune(ctx, p[0], p[1])
		switch {
		case err != nil && ctx.Err() == nil:
			s.o.Log.Debug("tool cache prune skipped", "project", p[1], "err", err)
		case err == nil && res.Removed > 0:
			s.o.Log.Info("scheduled tool cache prune", "project", p[1], "freed_bytes", res.FreedBytes, "entries", res.Removed)
		}
	}
}

// writeMetrics writes toolcache_requests{project,tool,result} (counters
// since the statistics began) and toolcache_bytes{project} (measured size).
func (s *Service) writeMetrics() {
	if s.o.Metrics == nil {
		return
	}
	ms := s.o.now().UnixMilli()
	var pts []*telemetryv1.MetricPoint
	s.statsMu.Lock()
	for k, st := range s.stats {
		for res, n := range map[string]uint64{ResHit: st.Hits, ResMiss: st.Misses, ResPut: st.Puts, ResRefused: st.Refused, ResError: st.Errors} {
			pts = append(pts, &telemetryv1.MetricPoint{Name: "toolcache_requests", TimeMs: ms, Value: float64(n),
				Labels: map[string]string{telemetry.KeyProject: k.Project, "tool": k.Tool, "result": res}})
		}
	}
	s.statsMu.Unlock()
	s.usageMu.Lock()
	for p, u := range s.usage {
		u.mu.Lock()
		n, at := u.bytes, u.at
		u.mu.Unlock()
		if !at.IsZero() && !strings.Contains(p, "/") { // what projects share is no project's
			pts = append(pts, &telemetryv1.MetricPoint{Name: "toolcache_bytes", TimeMs: ms, Value: float64(n), Labels: map[string]string{telemetry.KeyProject: p}})
		}
	}
	s.usageMu.Unlock()
	if len(pts) > 0 {
		s.o.Metrics(pts...)
	}
}
