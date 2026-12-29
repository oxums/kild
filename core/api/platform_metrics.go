package api

import (
	"context"
	"os"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/telemetry"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Platform metrics (D169): the machine the server runs on, Kild's own
// counts (services, builds, deployments, sandboxes, build caches, version)
// and volume usage, written next to the workloads' metrics so the query
// language reads them all. Deployments come from the per-environment cache
// (resourceIndex.state), so a sample of unchanged environments reads no
// database; sandboxes are two record listings for the whole instance.

var (
	setPlatformEvery = config.NewDuration("telemetry.metrics.platform_interval", 15*time.Second,
		config.Desc("Platform metrics interval", "How often the host's CPU, memory, disk and network and Kild's own counts (running services, builds, deployments, sandboxes, build caches, version) are written to the telemetry store."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000))
	setVolumeMetricsEvery = config.NewDuration("telemetry.metrics.volume_interval", 5*time.Minute,
		config.Desc("Volume metrics interval", "How often every environment's volume usage is measured for volume_used and volume_percent, even while nobody looks at it. "+
			"Measuring walks the volume on some drivers (v/dir), so keep it long on large volumes."),
		config.UnitOf("ms"), config.Range(10_000, 86_400_000), config.IsAdvanced())
)

// platformMetrics samples until ctx ends.
func (s *Server) platformMetrics(ctx context.Context) {
	node, _ := os.Hostname()
	var prev telemetry.HostCounters
	var volsAt time.Time
	live := map[string]int64{} // environment/service → its live deployment's revision, kept while a newer one builds
	warned := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(setPlatformEvery.Get(s.cfg, config.Instance)):
		}
		now := time.Now()
		pts := []*telemetryv1.MetricPoint{{Name: "kild_info", Labels: map[string]string{"version": s.version}, TimeMs: now.UnixMilli(), Value: 1}}
		if h, err := telemetry.ReadHost(); err == nil {
			pts = append(pts, s.hostPoints(node, prev, h)...)
			prev = h
		} else if !warned {
			warned = true
			s.log.Info("host metrics are off: Kild reads them from Linux /proc", "err", err)
		}
		pts = append(pts, s.countPoints(ctx, now, live)...)
		s.obs.pipe.Metrics(pts...)
		if now.Sub(volsAt) >= setVolumeMetricsEvery.Get(s.cfg, config.Instance) {
			volsAt = now
			for _, env := range s.index.envIDs(ctx) {
				s.volumeUsages(env) // stale ones refresh in the background and write volume_* (volumeMetrics)
			}
		}
	}
}

// hostPoints are the host_* metrics of one reading (rates need the one before).
func (s *Server) hostPoints(node string, prev, h telemetry.HostCounters) []*telemetryv1.MetricPoint {
	lb := map[string]string{"node": node}
	ms := h.Time.UnixMilli()
	pt := func(name string, v float64) *telemetryv1.MetricPoint {
		return &telemetryv1.MetricPoint{Name: name, Labels: lb, TimeMs: ms, Value: v}
	}
	var out []*telemetryv1.MetricPoint
	if h.Cores > 0 {
		out = append(out, pt("host_cpu_cores", float64(h.Cores)))
	}
	if r, ok := h.Rates(prev); ok {
		out = append(out, pt("host_cpu", r.CPU), pt("host_net_rx_bps", r.NetRx), pt("host_net_tx_bps", r.NetTx))
		if h.Cores > 0 {
			out = append(out, pt("host_cpu_percent", r.CPU/float64(h.Cores)*100))
		}
	}
	if h.MemTotal > 0 {
		used := h.MemTotal - min(h.MemAvailable, h.MemTotal)
		out = append(out, pt("host_memory", float64(used)), pt("host_memory_total", float64(h.MemTotal)), pt("host_memory_percent", float64(used)/float64(h.MemTotal)*100))
	}
	dir := s.dataDir
	if dir == "" {
		dir = "/"
	}
	if p := doctorProbe(); p.DiskUsage != nil {
		if total, free, err := p.DiskUsage(dir); err == nil && total > 0 {
			used := total - min(free, total)
			out = append(out, pt("host_disk_used", float64(used)), pt("host_disk_size", float64(total)), pt("host_disk_percent", float64(used)/float64(total)*100))
		}
	}
	return out
}

