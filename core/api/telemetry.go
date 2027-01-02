package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sync/singleflight"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/telemetry"
	"github.com/oxums/kild/core/vars"
	livev1 "github.com/oxums/kild/gen/kild/live/v1"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
	telemetryv1 "github.com/oxums/kild/gen/kild/telemetry/v1"
	"github.com/oxums/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

// The core side of observability (docs/09): every log line the server keeps
// goes to the active telemetry store, workloads' logs and stats and routers'
// access logs are collected (core/telemetry), and the canvas shows real stats
// where a workload reports them and the simulation where none ever did.

var (
	setTelemetryInstance = config.NewString("telemetry.instance", "", config.WidgetOf("instance:o"),
		config.Desc("Telemetry store", "Component instance id of the telemetry store (o/*) logs and metrics are written to and read from. Empty: the first one that is running."))
	setLiveMaxAge = config.NewDuration("telemetry.live.max_age", 5*time.Second,
		config.Desc("Live stats freshness", "A workload's stats older than this no longer count on the canvas (it is treated as stopped)."),
		config.UnitOf("ms"), config.Range(500, 600_000), config.IsAdvanced())
	setStoreEvery = config.NewDuration("telemetry.metrics.store_interval", 5*time.Second,
		config.Desc("Stored metrics resolution", "How often a workload's CPU, memory and network are written to the telemetry store (live views update every telemetry.collect.stats_interval)."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000))
	setFakeMetrics = config.NewBool("telemetry.fake.enabled", false,
		config.Desc("Simulated metrics and logs", "Show simulated CPU, memory, traffic and request logs for running resources whose workloads never reported real ones. Off on real installs; kild dev turns it on unless KILD_TELEMETRY_FAKE_ENABLED is set."))
	setHistoryTimeout = config.NewDuration("logs.history.timeout", 5*time.Second,
		config.Desc("Log history timeout", "How long reading older log lines from the telemetry store may take before only the in-memory lines are returned."),
		config.UnitOf("ms"), config.Range(100, 120_000), config.IsAdvanced())
	setHistoryScan = config.NewInt("logs.history.scan_max", 20_000,
		config.Desc("Log history scan limit", "Most stored lines read to answer one filtered history request (filters such as regex are applied after reading)."),
		config.Range(100, 10_000_000), config.IsAdvanced())
	setHistoryLines = config.NewInt("logs.history.max_lines", 2000,
		config.Desc("Log history lines", "Most stored lines returned when a request asks for all lines (limit 0)."),
		config.Range(1, 1_000_000), config.IsAdvanced())
	setHistoryPage = config.NewInt("logs.history.page", 1000,
		config.Desc("Log history page size", "Lines asked of the telemetry store per page while reading history."),
		config.Range(10, 100_000), config.IsAdvanced())
)

type obs struct {
	fnRates fnRates // functions' live requests and invocations per second (fn_rates.go)
	pipe    *telemetry.Pipeline
	coll    *telemetry.Collector
	live    *telemetry.Live

	mu       sync.Mutex
	clients  map[string]telemetryv1connect.TelemetryServiceClient
	stored   map[string]time.Time // resource/replica → last metrics write
	swapped  map[string]bool      // idem → it had something in swap
	projects map[string]string    // environment → project
	redact   map[string]*envRedactor
	masking  int                               // up by one when a setting about masking changes
	building singleflight.Group                // redactors being built
	deps     map[string]map[string]string      // deployment → workload labels (deployments never change)
	wires    map[string]map[[2]string]wireRate // environment → resource pair (a < b) → latest rates
	wireLast map[string][2]uint64              // network/a/b workload pair → last cumulative bytes
	sandbox  map[string]string                 // sandbox id → environment, for env.<id>.metrics (sandboxMetrics)
}

// wireRate is the traffic between two resources: bytes/s a→b and b→a.
type wireRate struct {
	ab, ba uint64
	t      time.Time
}

type envRedactor struct {
	doc     *domain.Document    // the head it was built from
	masking int                 // and the settings
	runs    map[string][]string // deployment → the secrets it runs with
	r       *redactor
}

