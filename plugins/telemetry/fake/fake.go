// Package fake is o/fake: an in-memory telemetry store. It keeps ingested logs
// and metric points in ring buffers, answers queries in the Kild filter syntax,
// and generates plausible app logs and smooth metric series of its own so the
// log explorer and metrics pages look alive in dev mode. Records live in memory
// only: a restart starts empty.
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/telemetry/query"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "o/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	MaxLogs                int       `json:"maxLogs"`
	MaxPoints              int       `json:"maxPoints"`
	MaxSpans               int       `json:"maxSpans"`
	RetentionHours         float64   `json:"retentionHours"`
	SyntheticLogsPerMinute float64   `json:"syntheticLogsPerMinute"`
	SyntheticServices      []string  `json:"syntheticServices"`
	DefaultLimit           int       `json:"defaultLimit"`
	MaxPointsPerSeries     int       `json:"maxPointsPerSeries"`
	TickMillis             int       `json:"tickMillis"`
	Chaos                  sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake telemetry store",
  "properties": {
    "maxLogs": {"type": "integer", "default": 20000, "minimum": 100, "maximum": 10000000, "title": "Log records kept", "x-ui": {"group": "Storage", "order": 1}},
    "maxPoints": {"type": "integer", "default": 100000, "minimum": 100, "maximum": 10000000, "title": "Metric points kept", "x-ui": {"group": "Storage", "order": 2}},
    "maxSpans": {"type": "integer", "default": 50000, "minimum": 100, "maximum": 10000000, "title": "Trace spans kept", "x-ui": {"group": "Storage", "order": 3}},
    "retentionHours": {"type": "number", "default": 168, "minimum": 0.01, "maximum": 87600, "title": "Retention", "x-ui": {"group": "Storage", "order": 3, "unit": "h"}},
    "syntheticLogsPerMinute": {"type": "number", "default": 90, "minimum": 0, "maximum": 60000, "title": "Generated log lines per minute",
      "description": "Pretend app logs, so the log explorer has something to show. 0 turns them off.", "x-ui": {"group": "Simulation", "order": 10}},
    "syntheticServices": {"type": "array", "items": {"type": "string"}, "default": ["api", "web", "worker"], "title": "Generated services",
      "description": "Services the generated logs and metrics are labelled with.", "x-ui": {"group": "Simulation", "order": 11, "widget": "tags"}},
    "defaultLimit": {"type": "integer", "default": 100, "minimum": 1, "maximum": 10000, "title": "Default search page size", "x-ui": {"group": "Queries", "order": 20, "advanced": true}},
    "maxPointsPerSeries": {"type": "integer", "default": 11000, "minimum": 10, "maximum": 1000000, "title": "Most points per series", "x-ui": {"group": "Queries", "order": 21, "advanced": true}},
    "tickMillis": {"type": "integer", "default": 250, "minimum": 10, "maximum": 10000, "title": "Simulation tick", "x-ui": {"group": "Simulation", "order": 12, "unit": "ms", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	s := &store{env: env, chaos: sim.NewChaotic(env), tails: map[chan *telemetryv1.LogRecord]*filter{}, stop: make(chan struct{})}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "telemetry", Version: "0.1.0", DisplayName: "Fake telemetry", Icon: "chart",
			Description:    "Keeps logs and metrics in memory and makes up lively ones of its own. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"telemetry": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"logs", "metrics", "traces"},
		},
		Configure: s.configure,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(telemetryv1connect.NewTelemetryServiceHandler(s, opts...))
		},
		Health: s.chaos.Health,
		Close:  s.close,
	}, nil
}

type store struct {
	telemetryv1connect.UnimplementedTelemetryServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	mu       sync.Mutex
	logs     []*telemetryv1.LogRecord // oldest first, capped at MaxLogs
	points   []*telemetryv1.MetricPoint
	spans    []*telemetryv1.Span // oldest first by arrival, capped at MaxSpans
	tails    map[chan *telemetryv1.LogRecord]*filter
	ticking  bool
	stop     chan struct{}
	stopOnce sync.Once
}

