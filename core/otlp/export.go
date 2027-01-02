package otlp

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/snappy"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry/otlpenc"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Exporters forward a copy of every record Kild collects (docs/09 "OpenTelemetry
// export"). One target per kind for now:
// shortcut: one OTLP, one Prometheus and one Loki endpoint per instance; make it a list (and per project) when someone needs two.
var (
	setOTLPEndpoint = config.NewString("telemetry.export.otlp.endpoint", "",
		config.Desc("Export to OTLP", "Base address of an OTLP/HTTP endpoint (a Collector, Grafana Cloud, Honeycomb…), e.g. https://otlp.example.com:4318. Kild posts to /v1/logs, /v1/metrics and /v1/traces under it. Empty turns it off."))
	setOTLPHeaders = config.NewString("telemetry.export.otlp.headers", "",
		config.Desc("OTLP export headers", "Headers sent with every OTLP export, as key=value pairs separated by commas (the OTEL_EXPORTER_OTLP_HEADERS format), e.g. x-honeycomb-team=KEY."),
		config.IsSecret())
	setOTLPSignals = config.NewString("telemetry.export.otlp.signals", "logs,metrics,traces",
		config.Desc("OTLP export signals", "Which signals go to the OTLP endpoint: any of logs, metrics, traces, comma-separated."))
	setPromURL = config.NewString("telemetry.export.prometheus.url", "",
		config.Desc("Export metrics to Prometheus", "A Prometheus remote-write URL (Prometheus with --web.enable-remote-write-receiver, Mimir, VictoriaMetrics, Grafana Cloud), e.g. http://prometheus:9090/api/v1/write. Empty turns it off."))
	setPromHeaders = config.NewString("telemetry.export.prometheus.headers", "",
		config.Desc("Prometheus export headers", "Headers sent with every remote write, key=value pairs separated by commas, e.g. Authorization=Bearer TOKEN."),
		config.IsSecret())
	setLokiURL = config.NewString("telemetry.export.loki.url", "",
		config.Desc("Export logs to Loki", "Base address of Loki (or its push URL), e.g. http://loki:3100. Kild pushes to /loki/api/v1/push. Empty turns it off."))
	setLokiHeaders = config.NewString("telemetry.export.loki.headers", "",
		config.Desc("Loki export headers", "Headers sent with every push, key=value pairs separated by commas, e.g. X-Scope-OrgID=tenant1,Authorization=Basic …"),
		config.IsSecret())
	setLokiLabels = config.NewString("telemetry.export.loki.labels", "project,environment,service,level",
		config.Desc("Loki stream labels", "Record labels that become Loki stream labels; keep them few and low-cardinality."), config.IsAdvanced())
	setExportEvery = config.NewDuration("telemetry.export.interval", 5*time.Second,
		config.Desc("Export interval", "How often queued records are sent to the export targets."),
		config.UnitOf("ms"), config.Range(200, 600_000), config.IsAdvanced())
	setExportQueue = config.NewInt("telemetry.export.queue_max", 50_000,
		config.Desc("Export queue", "Records held for export between sends. Past this the oldest are dropped (counted in the export status)."),
		config.Range(100, 10_000_000), config.IsAdvanced())
	setExportTimeout = config.NewDuration("telemetry.export.timeout", 10*time.Second,
		config.Desc("Export timeout", "How long one send to an export target may take."),
		config.UnitOf("ms"), config.Range(100, 300_000), config.IsAdvanced())
	setExportRetries = config.NewInt("telemetry.export.retries", 2,
		config.Desc("Export retries", "Extra attempts for a failed send (429 and 5xx only), 1 s then 2 s… apart. A batch that still fails is dropped and counted: exports never hold up Kild's own store."),
		config.Range(0, 10), config.IsAdvanced())
)

// TargetStats is one export target's status.
type TargetStats struct {
	Target    string    `json:"target" doc:"otlp, prometheus or loki."`
	Enabled   bool      `json:"enabled"`
	Sent      uint64    `json:"sent" doc:"Records delivered."`
	Failed    uint64    `json:"failed" doc:"Records dropped after the retries failed."`
	LastError string    `json:"lastError,omitempty"`
	LastSent  time.Time `json:"lastSent,omitzero"`
}

// Exporters is a telemetry.Tap: Offer queues, Run sends.
type Exporters struct {
	Config *config.Resolver
	Logger *slog.Logger
	Client *http.Client // nil: a client with the export timeout

	mu      sync.Mutex
	logs    []*telemetryv1.LogRecord
	points  []*telemetryv1.MetricPoint
	spans   []*telemetryv1.Span
	on      bool // some target is configured (refreshed each interval)
	dropped uint64
	stats   map[string]*TargetStats
}

// Offer queues records for export. Never blocks.
func (e *Exporters) Offer(logs []*telemetryv1.LogRecord, points []*telemetryv1.MetricPoint, spans []*telemetryv1.Span) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.on {
		return
	}
	e.logs, e.points, e.spans = append(e.logs, logs...), append(e.points, points...), append(e.spans, spans...)
	if over := len(e.logs) + len(e.points) + len(e.spans) - setExportQueue.Get(e.Config, config.Instance); over > 0 {
		n := min(over, len(e.points))
		e.points = e.points[n:]
		ns := min(over-n, len(e.spans))
		e.spans = e.spans[ns:]
		e.logs = e.logs[min(over-n-ns, len(e.logs)):]
		e.dropped += uint64(over)
	}
}