func (s *Server) initTelemetry() {
	s.obs = &obs{live: telemetry.NewLive(), clients: map[string]telemetryv1connect.TelemetryServiceClient{},
		stored: map[string]time.Time{}, swapped: map[string]bool{}, projects: map[string]string{}, redact: map[string]*envRedactor{},
		deps: map[string]map[string]string{}, wires: map[string]map[[2]string]wireRate{}, wireLast: map[string][2]uint64{}, sandbox: map[string]string{}}
	s.obs.pipe = telemetry.NewPipeline(s.cfg, s.log, s.telemetryClient)
	s.logs.redact = func(resourceID, envID, text string) string {
		if envID == "" {
			return s.redactLine(resourceID, text)
		}
		out, _ := s.redactorOf(envID).redact(text) // also when its service or environment was just deleted
		return out
	}
	s.cfg.OnChange(func(_ config.Ref, key string) { // another pattern, mask or shortest value: from the next line on
		if strings.HasPrefix(key, "logs.share.redact.") {
			s.obs.mu.Lock()
			s.obs.masking++
			s.obs.mu.Unlock()
		}
	})
	s.logs.capture = s.su.capture(s)
	s.logs.ship = s.shipLine
	s.logs.history = s.logHistory
	if s.host != nil {
		s.obs.coll = &telemetry.Collector{Host: &collectorHost{HostComponents: &deploy.HostComponents{Host: s.host, Store: s.st, Agent: s.agent, Nodes: s.nodes, Logins: s.regLogins()}, cfg: s.cfg, nodes: s.nodeSnapshots}, Config: s.cfg, Log: s.log.With("area", "telemetry"),
			Labels: s.workloadLabels, OnLog: s.collectedLine, OnSpan: s.routerSpan, OnStats: s.collectedStats, Since: s.collectedSince, Deployment: s.deploymentLabels, Serves: s.routerServes,
			Networks: s.index.envIDs, OnTraffic: s.collectedTraffic}
	}
}

// collectorHost is the component host plus, with an agent, the container
// backends and networks the agent runs (agent:container, agent:gvisor…):
// workloads the agent runs have logs and stats too (D148).
type collectorHost struct {
	*deploy.HostComponents
	cfg   *config.Resolver
	nodes func() []component.Snapshot // what connected nodes run (ops_nodes.go)

	mu    sync.Mutex
	agent []component.Snapshot // the agent's last answer; nil: it never answered
}

// agentKinds maps an agent component's prefix to the collector's kind (the
// agent's own Kind field varies between versions, so it isn't trusted).
var agentKinds = map[string]string{deploy.KindContainer: "container", deploy.KindNetwork: "network"}

func (h *collectorHost) List() (all []component.Snapshot) {
	out := h.HostComponents.List()
	if h.nodes != nil { // last: one that hangs delays nothing on this machine
		defer func() { all = append(all, h.nodes()...) }()
	}
	if h.Agent == nil {
		return out
	}
	return append(out, h.agentList()...)
}

// agentList asks the agent what it runs. Not answering, the last answer
// stands (followers keep retrying); never answered, its default container
// backend and network, assumed serving.
func (h *collectorHost) agentList() []component.Snapshot {
	if ac, ok := h.Agent.(agentComponents); ok {
		ctx, cancel := context.WithTimeout(context.Background(), setAgentTimeout.Get(h.cfg, config.Instance))
		list, err := ac.Components(ctx)
		cancel()
		if err == nil {
			snaps := []component.Snapshot{}
			for _, ci := range list {
				prefix, _, _ := strings.Cut(ci.Component, "/")
				if kind, ok := agentKinds[prefix]; ok {
					snaps = append(snaps, component.Snapshot{ID: deploy.AgentID("", ci.Name), Kind: kind, Component: ci.Component, Name: ci.Name, State: component.State(ci.State)})
				}
			}
			h.mu.Lock()
			h.agent = snaps
			h.mu.Unlock()
			return snaps
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agent != nil {
		return h.agent
	}
	var out []component.Snapshot
	for _, k := range []string{deploy.KindContainer, deploy.KindNetwork} {
		if id, ok := deploy.AgentInstance(k); ok {
			_, name, _ := deploy.ParseAgentID(id)
			out = append(out, component.Snapshot{ID: id, Kind: agentKinds[k], Component: deploy.AgentComponent(k), Name: name, State: component.StateServing})
		}
	}
	return out
}

// startTelemetry runs the pipeline and the collector until ctx ends.
func (s *Server) startTelemetry(ctx context.Context) {
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.obs.pipe.Run(ctx) }()
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.platformMetrics(ctx) }()
	if s.obs.coll != nil {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.obs.coll.Run(ctx) }()
	}
}

// telemetryClient is the active store: telemetry.instance, or the first serving one.
func (s *Server) telemetryClient() (telemetryv1connect.TelemetryServiceClient, bool) {
	if s.host == nil {
		return nil, false
	}
	want := setTelemetryInstance.Get(s.cfg, config.Instance)
	for _, sn := range s.host.List() {
		if sn.Kind != "telemetry" || (want != "" && sn.ID != want) {
			continue
		}
		if sn.State != component.StateServing && sn.State != component.StateHealthy && sn.State != component.StateReconfiguring {
			continue
		}
		s.obs.mu.Lock()
		c := s.obs.clients[sn.ID]
		if c == nil {
			conn, err := s.host.Conn(sn.ID)
			if err != nil {
				s.obs.mu.Unlock()
				continue
			}
			c = appLogs{telemetryv1connect.NewTelemetryServiceClient(conn.HTTPClient, conn.BaseURL)}
			s.obs.clients[sn.ID] = c
		}
		s.obs.mu.Unlock()
		return c, true
	}
	return nil, false
}