func (s *store) configure(_ context.Context, raw json.RawMessage) error {
	c, err := s.cfg.Set(raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if !s.ticking {
		s.ticking = true
		go s.tick()
	}
	s.mu.Unlock()
	s.env.Logger.Info("configured", "maxLogs", c.MaxLogs, "services", c.SyntheticServices)
	s.chaos.Apply(c.Chaos)
	return nil
}

func (s *store) close() {
	s.chaos.Stop()
	s.stopOnce.Do(func() { close(s.stop) })
}

// ---- storage ----

// shortcut: slices trimmed by copying when full, O(n) per trim; switch to a ring if maxLogs grows past ~1e6.
func trim[T any](xs []T, keep int) []T {
	if over := len(xs) - keep; over > 0 {
		return append(xs[:0:0], xs[over:]...)
	}
	return xs
}

// addLogs stores records and feeds tails. Callers hold s.mu.
func (s *store) addLogs(recs []*telemetryv1.LogRecord) {
	s.logs = trim(append(s.logs, recs...), s.cfg.Get().MaxLogs)
	for _, r := range recs {
		for ch, f := range s.tails {
			if f.MatchLog(r) {
				select {
				case ch <- r:
				default: // a slow tail misses lines rather than blocking ingestion
				}
			}
		}
	}
}

func (s *store) expire(now time.Time) {
	cutoff := now.Add(-time.Duration(s.cfg.Get().RetentionHours * float64(time.Hour))).UnixMilli()
	i := sort.Search(len(s.logs), func(i int) bool { return s.logs[i].TimeMs >= cutoff })
	s.logs = s.logs[i:]
	kept := s.points[:0]
	for _, p := range s.points {
		if p.TimeMs >= cutoff {
			kept = append(kept, p)
		}
	}
	s.points = kept
	keptSpans := s.spans[:0]
	for _, sp := range s.spans {
		if sp.StartMs >= cutoff {
			keptSpans = append(keptSpans, sp)
		}
	}
	s.spans = keptSpans
}

// ---- synthetic data ----

var (
	infoLines  = []string{"GET /api/orders 200 %dms", "POST /api/login 200 %dms", "job email.send done in %dms", "cache refreshed (%d keys)", "user %d signed in", "connected to postgres (pool %d)"}
	warnLines  = []string{"slow query took %dms", "retrying payments.internal (attempt %d)", "queue depth %d above target"}
	errorLines = []string{"upstream timed out after %dms", "connection refused (10.0.3.%d:5432)", "failed to process job %d: context deadline exceeded"}
)

func (s *store) tick() {
	carry := 0.0
	for {
		c := s.cfg.Get()
		d := time.Duration(max(10, c.TickMillis)) * time.Millisecond
		select {
		case <-s.stop:
			return
		case <-time.After(d):
		}
		now := time.Now()
		carry += c.SyntheticLogsPerMinute * d.Minutes()
		var recs []*telemetryv1.LogRecord
		for ; carry >= 1 && len(c.SyntheticServices) > 0; carry-- {
			recs = append(recs, synthetic(c.SyntheticServices[rand.IntN(len(c.SyntheticServices))], now))
		}
		s.mu.Lock()
		s.addLogs(recs)
		s.expire(now)
		s.mu.Unlock()
	}
}

func synthetic(service string, now time.Time) *telemetryv1.LogRecord {
	load := sim.Bursty(sim.Seed(service), now, 40*time.Second)
	level, lines := "info", infoLines
	switch roll := rand.Float64(); {
	case roll < 0.02+0.08*load:
		level, lines = "error", errorLines
	case roll < 0.08+0.12*load:
		level, lines = "warn", warnLines
	}
	return &telemetryv1.LogRecord{
		TimeMs: now.UnixMilli(), Level: level, Body: fmt.Sprintf(lines[rand.IntN(len(lines))], 1+rand.IntN(900)),
		Labels:     map[string]string{"service": service, "environment": "production", "replica": strconv.Itoa(rand.IntN(2))},
		Attributes: map[string]string{"user_id": strconv.Itoa(1 + rand.IntN(200))},
		TraceId:    fmt.Sprintf("%016x%016x", rand.Uint64(), rand.Uint64()),
	}
}

// syntheticValue is a smooth value for a well-known metric, or false for unknown names.
func syntheticValue(name, service string, t time.Time) (float64, bool) {
	seed := sim.Seed(service + "/" + name)
	load := sim.Bursty(sim.Seed(service), t, 40*time.Second)
	switch name {
	case "cpu":
		return 0.05 + 1.4*load, true
	case "memory":
		return (200 + 400*sim.Smooth(seed, t, 5*time.Minute)) * (1 << 20), true
	case "rps":
		return 5 + 300*load, true
	case "latency_p95":
		return 20 + 380*load*load + 10*sim.Smooth(seed, t, 20*time.Second), true
	}
	return 0, false
}

// ---- service ----

func (s *store) GetCapabilities(context.Context, *connect.Request[telemetryv1.GetCapabilitiesRequest]) (*connect.Response[telemetryv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&telemetryv1.GetCapabilitiesResponse{Capabilities: &telemetryv1.Capabilities{
		Logs: true, Metrics: true, Traces: true, MaxRetentionMs: int64(s.cfg.Get().RetentionHours * float64(time.Hour/time.Millisecond)),
		LogsRetentionMs: int64(s.cfg.Get().RetentionHours * float64(time.Hour/time.Millisecond)), MetricsRetentionMs: int64(s.cfg.Get().RetentionHours * float64(time.Hour/time.Millisecond)),
	}}), nil
}

func (s *store) Validate(_ context.Context, req *connect.Request[telemetryv1.ValidateRequest]) (*connect.Response[telemetryv1.ValidateResponse], error) {
	d := &componentv1.Diagnostics{}
	if _, err := parseFilter(req.Msg.Query); err != nil {
		var se *syntaxError
		errors.As(err, &se)
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/" + strconv.Itoa(se.Offset), Code: "syntax", Message: se.Msg})
	}
	return connect.NewResponse(&telemetryv1.ValidateResponse{Diagnostics: d}), nil
}

func badQuery(err error) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("query %w", err))
}

