package otlp

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/netx"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var (
	setEnabled = config.NewBool("telemetry.otlp.enabled", true,
		config.Desc("OTLP receiver", "Accept OpenTelemetry logs, metrics and traces from workloads (OTLP over gRPC and HTTP). Workloads get OTEL_* variables pointing here."),
		config.NeedsRestart())
	setGRPCListen = config.NewString("telemetry.otlp.grpc_listen", ":4317",
		config.Desc("OTLP gRPC address", "Where the receiver listens for OTLP over gRPC (host:port). Both ports also accept the other protocol. Empty turns gRPC off."),
		config.NeedsRestart())
	setHTTPListen = config.NewString("telemetry.otlp.http_listen", ":4318",
		config.Desc("OTLP HTTP address", "Where the receiver listens for OTLP over HTTP (host:port; /v1/traces, /v1/logs, /v1/metrics). Empty turns HTTP off."),
		config.NeedsRestart())
	setMaxBody = config.NewInt("telemetry.otlp.max_body", 8<<20,
		config.Desc("Largest OTLP request", "Bigger requests (after decompression) are refused with 413 / RESOURCE_EXHAUSTED; SDKs then split their batches."),
		config.UnitOf("bytes"), config.Range(64<<10, 1<<30), config.NeedsRestart(), config.IsAdvanced())
	setRate = config.NewFloat("telemetry.otlp.rate_limit", 2000,
		config.Desc("OTLP spans and points per second per service", "Spans and metric points one service may send per second; past it requests are refused with 429 / RESOURCE_EXHAUSTED so the SDK retries later. Logs follow telemetry.logs.rate_limit. 0 turns the limit off."),
		config.Range(0, 10_000_000))
	setBurst = config.NewInt("telemetry.otlp.burst", 20000,
		config.Desc("OTLP burst per service", "Spans and points a service may send at once above telemetry.otlp.rate_limit."),
		config.Range(1, 100_000_000), config.IsAdvanced())
	setMaxAttrs = config.NewInt("telemetry.otlp.max_attributes", 64,
		config.Desc("Attributes kept per record", "Attributes past this on a log record, span or span event are dropped."),
		config.Range(1, 1024), config.IsAdvanced())
	setMaxValue = config.NewInt("telemetry.otlp.max_value_length", 4096,
		config.Desc("Longest attribute value", "Longer log bodies, span names and attribute values are cut."),
		config.UnitOf("bytes"), config.Range(64, 1<<20), config.IsAdvanced())
	setMetricLabels = config.NewInt("telemetry.otlp.metric_labels", 10,
		config.Desc("Labels kept per metric point", "Data point attributes kept as metric labels, so a request path or user id cannot explode the metric store. Kild's own labels are always kept."),
		config.Range(0, 64), config.IsAdvanced())
)

// Sink is where converted records go: core/telemetry's Pipeline.
type Sink interface {
	Log(r *telemetryv1.LogRecord) bool
	Metrics(pts ...*telemetryv1.MetricPoint)
	Spans(sp ...*telemetryv1.Span)
}

// ReceiverStats are counters since start.
type ReceiverStats struct {
	Requests, Unauthorized, Limited, Rejected uint64
	Logs, Points, Spans                       uint64
	GRPC, HTTP                                string // listening addresses ("" = off)
	LastError                                 string
}

// Receiver serves OTLP. Set the fields, then Run.
type Receiver struct {
	Sink   Sink
	Config *config.Resolver
	Logger *slog.Logger
	Key    func() []byte                             // the ingest token key
	Check  func(ctx context.Context, c Claims) error // optional: refuse tokens of deleted services
	// Exceptions gets the errors found in logs and spans, whole and not redacted (optional; must not block).
	Exceptions func(...Exception)

	mu                                                   sync.Mutex
	buckets                                              map[string]*bucket
	stats                                                ReceiverStats
	reqs, unauth, limited, rejected, logs, points, spans atomic.Uint64
}

type bucket struct {
	tokens float64
	at     time.Time
}

// Stats returns the counters.
func (r *Receiver) Stats() ReceiverStats {
	r.mu.Lock()
	s := r.stats
	r.mu.Unlock()
	s.Requests, s.Unauthorized, s.Limited, s.Rejected = r.reqs.Load(), r.unauth.Load(), r.limited.Load(), r.rejected.Load()
	s.Logs, s.Points, s.Spans = r.logs.Load(), r.points.Load(), r.spans.Load()
	return s
}

func (r *Receiver) limits() Limits {
	return Limits{MaxAttributes: setMaxAttrs.Get(r.Config, config.Instance), MaxValueLen: setMaxValue.Get(r.Config, config.Instance),
		MetricLabels: setMetricLabels.Get(r.Config, config.Instance)}
}