// redactLine masks the secrets of a resource's environment.
func (s *Server) redactLine(resourceID, text string) string {
	envID, _ := s.index.env(context.Background(), resourceID)
	out, _ := s.redactorOf(envID).redact(text)
	return out
}

// redactorOf knows an environment's secret values and the token patterns. It is
// built anew when the environment's head document, one of its deployments or a
// setting about masking changes. While they can not be read, or are deleted, the
// last one goes on, or the patterns alone.
func (s *Server) redactorOf(envID string) *redactor {
	if envID == "" {
		return s.newRedactor(nil)
	}
	ctx := context.Background()
	doc, latest, err := s.envState(ctx, envID)
	s.obs.mu.Lock()
	er, masking := s.obs.redact[envID], s.obs.masking
	s.obs.mu.Unlock()
	if err == nil && latest != nil && (er == nil || er.doc != doc || er.masking != masking) { // nil: it was deleted
		// The next line of every service asks for this one: the first builds it, the others wait.
		next, err, _ := s.obs.building.Do(fmt.Sprintf("%s %p %d", envID, doc, masking), func() (any, error) {
			next, err := s.newEnvRedactor(ctx, envID, doc, latest, er)
			if err != nil {
				return nil, err
			}
			next.masking = masking
			s.obs.mu.Lock()
			s.obs.redact[envID] = next
			s.obs.mu.Unlock()
			return next, nil
		})
		if err == nil {
			er = next.(*envRedactor)
		}
	}
	if er == nil {
		return s.newRedactor(nil)
	}
	return er.r
}

// newEnvRedactor knows the secrets of the environment's variables, and those its
// deployments run with. After a rollback, during a rollout or while the next one
// waits these are older ones, and what a reference fills in, such as the password
// of a key-value store, is in no variable. was: the one before.
func (s *Server) newEnvRedactor(ctx context.Context, envID string, doc *domain.Document, latest map[string]*domain.Deployment, was *envRedactor) (*envRedactor, error) {
	run, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, Unfinished: true, // with states: from an index
		States: []domain.DeploymentState{domain.DeployDeploying, domain.DeployActive, domain.DeploySleeping, domain.DeployPaused, domain.DeployDraining}}, store.Page{Limit: 1000})
	if err != nil {
		return nil, err
	}
	open := vars.NewOpener(s.st.Sealer(), s.st, envID)
	er := &envRedactor{doc: doc, runs: map[string][]string{}}
	for id, d := range latest { // also one that crashed, but none of a service that is gone
		if doc.Resources[id] != nil {
			run.Items = append(run.Items, d)
		}
	}
	var all []string
	for _, d := range run.Items {
		values, known := er.runs[d.ID]
		if known {
			continue
		}
		if was != nil {
			values, known = was.runs[d.ID]
		}
		if !known { // a deployment's variables never change
			values = deploymentSecrets(ctx, open, d)
		}
		er.runs[d.ID] = values
		all = append(all, values...)
	}
	er.r = s.newRedactor(vars.OpenDocument(ctx, open, doc), all...) // sealed values are stored encrypted
	return er, nil
}

// deploymentSecrets are the values a deployment runs with that newRedactor would
// mask: sealed ones, what was made of them, and those whose name says so.
func deploymentSecrets(ctx context.Context, open vars.Opener, d *domain.Deployment) []string {
	snap := deploy.ReadSnapshot(d)
	var out []string
	for name, v := range snap.SecretEnv {
		if pt, err := open(ctx, "deploy."+d.ResourceID, name, v); err == nil {
			out = append(out, vars.Generic(pt))
		}
	}
	if snap.Resource != nil {
		for name, v := range snap.Resource.Variables {
			if value := cmp.Or(vars.Generic(snap.Env[name]), v.Value); !vars.IsSealed(v) && secretByName(name, value) { // Env: with its references filled in
				out = append(out, value)
			}
		}
	}
	return out
}

// projectOf is the environment's project, cached (it never changes).
func (s *Server) projectOf(ctx context.Context, envID string) string {
	s.obs.mu.Lock()
	p, ok := s.obs.projects[envID]
	s.obs.mu.Unlock()
	if ok {
		return p
	}
	e, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return ""
	}
	s.obs.mu.Lock()
	s.obs.projects[envID] = e.ProjectID
	s.obs.mu.Unlock()
	return e.ProjectID
}

