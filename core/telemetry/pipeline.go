// Package telemetry is the core side of observability (docs/09): it collects
// workload logs and stats from container backends, access logs from routers,
// and ships every record, tagged and rate-limited, to the active telemetry
// store (o/*) through kild.telemetry.v1 Ingest.
//
// The pieces:
//   - Pipeline: an in-memory batch queue in front of Ingest, with a per-replica
//     token bucket and a bounded buffer that rides out store restarts.
//   - Collector: level-triggered discovery of running workloads (container
//     List, by label) and router instances; one log follower per workload, one
//     Stats stream per backend, one AccessLogs stream per router.
//   - Live: the latest stats per resource, for the canvas sparklines.
//   - cgroup: cgroup v2 and net/dev readers for container backends' Stats.
package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

// Workload labels (container WorkloadSpec.labels) the deploy engine sets and
// the collector reads.
const (
	LabelProject     = "kild.project"
	LabelEnvironment = "kild.environment"
	LabelResource    = "kild.resource"
	LabelDeployment  = "kild.deployment"
	LabelReplica     = "kild.replica"
)

// Record labels in the telemetry store (LogRecord.labels, MetricPoint.labels).
// `service` is the resource id: ids are stable across renames and environments.
const (
	KeyProject     = "project"
	KeyEnvironment = "environment"
	KeyService     = "service"
	KeyDeployment  = "deployment"
	KeyReplica     = "replica"
	KeyStream      = "stream"
	AttrSeq        = "kild.seq" // the per-resource log seq (microseconds), so history keeps its seq
)

var (
	setFlushEvery = config.NewDuration("telemetry.pipeline.flush_interval", time.Second,
		config.Desc("Telemetry flush interval", "How often collected logs and metrics are sent to the telemetry store in one batch."),
		config.UnitOf("ms"), config.Range(50, 60_000), config.IsAdvanced())
	setBatchMax = config.NewInt("telemetry.pipeline.batch_max", 5000,
		config.Desc("Telemetry batch size", "Most records sent in one Ingest call; a fuller queue is sent right away."),
		config.Range(1, 1_000_000), config.IsAdvanced())
	setBufferMax = config.NewInt("telemetry.pipeline.buffer_max", 100_000,
		config.Desc("Telemetry buffer", "Records held in memory while the telemetry store is unreachable. Past this the oldest are dropped (and counted)."),
		config.Range(100, 10_000_000), config.IsAdvanced())
	setIngestTimeout = config.NewDuration("telemetry.pipeline.ingest_timeout", 10*time.Second,
		config.Desc("Telemetry ingest timeout", "How long one Ingest call to the telemetry store may take."),
		config.UnitOf("ms"), config.Range(100, 300_000), config.IsAdvanced())
	setRate = config.NewFloat("telemetry.logs.rate_limit", 500,
		config.Desc("Log lines per second per replica", "Lines a single replica may send to the log store per second, so one noisy app cannot fill the disk. Extra lines are dropped and counted in a system line. 0 turns the limit off."),
		config.Range(0, 1_000_000))
	setBurst = config.NewInt("telemetry.logs.burst", 5000,
		config.Desc("Log burst per replica", "Lines a replica may send at once above telemetry.logs.rate_limit before it is limited."),
		config.Range(1, 10_000_000), config.IsAdvanced())
)

// Ingester is where batches go: the active store's client, or false when none
// is serving (records are then buffered).
type Ingester func() (telemetryv1connect.TelemetryServiceClient, bool)

// PipelineStats are counters since start.
type PipelineStats struct {
	Sent, Rejected, Dropped, RateLimited, Failures uint64
	Buffered                                       int
	LastError                                      string
}

// Pipeline batches records to the store. Safe for concurrent use.
type Pipeline struct {
	cfg    *config.Resolver
	log    *slog.Logger
	ingest Ingester
	now    func() time.Time

	mu      sync.Mutex
	logs    []*telemetryv1.LogRecord
	points  []*telemetryv1.MetricPoint
	spans   []*telemetryv1.Span
	buckets map[string]*bucket
	req     requests
	// Tap sees every record queued (after rate limiting), for exporters
	// (core/otlp). It must not block. Set before Run.
	Tap Tap
	// Analytics sees every record before rate limiting (core/analytics,
	// D202). It must not block. Set before Run.
	Analytics func(*telemetryv1.LogRecord)
	// LogMetrics sees every record before rate limiting (core/queries, D213). It must not block. Set before Run.
	LogMetrics func(*telemetryv1.LogRecord)
	stats      PipelineStats
	wake       chan struct{}
}

