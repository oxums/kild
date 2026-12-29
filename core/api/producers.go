package api

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/static"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// Ephemeral live producers. The hub runs each only while someone is
// subscribed to the topic, so an unwatched environment costs nothing.

func running(d *domain.Deployment) bool {
	return d != nil && (d.State == domain.DeployActive || deploy.StateOf(d) == domain.DeployDraining)
}

// envState is what samples are computed from: cached per environment and
// dropped on its next revision or deployment event (resourceIndex.state), so a
// tick on an unchanged environment reads no database.
func (s *Server) envState(ctx context.Context, envID string) (*domain.Document, map[string]*domain.Deployment, error) {
	return s.index.state(ctx, envID)
}

type metricsProducer struct{ s *Server }

func (p *metricsProducer) Match(topic string) bool {
	return strings.HasPrefix(topic, "env.") && strings.HasSuffix(topic, ".metrics")
}
func (p *metricsProducer) Interval() time.Duration {
	return setMetricsEvery.Get(p.s.cfg, config.Instance)
}

func (p *metricsProducer) Sample(ctx context.Context, topic string) (*domain.Event, error) {
	envID := strings.TrimSuffix(strings.TrimPrefix(topic, "env."), ".metrics")
	doc, latest, err := p.s.envState(ctx, envID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	vols := p.s.volumeUsages(envID)
	var counts map[string]functions.Count
	if p.s.fn != nil {
		counts = p.s.fn.Counts()
	}
	maxGap := 3 * p.Interval()
	var sites map[string]static.SiteRate // static sites' requests, read once for every environment watched (D307)
	out := &livev1.MetricsSample{}
	for id, r := range doc.Resources {
		if r != nil && r.Kind == domain.KindBucket {
			out.Resources = append(out.Resources, p.s.bucketMetrics(ctx, envID, id)...) // ops_buckets.go
			continue
		}
		if r == nil || !deployable(r.Kind) {
			continue
		}
		m := p.s.sampleAt(id, r, now, running(latest[id]))
		rm := liveMetrics(id, m)
		if r.Kind == domain.KindFunction {
			inv, req := p.s.obs.fnRates.at(id, counts[id], now, maxGap)
			rm.InvocationsPerSec, rm.RequestsPerSec = float32(inv), float32(req)
		}
		if r.Kind == domain.KindStatic && p.s.static != nil {
			if sites == nil {
				sites = p.s.static.Rates(ctx, p.Interval()/2)
			}
			rm.RequestsPerSec = float32(sites[envID+"/"+id].PerSec)
		}
		if r.Kind == domain.KindVM {
			rm.DiskLimitBytes = uint64(max(vmDisk(r), 0))
		}
		for _, va := range r.Volumes {
			if v := doc.Resources[va.Volume]; v != nil {
				rm.DiskLimitBytes += uint64(volumeCapacity(doc, v)) //nolint:gosec // sizes are positive
				rm.DiskUsedBytes += uint64(vols[va.Volume].used)    //nolint:gosec // sizes are positive
			}
		}
		out.Resources = append(out.Resources, rm)
	}
	out.Resources = append(out.Resources, p.s.sandboxMetrics(envID, now)...)
	return &domain.Event{Topic: topic, Kind: "metrics", SubjectID: envID, Time: now, Data: out}, nil
}

type wiresProducer struct{ s *Server }

func (p *wiresProducer) Match(topic string) bool {
	return strings.HasPrefix(topic, "env.") && strings.HasSuffix(topic, ".wires")
}
func (p *wiresProducer) Interval() time.Duration { return setWiresEvery.Get(p.s.cfg, config.Instance) }

func (p *wiresProducer) Sample(ctx context.Context, topic string) (*domain.Event, error) {
	envID := strings.TrimSuffix(strings.TrimPrefix(topic, "env."), ".wires")
	doc, latest, err := p.s.envState(ctx, envID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	pairs, err := p.s.traffic.pairs(ctx, envID, now.Add(-setTrafficTTL.Get(p.s.cfg, config.Instance)))
	if err != nil {
		return nil, err
	}
	out := &livev1.WireTraffic{}
	wires := varWires(doc)
	for _, w := range wires {
		delete(pairs, [2]string{w.A, w.B})
	}
	for k := range pairs {
		if doc.Resources[k[0]] != nil && doc.Resources[k[1]] != nil {
			wires = append(wires, WireRef{A: k[0], B: k[1]})
		}
	}
	for _, w := range wires {
		wire := &livev1.Wire{A: w.A, B: w.B}
		if ab, ba, ok := p.s.wireSample(envID, w.A, w.B, now); ok {
			wire.AToBBps, wire.BToABps = ab, ba // measured by the network component
		} else if running(latest[w.A]) && running(latest[w.B]) && !p.s.realLogs(w.A) && !p.s.realLogs(w.B) {
			wire.AToBBps, wire.BToABps = wireAt(w.A, w.B, now) // the simulation, for the fake pipeline
		}
		out.Wires = append(out.Wires, wire)
	}
	return &domain.Event{Topic: topic, Kind: "wires", SubjectID: envID, Time: now, Data: out}, nil
}

// runtimeLogProducer writes request log lines for a running fake service while its logs are watched.
type runtimeLogProducer struct{ s *Server }

func (p *runtimeLogProducer) Match(topic string) bool {
	return strings.HasPrefix(topic, "resource.") && strings.HasSuffix(topic, ".logs")
}
func (p *runtimeLogProducer) Interval() time.Duration {
	return setFakeLogEvery.Get(p.s.cfg, config.Instance)
}

var fakePaths = []string{"/", "/api/items", "/api/session", "/health", "/assets/app.js", "/api/search?q=kild"}

func (p *runtimeLogProducer) Sample(ctx context.Context, topic string) (*domain.Event, error) {
	resID := strings.TrimSuffix(strings.TrimPrefix(topic, "resource."), ".logs")
	envID, err := p.s.index.env(ctx, resID)
	if err != nil {
		return nil, nil
	}
	_, latest, err := p.s.envState(ctx, envID)
	if err != nil {
		return nil, err
	}
	d := latest[resID]
	if d == nil || d.State != domain.DeployActive || p.s.realLogs(resID) {
		return nil, nil // real workloads write their own lines
	}
	status := 200
	if rand.IntN(20) == 0 {
		status = 404
	}
	line := fmt.Sprintf(`%s "GET %s" %d %dms`, time.Now().UTC().Format(time.RFC3339), fakePaths[rand.IntN(len(fakePaths))], status, 2+rand.IntN(80))
	p.s.logs.append(resID, d.ID, "stdout", line) // publishes on the topic itself
	return nil, nil
}