// routerSpan keeps the span of a request that a router traced.
func (s *Server) routerSpan(sp *telemetryv1.Span) {
	sp.Labels[telemetry.KeyProject] = s.projectOf(context.Background(), sp.Labels[telemetry.KeyEnvironment])
	maskedSink{s.obs.pipe, s}.Spans(sp)
}

// shipLine sends a kept line to the store, tagged with its resource's place.
func (s *Server) shipLine(resourceID string, l *livev1.LogLine, m logMeta) {
	labels := map[string]string{telemetry.KeyService: resourceID, telemetry.KeyStream: l.Stream}
	if l.DeploymentId != "" {
		labels[telemetry.KeyDeployment] = l.DeploymentId
	}
	if envID, err := s.index.env(context.Background(), resourceID); err == nil {
		labels[telemetry.KeyEnvironment] = envID
		if p := s.projectOf(context.Background(), envID); p != "" {
			labels[telemetry.KeyProject] = p
		}
	}
	for k, v := range m.labels {
		labels[k] = v
	}
	level := lineLevel(l, config.UILogsStderrLevel.Get(s.cfg, config.Instance))
	attrs := map[string]string{telemetry.AttrSeq: strconv.FormatUint(l.Seq, 10)}
	for k, v := range m.attrs {
		attrs[k] = v
	}
	if l.SpanId != "" {
		attrs["span_id"] = l.SpanId
	}
	if l.Marker != "" {
		attrs[attrMarker] = l.Marker
	}
	s.obs.pipe.Log(&telemetryv1.LogRecord{TimeMs: l.TimeMs, Level: level, Body: l.Text, Labels: labels, Attributes: attrs, TraceId: l.TraceId})
}

// attrMarker keeps a line's [kild:…] marker in the store (the body is the text without it).
const attrMarker = "kild.marker"

// recordLine turns a stored record back into a LogLine.
func recordLine(r *telemetryv1.LogRecord) *livev1.LogLine {
	seq, _ := strconv.ParseUint(r.Attributes[telemetry.AttrSeq], 10, 64)
	if seq == 0 {
		seq = uint64(r.TimeMs) * 1000 // a record from another source: its time is its seq
	}
	return &livev1.LogLine{Seq: seq, TimeMs: r.TimeMs, Stream: r.Labels[telemetry.KeyStream], Text: r.Body, DeploymentId: r.Labels[telemetry.KeyDeployment], Level: normLevel(r.Level),
		TraceId: r.TraceId, SpanId: r.Attributes["span_id"], Marker: r.Attributes[attrMarker]}
}

// storeQuery is a Kild filter selecting a resource's lines; deployment and a
// single stream narrow it in the store, the rest of f is applied after reading.
func storeQuery(resourceID string, f *logFilter) string {
	q := telemetry.KeyService + "=" + resourceID
	if f != nil && f.deploymentID != "" {
		q += " " + telemetry.KeyDeployment + "=" + strconv.Quote(f.deploymentID)
	}
	if f != nil && len(f.streams) == 1 {
		for st := range f.streams {
			q += " " + telemetry.KeyStream + "=" + strconv.Quote(st)
		}
	}
	return q
}

// logHistory reads stored lines with after < seq < before that f matches,
// newest first, until limit matched or logs.history.scan_max were read.
func (s *Server) logHistory(ctx context.Context, resourceID string, after, before uint64, limit int, f *logFilter) []*livev1.LogLine {
	c, ok := s.telemetryClient()
	if !ok {
		return nil
	}
	if limit <= 0 {
		limit = setHistoryLines.Get(s.cfg, config.Instance)
	}
	ctx, cancel := context.WithTimeout(ctx, setHistoryTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	start := int64(after / 1000) // seq is µs, LogRecord time ms; seq ≥ time, so this bound is safe
	end := int64(0)
	if before != 0 && before < uint64(1)<<62 {
		end = int64(before/1000) + 1
	}
	if f != nil && !f.since.IsZero() {
		start = max(start, f.since.UnixMilli())
	}
	if f != nil && !f.until.IsZero() && (end == 0 || f.until.UnixMilli() < end) {
		end = f.until.UnixMilli()
	}
	scanMax := setHistoryScan.Get(s.cfg, config.Instance)
	q := storeQuery(resourceID, f)
	var out []*livev1.LogLine
	cursor, scanned := "", 0
	for len(out) < limit && scanned < scanMax {
		res, err := c.SearchLogs(ctx, connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: q, StartMs: start, EndMs: end,
			Limit: uint32(setHistoryPage.Get(s.cfg, config.Instance)), Cursor: cursor}))
		if err != nil {
			if !errors.Is(ctx.Err(), context.Canceled) {
				s.log.Warn("reading log history from the telemetry store failed; answering with the lines in memory", "resource", resourceID, "err", err)
			}
			break
		}
		for _, r := range res.Msg.Records {
			scanned++
			l := recordLine(r)
			if l.Seq <= after || (before != 0 && l.Seq >= before) || !f.match(l) {
				continue
			}
			if out = append(out, l); len(out) == limit {
				break
			}
		}
		if cursor = res.Msg.NextCursor; cursor == "" {
			break
		}
	}
	slices.Reverse(out)
	return out
}