// Stats returns every target's status and the records dropped from the queue.
func (e *Exporters) Stats() ([]TargetStats, uint64) {
	e.refresh()
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []TargetStats
	for _, t := range []string{"otlp", "prometheus", "loki"} {
		out = append(out, *e.stat(t))
	}
	return out, e.dropped
}

func (e *Exporters) stat(t string) *TargetStats {
	if e.stats == nil {
		e.stats = map[string]*TargetStats{}
	}
	if e.stats[t] == nil {
		e.stats[t] = &TargetStats{Target: t}
	}
	return e.stats[t]
}

func (e *Exporters) refresh() {
	c := e.Config
	e.mu.Lock() // before it reads: with an older answer written last, nothing would be exported until the next interval
	defer e.mu.Unlock()
	otlp, prom, loki := setOTLPEndpoint.Get(c, config.Instance) != "", setPromURL.Get(c, config.Instance) != "", setLokiURL.Get(c, config.Instance) != ""
	e.on = otlp || prom || loki
	e.stat("otlp").Enabled, e.stat("prometheus").Enabled, e.stat("loki").Enabled = otlp, prom, loki
	if !e.on {
		e.logs, e.points, e.spans = nil, nil, nil
	}
}

// Run sends queued records every telemetry.export.interval until ctx ends.
func (e *Exporters) Run(ctx context.Context) {
	if e.Logger == nil {
		e.Logger = slog.Default()
	}
	for {
		e.refresh()
		t := time.NewTimer(setExportEvery.Get(e.Config, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		e.Flush(ctx)
	}
}

// Flush sends what is queued to every configured target, in parallel.
func (e *Exporters) Flush(ctx context.Context) {
	e.mu.Lock()
	logs, points, spans := e.logs, e.points, e.spans
	e.logs, e.points, e.spans = nil, nil, nil
	e.mu.Unlock()
	if len(logs)+len(points)+len(spans) == 0 {
		return
	}
	c := e.Config
	type job struct {
		target string
		n      int
		send   func(context.Context) error
	}
	var jobs []job
	if base := strings.TrimRight(setOTLPEndpoint.Get(c, config.Instance), "/"); base != "" {
		h := ParseHeaders(setOTLPHeaders.Reveal(c, config.Instance))
		sig := setOTLPSignals.Get(c, config.Instance)
		if strings.Contains(sig, "logs") && len(logs) > 0 {
			jobs = append(jobs, job{"otlp", len(logs), func(ctx context.Context) error { return e.postProto(ctx, base+"/v1/logs", h, otlpenc.Logs(logs)) }})
		}
		if strings.Contains(sig, "metrics") && len(points) > 0 {
			jobs = append(jobs, job{"otlp", len(points), func(ctx context.Context) error {
				return e.postProto(ctx, base+"/v1/metrics", h, otlpenc.Metrics(points))
			}})
		}
		if strings.Contains(sig, "traces") && len(spans) > 0 {
			td, _, _ := otlpenc.Spans(spans)
			jobs = append(jobs, job{"otlp", len(spans), func(ctx context.Context) error { return e.postProto(ctx, base+"/v1/traces", h, td) }})
		}
	}
	if u := setPromURL.Get(c, config.Instance); u != "" && len(points) > 0 {
		h := ParseHeaders(setPromHeaders.Reveal(c, config.Instance))
		jobs = append(jobs, job{"prometheus", len(points), func(ctx context.Context) error {
			h2 := http.Header{"Content-Encoding": {"snappy"}, "X-Prometheus-Remote-Write-Version": {"0.1.0"}}
			for k, v := range h {
				h2[k] = v
			}
			return e.post(ctx, u, "application/x-protobuf", h2, snappy.Encode(nil, RemoteWrite(points)))
		}})
	}
	if u := strings.TrimRight(setLokiURL.Get(c, config.Instance), "/"); u != "" && len(logs) > 0 {
		if !strings.HasSuffix(u, "/push") {
			u += "/loki/api/v1/push"
		}
		h := ParseHeaders(setLokiHeaders.Reveal(c, config.Instance))
		body := LokiPush(logs, strings.Split(setLokiLabels.Get(c, config.Instance), ","))
		jobs = append(jobs, job{"loki", len(logs), func(ctx context.Context) error { return e.post(ctx, u, "application/json", h, body) }})
	}
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := e.retry(ctx, j.send)
			e.mu.Lock()
			st := e.stat(j.target)
			if err != nil {
				st.Failed += uint64(j.n)
				if st.LastError != err.Error() {
					e.Logger.Warn("telemetry export failed; the batch was dropped", "target", j.target, "records", j.n, "err", err)
				}
				st.LastError = err.Error()
			} else {
				st.Sent += uint64(j.n)
				st.LastError, st.LastSent = "", time.Now()
			}
			e.mu.Unlock()
		}()
	}
	wg.Wait()
}

