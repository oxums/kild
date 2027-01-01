package api

// P2 observability (OXU-643, obs agent): the OTLP receiver and exporters
// (core/otlp), traces, project-wide telemetry queries for dashboards, and the
// monitors service (core/monitors; endpoints in ops_monitors*.go).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/otlp"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/telemetry/ql"
	"github.com/lu2000luk/kild/core/telemetry/query"
	"github.com/lu2000luk/kild/core/workflows"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var (
	setTokenKey = config.NewString("telemetry.otlp.token_key", "",
		config.Desc("OTLP ingest token key", "Signs the ingest tokens workloads send with their telemetry. Generated on first start. Changing it revokes every token: redeploy services afterwards."),
		config.IsSecret(), config.IsAdvanced())
	setInject = config.NewBool("telemetry.otlp.inject", true,
		config.Desc("Inject OTEL_* variables", "Give every deployment OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_EXPORTER_OTLP_HEADERS, OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES, so an instrumented app reports here with no configuration. Variables you set yourself always win."),
		config.In(config.ScopeProject))
	setWorkloadEndpoint = config.NewString("telemetry.otlp.endpoint", "",
		config.Desc("OTLP address for workloads", "The OTEL_EXPORTER_OTLP_ENDPOINT workloads get. Empty: http://{gateway}:<port of telemetry.otlp.http_listen>, where {gateway} is the host's address on the environment's network. {gateway} is replaced in a custom value too."))
	setPublicEndpoint = config.NewString("telemetry.otlp.public_endpoint", "",
		config.Desc("OTLP address from outside", "The address shown for sending telemetry from your own machine as a service (Copy OTEL variables), e.g. https://otlp.example.com. Empty: this server's host with the OTLP HTTP port."))
	setTraceLimit = config.NewInt("traces.search.max", 200,
		config.Desc("Traces per search", "Most traces one search returns."), config.Range(1, 10_000), config.IsAdvanced())
	setTraceRange = config.NewDuration("traces.search.default_range", time.Hour,
		config.Desc("Default trace search range", "How far back a trace search looks when it gives no start."),
		config.UnitOf("ms"), config.Range(60_000, 30*86_400_000))
	setQuerySeries = config.NewInt("telemetry.query.max_series", 50,
		config.Desc("Series per chart", "Most lines one dashboard query returns; the rest are summed into \"other\"."), config.Range(1, 1000), config.IsAdvanced())
)

// obsP2 is the P2 observability state of the server.
type obsP2 struct {
	receiver  *otlp.Receiver
	exporters *otlp.Exporters
	monitors  *monitors.Service
	key       []byte
}

func (s *Server) initObsP2() {
	o := &obsP2{}
	s.obs2 = o
	o.exporters = &otlp.Exporters{Config: s.cfg, Logger: s.log.With("area", "export")}
	s.obs.pipe.Tap = o.exporters
	o.receiver = &otlp.Receiver{Sink: maskedSink{s.obs.pipe, s}, Config: s.cfg, Logger: s.log, Key: func() []byte { return o.key },
		Check: func(ctx context.Context, c otlp.Claims) error {
			env, err := s.index.env(ctx, c.Service)
			if err != nil || env != c.Environment {
				return errors.New("the service of this token no longer exists")
			}
			return nil
		}}
	o.monitors = &monitors.Service{Records: s.st, Config: s.cfg, Logger: s.log.With("area", "monitors"), Telemetry: monitorTelemetry{s},
		Notifier: alertNotifier{s}, Points: s.obs.pipe.Metrics,
		Publish: func(ctx context.Context, evs ...domain.Event) error { return s.bus.Publish(ctx, evs...) }}
	deploy.WorkloadEnv = s.otelEnv
}

// maskedSink masks an environment's secrets in what its services send over
// OpenTelemetry. Only the values it knows: the patterns for others cost too much
// for every attribute of every span.
type maskedSink struct {
	*telemetry.Pipeline
	s *Server
}

func (m maskedSink) Log(r *telemetryv1.LogRecord) bool {
	k := m.s.redactorOf(r.Labels[telemetry.KeyEnvironment])
	r.Body, _ = k.known(r.Body)
	k.knownIn(r.Attributes)
	return m.Pipeline.Log(r)
}

func (m maskedSink) Spans(spans ...*telemetryv1.Span) {
	for _, sp := range spans {
		k := m.s.redactorOf(sp.Labels[telemetry.KeyEnvironment])
		sp.Name, _ = k.known(sp.Name)
		sp.StatusMessage, _ = k.known(sp.StatusMessage)
		k.knownIn(sp.Attributes)
		k.knownIn(sp.Resource)
		for _, e := range sp.Events {
			e.Name, _ = k.known(e.Name)
			k.knownIn(e.Attributes)
		}
	}
	m.Pipeline.Spans(spans...)
}