// HTTPPort is the configured OTLP/HTTP port (0 when off), for the injected endpoint.
func HTTPPort(cfg *config.Resolver) int {
	_, p, err := net.SplitHostPort(setHTTPListen.Get(cfg, config.Instance))
	if err != nil || !setEnabled.Get(cfg, config.Instance) {
		return 0
	}
	n, _ := strconv.Atoi(p)
	return n
}

// Port is the HTTP port workloads send to: the bound one while listening
// (so telemetry.otlp.http_listen may use port 0), else the configured one.
func (r *Receiver) Port() int {
	r.mu.Lock()
	addr := r.stats.HTTP
	r.mu.Unlock()
	if _, p, err := net.SplitHostPort(addr); err == nil && setEnabled.Get(r.Config, config.Instance) {
		n, _ := strconv.Atoi(p)
		return n
	}
	return HTTPPort(r.Config)
}

// Run listens until ctx ends. A listener that cannot start is logged with
// the fix and left off; the rest of Kild keeps running.
func (r *Receiver) Run(ctx context.Context) {
	if r.Logger == nil {
		r.Logger = slog.Default()
	}
	r.Logger = r.Logger.With("area", "otlp")
	r.buckets = map[string]*bucket{}
	if !setEnabled.Get(r.Config, config.Instance) {
		return
	}
	maxBody := setMaxBody.Get(r.Config, config.Instance)
	gs := grpc.NewServer(grpc.MaxRecvMsgSize(maxBody))
	coltracepb.RegisterTraceServiceServer(gs, traceSvc{r: r})
	collogspb.RegisterLogsServiceServer(gs, logsSvc{r: r})
	colmetricspb.RegisterMetricsServiceServer(gs, metricsSvc{r: r})
	httpH := r.httpHandler(maxBody)
	// Both ports take both protocols: gRPC is HTTP/2 with content-type application/grpc.
	both := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor == 2 && strings.HasPrefix(req.Header.Get("Content-Type"), "application/grpc") {
			gs.ServeHTTP(w, req)
			return
		}
		httpH.ServeHTTP(w, req)
	})
	var wg sync.WaitGroup
	var servers []*http.Server
	for _, l := range []struct{ name, addr string }{{"gRPC", setGRPCListen.Get(r.Config, config.Instance)}, {"HTTP", setHTTPListen.Get(r.Config, config.Instance)}} {
		if l.addr == "" {
			continue
		}
		ln, err := netx.Listen("tcp", l.addr)
		if err != nil {
			msg := fmt.Sprintf("the OTLP %s receiver could not listen on %s: %v. Another program (an OpenTelemetry Collector?) may hold the port: stop it, or set telemetry.otlp.%s_listen to a free address and restart Kild", l.name, l.addr, err, strings.ToLower(l.name))
			r.Logger.Error(msg)
			r.mu.Lock()
			r.stats.LastError = msg
			r.mu.Unlock()
			continue
		}
		p := new(http.Protocols)
		p.SetHTTP1(true)
		p.SetUnencryptedHTTP2(true)
		srv := &http.Server{Handler: both, Protocols: p, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, srv)
		r.mu.Lock()
		if l.name == "gRPC" {
			r.stats.GRPC = ln.Addr().String()
		} else {
			r.stats.HTTP = ln.Addr().String()
		}
		r.mu.Unlock()
		r.Logger.Info("OTLP receiver listening", "protocol", l.name, "addr", ln.Addr().String())
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				r.Logger.Error("OTLP receiver stopped", "err", err)
			}
		}()
	}
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx) // shutdown errors only mean connections were cut
	}
	gs.Stop()
	wg.Wait()
}

// errAuth explains what to do about a refused token.
const errAuth = "missing or invalid Kild ingest token. Kild sets OTEL_EXPORTER_OTLP_HEADERS (authorization=Bearer kotlp1…) on every deployment: redeploy the service if it was deployed before the receiver existed, " +
	"and keep that header if you configure the SDK yourself. Tokens stop working when the service is deleted or telemetry.otlp.token_key changes"

// admit checks the token and the service's rate budget for n spans/points.
func (r *Receiver) admit(ctx context.Context, auth string, n int) (Claims, codes.Code, error) {
	r.reqs.Add(1)
	c, err := Verify(r.Key(), auth)
	if err == nil && r.Check != nil {
		err = r.Check(ctx, c)
	}
	if err != nil {
		r.unauth.Add(1)
		return c, codes.Unauthenticated, errors.New(errAuth)
	}
	rate := setRate.Get(r.Config, config.Instance)
	if rate <= 0 || n == 0 {
		return c, codes.OK, nil
	}
	burst := float64(setBurst.Get(r.Config, config.Instance))
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.buckets[c.Service]
	if b == nil {
		b = &bucket{tokens: burst, at: now}
		r.buckets[c.Service] = b
	}
	b.tokens = min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
	b.at = now
	if b.tokens < float64(n) && b.tokens < burst { // a batch larger than the burst passes when the bucket is full
		r.limited.Add(1)
		return c, codes.ResourceExhausted, fmt.Errorf("this service sent more than %g spans and metric points per second (setting telemetry.otlp.rate_limit); retry later", rate)
	}
	b.tokens -= float64(n)
	return c, codes.OK, nil
}