type retryable struct{ error }

func (e *Exporters) retry(ctx context.Context, send func(context.Context) error) error {
	n := setExportRetries.Get(e.Config, config.Instance)
	wait := time.Second
	for i := 0; ; i++ {
		err := send(ctx)
		var r retryable
		if err == nil || i >= n || !errors.As(err, &r) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait *= 2
	}
}

func (e *Exporters) postProto(ctx context.Context, u string, h http.Header, m proto.Message) error {
	b, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(b)
	_ = w.Close() // writes to memory
	h2 := http.Header{"Content-Encoding": {"gzip"}}
	for k, v := range h {
		h2[k] = v
	}
	return e.post(ctx, u, "application/x-protobuf", h2, gz.Bytes())
}

func (e *Exporters) post(ctx context.Context, u, ctype string, h http.Header, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, setExportTimeout.Get(e.Config, config.Instance))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s is not a valid address: %w", u, err)
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("User-Agent", "kild")
	c := e.Client
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		return retryable{fmt.Errorf("%s: %w (check the address and that this server can reach it)", u, err)}
	}
	defer func() { _ = res.Body.Close() }() // read side
	if res.StatusCode/100 == 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	err = fmt.Errorf("%s answered %s: %s", u, res.Status, strings.TrimSpace(string(msg)))
	switch {
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w (check the headers setting: the endpoint refused the credentials)", err)
	case res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500:
		return retryable{err}
	}
	return err
}

// ParseHeaders reads "k=v,k2=v2" (OTEL_EXPORTER_OTLP_HEADERS format; values may be URL-encoded).
func ParseHeaders(s string) http.Header {
	h := http.Header{}
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if k = strings.TrimSpace(k); !ok || k == "" {
			continue
		}
		if dv, err := url.QueryUnescape(strings.TrimSpace(v)); err == nil {
			v = dv
		}
		h.Set(k, strings.TrimSpace(v))
	}
	return h
}