func (r *redactor) knownIn(m map[string]string) {
	for k, v := range m {
		if masked, n := r.known(v); n > 0 {
			m[k] = masked
		}
	}
}

// tokenKey reads telemetry.otlp.token_key, generating and storing one on first start.
func (s *Server) tokenKey() []byte {
	k := setTokenKey.Reveal(s.cfg, config.Instance)
	if k == "" {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		k = hex.EncodeToString(b)
		if err := s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, setTokenKey.Key, k, "system"); err != nil {
			s.log.Warn("could not store the OTLP token key; ingest tokens will change at the next restart", "err", err)
		}
	}
	return []byte(k)
}

func (s *Server) startObsP2(ctx context.Context) {
	s.obs2.key = s.tokenKey()
	for _, run := range []func(context.Context){s.obs2.receiver.Run, s.obs2.exporters.Run, s.obs2.monitors.Run} {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); run(ctx) }()
	}
}

// otelVars are the OTEL_* variables of one workload.
func (s *Server) otelVars(projectID, envID, resID, depID, replica, endpoint string, env map[string]string) map[string]string {
	tok := otlp.Mint(s.obs2.key, otlp.Claims{Project: projectID, Environment: envID, Service: resID})
	attrs := []string{"kild.project=" + projectID, "kild.environment=" + envID, "kild.service=" + resID}
	if depID != "" {
		attrs = append(attrs, otlp.AttrDeployment+"="+depID)
	}
	if replica != "" {
		attrs = append(attrs, otlp.AttrReplica+"="+replica, "service.instance.id="+url.PathEscape(env["KILD_REPLICA_ID"]))
	}
	if n := env["KILD_ENVIRONMENT_NAME"]; n != "" {
		attrs = append(attrs, "deployment.environment.name="+url.PathEscape(n))
	}
	name := env["KILD_SERVICE_NAME"]
	if name == "" {
		name = resID
	}
	return map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint,
		"OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf",
		"OTEL_EXPORTER_OTLP_HEADERS":  "authorization=Bearer%20" + tok,
		"OTEL_SERVICE_NAME":           name,
		"OTEL_RESOURCE_ATTRIBUTES":    strings.Join(attrs, ","),
	}
}

// otelEnv is deploy.WorkloadEnv: OTEL_* variables for every replica.
func (s *Server) otelEnv(projectID, envID, resID, depID string, replica int, join *containerv1.NetworkJoin, env map[string]string) {
	port := s.obs2.receiver.Port()
	if port == 0 || len(s.obs2.key) == 0 || !setInject.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}) {
		return
	}
	gw := "127.0.0.1" // no network component: the backend's host networking
	if join != nil && len(join.DnsServers) > 0 {
		gw = join.DnsServers[0] // the environment network's gateway (net/* resolves through it)
	}
	ep := setWorkloadEndpoint.Get(s.cfg, config.Instance)
	if ep == "" {
		ep = "http://{gateway}:" + strconv.Itoa(port)
	}
	ep = strings.ReplaceAll(ep, "{gateway}", gw)
	for k, v := range s.otelVars(projectID, envID, resID, depID, strconv.Itoa(replica), ep, env) {
		if _, set := env[k]; !set {
			env[k] = v
		}
	}
}

// ---- telemetry reads, scoped to a project ----

var errNoStore = errors.New("no telemetry store is running: start one in Settings → Components (o/victoria, or o/fake in development)")

type monitorTelemetry struct{ s *Server }