// countPoints are Kild's own counts: running services, builds and newest
// deployment states per environment, live deployment numbers, sandboxes,
// snapshots and build cache sizes.
func (s *Server) countPoints(ctx context.Context, now time.Time, live map[string]int64) []*telemetryv1.MetricPoint {
	ms := now.UnixMilli()
	var out []*telemetryv1.MetricPoint
	pt := func(name string, lb map[string]string, v float64) {
		out = append(out, &telemetryv1.MetricPoint{Name: name, Labels: lb, TimeMs: ms, Value: v})
	}
	maxAge := setLiveMaxAge.Get(s.cfg, config.Instance)
	seen := map[string]bool{}
	for _, env := range s.index.envIDs(ctx) {
		doc, latest, err := s.index.state(ctx, env)
		if err != nil {
			continue
		}
		project := s.projectOf(ctx, env)
		byBackend := map[string]int{} // backend → running services
		states := map[domain.DeploymentState]int{}
		builds := 0
		for id, r := range doc.Resources {
			if r == nil || !deployable(r.Kind) {
				continue
			}
			key := env + "/" + id
			seen[key] = true
			d := latest[id]
			if d == nil {
				continue
			}
			states[deploy.StateOf(d)]++
			if d.State == domain.DeployBuilding {
				builds++
			}
			if d.State == domain.DeployActive || d.State == domain.DeploySleeping {
				live[key] = d.Revision
			}
			if rev, ok := live[key]; ok {
				pt("deployment_revision", map[string]string{telemetry.KeyService: id, telemetry.KeyEnvironment: env, telemetry.KeyProject: project}, float64(rev))
			}
			if running(d) {
				st, _, _ := s.obs.live.Resource(id, maxAge, now)
				byBackend[st.Backend]++
			}
		}
		at := func(extra ...string) map[string]string {
			lb := map[string]string{telemetry.KeyEnvironment: env, telemetry.KeyProject: project}
			for i := 0; i+1 < len(extra); i += 2 {
				lb[extra[i]] = extra[i+1]
			}
			return lb
		}
		for b, n := range byBackend {
			pt("services_running", at("backend", b), float64(n))
		}
		for st, n := range states {
			pt("deployments", at("state", string(st)), float64(n))
		}
		pt("builds_active", at(), float64(builds))
	}
	for key := range live {
		if !seen[key] {
			delete(live, key) // the service is gone
		}
	}
	if s.sandboxes != nil {
		if boxes, snaps, err := s.sandboxes.Counts(ctx); err == nil {
			for _, c := range boxes {
				pt("sandboxes", map[string]string{telemetry.KeyEnvironment: c.EnvironmentID, telemetry.KeyProject: c.ProjectID, "state": c.State}, float64(c.N))
			}
			for _, c := range snaps {
				lb := map[string]string{telemetry.KeyEnvironment: c.EnvironmentID, telemetry.KeyProject: c.ProjectID}
				pt("sandbox_snapshots", lb, float64(c.N))
				pt("sandbox_snapshot_bytes", lb, float64(c.Bytes))
			}
		}
	}
	for _, c := range s.cacheClients(ctx, "") {
		cctx, cancel := context.WithTimeout(ctx, setCacheUsageTimeout.Get(s.cfg, config.Instance))
		res, err := c.c.Usage(cctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: &buildcachev1.Scope{}}))
		cancel()
		if err == nil {
			pt("build_cache_bytes", map[string]string{"instance": c.v.ID}, float64(res.Msg.Bytes))
		}
	}
	return out
}

// volumeMetrics writes what a volume usage refresh measured: volume_used, and
// for sized volumes volume_size and volume_percent (service is the volume).
func (s *Server) volumeMetrics(project, env string, doc *domain.Document, got map[string]volUsage) {
	ms := time.Now().UnixMilli()
	var pts []*telemetryv1.MetricPoint
	for id, u := range got {
		r := doc.Resources[id]
		if r == nil || u.state != usageMeasured {
			continue
		}
		lb := map[string]string{telemetry.KeyService: id, telemetry.KeyEnvironment: env, telemetry.KeyProject: project}
		pt := func(name string, v float64) {
			pts = append(pts, &telemetryv1.MetricPoint{Name: name, Labels: lb, TimeMs: ms, Value: v})
		}
		pt("volume_used", float64(u.used))
		if size := volumeCapacity(doc, r); size > 0 {
			pt("volume_size", float64(size))
			pt("volume_percent", float64(u.used)/float64(size)*100)
		}
	}
	s.obs.pipe.Metrics(pts...)
}