// RemoteWrite encodes points as a Prometheus remote-write WriteRequest
// (prometheus/prompb: timeseries=1{labels=1{name=1,value=2}, samples=2{value=1,timestamp=2}}),
// one series per name and label set, labels sorted by name.
func RemoteWrite(points []*telemetryv1.MetricPoint) []byte {
	type series struct {
		labels  [][2]string
		samples []*telemetryv1.MetricPoint
	}
	byKey := map[string]*series{}
	var order []string
	for _, p := range points {
		if math.IsNaN(p.Value) {
			continue
		}
		lbs := [][2]string{{"__name__", promName(p.Name)}}
		for k, v := range p.Labels {
			if v != "" {
				lbs = append(lbs, [2]string{promName(k), v})
			}
		}
		sort.Slice(lbs, func(i, j int) bool { return lbs[i][0] < lbs[j][0] })
		var kb strings.Builder
		for _, l := range lbs {
			kb.WriteString(l[0] + "\x00" + l[1] + "\x00")
		}
		k := kb.String()
		if byKey[k] == nil {
			byKey[k] = &series{labels: lbs}
			order = append(order, k)
		}
		byKey[k].samples = append(byKey[k].samples, p)
	}
	var out []byte
	for _, k := range order {
		s := byKey[k]
		sort.Slice(s.samples, func(i, j int) bool { return s.samples[i].TimeMs < s.samples[j].TimeMs })
		var ts []byte
		for _, l := range s.labels {
			var lb []byte
			lb = protowire.AppendTag(lb, 1, protowire.BytesType)
			lb = protowire.AppendString(lb, l[0])
			lb = protowire.AppendTag(lb, 2, protowire.BytesType)
			lb = protowire.AppendString(lb, l[1])
			ts = protowire.AppendTag(ts, 1, protowire.BytesType)
			ts = protowire.AppendBytes(ts, lb)
		}
		for _, p := range s.samples {
			var sm []byte
			sm = protowire.AppendTag(sm, 1, protowire.Fixed64Type)
			sm = protowire.AppendFixed64(sm, math.Float64bits(p.Value))
			sm = protowire.AppendTag(sm, 2, protowire.VarintType)
			sm = protowire.AppendVarint(sm, uint64(p.TimeMs))
			ts = protowire.AppendTag(ts, 2, protowire.BytesType)
			ts = protowire.AppendBytes(ts, sm)
		}
		out = protowire.AppendTag(out, 1, protowire.BytesType)
		out = protowire.AppendBytes(out, ts)
	}
	return out
}

func promName(n string) string {
	b := []byte(n)
	for i, c := range b {
		ok := c == '_' || c == ':' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' && i > 0
		if !ok {
			b[i] = '_'
		}
	}
	return string(b)
}

// LokiPush encodes logs as a Loki push request (JSON), one stream per label set.
func LokiPush(logs []*telemetryv1.LogRecord, labelKeys []string) []byte {
	type stream struct {
		Stream map[string]string `json:"stream"`
		Values [][2]string       `json:"values"`
	}
	byKey := map[string]*stream{}
	var order []string
	logs = append([]*telemetryv1.LogRecord(nil), logs...)
	sort.SliceStable(logs, func(i, j int) bool { return logs[i].TimeMs < logs[j].TimeMs }) // Loki wants each stream in time order
	for _, r := range logs {
		lb := map[string]string{}
		var kb strings.Builder
		for _, k := range labelKeys {
			k = strings.TrimSpace(k)
			v := r.Labels[k]
			if k == "level" {
				v = r.Level
			}
			if k != "" && v != "" {
				lb[k] = v
				kb.WriteString(k + "=" + v + "\x00")
			}
		}
		if len(lb) == 0 {
			lb["job"] = "kild"
		}
		k := kb.String()
		if byKey[k] == nil {
			byKey[k] = &stream{Stream: lb}
			order = append(order, k)
		}
		line := r.Body
		if r.TraceId != "" {
			line += " trace_id=" + r.TraceId
		}
		byKey[k].Values = append(byKey[k].Values, [2]string{strconv.FormatInt(r.TimeMs*1e6, 10), line})
	}
	out := struct {
		Streams []*stream `json:"streams"`
	}{}
	for _, k := range order {
		out.Streams = append(out.Streams, byKey[k])
	}
	b, _ := json.Marshal(out)
	return b
}