func (s *store) Ingest(_ context.Context, req *connect.Request[telemetryv1.IngestRequest]) (*connect.Response[telemetryv1.IngestResponse], error) {
	if len(req.Msg.Otlp) > 0 {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("raw OTLP is not supported by o/fake; send logs and metrics records"))
	}
	now := time.Now().UnixMilli()
	res := &telemetryv1.IngestResponse{}
	var logs []*telemetryv1.LogRecord
	for _, r := range req.Msg.Logs {
		if r.Body == "" && len(r.Attributes) == 0 {
			res.Rejected++
			continue
		}
		if r.TimeMs == 0 {
			r.TimeMs = now
		}
		if r.Level == "" {
			r.Level = "info"
		}
		logs = append(logs, r)
	}
	var points []*telemetryv1.MetricPoint
	for _, p := range req.Msg.Metrics {
		if p.Name == "" || math.IsNaN(p.Value) || math.IsInf(p.Value, 0) {
			res.Rejected++
			continue
		}
		if p.TimeMs == 0 {
			p.TimeMs = now
		}
		points = append(points, p)
	}
	var spans []*telemetryv1.Span
	for _, sp := range req.Msg.Spans {
		if sp.TraceId == "" || sp.SpanId == "" || sp.Name == "" {
			res.Rejected++
			continue
		}
		if sp.StartMs == 0 && sp.StartUs == 0 {
			sp.StartMs = now
		}
		if sp.StartUs == 0 {
			sp.StartUs = sp.StartMs * 1000
		}
		sp.StartMs = sp.StartUs / 1000
		spans = append(spans, sp)
	}
	sort.SliceStable(logs, func(i, j int) bool { return logs[i].TimeMs < logs[j].TimeMs })
	s.mu.Lock()
	// Keep s.logs sorted by time: late records are merged in, the common case appends.
	if len(logs) > 0 && len(s.logs) > 0 && logs[0].TimeMs < s.logs[len(s.logs)-1].TimeMs {
		merged := append(append([]*telemetryv1.LogRecord(nil), s.logs...), logs...)
		sort.SliceStable(merged, func(i, j int) bool { return merged[i].TimeMs < merged[j].TimeMs })
		s.logs = merged[:len(s.logs)]
		logs = merged[len(s.logs):]
	}
	s.addLogs(logs)
	s.points = trim(append(s.points, points...), s.cfg.Get().MaxPoints)
	s.spans = trim(append(s.spans, spans...), s.cfg.Get().MaxSpans)
	s.mu.Unlock()
	res.Accepted = uint64(len(logs) + len(points) + len(spans))
	return connect.NewResponse(res), nil
}