func (t monitorTelemetry) QueryMetrics(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]*telemetryv1.Series, error) {
	c, ok := t.s.telemetryClient()
	if !ok {
		return nil, errNoStore
	}
	res, err := c.QueryMetrics(ctx, connect.NewRequest(&telemetryv1.QueryMetricsRequest{Query: q, StartMs: start.UnixMilli(), EndMs: end.UnixMilli(), StepMs: step.Milliseconds()}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Series, nil
}

func (t monitorTelemetry) Query(ctx context.Context, m *monitors.Monitor, start, end time.Time) ([]*telemetryv1.Series, string, error) {
	// checked on save too, but a query that was saved before, or changed since, must not watch just its first graph
	if err := ql.One(m.Query, "a monitor watches", "Make a monitor for each of the others."); err != nil {
		return nil, "", err
	}
	res, err := t.s.runQuery(ctx, m.ProjectID, m.ServiceID, QueryInput{Query: m.Query, Environment: m.EnvironmentID, Start: start.UnixMilli(), End: end.UnixMilli(), Whole: true})
	if err != nil {
		return nil, "", err
	}
	var out []*telemetryv1.Series
	for _, sr := range res.Series {
		s := &telemetryv1.Series{Labels: sr.Labels}
		for _, p := range sr.Points {
			s.Points = append(s.Points, &telemetryv1.Point{TimeMs: int64(p[0]), Value: p[1]})
		}
		out = append(out, s)
	}
	return out, res.Unit, nil
}

func (t monitorTelemetry) CountLogs(ctx context.Context, q string, start, end time.Time) (uint64, error) {
	pts, total, err := t.s.countLogs(ctx, q, start.UnixMilli(), end.UnixMilli(), 0)
	_ = pts
	return total, err
}

// countLogs asks the store for counts; a store without CountLogs is paged instead (bounded).
func (s *Server) countLogs(ctx context.Context, q string, start, end, step int64) ([]*telemetryv1.Point, uint64, error) {
	c, ok := s.telemetryClient()
	if !ok {
		return nil, 0, errNoStore
	}
	res, err := c.CountLogs(ctx, connect.NewRequest(&telemetryv1.CountLogsRequest{Query: q, StartMs: start, EndMs: end, StepMs: step}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		if err != nil {
			return nil, 0, err
		}
		return res.Msg.Points, res.Msg.Total, nil
	}
	// shortcut: counts at most logs.history.scan_max lines on stores without CountLogs; fine for thresholds, not for exact totals.
	max := setHistoryScan.Get(s.cfg, config.Instance)
	buckets := map[int64]float64{}
	var total uint64
	cursor := ""
	for total < uint64(max) {
		page, err := c.SearchLogs(ctx, connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: q, StartMs: start, EndMs: end, Limit: uint32(setHistoryPage.Get(s.cfg, config.Instance)), Cursor: cursor}))
		if err != nil {
			return nil, 0, err
		}
		for _, r := range page.Msg.Records {
			b := start
			if step > 0 {
				b = start + (r.TimeMs-start)/step*step
			}
			buckets[b]++
			total++
		}
		if cursor = page.Msg.NextCursor; cursor == "" {
			break
		}
	}
	var pts []*telemetryv1.Point
	for t, n := range buckets {
		pts = append(pts, &telemetryv1.Point{TimeMs: t, Value: n})
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].TimeMs < pts[j].TimeMs })
	return pts, total, nil
}

// alertNotifier records alerts in the project's activity feed and sends
// them through core/notify (channels, rules, inbox) when they are delivered.
type alertNotifier struct{ s *Server }

func (n alertNotifier) Notify(ctx context.Context, x monitors.Notification) {
	ctx = store.WithActor(ctx, "system")
	ev := activity.Event(ctx, x.ProjectID, activity.Entry{Kind: x.Event, Text: x.Title, ActorID: "system",
		EnvironmentID: x.EnvironmentID, ResourceID: x.ServiceID, Message: x.Text})
	if err := n.s.bus.Publish(ctx, ev); err != nil {
		n.s.log.Warn("recording an alert in the activity feed failed", "monitor", x.MonitorID, "err", err)
	}
	if !x.Deliver || n.s.Notify() == nil {
		return
	}
	event := x.Event
	if event == "alert.repeat" {
		event = "alert.firing" // channels subscribe to alert.firing; the title says "Still firing"
	}
	sev := notify.Severity(x.Severity)
	if event == "alert.resolved" {
		sev = notify.Info
	}
	data, _ := json.Marshal(x)
	err := n.s.Notify().Send(ctx, notify.Notification{Event: event, Severity: sev, Title: x.Title, Body: x.Text, Link: x.Link,
		ProjectID: x.ProjectID, EnvironmentID: x.EnvironmentID, ResourceID: x.ServiceID,
		Fields:   map[string]string{"Monitor": x.Monitor, "Value": strconv.FormatFloat(x.Value, 'g', 6, 64)},
		DedupKey: x.MonitorID + ":" + x.Event + ":" + strconv.FormatInt(time.Now().Unix()/60, 10), Data: data})
	if err != nil {
		n.s.log.Warn("sending an alert notification failed", "monitor", x.MonitorID, "err", err)
	}
}

// ---- views ----

// SpanView is a span as the API shows it.
type SpanView struct {
	TraceID       string            `json:"traceId"`
	SpanID        string            `json:"spanId"`
	ParentSpanID  string            `json:"parentSpanId,omitempty"`
	Name          string            `json:"name"`
	Service       string            `json:"service" doc:"The OpenTelemetry service.name."`
	ResourceID    string            `json:"resourceId,omitempty" doc:"The Kild service (resource id) that sent it."`
	EnvironmentID string            `json:"environmentId,omitempty"`
	DeploymentID  string            `json:"deploymentId,omitempty"`
	Kind          string            `json:"kind,omitempty" enum:"internal,server,client,producer,consumer,"`
	StartUs       int64             `json:"startUs" doc:"Start, microseconds since the epoch."`
	DurationUs    int64             `json:"durationUs"`
	Error         bool              `json:"error"`
	Running       bool              `json:"running,omitempty" doc:"It is not over: its duration is the time so far."`
	StatusMessage string            `json:"statusMessage,omitempty"`
	Attributes    map[string]string `json:"attributes"`
	Resource      map[string]string `json:"resource"`
	Events        []SpanEventView   `json:"events"`
}