func (r *Receiver) traces(ctx context.Context, auth string, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, codes.Code, error) {
	n := 0
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			n += len(ss.Spans)
		}
	}
	c, code, err := r.admit(ctx, auth, n)
	if err != nil {
		return nil, code, err
	}
	if r.Exceptions != nil {
		r.Exceptions(r.limits().spanExceptions(c, req.ResourceSpans)...)
	}
	spans, bad := r.limits().Spans(c, req.ResourceSpans)
	r.Sink.Spans(spans...)
	r.spans.Add(uint64(len(spans)))
	out := &coltracepb.ExportTraceServiceResponse{}
	if bad > 0 {
		r.rejected.Add(uint64(bad))
		out.PartialSuccess = &coltracepb.ExportTracePartialSuccess{RejectedSpans: int64(bad), ErrorMessage: "spans need a 16-byte trace id, an 8-byte span id and a name"}
	}
	return out, codes.OK, nil
}

func (r *Receiver) logsIn(ctx context.Context, auth string, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, codes.Code, error) {
	c, code, err := r.admit(ctx, auth, 0) // logs are limited per replica by the pipeline
	if err != nil {
		return nil, code, err
	}
	if r.Exceptions != nil {
		r.Exceptions(logExceptions(c, req.ResourceLogs)...)
	}
	recs := r.limits().Logs(c, req.ResourceLogs)
	dropped := 0
	for _, rec := range recs {
		if !r.Sink.Log(rec) {
			dropped++
		}
	}
	r.logs.Add(uint64(len(recs) - dropped))
	out := &collogspb.ExportLogsServiceResponse{}
	if dropped > 0 {
		r.rejected.Add(uint64(dropped))
		out.PartialSuccess = &collogspb.ExportLogsPartialSuccess{RejectedLogRecords: int64(dropped), ErrorMessage: "rate limited (setting telemetry.logs.rate_limit)"}
	}
	return out, codes.OK, nil
}

func (r *Receiver) metricsIn(ctx context.Context, auth string, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, codes.Code, error) {
	c, code, err := r.admit(ctx, auth, countPoints(req))
	if err != nil {
		return nil, code, err
	}
	points := r.limits().Metrics(c, req.ResourceMetrics)
	r.Sink.Metrics(points...)
	r.points.Add(uint64(len(points)))
	return &colmetricspb.ExportMetricsServiceResponse{}, codes.OK, nil
}

func countPoints(req *colmetricspb.ExportMetricsServiceRequest) int {
	n := 0
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				n += len(m.GetGauge().GetDataPoints()) + len(m.GetSum().GetDataPoints()) + len(m.GetHistogram().GetDataPoints()) +
					len(m.GetExponentialHistogram().GetDataPoints()) + len(m.GetSummary().GetDataPoints())
			}
		}
	}
	return n
}

// ---- gRPC ----

func authOf(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("authorization"); len(v) > 0 {
		return v[0]
	}
	return ""
}

type traceSvc struct {
	coltracepb.UnimplementedTraceServiceServer
	r *Receiver
}

func (s traceSvc) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	out, code, err := s.r.traces(ctx, authOf(ctx), req)
	if err != nil {
		return nil, status.Error(code, err.Error())
	}
	return out, nil
}

type logsSvc struct {
	collogspb.UnimplementedLogsServiceServer
	r *Receiver
}

func (s logsSvc) Export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	out, code, err := s.r.logsIn(ctx, authOf(ctx), req)
	if err != nil {
		return nil, status.Error(code, err.Error())
	}
	return out, nil
}

type metricsSvc struct {
	colmetricspb.UnimplementedMetricsServiceServer
	r *Receiver
}

func (s metricsSvc) Export(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	out, code, err := s.r.metricsIn(ctx, authOf(ctx), req)
	if err != nil {
		return nil, status.Error(code, err.Error())
	}
	return out, nil
}

// ---- HTTP (OTLP/HTTP: opentelemetry.io/docs/specs/otlp/#otlphttp) ----

var httpStatus = map[codes.Code]int{codes.Unauthenticated: http.StatusUnauthorized, codes.ResourceExhausted: http.StatusTooManyRequests,
	codes.InvalidArgument: http.StatusBadRequest}