// ---- collector callbacks ----

func (s *Server) collectedLine(lb map[string]string, l telemetry.Line) {
	m := logMeta{level: l.Level, attrs: l.Attrs, env: lb[telemetry.LabelEnvironment], app: true}
	if r := lb[telemetry.LabelReplica]; r != "" {
		m.labels = map[string]string{telemetry.KeyReplica: r}
	}
	s.logs.appendAt(lb[telemetry.LabelResource], lb[telemetry.LabelDeployment], l.Stream, l.Time, m, l.Text)
	if st := l.Attrs["status"]; l.Stream == "http" && (st == "502" || st == "504") { // <resource>:<port>
		if _, p, _ := strings.Cut(l.Attrs["route_id"], ":"); p != "" {
			if port, err := strconv.Atoi(strings.TrimRight(p, "+")); err == nil { // "+": a part of a route that is split for now
				s.deploy.WebFailed(lb[telemetry.LabelDeployment], port)
			}
		}
	}
}

// collectedSince is when the newest line was printed that the log has of a
// replica, by the clock of its machine. What Kild itself says about a replica
// in the same streams names none.
func (s *Server) collectedSince(ctx context.Context, lb map[string]string, stream string, created time.Time) time.Time {
	c, ok := s.telemetryClient()
	if !ok {
		return time.Time{}
	}
	q := storeQuery(lb[telemetry.LabelResource], &logFilter{deploymentID: lb[telemetry.LabelDeployment], streams: map[string]bool{stream: true}})
	if r := lb[telemetry.LabelReplica]; r != "" {
		q += " " + telemetry.KeyReplica + "=" + strconv.Quote(r)
	}
	ctx, cancel := context.WithTimeout(ctx, setHistoryTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	// From about when it was made, so that a new replica does not cost a search through all logs of its
	// service, and into the future: the clock of another machine can be ahead, or was set back.
	r, err := c.SearchLogs(ctx, connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: q, Limit: 1,
		StartMs: max(created.Add(-time.Hour).UnixMilli(), 0), EndMs: time.Now().Add(48 * time.Hour).UnixMilli()}))
	if err != nil || len(r.Msg.Records) == 0 {
		return time.Time{}
	}
	return time.UnixMilli(r.Msg.Records[0].TimeMs)
}