// TraceRunView is the run of a workflow that a trace shows (D490).
type TraceRunView struct {
	ID       string `json:"id"`
	Workflow string `json:"workflow"`
	Status   string `json:"status,omitempty" enum:"running,waiting,paused,stopped,done,failed,cancelled," doc:"Where it is now. Empty: its end is not known, and the run is not kept any more."`
	Running  bool   `json:"running,omitempty" doc:"It is not over: the trace's duration is the time so far."`
}

// SpanEventView is a span event.
type SpanEventView struct {
	TimeUs     int64             `json:"timeUs"`
	Name       string            `json:"name"`
	Attributes map[string]string `json:"attributes"`
}

// TraceView is a trace in a search result.
type TraceView struct {
	TraceID       string        `json:"traceId"`
	RootName      string        `json:"rootName"`
	Service       string        `json:"service"`
	ResourceID    string        `json:"resourceId,omitempty"`
	EnvironmentID string        `json:"environmentId,omitempty"`
	StartMs       int64         `json:"startMs"`
	DurationUs    int64         `json:"durationUs"`
	Spans         int           `json:"spans"`
	Error         bool          `json:"error"`
	Services      []string      `json:"services"`
	Run           *TraceRunView `json:"run,omitempty" doc:"The trace is a run of a workflow."`
}

func spanView(sp *telemetryv1.Span) SpanView {
	v := SpanView{TraceID: sp.TraceId, SpanID: sp.SpanId, ParentSpanID: sp.ParentSpanId, Name: sp.Name, Service: sp.Service,
		ResourceID: sp.Labels["service"], EnvironmentID: sp.Labels["environment"], DeploymentID: sp.Labels["deployment"], Kind: sp.Kind,
		StartUs: query.StartUs(sp), DurationUs: sp.DurationUs, Error: sp.Error, StatusMessage: sp.StatusMessage,
		Attributes: sp.Attributes, Resource: sp.Resource, Events: []SpanEventView{}}
	if v.Attributes == nil {
		v.Attributes = map[string]string{}
	}
	if v.Resource == nil {
		v.Resource = map[string]string{}
	}
	v.Running = query.Pending(sp)
	for _, e := range sp.Events {
		v.Events = append(v.Events, SpanEventView{TimeUs: e.TimeUs, Name: e.Name, Attributes: e.Attributes})
	}
	return v
}

// SeriesView is one chart line: [time ms, value] pairs.
type SeriesView struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
	Points [][2]float64      `json:"points" doc:"[time in ms, value], oldest first."`
}

// LogRecordView is a stored log line.
type LogRecordView struct {
	TimeMs     int64             `json:"timeMs"`
	Level      string            `json:"level"`
	Body       string            `json:"body"`
	ResourceID string            `json:"resourceId,omitempty"`
	TraceID    string            `json:"traceId,omitempty"`
	Labels     map[string]string `json:"labels"`
	Attributes map[string]string `json:"attributes"`
}

// ---- operations ----

// projectScope checks read access to the project (and that env belongs to it) and returns the scoping terms.
func (s *Server) projectScope(ctx context.Context, act authz.Action, projectID, envID string) (*auth.Principal, string, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, "", err
	}
	if _, err := s.Authz.Project(ctx, p, act, projectID); err != nil {
		return nil, "", err
	}
	terms := " project=" + projectID
	if envID != "" {
		e, _, err := s.Authz.Env(ctx, p, authz.Read, envID)
		if err != nil {
			return nil, "", err
		}
		if e.ProjectID != projectID {
			return nil, "", problem(422, "invalid", "Not valid", "environment "+envID+" is not in project "+projectID)
		}
		terms += " environment=" + envID
	}
	return p, terms, nil
}

func badQuery(q string) error {
	if _, err := query.Parse(q); err != nil {
		return problem(422, "invalid_query", "Query not valid", fmt.Sprintf("%v. The syntax: service=api level>=warn @user_id=42 \"connection refused\"", err))
	}
	return nil
}

// storeErr maps a store's connect error to a problem that says what to do.
func (s *Server) storeErr(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		return problem(422, "invalid_query", "Query not valid", err.Error())
	case connect.CodeNotFound:
		return problem(404, "not_found", "Not found", err.Error())
	case connect.CodeFailedPrecondition, connect.CodeUnimplemented:
		return problem(409, "not_supported", "The telemetry store cannot do this", err.Error())
	case connect.CodeUnavailable:
		return problem(503, "store_unavailable", "Telemetry store unavailable", err.Error()+". It may still be starting; see Settings → Components.")
	}
	if errors.Is(err, errNoStore) {
		return problem(503, "no_store", "No telemetry store", err.Error())
	}
	return s.fail(err)
}