func (r *Receiver) httpHandler(maxBody int) http.Handler {
	type handler func(ctx context.Context, auth string, body []byte, json bool) (proto.Message, codes.Code, error)
	decode := func(body []byte, isJSON bool, m proto.Message) error {
		if isJSON {
			b, err := hexIDsToBase64(body)
			if err != nil {
				return err
			}
			return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, m)
		}
		return proto.Unmarshal(body, m)
	}
	routes := map[string]handler{
		"/v1/traces": func(ctx context.Context, auth string, body []byte, j bool) (proto.Message, codes.Code, error) {
			req := &coltracepb.ExportTraceServiceRequest{}
			if err := decode(body, j, req); err != nil {
				return nil, codes.InvalidArgument, fmt.Errorf("not an OTLP ExportTraceServiceRequest: %w", err)
			}
			return r.traces(ctx, auth, req)
		},
		"/v1/logs": func(ctx context.Context, auth string, body []byte, j bool) (proto.Message, codes.Code, error) {
			req := &collogspb.ExportLogsServiceRequest{}
			if err := decode(body, j, req); err != nil {
				return nil, codes.InvalidArgument, fmt.Errorf("not an OTLP ExportLogsServiceRequest: %w", err)
			}
			return r.logsIn(ctx, auth, req)
		},
		"/v1/metrics": func(ctx context.Context, auth string, body []byte, j bool) (proto.Message, codes.Code, error) {
			req := &colmetricspb.ExportMetricsServiceRequest{}
			if err := decode(body, j, req); err != nil {
				return nil, codes.InvalidArgument, fmt.Errorf("not an OTLP ExportMetricsServiceRequest: %w", err)
			}
			return r.metricsIn(ctx, auth, req)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h := routes[strings.TrimSuffix(req.URL.Path, "/")]
		isJSON := strings.HasPrefix(req.Header.Get("Content-Type"), "application/json")
		fail := func(code int, msg string) {
			st := &spb.Status{Code: int32(code), Message: msg}
			if isJSON {
				w.Header().Set("Content-Type", "application/json")
				b, _ := protojson.Marshal(st)
				w.WriteHeader(code)
				_, _ = w.Write(b)
				return
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
			b, _ := proto.Marshal(st)
			w.WriteHeader(code)
			_, _ = w.Write(b)
		}
		switch {
		case h == nil:
			fail(http.StatusNotFound, req.URL.Path+" is not an OTLP endpoint: send to /v1/traces, /v1/logs or /v1/metrics (OTEL_EXPORTER_OTLP_ENDPOINT is the base address without them)")
			return
		case req.Method != http.MethodPost:
			fail(http.StatusMethodNotAllowed, "OTLP/HTTP takes POST")
			return
		case !isJSON && !strings.HasPrefix(req.Header.Get("Content-Type"), "application/x-protobuf"):
			fail(http.StatusUnsupportedMediaType, "send application/x-protobuf or application/json (OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf or http/json)")
			return
		}
		if _, err := Verify(r.Key(), req.Header.Get("Authorization")); err != nil { // before reading a stranger's body
			r.reqs.Add(1)
			r.unauth.Add(1)
			fail(http.StatusUnauthorized, errAuth)
			return
		}
		var body io.Reader = http.MaxBytesReader(w, req.Body, int64(maxBody))
		if strings.EqualFold(req.Header.Get("Content-Encoding"), "gzip") {
			gz, err := gzip.NewReader(body)
			if err != nil {
				fail(http.StatusBadRequest, "the body says gzip but is not: "+err.Error())
				return
			}
			defer func() { _ = gz.Close() }() // read side
			body = io.LimitReader(gz, int64(maxBody)+1)
		}
		raw, err := io.ReadAll(body)
		if err != nil || len(raw) > maxBody {
			fail(http.StatusRequestEntityTooLarge, fmt.Sprintf("the request is larger than %d bytes (setting telemetry.otlp.max_body): lower the SDK's batch size (OTEL_BSP_MAX_EXPORT_BATCH_SIZE)", maxBody))
			return
		}
		out, code, err := h(req.Context(), req.Header.Get("Authorization"), raw, isJSON)
		if err != nil {
			hs := httpStatus[code]
			if hs == 0 {
				hs = http.StatusInternalServerError
			}
			if hs == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			fail(hs, err.Error())
			return
		}
		var b []byte
		if isJSON {
			w.Header().Set("Content-Type", "application/json")
			b, _ = protojson.Marshal(out)
		} else {
			w.Header().Set("Content-Type", "application/x-protobuf")
			b, _ = proto.Marshal(out)
		}
		_, _ = w.Write(b)
	})
}