func (s *Server) collectedStats(lb map[string]string, st telemetry.Stats) {
	res, rep := lb[telemetry.LabelResource], lb[telemetry.LabelReplica]
	s.obs.live.Record(res, rep, st)
	key := res + "/" + rep
	if isSandboxID(res) && lb[telemetry.LabelProject] == "" { // sandbox labels name no project (core/telemetry sandboxLabels)
		lb = maps.Clone(lb)
		lb[telemetry.LabelProject] = s.projectOf(context.Background(), lb[telemetry.LabelEnvironment])
	}
	s.obs.mu.Lock()
	if isSandboxID(res) {
		s.obs.sandbox[res] = lb[telemetry.LabelEnvironment]
	}
	before, swapped := s.obs.stored[key], s.obs.swapped[key]
	due := st.Time.Sub(before) >= setStoreEvery.Get(s.cfg, config.Instance)
	if due {
		s.obs.stored[key] = st.Time
		s.obs.swapped[key] = swapped || st.SwapBytes > 0
	}
	s.obs.mu.Unlock()
	if !due {
		return
	}
	kind := "service"
	if isSandboxID(res) {
		kind = "sandbox" // metric cpu{kind=sandbox} | sum: every sandbox (D169)
	}
	labels := map[string]string{telemetry.KeyService: res, telemetry.KeyReplica: rep, telemetry.KeyDeployment: lb[telemetry.LabelDeployment],
		telemetry.KeyEnvironment: lb[telemetry.LabelEnvironment], telemetry.KeyProject: lb[telemetry.LabelProject], "kind": kind, "backend": st.Backend}
	ms := st.Time.UnixMilli()
	pt := func(name string, v float64) *telemetryv1.MetricPoint {
		return &telemetryv1.MetricPoint{Name: name, Labels: labels, TimeMs: ms, Value: v}
	}
	s.obs.pipe.Metrics(pt("cpu", st.CPU), pt("memory", float64(st.MemoryBytes)), pt("memory_limit", float64(st.MemoryLimitBytes)),
		pt("net_rx_bps", float64(st.NetRxBps)), pt("net_tx_bps", float64(st.NetTxBps)), pt("pids", float64(st.Pids)),
		pt("io_read_bps", float64(st.IOReadBps)), pt("io_write_bps", float64(st.IOWriteBps)), pt("oom_kills", float64(st.OOMKills)),
		pt("cpu_throttled_us", float64(st.CPUThrottledUs)))
	// Utilisation (D169): over the limit, else over the backend host's size when it reports one.
	if st.CPULimit > 0 {
		s.obs.pipe.Metrics(pt("cpu_limit", st.CPULimit), pt("cpu_percent", st.CPU/st.CPULimit*100))
	} else if st.HostCPUCores > 0 {
		s.obs.pipe.Metrics(pt("cpu_percent", st.CPU/float64(st.HostCPUCores)*100))
	}
	if mem := cmp.Or(st.MemoryLimitBytes, st.HostMemoryBytes); mem > 0 {
		s.obs.pipe.Metrics(pt("memory_percent", float64(st.MemoryBytes)/float64(mem)*100))
	}
	// Most services never swap: no series for them. One that does has its zeros too, from just before the
	// first time on, so that the least of an hour is what stayed there (core/insight).
	if st.SwapBytes > 0 || swapped {
		p := pt("memory_swap", float64(st.SwapBytes))
		if s.obs.pipe.Metrics(p); !swapped && !before.IsZero() {
			s.obs.pipe.Metrics(&telemetryv1.MetricPoint{Name: p.Name, Labels: labels, TimeMs: before.UnixMilli()})
		}
	}
	if st.MemoryHighBytes > 0 { // P2b soft limit: the second line and the throttled band (ops_memory.go)
		s.obs.pipe.Metrics(pt("memory_high", float64(st.MemoryHighBytes)), pt("memory_high_events", float64(st.MemoryHighEvents)),
			pt("memory_pressure", st.MemoryPressure))
	}
	for _, g := range st.GPUs { // one line per card (D381)
		labels = maps.Clone(labels)
		labels["gpu"] = g.ID
		if g.Percent >= 0 {
			s.obs.pipe.Metrics(pt("gpu_percent", g.Percent))
		}
		s.obs.pipe.Metrics(pt("gpu_memory", float64(g.MemoryBytes)))
		if g.MemoryTotalBytes > 0 {
			s.obs.pipe.Metrics(pt("gpu_memory_total", float64(g.MemoryTotalBytes)))
		}
		if g.Temperature > 0 {
			s.obs.pipe.Metrics(pt("gpu_temperature", g.Temperature))
		}
	}
	s.overLimit(lb, st)
}

func (s *Server) deploymentLabels(ctx context.Context, id string) (map[string]string, bool) {
	s.obs.mu.Lock()
	lb, ok := s.obs.deps[id]
	s.obs.mu.Unlock()
	if ok {
		return lb, true
	}
	d, err := s.st.GetDeployment(ctx, id)
	if err != nil {
		return nil, false
	}
	lb = map[string]string{telemetry.LabelResource: d.ResourceID, telemetry.LabelDeployment: d.ID, telemetry.LabelEnvironment: d.EnvironmentID}
	s.obs.mu.Lock()
	s.obs.deps[id] = lb
	s.obs.mu.Unlock()
	return lb, true
}

// workloadResource maps a network workload id (the deploy engine's
// "<deployment>-<replica>", or a machine's) to its resource.
func (s *Server) workloadResource(ctx context.Context, workloadID string) string {
	if id, ok := deploy.VMResource(workloadID); ok {
		return id
	}
	dep := workloadID
	if i := strings.LastIndexByte(workloadID, '-'); i > 0 {
		dep = workloadID[:i]
	}
	if lb, ok := s.deploymentLabels(ctx, dep); ok {
		return lb[telemetry.LabelResource]
	}
	return ""
}