func (s *store) SearchLogs(_ context.Context, req *connect.Request[telemetryv1.SearchLogsRequest]) (*connect.Response[telemetryv1.SearchLogsResponse], error) {
	f, err := parseFilter(req.Msg.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	end := req.Msg.EndMs
	if end == 0 {
		end = time.Now().UnixMilli() + 1
	}
	limit := int(req.Msg.Limit)
	if limit == 0 {
		limit = s.cfg.Get().DefaultLimit
	}
	cur, err := query.ParseCursor(req.Msg.Cursor)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	s.mu.Lock()
	var matched []*telemetryv1.LogRecord
	for _, r := range s.logs {
		if r.TimeMs >= req.Msg.StartMs && r.TimeMs < end && f.MatchLog(r) {
			matched = append(matched, r)
		}
	}
	s.mu.Unlock()
	if !req.Msg.Ascending {
		for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
			matched[i], matched[j] = matched[j], matched[i]
		}
	}
	timeNs := func(r *telemetryv1.LogRecord) int64 { return r.TimeMs * 1e6 }
	page := query.After(matched, cur, req.Msg.Ascending, timeNs)
	out := &telemetryv1.SearchLogsResponse{}
	if len(page) > limit {
		page = page[:limit]
		times := make([]int64, len(page))
		for i, r := range page {
			times[i] = timeNs(r)
		}
		out.NextCursor = cur.Next(times).String()
	}
	out.Records = page
	return connect.NewResponse(out), nil
}

func (s *store) TailLogs(ctx context.Context, req *connect.Request[telemetryv1.TailLogsRequest], stream *connect.ServerStream[telemetryv1.TailLogsResponse]) error {
	f, err := parseFilter(req.Msg.Query)
	if err != nil {
		return badQuery(err)
	}
	ch := make(chan *telemetryv1.LogRecord, 512)
	s.mu.Lock()
	var back []*telemetryv1.LogRecord
	for i := len(s.logs) - 1; i >= 0 && len(back) < int(req.Msg.Backfill); i-- {
		if f.MatchLog(s.logs[i]) {
			back = append(back, s.logs[i])
		}
	}
	s.tails[ch] = f
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.tails, ch)
		s.mu.Unlock()
	}()
	for i, j := 0, len(back)-1; i < j; i, j = i+1, j-1 {
		back[i], back[j] = back[j], back[i]
	}
	if len(back) > 0 {
		if err := stream.Send(&telemetryv1.TailLogsResponse{Records: back}); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.stop:
			return nil
		case r := <-ch:
			batch := []*telemetryv1.LogRecord{r}
			for len(ch) > 0 {
				batch = append(batch, <-ch)
			}
			if err := stream.Send(&telemetryv1.TailLogsResponse{Records: batch}); err != nil {
				return err
			}
		}
	}
}