func timeRange(startMs, endMs int64, def time.Duration) (int64, int64) {
	if endMs == 0 {
		endMs = time.Now().UnixMilli()
	}
	if startMs == 0 {
		startMs = endMs - def.Milliseconds()
	}
	return startMs, endMs
}

func (s *Server) registerTraces() {
	tags := []string{"Observability"}
	type tracesIn struct {
		ID            string `path:"id" doc:"Project id."`
		Environment   string `query:"environment" doc:"Only this environment."`
		Service       string `query:"service" doc:"Only spans of this Kild service (resource id)."`
		ServiceName   string `query:"serviceName" doc:"Only spans with this OpenTelemetry service.name."`
		Q             string `query:"q" doc:"Kild filter over spans: name=GET, @http.route=/orders, status=error, kind=server, words in the span name."`
		MinDurationMs int64  `query:"minDurationMs" minimum:"0" doc:"Only traces with a span at least this long. Of a run in progress, its finished steps count."`
		Errors        bool   `query:"errors" doc:"Only traces with a failed span; of workflows only runs that failed."`
		Workflow      string `query:"workflow" maxLength:"200" doc:"Only runs of this workflow. *: of every workflow."`
		Start         int64  `query:"start" doc:"Milliseconds since the epoch. Default: traces.search.default_range ago."`
		End           int64  `query:"end" doc:"Milliseconds since the epoch. Default: now."`
		Limit         int    `query:"limit" minimum:"0" maximum:"10000" doc:"Default 50, at most traces.search.max."`
	}
	type tracesOut struct {
		Body struct {
			Items []TraceView `json:"items" doc:"Newest first."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "search-traces", Method: http.MethodGet, Path: "/v1/projects/{id}/traces", Tags: tags,
		Summary: "Search traces", Description: "Traces with at least one span matching every filter, newest first, as summaries (root span, duration, span count, services, error)."},
		func(ctx context.Context, in *tracesIn) (*tracesOut, error) {
			_, terms, err := s.projectScope(ctx, authz.Read, in.ID, in.Environment)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := badQuery(in.Q); err != nil {
				return nil, err
			}
			q := in.Q + terms
			if in.Service != "" {
				q += " service=" + in.Service
			}
			if in.Errors { // a try that failed and went well the next time is no failed run
				q += " (" + query.LabelWorkflow + "!=* OR " + query.LabelStatus + "=" + string(workflows.Failed) + ")"
			}
			switch in.Workflow {
			case "":
			case "*":
				q += " " + query.LabelWorkflow + "=*"
			default:
				q += " " + query.LabelWorkflow + "=" + strconv.Quote(strings.ReplaceAll(in.Workflow, "*", `\*`))
			}
			c, ok := s.telemetryClient()
			if !ok {
				return nil, s.storeErr(errNoStore)
			}
			limit := in.Limit
			if limit == 0 {
				limit = 50
			}
			limit = min(limit, setTraceLimit.Get(s.cfg, config.Instance))
			start, end := timeRange(in.Start, in.End, setTraceRange.Get(s.cfg, config.Instance))
			out := &tracesOut{}
			var found []*telemetryv1.TraceSummary
			for ask, most := limit, max(limit, setTraceLimit.Get(s.cfg, config.Instance)); ; ask = min(ask*4, most) {
				res, err := c.SearchTraces(ctx, connect.NewRequest(&telemetryv1.SearchTracesRequest{Query: strings.TrimSpace(q), Service: in.ServiceName,
					MinDurationUs: in.MinDurationMs * 1000, ErrorsOnly: in.Errors, StartMs: start, EndMs: end, Limit: uint32(ask)}))
				if err != nil {
					return nil, s.storeErr(err)
				}
				n := len(res.Msg.Traces)
				found = slices.DeleteFunc(res.Msg.Traces, func(t *telemetryv1.TraceSummary) bool {
					return in.Errors && !t.Error && traceRun(t.Labels) != nil // what the app did in a step failed once, and the run went on
				})
				if len(found) >= limit || n < ask || ask >= most {
					break
				}
			}
			out.Body.Items = []TraceView{}
			for _, t := range found[:min(len(found), limit)] {
				run := traceRun(t.Labels)
				out.Body.Items = append(out.Body.Items, TraceView{TraceID: t.TraceId, RootName: t.RootName, Service: t.Service, ResourceID: t.Labels["service"],
					EnvironmentID: t.Labels["environment"], StartMs: t.StartMs, DurationUs: t.DurationUs, Spans: int(t.Spans), Error: t.Error, Services: append([]string{}, t.Services...), Run: run})
			}
			s.runsNow(ctx, in.ID, out.Body.Items)
			return out, nil
		})

	type traceIn struct {
		ID      string `path:"id" doc:"Project id."`
		TraceID string `path:"traceId" doc:"32 hex characters."`
	}
	type traceOut struct {
		Body struct {
			TraceID string        `json:"traceId"`
			Run     *TraceRunView `json:"run,omitempty" doc:"The trace is a run of a workflow. Steps that are not over are among the spans."`
			Spans   []SpanView    `json:"spans" doc:"Ordered by start."`
			Hidden  int           `json:"hidden,omitempty" doc:"Spans of the same trace sent by other projects, which you may not see."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-trace", Method: http.MethodGet, Path: "/v1/projects/{id}/traces/{traceId}", Tags: tags,
		Summary: "Get a trace", Description: "Every span of a trace that this project's services sent, ordered by start. Logs of the trace: GET /v1/projects/{id}/telemetry/logs?traceId=…"},
		func(ctx context.Context, in *traceIn) (*traceOut, error) {
			if _, _, err := s.projectScope(ctx, authz.Read, in.ID, ""); err != nil {
				return nil, s.fail(err)
			}
			c, ok := s.telemetryClient()
			if !ok {
				return nil, s.storeErr(errNoStore)
			}
			res, err := c.GetTrace(ctx, connect.NewRequest(&telemetryv1.GetTraceRequest{TraceId: strings.ToLower(in.TraceID)}))
			if err != nil {
				return nil, s.storeErr(err)
			}
			out := &traceOut{}
			out.Body.TraceID, out.Body.Spans = strings.ToLower(in.TraceID), []SpanView{}
			var own []*telemetryv1.Span
			for _, sp := range res.Msg.Spans {
				if sp.Labels["project"] != in.ID {
					out.Body.Hidden++
					continue
				}
				own = append(own, sp)
			}
			own, out.Body.Run = s.wholeRun(ctx, in.ID, query.Merge(own)) // a foreign span with the same id must not stand in for one of ours
			for _, sp := range own {
				out.Body.Spans = append(out.Body.Spans, spanView(sp))
			}
			if len(out.Body.Spans) == 0 {
				return nil, problem(404, "not_found", "Not found", "no spans of trace "+in.TraceID+" belong to this project (it may have expired)")
			}
			return out, nil
		})

	// ---- dashboard queries ----
	type metricsIn struct {
		ID          string `path:"id"`
		Environment string `query:"environment"`
		Q           string `query:"q" required:"true" doc:"A metric query: the name, then label filters: cpu service=…"`
		Start       int64  `query:"start" doc:"Milliseconds since the epoch. Default: an hour ago."`
		End         int64  `query:"end"`
		Step        int64  `query:"step" minimum:"0" doc:"Milliseconds between points. Default: about 120 points."`
		Aggregate   string `query:"aggregate" enum:"sum,avg,max,min,none," doc:"Combine series per step. Default sum; none keeps every series."`
		GroupBy     string `query:"groupBy" doc:"One series per value of this label (service, replica…)."`
	}
	type metricsOut struct {
		Body struct {
			Series []SeriesView `json:"series"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "query-project-metrics", Method: http.MethodGet, Path: "/v1/projects/{id}/telemetry/metrics", Tags: tags,
		Summary: "Query metrics", Description: "A metric query over the project (and environment), combined per step for charts. Metric names: cpu, memory, memory_limit, net_rx_bps, net_tx_bps, io_read_bps, io_write_bps, pids, oom_kills, uptime_up, uptime_latency_ms, and every OTLP metric your services send."},
		func(ctx context.Context, in *metricsIn) (*metricsOut, error) {
			_, terms, err := s.projectScope(ctx, authz.Read, in.ID, in.Environment)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := badQuery(in.Q); err != nil {
				return nil, err
			}
			start, end := timeRange(in.Start, in.End, time.Hour)
			step := in.Step
			if step <= 0 {
				step = max((end-start)/120, 1000)
			}
			series, err := monitorTelemetry{s}.QueryMetrics(ctx, in.Q+terms, time.UnixMilli(start), time.UnixMilli(end), time.Duration(step)*time.Millisecond)
			if err != nil {
				return nil, s.storeErr(err)
			}
			out := &metricsOut{}
			out.Body.Series = combine(series, in.Aggregate, in.GroupBy, setQuerySeries.Get(s.cfg, config.Instance))
			return out, nil
		})

	type countIn struct {
		ID          string `path:"id"`
		Environment string `query:"environment"`
		Q           string `query:"q" doc:"A log filter: level>=error service=…"`
		Start       int64  `query:"start"`
		End         int64  `query:"end"`
		Step        int64  `query:"step" minimum:"0" doc:"Bucket size in ms. Default: about 60 buckets."`
	}
	type countOut struct {
		Body struct {
			Points [][2]float64 `json:"points" doc:"[bucket start ms, lines], oldest first; empty buckets are left out."`
			Total  uint64       `json:"total"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "count-project-logs", Method: http.MethodGet, Path: "/v1/projects/{id}/telemetry/logs/count", Tags: tags,
		Summary: "Count log lines", Description: "Matching log lines per time bucket, for log volume charts."},
		func(ctx context.Context, in *countIn) (*countOut, error) {
			_, terms, err := s.projectScope(ctx, authz.Read, in.ID, in.Environment)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := badQuery(in.Q); err != nil {
				return nil, err
			}
			start, end := timeRange(in.Start, in.End, time.Hour)
			step := in.Step
			if step <= 0 {
				step = max((end-start)/60, 1000)
			}
			pts, total, err := s.countLogs(ctx, strings.TrimSpace(in.Q+terms), start, end, step)
			if err != nil {
				return nil, s.storeErr(err)
			}
			out := &countOut{}
			out.Body.Points, out.Body.Total = [][2]float64{}, total
			for _, p := range pts {
				out.Body.Points = append(out.Body.Points, [2]float64{float64(p.TimeMs), p.Value})
			}
			return out, nil
		})

	type logsIn struct {
		ID          string `path:"id"`
		Environment string `query:"environment"`
		Q           string `query:"q"`
		TraceID     string `query:"traceId" doc:"Only lines of this trace (logs linked to a trace view)."`
		Start       int64  `query:"start" doc:"Default: the trace's or an hour's range."`
		End         int64  `query:"end"`
		Limit       int    `query:"limit" minimum:"0" maximum:"1000" doc:"Default 100."`
		Cursor      string `query:"cursor"`
		Ascending   bool   `query:"ascending"`
	}
	type logsOut struct {
		Body struct {
			Items []LogRecordView `json:"items"`
			Next  string          `json:"next,omitempty" doc:"Pass as cursor for the next page."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "search-project-logs", Method: http.MethodGet, Path: "/v1/projects/{id}/telemetry/logs", Tags: tags,
		Summary: "Search logs across services", Description: "Stored log lines of every service of the project, newest first (keyset paging with cursor)."},
		func(ctx context.Context, in *logsIn) (*logsOut, error) {
			_, terms, err := s.projectScope(ctx, authz.Read, in.ID, in.Environment)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := badQuery(in.Q); err != nil {
				return nil, err
			}
			c, ok := s.telemetryClient()
			if !ok {
				return nil, s.storeErr(errNoStore)
			}
			q := in.Q + terms
			def := time.Hour
			if in.TraceID != "" {
				if !validTraceID(in.TraceID) {
					return nil, problem(422, "invalid", "Not valid", "traceId is 32 hex characters")
				}
				def = 3 * 24 * time.Hour
			}
			start, end := timeRange(in.Start, in.End, def)
			limit := in.Limit
			if limit == 0 {
				limit = 100
			}
			out := &logsOut{}
			out.Body.Items = []LogRecordView{}
			cursor := in.Cursor
			// Trace ids are not a query term: page and filter (bounded by logs.history.scan_max).
			for scanned := 0; len(out.Body.Items) < limit && scanned < setHistoryScan.Get(s.cfg, config.Instance); {
				res, err := c.SearchLogs(ctx, connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: strings.TrimSpace(q), StartMs: start, EndMs: end,
					Limit: uint32(max(limit, 100)), Cursor: cursor, Ascending: in.Ascending}))
				if err != nil {
					return nil, s.storeErr(err)
				}
				for _, r := range res.Msg.Records {
					scanned++
					if in.TraceID != "" && !strings.EqualFold(r.TraceId, in.TraceID) {
						continue
					}
					if len(out.Body.Items) < limit {
						out.Body.Items = append(out.Body.Items, LogRecordView{TimeMs: r.TimeMs, Level: r.Level, Body: r.Body, ResourceID: r.Labels["service"],
							TraceID: r.TraceId, Labels: r.Labels, Attributes: r.Attributes})
					}
				}
				cursor = res.Msg.NextCursor
				if in.TraceID == "" || cursor == "" {
					break
				}
			}
			out.Body.Next = cursor
			return out, nil
		})

	// ---- OTLP ----
	type otlpIn struct {
		ID string `path:"id" doc:"Resource (service) id."`
	}
	type otlpOut struct {
		Body struct {
			Endpoint string            `json:"endpoint" doc:"OTLP/HTTP base address reachable from outside (telemetry.otlp.public_endpoint)."`
			Env      map[string]string `json:"env" doc:"The OTEL_* variables to send telemetry as this service, e.g. from your machine."`
			Enabled  bool              `json:"enabled" doc:"False when the receiver is off (telemetry.otlp.enabled)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "service-otlp", Method: http.MethodGet, Path: "/v1/resources/{id}/otlp", Tags: tags,
		Summary: "OTEL variables of a service", Description: "The OTEL_* variables (with the service's ingest token) that make an OpenTelemetry SDK report as this service. Deployments get them automatically; this is for running the app elsewhere. Needs deploy permission: the token can write this service's telemetry."},
		func(ctx context.Context, in *otlpIn) (*otlpOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			envID, err := s.index.env(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Deploy, envID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &otlpOut{}
			port := s.obs2.receiver.Port()
			out.Body.Enabled = port != 0
			ep := setPublicEndpoint.Get(s.cfg, config.Instance)
			if ep == "" {
				host := requestFrom(ctx).Host
				if h, _, err := splitHostPort(host); err == nil {
					host = h
				}
				ep = "http://" + host + ":" + strconv.Itoa(port)
			}
			out.Body.Endpoint = ep
			doc, _, err := s.envState(ctx, envID)
			if err != nil {
				return nil, s.fail(err)
			}
			env := map[string]string{"KILD_ENVIRONMENT_NAME": e.Name}
			if r := doc.Resources[in.ID]; r != nil {
				env["KILD_SERVICE_NAME"] = r.Name
			}
			out.Body.Env = s.otelVars(e.ProjectID, envID, in.ID, "", "", ep, env)
			return out, nil
		})

	type adminOut struct {
		Body struct {
			Receiver  otlp.ReceiverStats `json:"receiver"`
			Exporters []otlp.TargetStats `json:"exporters"`
			Dropped   uint64             `json:"exportDropped" doc:"Records dropped because the export queue was full."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "telemetry-status", Method: http.MethodGet, Path: "/v1/admin/telemetry", Tags: []string{"Admin"},
		Summary: "OTLP receiver and exporters (admins)", Description: "Counters and last errors of the OTLP receiver and of each export target."},
		func(ctx context.Context, _ *empty) (*adminOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			out := &adminOut{}
			out.Body.Receiver = s.obs2.receiver.Stats()
			out.Body.Exporters, out.Body.Dropped = s.obs2.exporters.Stats()
			return out, nil
		})
}

func validTraceID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func splitHostPort(h string) (string, string, error) {
	u, err := url.Parse("//" + h)
	if err != nil {
		return "", "", err
	}
	return u.Hostname(), u.Port(), nil
}

// combine merges series per step: by groupBy's label (one line per value) with
// agg (sum by default; none keeps them all), capped at max lines (the
// smallest summed into "other").
func combine(series []*telemetryv1.Series, agg, groupBy string, maxLines int) []SeriesView {
	if agg == "" {
		agg = "sum"
	}
	type acc struct {
		labels map[string]string
		vals   map[int64][]float64
	}
	groups := map[string]*acc{}
	var order []string
	for _, sr := range series {
		key, lb := "", map[string]string{}
		switch {
		case agg == "none":
			key, lb = labelKeyOf(sr.Labels), sr.Labels
		case groupBy != "":
			key = sr.Labels[groupBy]
			lb[groupBy] = key
		}
		g := groups[key]
		if g == nil {
			g = &acc{labels: lb, vals: map[int64][]float64{}}
			groups[key] = g
			order = append(order, key)
		}
		for _, p := range sr.Points {
			g.vals[p.TimeMs] = append(g.vals[p.TimeMs], p.Value)
		}
	}
	out := make([]SeriesView, 0, len(order))
	weight := map[int]float64{}
	name := ""
	if len(series) > 0 {
		name = series[0].Name
	}
	for _, k := range order {
		g := groups[k]
		sv := SeriesView{Name: name, Labels: g.labels, Points: [][2]float64{}}
		times := make([]int64, 0, len(g.vals))
		for t := range g.vals {
			times = append(times, t)
		}
		sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
		total := 0.0
		for _, t := range times {
			v := reduceVals(g.vals[t], agg)
			total += math.Abs(v)
			sv.Points = append(sv.Points, [2]float64{float64(t), v})
		}
		weight[len(out)] = total
		out = append(out, sv)
	}
	if len(out) <= maxLines {
		return out
	}
	idx := make([]int, len(out))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return weight[idx[a]] > weight[idx[b]] })
	kept := make([]SeriesView, 0, maxLines)
	other := map[float64]float64{}
	for rank, i := range idx {
		if rank < maxLines-1 {
			kept = append(kept, out[i])
			continue
		}
		for _, p := range out[i].Points {
			other[p[0]] += p[1]
		}
	}
	o := SeriesView{Name: name, Labels: map[string]string{groupBy: "other"}, Points: [][2]float64{}}
	for t, v := range other {
		o.Points = append(o.Points, [2]float64{t, v})
	}
	sort.Slice(o.Points, func(i, j int) bool { return o.Points[i][0] < o.Points[j][0] })
	return append(kept, o)
}

func reduceVals(vs []float64, agg string) float64 {
	out := vs[0]
	switch agg {
	case "avg":
		out = 0
		for _, v := range vs {
			out += v
		}
		return out / float64(len(vs))
	case "max":
		for _, v := range vs {
			out = max(out, v)
		}
	case "min":
		for _, v := range vs {
			out = min(out, v)
		}
	default: // sum, none
		out = 0
		for _, v := range vs {
			out += v
		}
	}
	return out
}

func labelKeyOf(l map[string]string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + l[k] + "\x00")
	}
	return b.String()
}