// collectedTraffic turns a network's per-workload-pair sample into resource
// pairs: rates for the wire bubble, byte deltas for traffic wires (D42).
func (s *Server) collectedTraffic(network string, t time.Time, wires []*networkv1.WireSample) {
	ctx := context.Background()
	rates := map[[2]string]wireRate{}
	type delta struct {
		a, b   string
		ab, ba uint64
	}
	var deltas []delta
	for _, w := range wires {
		ra, rb := s.workloadResource(ctx, w.A), s.workloadResource(ctx, w.B)
		if ra == "" || rb == "" || ra == rb {
			continue
		}
		ab, ba, abBytes, baBytes := w.AToBBps, w.BToABps, w.AToBBytes, w.BToABytes
		if rb < ra {
			ra, rb, ab, ba, abBytes, baBytes = rb, ra, ba, ab, baBytes, abBytes
		}
		k := [2]string{ra, rb}
		r := rates[k]
		r.ab, r.ba, r.t = r.ab+ab, r.ba+ba, t
		rates[k] = r
		key := network + "/" + w.A + "/" + w.B
		s.obs.mu.Lock()
		last, seen := s.obs.wireLast[key]
		s.obs.wireLast[key] = [2]uint64{abBytes, baBytes}
		s.obs.mu.Unlock()
		d := delta{a: ra, b: rb, ab: abBytes, ba: baBytes}
		if seen { // a lower count means the network component restarted: count from zero
			if abBytes >= last[0] {
				d.ab = abBytes - last[0]
			}
			if baBytes >= last[1] {
				d.ba = baBytes - last[1]
			}
		}
		deltas = append(deltas, d)
	}
	s.obs.mu.Lock()
	s.obs.wires[network] = rates // network ids are environment ids
	s.obs.mu.Unlock()
	for _, d := range deltas {
		if d.ab > 0 {
			s.traffic.observe(network, d.a, d.b, d.ab, t)
		}
		if d.ba > 0 {
			s.traffic.observe(network, d.b, d.a, d.ba, t)
		}
	}
}

// wireSample is the real traffic a→b and b→a, when the network reported it lately.
func (s *Server) wireSample(envID, a, b string, now time.Time) (ab, ba uint64, ok bool) {
	k, swap := [2]string{a, b}, false
	if b < a {
		k, swap = [2]string{b, a}, true
	}
	s.obs.mu.Lock()
	r, found := s.obs.wires[envID][k]
	s.obs.mu.Unlock()
	if !found || now.Sub(r.t) > setLiveMaxAge.Get(s.cfg, config.Instance) {
		return 0, 0, false
	}
	if swap {
		return r.ba, r.ab, true
	}
	return r.ab, r.ba, true
}

// ---- live and history samples ----

// liveSample is a resource's newest real stats; real is false when its
// workloads never reported (show the simulation, if on), and running is false
// when they reported but not lately.
func (s *Server) liveSample(resourceID string, now time.Time) (m sample, real, running bool) {
	st, ok, seen := s.obs.live.Resource(resourceID, setLiveMaxAge.Get(s.cfg, config.Instance), now)
	if !seen {
		return sample{}, false, false
	}
	return sample{CPU: st.CPU, Mem: st.MemoryBytes, MemLimit: st.MemoryLimitBytes, Swap: st.SwapBytes, Rx: st.NetRxBps, Tx: st.NetTxBps,
		Pids: st.Pids, IORead: st.IOReadBps, IOWrite: st.IOWriteBps, GPUs: st.GPUs}, true, ok
}

// sandboxMetrics are the live samples of an environment's running sandboxes
// (env.<id>.metrics carries them next to its resources). No database read:
// the collector's labels say which environment a sandbox is in.
func (s *Server) sandboxMetrics(envID string, now time.Time) []*livev1.ResourceMetrics {
	s.obs.mu.Lock()
	var ids []string
	for id, env := range s.obs.sandbox {
		if env == envID {
			ids = append(ids, id)
		}
	}
	s.obs.mu.Unlock()
	var out []*livev1.ResourceMetrics
	for _, id := range ids {
		m, _, running := s.liveSample(id, now)
		if !running { // paused, stopped or deleted: it comes back with its next reading
			s.obs.mu.Lock()
			delete(s.obs.sandbox, id)
			s.obs.mu.Unlock()
			continue
		}
		out = append(out, liveMetrics(id, m))
	}
	return out
}

// liveMetrics is a sample on the live topic.
func liveMetrics(id string, m sample) *livev1.ResourceMetrics {
	out := &livev1.ResourceMetrics{ResourceId: id, Cpu: float32(m.CPU), MemoryBytes: m.Mem, MemoryLimitBytes: m.MemLimit, SwapBytes: m.Swap, NetRxBps: m.Rx, NetTxBps: m.Tx,
		Pids: m.Pids, IoReadBps: m.IORead, IoWriteBps: m.IOWrite}
	known := 0
	for _, g := range m.GPUs {
		out.GpuMemoryBytes += g.MemoryBytes
		out.GpuMemoryTotalBytes += g.MemoryTotalBytes
		if g.Percent >= 0 {
			known++
			out.GpuPercent += (float32(g.Percent) - out.GpuPercent) / float32(known) // their average
		}
	}
	return out
}