// NewPipeline builds a Pipeline; call Run to start sending.
func NewPipeline(cfg *config.Resolver, log *slog.Logger, ingest Ingester) *Pipeline {
	if log == nil {
		log = slog.Default()
	}
	return &Pipeline{cfg: cfg, log: log.With("area", "telemetry"), ingest: ingest, now: time.Now,
		buckets: map[string]*bucket{}, wake: make(chan struct{}, 1)}
}

type bucket struct {
	tokens  float64
	at      time.Time
	dropped uint64 // since the last notice
	labels  map[string]string
}

// Tap receives records as they are queued.
type Tap interface {
	Offer(logs []*telemetryv1.LogRecord, points []*telemetryv1.MetricPoint, spans []*telemetryv1.Span)
}

// Spans queues trace spans (never rate limited, like metrics; the OTLP
// receiver bounds them per request).
func (p *Pipeline) Spans(sp ...*telemetryv1.Span) {
	if len(sp) == 0 {
		return
	}
	if p.Tap != nil {
		p.Tap.Offer(nil, nil, sp)
	}
	p.mu.Lock()
	p.spans = append(p.spans, sp...)
	p.trim()
	full := p.queued() >= setBatchMax.Get(p.cfg, config.Instance)
	p.mu.Unlock()
	if full {
		p.poke()
	}
}

// Own queues what only Kild's own store is to have: no exporter, log metric or analytics sees it, and it
// has no rate limit, because Kild itself writes it.
func (p *Pipeline) Own(logs []*telemetryv1.LogRecord, sp []*telemetryv1.Span) {
	p.mu.Lock()
	p.logs, p.spans = append(p.logs, logs...), append(p.spans, sp...)
	p.trim()
	full := p.queued() >= setBatchMax.Get(p.cfg, config.Instance)
	p.mu.Unlock()
	if full {
		p.poke()
	}
}

func (p *Pipeline) queued() int { return len(p.logs) + len(p.points) + len(p.spans) }

// Log queues a record. Records of one replica past its rate limit are dropped;
// the next allowed record is preceded by a system line saying how many.
func (p *Pipeline) Log(r *telemetryv1.LogRecord) bool {
	rate := setRate.Get(p.cfg, config.Instance)
	burst := float64(setBurst.Get(p.cfg, config.Instance))
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observe(r) // every request counts, even one whose line is rate limited
	if p.Analytics != nil {
		p.Analytics(r)
	}
	if p.LogMetrics != nil {
		p.LogMetrics(r)
	}
	if rate > 0 {
		key := r.Labels[KeyService] + "/" + r.Labels[KeyReplica]
		now := p.now()
		b := p.buckets[key]
		if b == nil {
			b = &bucket{tokens: burst, at: now}
			p.buckets[key] = b
		}
		b.tokens = min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
		b.at = now
		if b.tokens < 1 {
			b.dropped++
			b.labels = r.Labels
			p.stats.RateLimited++
			return false
		}
		b.tokens--
		if b.dropped > 0 {
			lb := make(map[string]string, len(b.labels))
			for k, v := range b.labels {
				lb[k] = v
			}
			lb[KeyStream] = "system"
			p.push(&telemetryv1.LogRecord{TimeMs: r.TimeMs, Level: "warn", Labels: lb,
				Body: fmt.Sprintf("Kild dropped %d log lines from this replica: it logged faster than %g lines/s (setting telemetry.logs.rate_limit).", b.dropped, rate)})
			b.dropped = 0
		}
	}
	p.push(r)
	return true
}

// Metrics queues metric points (never rate limited: their rate is set by the collector).
func (p *Pipeline) Metrics(pts ...*telemetryv1.MetricPoint) {
	if len(pts) == 0 {
		return
	}
	if p.Tap != nil {
		p.Tap.Offer(nil, pts, nil)
	}
	p.mu.Lock()
	p.points = append(p.points, pts...)
	p.trim()
	full := p.queued() >= setBatchMax.Get(p.cfg, config.Instance)
	p.mu.Unlock()
	if full {
		p.poke()
	}
}