func (s *store) QueryMetrics(_ context.Context, req *connect.Request[telemetryv1.QueryMetricsRequest]) (*connect.Response[telemetryv1.QueryMetricsResponse], error) {
	f, err := parseFilter(req.Msg.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	name, terms := f.Metric()
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("query needs a metric name first, like: cpu service=api"))
	}
	start, end, step := req.Msg.StartMs, req.Msg.EndMs, req.Msg.StepMs
	if end == 0 {
		end = time.Now().UnixMilli()
	}
	if end <= start {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("end must be after start"))
	}
	if step <= 0 {
		step = max(1, (end-start)/300)
	}
	if n := (end - start) / step; n > int64(s.cfg.Get().MaxPointsPerSeries) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d points per series; raise step to at most %d points", n, s.cfg.Get().MaxPointsPerSeries))
	}
	if req.Msg.OverTime != "" || req.Msg.Aggregate != "" {
		w := req.Msg.WindowMs
		if w <= 0 {
			w = step
		}
		var raw []*telemetryv1.MetricPoint
		s.mu.Lock()
		for _, p := range s.points {
			if strings.EqualFold(p.Name, name) && p.TimeMs > start-w && p.TimeMs <= end && query.MatchLabels(terms, p.Labels) {
				raw = append(raw, p)
			}
		}
		s.mu.Unlock()
		series, err := rollupMetrics(raw, req.Msg, start, end, step)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return connect.NewResponse(&telemetryv1.QueryMetricsResponse{Series: series, Native: "fake: " + req.Msg.OverTime + "_over_time " + f.String()}), nil
	}
	start -= start % step // align buckets to step

	type bucket struct{ sum, n float64 }
	series := map[string]*telemetryv1.Series{}
	buckets := map[string]map[int64]*bucket{}
	s.mu.Lock()
	for _, p := range s.points {
		if !strings.EqualFold(p.Name, name) || p.TimeMs < start || p.TimeMs > end || !query.MatchLabels(terms, p.Labels) {
			continue
		}
		key := labelKey(p.Labels)
		if series[key] == nil {
			series[key], buckets[key] = &telemetryv1.Series{Name: p.Name, Labels: p.Labels}, map[int64]*bucket{}
		}
		t := p.TimeMs - p.TimeMs%step
		b := buckets[key][t]
		if b == nil {
			b = &bucket{}
			buckets[key][t] = b
		}
		b.sum, b.n = b.sum+p.Value, b.n+1
	}
	s.mu.Unlock()
	out := &telemetryv1.QueryMetricsResponse{}
	keys := make([]string, 0, len(series))
	for k := range series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sr := series[k]
		for t, b := range buckets[k] {
			sr.Points = append(sr.Points, &telemetryv1.Point{TimeMs: t, Value: b.sum / b.n})
		}
		sort.Slice(sr.Points, func(i, j int) bool { return sr.Points[i].TimeMs < sr.Points[j].TimeMs })
		out.Series = append(out.Series, sr)
	}
	if svc := query.LabelValue(terms, "service"); len(out.Series) == 0 && svc != "" {
		if _, known := syntheticValue(name, svc, time.Now()); known {
			sr := &telemetryv1.Series{Name: name, Labels: map[string]string{"service": svc}}
			for t := start; t <= end; t += step {
				v, _ := syntheticValue(name, svc, time.UnixMilli(t))
				sr.Points = append(sr.Points, &telemetryv1.Point{TimeMs: t, Value: v})
			}
			out.Series = append(out.Series, sr)
		}
	}
	return connect.NewResponse(out), nil
}

func labelKey(l map[string]string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k + "=" + l[k] + "\x00")
	}
	return sb.String()
}

func (s *store) GetTrace(_ context.Context, req *connect.Request[telemetryv1.GetTraceRequest]) (*connect.Response[telemetryv1.GetTraceResponse], error) {
	out := &telemetryv1.GetTraceResponse{}
	s.mu.Lock()
	for _, sp := range s.spans {
		if sp.TraceId == req.Msg.TraceId {
			out.Spans = append(out.Spans, sp)
		}
	}
	s.mu.Unlock()
	if len(out.Spans) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no trace %q (it may have expired; traces are kept %gh)", req.Msg.TraceId, s.cfg.Get().RetentionHours))
	}
	sort.SliceStable(out.Spans, func(i, j int) bool { return query.StartUs(out.Spans[i]) < query.StartUs(out.Spans[j]) })
	return connect.NewResponse(out), nil
}