// sampleAt is a resource's sample for the live topic: real stats when its
// workloads report them, else the simulation (when telemetry.fake.enabled).
func (s *Server) sampleAt(resID string, r *domain.Resource, t time.Time, running bool) sample {
	if m, real, _ := s.liveSample(resID, t); real {
		return m
	}
	if !setFakeMetrics.Get(s.cfg, config.Instance) {
		return metricsAt(resID, r, t, false)
	}
	return metricsAt(resID, r, t, running)
}

// metricHistory has the shape of the resource-metrics answer.
type metricHistory struct {
	T    []int64   `json:"t" doc:"Sample times, ms since epoch."`
	CPU  []float64 `json:"cpu"`
	Mem  []uint64  `json:"mem"`
	Swap []uint64  `json:"swap"`
	Rx   []uint64  `json:"rx"`
	Tx   []uint64  `json:"tx"`
}

// storedMetrics reads a resource's history from the telemetry store, replicas
// summed, in points steps ending now. ok is false when the resource never had
// real stats or the store cannot answer (callers fall back to the simulation).
func (s *Server) storedMetrics(ctx context.Context, resourceID string, span time.Duration, points int) (metricHistory, bool) {
	var h metricHistory
	t, vals, ok := s.storedSeries(ctx, resourceID, span, points, "cpu", "memory", "memory_swap", "net_rx_bps", "net_tx_bps")
	if !ok {
		return h, false
	}
	for i := range t {
		h.T = append(h.T, t[i])
		h.CPU = append(h.CPU, vals["cpu"][i])
		h.Mem = append(h.Mem, uint64(vals["memory"][i]))
		h.Swap = append(h.Swap, uint64(vals["memory_swap"][i]))
		h.Rx = append(h.Rx, uint64(vals["net_rx_bps"][i]))
		h.Tx = append(h.Tx, uint64(vals["net_tx_bps"][i]))
	}
	return h, true
}

// storedSeries reads metrics names (collectedStats' point names) for a
// resource, replicas summed, in points steps ending now.
func (s *Server) storedSeries(ctx context.Context, resourceID string, span time.Duration, points int, names ...string) ([]int64, map[string][]float64, bool) {
	if _, real, _ := s.liveSample(resourceID, time.Now()); !real {
		return nil, nil, false
	}
	return s.querySeries(ctx, resourceID, span, points, names...)
}

// increases turns a counter's per-step values into what it grew by in each
// step; a drop is a restart from 0 (Prometheus' increase()).
func increases(v []float64) []uint64 {
	out := make([]uint64, len(v))
	for i := 1; i < len(v); i++ {
		if d := v[i] - v[i-1]; d >= 0 {
			out[i] = uint64(d)
		} else {
			out[i] = uint64(v[i])
		}
	}
	return out
}

// querySeries is storedSeries without the live check (counters of things that
// are not workloads, such as function invocations).
func (s *Server) querySeries(ctx context.Context, resourceID string, span time.Duration, points int, names ...string) ([]int64, map[string][]float64, bool) {
	c, ok := s.telemetryClient()
	if !ok {
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, setHistoryTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	end := time.Now().UnixMilli()
	step := max(span.Milliseconds()/int64(points), 1)
	start := end - step*int64(points-1)
	sum := func(name string) ([]float64, error) {
		q := &telemetryv1.QueryMetricsRequest{Query: name + " " + telemetry.KeyService + "=" + resourceID, StartMs: start, EndMs: end, StepMs: step}
		if name == "gpu_percent" { // the one that does not add up
			q.Aggregate = "avg"
		}
		res, err := c.QueryMetrics(ctx, connect.NewRequest(q))
		if err != nil {
			return nil, err
		}
		out := make([]float64, points)
		for _, sr := range res.Msg.Series {
			for _, p := range sr.Points {
				// Points snap to the nearest step slot; a missing slot stays 0 (not running).
				if i := int((p.TimeMs - start + step/2) / step); i >= 0 && i < points {
					out[i] += p.Value
				}
			}
		}
		return out, nil
	}
	vals := map[string][]float64{}
	for _, name := range names {
		v, err := sum(name)
		if err != nil {
			s.log.Warn("reading metric history from the telemetry store failed", "resource", resourceID, "err", err)
			return nil, nil, false
		}
		vals[name] = v
	}
	t := make([]int64, points)
	for i := range t {
		t[i] = start + int64(i)*step
	}
	return t, vals, true
}

// realLogs reports whether a resource's workloads report real data, so the
// fake runtime log producer stays quiet for it.
func (s *Server) realLogs(resourceID string) bool {
	_, real, _ := s.liveSample(resourceID, time.Now())
	return real || !setFakeMetrics.Get(s.cfg, config.Instance)
}