// push appends a log record. Callers hold p.mu.
func (p *Pipeline) push(r *telemetryv1.LogRecord) {
	if p.Tap != nil {
		p.Tap.Offer([]*telemetryv1.LogRecord{r}, nil, nil)
	}
	p.logs = append(p.logs, r)
	p.trim()
	if p.queued() >= setBatchMax.Get(p.cfg, config.Instance) {
		p.poke()
	}
}

func (p *Pipeline) poke() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// trim drops the oldest records past the buffer cap. Callers hold p.mu.
func (p *Pipeline) trim() {
	max := setBufferMax.Get(p.cfg, config.Instance)
	if over := p.queued() - max; over > 0 {
		// Metrics are cheaper to lose than spans, spans than logs: drop the oldest points first.
		n := min(over, len(p.points))
		p.points = append(p.points[:0:0], p.points[n:]...)
		ns := min(over-n, len(p.spans))
		p.spans = append(p.spans[:0:0], p.spans[ns:]...)
		if m := over - n - ns; m > 0 {
			p.logs = append(p.logs[:0:0], p.logs[m:]...)
		}
		p.stats.Dropped += uint64(over)
	}
}

// Stats returns the counters.
func (p *Pipeline) Stats() PipelineStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stats
	s.Buffered = p.queued()
	return s
}

// Run sends batches until ctx ends, then makes one last attempt.
func (p *Pipeline) Run(ctx context.Context) {
	for {
		t := time.NewTimer(setFlushEvery.Get(p.cfg, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			p.Last()
			return
		case <-t.C:
		case <-p.wake:
			t.Stop()
		}
		p.flushRequests(false)
		p.Flush(ctx)
	}
}

// Last makes one last attempt, also after Run has ended: what stops after it still has something to say.
func (p *Pipeline) Last() {
	ctx, cancel := context.WithTimeout(context.Background(), setIngestTimeout.Get(p.cfg, config.Instance))
	defer cancel()
	p.flushRequests(true)
	p.Flush(ctx)
}

// Flush sends everything queued, a batch at a time. Records stay queued when
// the store is missing or fails, and are retried on the next flush.
func (p *Pipeline) Flush(ctx context.Context) {
	for {
		c, ok := p.ingest()
		if !ok {
			return
		}
		max := setBatchMax.Get(p.cfg, config.Instance)
		p.mu.Lock()
		nl := min(len(p.logs), max)
		np := min(len(p.points), max-nl)
		ns := min(len(p.spans), max-nl-np)
		if nl+np+ns == 0 {
			p.mu.Unlock()
			return
		}
		req := &telemetryv1.IngestRequest{Logs: p.logs[:nl:nl], Metrics: p.points[:np:np], Spans: p.spans[:ns:ns]}
		p.mu.Unlock()

		cctx, cancel := context.WithTimeout(ctx, setIngestTimeout.Get(p.cfg, config.Instance))
		res, err := c.Ingest(cctx, connect.NewRequest(req))
		cancel()
		p.mu.Lock()
		if err != nil {
			p.stats.Failures++
			msg := fmt.Sprintf("sending %d records to the telemetry store failed: %v; they stay buffered and are retried every telemetry.pipeline.flush_interval", nl+np+ns, err)
			if p.stats.LastError != msg {
				p.log.Warn(msg)
			}
			p.stats.LastError = msg
			p.mu.Unlock()
			return
		}
		// Only what was sent leaves the queue: records trimmed meanwhile shift the front.
		p.logs = dropFront(p.logs, req.Logs)
		p.points = dropFront(p.points, req.Metrics)
		p.spans = dropFront(p.spans, req.Spans)
		p.stats.Sent += res.Msg.Accepted
		p.stats.Rejected += res.Msg.Rejected
		p.stats.LastError = ""
		p.mu.Unlock()
		if nl+np+ns < max {
			return
		}
	}
}

// dropFront removes sent from the front of q, if trim has not already dropped them.
func dropFront[T comparable](q, sent []T) []T {
	if len(sent) == 0 {
		return q
	}
	last := sent[len(sent)-1]
	for i, x := range q {
		if x == last {
			return append(q[:0:0], q[i+1:]...)
		}
	}
	return q // every sent record was already trimmed
}