func (s *store) SearchTraces(_ context.Context, req *connect.Request[telemetryv1.SearchTracesRequest]) (*connect.Response[telemetryv1.SearchTracesResponse], error) {
	m := req.Msg
	f, err := parseFilter(m.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	end := m.EndMs
	if end == 0 {
		end = time.Now().UnixMilli() + 1
	}
	limit := int(m.Limit)
	if limit == 0 {
		limit = 20
	}
	s.mu.Lock()
	byTrace := map[string][]*telemetryv1.Span{}
	hit := map[string]bool{}
	for _, sp := range s.spans {
		byTrace[sp.TraceId] = append(byTrace[sp.TraceId], sp)
		if sp.StartMs >= m.StartMs && sp.StartMs < end && (m.Service == "" || sp.Service == m.Service) &&
			sp.DurationUs >= m.MinDurationUs && (!m.ErrorsOnly || sp.Error) && f.MatchSpan(sp) {
			hit[sp.TraceId] = true
		}
	}
	s.mu.Unlock()
	out := &telemetryv1.SearchTracesResponse{}
	for id := range hit {
		out.Traces = append(out.Traces, query.Summarize(byTrace[id]))
	}
	sort.Slice(out.Traces, func(i, j int) bool {
		a, b := out.Traces[i], out.Traces[j]
		return a.StartMs > b.StartMs || (a.StartMs == b.StartMs && a.TraceId < b.TraceId)
	})
	if len(out.Traces) > limit {
		out.Traces = out.Traces[:limit]
	}
	return connect.NewResponse(out), nil
}

func (s *store) CountLogs(_ context.Context, req *connect.Request[telemetryv1.CountLogsRequest]) (*connect.Response[telemetryv1.CountLogsResponse], error) {
	f, err := parseFilter(req.Msg.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	start, end, step := req.Msg.StartMs, req.Msg.EndMs, req.Msg.StepMs
	if end == 0 {
		end = time.Now().UnixMilli() + 1
	}
	if end <= start {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("end must be after start"))
	}
	if step <= 0 {
		step = end - start
	}
	if n := (end - start) / step; n > int64(s.cfg.Get().MaxPointsPerSeries) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d buckets; raise step so there are at most %d (setting maxPointsPerSeries)", n, s.cfg.Get().MaxPointsPerSeries))
	}
	buckets := map[int64]float64{}
	out := &telemetryv1.CountLogsResponse{}
	s.mu.Lock()
	for _, r := range s.logs {
		if r.TimeMs >= start && r.TimeMs < end && f.MatchLog(r) {
			buckets[start+(r.TimeMs-start)/step*step]++
			out.Total++
		}
	}
	s.mu.Unlock()
	for t, n := range buckets {
		out.Points = append(out.Points, &telemetryv1.Point{TimeMs: t, Value: n})
	}
	sort.Slice(out.Points, func(i, j int) bool { return out.Points[i].TimeMs < out.Points[j].TimeMs })
	return connect.NewResponse(out), nil
}

func (s *store) Usage(context.Context, *connect.Request[telemetryv1.UsageRequest]) (*connect.Response[telemetryv1.UsageResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &telemetryv1.UsageResponse{Records: uint64(len(s.logs) + len(s.points) + len(s.spans)),
		RetentionMs: int64(s.cfg.Get().RetentionHours * float64(time.Hour/time.Millisecond))}
	var bytes uint64
	for _, r := range s.logs {
		bytes += uint64(64 + len(r.Body) + 32*(len(r.Labels)+len(r.Attributes))) // rough per-record size
	}
	bytes += uint64(len(s.points)) * 96
	out.BytesUsed = bytes
	if len(s.logs) > 0 {
		out.OldestRecordMs = s.logs[0].TimeMs
	}
	for _, p := range s.points {
		if out.OldestRecordMs == 0 || p.TimeMs < out.OldestRecordMs {
			out.OldestRecordMs = p.TimeMs
		}
	}
	return connect.NewResponse(out), nil
}
