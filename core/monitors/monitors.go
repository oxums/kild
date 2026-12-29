// Package monitors is Kild's alerting (docs/09 "Alerts and notifications"):
// monitors that watch metrics, log queries, the absence of data and HTTP
// endpoints, with alert states modelled on Prometheus alerting rules
// (pending for `for`, firing, kept firing for `keep_firing_for`) plus a
// recovery threshold for hysteresis, silences and acknowledgements, and
// repeat notifications on Alertmanager's repeat_interval. It also keeps
// custom dashboards (dashboards.go).
//
// Everything is stored as records (store.Ops.PutRecord): kinds "monitor",
// "monitor.state", "monitor.event" and "dashboard". Changes go out as events
// on the project topic: monitor.created|updated|deleted|state,
// dashboard.created|updated|deleted.
package monitors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry/ql"
	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Record kinds.
const (
	KindMonitor   = "monitor"
	KindState     = "monitor.state"
	KindEvent     = "monitor.event"
	KindDashboard = "dashboard"
)

var (
	setMaxMonitors = config.NewInt("monitors.max_per_project", 100,
		config.Desc("Monitors per project", "Most monitors one project may have."), config.Range(1, 100_000))
	setDefInterval = config.NewDuration("monitors.default_interval", time.Minute,
		config.Desc("Default check interval", "How often a monitor is evaluated when it does not set its own interval."),
		config.UnitOf("ms"), config.Range(5_000, 86_400_000))
	setMinInterval = config.NewDuration("monitors.min_interval", 10*time.Second,
		config.Desc("Shortest check interval", "Monitors may not be evaluated more often than this (protects the telemetry store and checked sites)."),
		config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced())
	setDefWindow = config.NewDuration("monitors.default_window", 5*time.Minute,
		config.Desc("Default monitor window", "How far back a metric, log or absence monitor looks when it does not set its own window."),
		config.UnitOf("ms"), config.Range(10_000, 7*86_400_000))
	setDefRepeat = config.NewDuration("monitors.default_repeat", 4*time.Hour,
		config.Desc("Repeat notifications every", "A firing alert that is neither acknowledged nor silenced notifies again after this (Alertmanager's repeat_interval). 0: never repeat."),
		config.UnitOf("ms"), config.Range(0, 30*86_400_000))
	setHistory = config.NewDuration("monitors.history.retention", 90*24*time.Hour,
		config.Desc("Alert history kept", "State changes, acknowledgements and silences older than this are deleted."),
		config.UnitOf("ms"), config.Range(3_600_000, 3650*86_400_000))
)

// Monitor is one alert rule.
// UnmarshalJSON defaults enabled and notify to true when they are left out.
// Not a default:"true" tag: huma then turns an explicit false back into true.
func (m *Monitor) UnmarshalJSON(b []byte) error {
	type plain Monitor
	p := plain{Enabled: true, Notify: true}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*m = Monitor(p)
	return nil
}

type Monitor struct {
	ID            string `json:"id" readOnly:"true"`
	ProjectID     string `json:"projectId" readOnly:"true"`
	EnvironmentID string `json:"environmentId,omitempty" doc:"Only this environment's data. Empty: every environment of the project."`
	ServiceID     string `json:"serviceId,omitempty" doc:"Only this service's data (resource id). Empty: the whole project."`
	Name          string `json:"name" minLength:"1" maxLength:"120"`
	Kind          string `json:"kind" enum:"metric,logs,absence,uptime,cron,query" doc:"query: a threshold on a telemetry query (kQL: p95 latency, 5xx share, anything that gives numbers), run over the window. metric: a threshold on a metric query. logs: a threshold on the number of matching log lines in the window. absence: fires when a query has no data for the window. uptime: an HTTP, TCP, DNS or certificate check (checkType). cron: a scheduled job missed, ran late, failed, ran too long or unusually long (settings in cron)."`

	SavedQuery string   `json:"savedQuery,omitempty" doc:"query: a saved query (core/queries) to follow by id. Its current text replaces query on every save, and editing the saved query updates this monitor."`
	Query      string   `json:"query,omitempty" doc:"query: a telemetry query, like http{service=api} rollup histogram(total_duration) | p95 or ((http{http_status>=500} rollup count) / (http rollup count)) | to %. Otherwise Kild filter syntax. metric: \"cpu\", \"memory service=…\". logs: \"level>=error\", \"\\\"timed out\\\"\". The project (and environment and service, when set) is always added."`
	Aggregate  string   `json:"aggregate,omitempty" enum:"avg,max,min,sum,last" doc:"metric: how each series is reduced over the window. Default avg."`
	Across     string   `json:"across,omitempty" enum:"each,sum,avg" doc:"metric: each fires when any series breaches (replicas, services); sum and avg combine the series first. Default each."`
	Op         string   `json:"op,omitempty" enum:">,>=,<,<=,==,!=" doc:"Comparison with the threshold. Default >."`
	Threshold  float64  `json:"threshold" required:"false" doc:"metric: the value. logs: the line count. uptime: the slowest acceptable response in ms (0: any)."`
	Recover    *float64 `json:"recoverThreshold,omitempty" doc:"Hysteresis: a firing alert resolves only once the value passes this (e.g. fire above 90, resolve below 80). Default: the threshold."`
	Signal     string   `json:"signal,omitempty" enum:"metrics,logs" doc:"absence: which data must keep arriving. Default metrics."`

	URL          string `json:"url,omitempty" doc:"uptime: the address to check (http or https)."`
	Method       string `json:"method,omitempty" enum:"GET,HEAD,POST" doc:"uptime: default GET."`
	ExpectStatus string `json:"expectStatus,omitempty" doc:"uptime: accepted status codes, e.g. 200-399 (default) or 200,204."`
	Keyword      string `json:"keyword,omitempty" doc:"uptime: text the response body must contain."`
	TimeoutMs    int    `json:"timeoutMs,omitempty" minimum:"0" maximum:"120000" doc:"uptime: default monitors.uptime.timeout."`

	CheckType         string `json:"checkType,omitempty" enum:"http,tcp,dns,cert," doc:"uptime: http (default), tcp, dns or cert. tcp, dns and cert need flags.uptime."`
	Host              string `json:"host,omitempty" maxLength:"253" doc:"uptime tcp and cert: the host to connect to. dns: the name to look up."`
	Port              int    `json:"port,omitempty" minimum:"0" maximum:"65535" doc:"uptime tcp: required. cert: default 443."`
	Send              string `json:"send,omitempty" maxLength:"1024" doc:"uptime tcp: bytes to send once connected (\\n, \\r, \\t and \\xNN are escapes)."`
	Expect            string `json:"expect,omitempty" maxLength:"1024" doc:"uptime tcp: text the reply must contain; without it, a port that accepts and stays silent is up. dns: a value the answer must hold (TXT: contain)."`
	Record            string `json:"record,omitempty" enum:"A,AAAA,CNAME,MX,NS,TXT," doc:"uptime dns: the record type, default A."`
	Resolver          string `json:"resolver,omitempty" maxLength:"64" doc:"uptime dns: a resolver's address (1.1.1.1 or 1.1.1.1:53). Empty: the system's."`
	ExpiresWithinDays int    `json:"expiresWithinDays,omitempty" minimum:"0" maximum:"365" doc:"uptime cert: down when the certificate expires within this many days. 0: monitors.cert.expires_within."`
	Retries           *int   `json:"retries,omitempty" minimum:"0" maximum:"10" doc:"uptime: attempts after a failure before it counts as down. Omitted: monitors.uptime.retries."`

	Cron *CronSpec `json:"cron,omitempty" doc:"cron: what to watch and which problems alert (core/cronmon)."`

	IntervalSeconds      int `json:"intervalSeconds,omitempty" minimum:"0" doc:"How often to evaluate. 0: monitors.default_interval."`
	WindowSeconds        int `json:"windowSeconds,omitempty" minimum:"0" doc:"How far back to look. 0: monitors.default_window."`
	ForSeconds           int `json:"forSeconds,omitempty" minimum:"0" doc:"The condition must hold this long before the alert fires (pending until then)."`
	KeepFiringForSeconds int `json:"keepFiringForSeconds,omitempty" minimum:"0" doc:"Once firing, keep firing this long after the condition clears (stops flapping)."`
	RepeatSeconds        int `json:"repeatSeconds,omitempty" minimum:"-1" doc:"Notify again while firing, unacknowledged and not silenced. 0: monitors.default_repeat; -1: never."`

	Severity string `json:"severity,omitempty" enum:"critical,warning,info" doc:"Default warning."`
	Enabled  bool   `json:"enabled" required:"false" doc:"Default true. Off: not evaluated (state paused)."`
	Notify   bool   `json:"notify" required:"false" doc:"Default true. Send notifications on firing and resolving (the activity feed always records them)."`

	CreatedBy string      `json:"createdBy,omitempty" readOnly:"true"`
	CreatedAt time.Time   `json:"createdAt" readOnly:"true"`
	UpdatedAt time.Time   `json:"updatedAt" readOnly:"true"`
	State     *AlertState `json:"state,omitempty" readOnly:"true" doc:"The current alert state (in lists and reads)."`
}

// Alert states.
const (
	StateOK        = "ok"
	StatePending   = "pending"
	StateFiring    = "firing"
	StateResolving = "resolving" // firing, inside keep_firing_for after the condition cleared
	StatePaused    = "paused"
)

// AlertState is a monitor's alert state.
type AlertState struct {
	State         string    `json:"state" enum:"ok,pending,firing,resolving,paused"`
	Since         time.Time `json:"since" doc:"When it entered this state."`
	Value         float64   `json:"value" doc:"The last evaluated value."`
	HasValue      bool      `json:"hasValue" doc:"False when the last evaluation found no data."`
	Message       string    `json:"message,omitempty" doc:"What the last evaluation saw, in a sentence."`
	Error         string    `json:"error,omitempty" doc:"Why the last evaluation failed (the state is kept)."`
	LastEval      time.Time `json:"lastEval,omitzero"`
	FiredAt       time.Time `json:"firedAt,omitzero"`
	LastNotified  time.Time `json:"lastNotified,omitzero"`
	AckBy         string    `json:"ackBy,omitempty"`
	AckAt         time.Time `json:"ackAt,omitzero"`
	SilencedUntil time.Time `json:"silencedUntil,omitzero"`
	SilencedBy    string    `json:"silencedBy,omitempty"`
}

// AlertEvent is one line of a monitor's history.
type AlertEvent struct {
	ID        string    `json:"id"`
	MonitorID string    `json:"monitorId"`
	Kind      string    `json:"kind" enum:"state,ack,unack,silence,unsilence,test" doc:"state: the alert state changed."`
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	Value     float64   `json:"value"`
	Message   string    `json:"message,omitempty"`
	ActorID   string    `json:"actorId,omitempty"`
	Time      time.Time `json:"time"`
}

// Records is the part of the store monitors use.
type Records interface {
	PutRecord(ctx context.Context, r *store.Record) error
	GetRecord(ctx context.Context, kind, id string) (*store.Record, error)
	ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error)
	DeleteRecord(ctx context.Context, kind, id string) error
	PruneRecords(ctx context.Context, kind string, before time.Time) (int, error)
}

// Telemetry is how monitors read data (the API scopes and routes it).
type Telemetry interface {
	QueryMetrics(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]*telemetryv1.Series, error)
	CountLogs(ctx context.Context, q string, start, end time.Time) (uint64, error)
	// Query runs a telemetry query (core/telemetry/ql) over the whole window
	// in the monitor's scope: one point per series, and the result's unit.
	Query(ctx context.Context, m *Monitor, start, end time.Time) ([]*telemetryv1.Series, string, error)
}

// Notification is what a delivery channel gets.
type Notification struct {
	Event         string  `json:"event" doc:"alert.firing, alert.resolved or alert.repeat."`
	ProjectID     string  `json:"projectId"`
	EnvironmentID string  `json:"environmentId,omitempty"`
	ServiceID     string  `json:"serviceId,omitempty"`
	MonitorID     string  `json:"monitorId"`
	Monitor       string  `json:"monitor"`
	Severity      string  `json:"severity"`
	Title         string  `json:"title"`
	Text          string  `json:"text"`
	Value         float64 `json:"value"`
	Link          string  `json:"link" doc:"Path of the monitor in the dashboard."`
	// Deliver is false when the monitor has notify off or is silenced: record it (activity feed), send nothing.
	Deliver bool `json:"deliver"`
}

// Notifier records alerts in the activity feed and delivers them (core/notify) when Deliver is set.
type Notifier interface {
	Notify(ctx context.Context, n Notification)
}

// Service owns monitors and dashboards. Fill the fields, then Run.
type Service struct {
	Records   Records
	Publish   func(ctx context.Context, evs ...domain.Event) error // the event bus
	Config    *config.Resolver
	Logger    *slog.Logger
	Telemetry Telemetry
	Notifier  Notifier
	Points    func(pts ...*telemetryv1.MetricPoint) // uptime results into the metrics store; may be nil
	Cron      CronChecker                           // cron monitors (core/cronmon); nil: they fail with a reason
	// SavedQuery resolves the saved query a monitor or panel follows
	// (core/queries, D280): its text, if the reference is allowed for a
	// thing in projectID owned by ownerID (shared: everyone in the project
	// sees it). Nil: saved queries are off.
	SavedQuery func(ctx context.Context, id, projectID, ownerID string, shared bool) (string, error)
	// ProbeResults gives what external probes last posted for an uptime
	// monitor (core/api ops_probe.go, D285). Nil: no probes.
	ProbeResults func(ctx context.Context, m *Monitor) []ProbeResult

	locks sync.Map // monitor id → *sync.Mutex: state read-modify-write
	wake  chan struct{}
	once  sync.Once
}

func (s *Service) lock(id string) func() {
	m, _ := s.locks.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Service) poke() {
	s.once.Do(func() { s.wake = make(chan struct{}, 1) })
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) emit(ctx context.Context, projectID, kind, id string, v any) {
	if s.Publish == nil {
		return
	}
	if err := s.Publish(ctx, store.NewEvent(ctx, domain.TopicProject(projectID), kind, id, v)); err != nil {
		s.log().Warn("publishing a monitor event failed", "kind", kind, "err", err)
	}
}

func (s *Service) log() *slog.Logger {
	if s.Logger == nil {
		return slog.Default()
	}
	return s.Logger
}

// ErrInvalid matches validation errors (errors.Is); the API answers 422 with the message.
var ErrInvalid = errors.New("invalid")

type invalidError struct{ msg string }

func (e invalidError) Error() string        { return e.msg }
func (e invalidError) Is(target error) bool { return target == ErrInvalid }

// Problem lets the API answer 422 with the message (core/api fail).
func (e invalidError) Problem() (int, string, string, string) {
	return 422, "invalid", "Not valid", e.msg
}

func invalid(format string, a ...any) error { return invalidError{fmt.Sprintf(format, a...)} }

var ops = map[string]func(a, b float64) bool{
	">": func(a, b float64) bool { return a > b }, ">=": func(a, b float64) bool { return a >= b },
	"<": func(a, b float64) bool { return a < b }, "<=": func(a, b float64) bool { return a <= b },
	"==": func(a, b float64) bool { return a == b }, "!=": func(a, b float64) bool { return a != b },
}

// Normalize fills defaults and validates. Errors say what to change.
func (s *Service) Normalize(m *Monitor) error {
	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		return invalid("name a monitor (it shows in alerts)")
	}
	def := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	def(&m.Severity, "warning")
	def(&m.Op, ">")
	if _, ok := ops[m.Op]; !ok {
		return invalid("op %q: use one of > >= < <= == !=", m.Op)
	}
	if m.Recover != nil && m.Op != ">" && m.Op != ">=" && m.Op != "<" && m.Op != "<=" {
		return invalid("a recovery threshold needs op >, >=, < or <=")
	}
	if m.Recover != nil && ((m.Op[0] == '>' && *m.Recover > m.Threshold) || (m.Op[0] == '<' && *m.Recover < m.Threshold)) {
		return invalid("the recovery threshold %g must be on the healthy side of the threshold %g (below it for %s, above it for %s)", *m.Recover, m.Threshold, ">", "<")
	}
	minIv := int(setMinInterval.Get(s.Config, config.Instance) / time.Second)
	if m.IntervalSeconds != 0 && m.IntervalSeconds < minIv {
		return invalid("interval %ds is shorter than the %ds minimum (setting monitors.min_interval)", m.IntervalSeconds, minIv)
	}
	switch m.Kind {
	case "metric":
		def(&m.Aggregate, "avg")
		def(&m.Across, "each")
		f, err := query.Parse(m.Query)
		if err != nil {
			return invalid("query: %v", err)
		}
		if name, _ := f.Metric(); name == "" {
			return invalid("a metric monitor's query starts with the metric name, like: cpu  or  memory service=…")
		}
	case "logs":
		if _, err := query.Parse(m.Query); err != nil {
			return invalid("query: %v", err)
		}
	case "query":
		def(&m.Across, "each")
		if err := ql.One(m.Query, "a monitor watches", "Make a monitor for each of the others."); err != nil {
			return invalid("query: %v", err)
		}
		kinds, err := ql.Kinds(m.Query, ql.Options{})
		if err != nil {
			return invalid("query: %v", err)
		}
		kind := kinds[0]
		if kind == ql.KindHistogram || kind == ql.KindRows || kind == "traces" || kind == "spans" {
			return invalid("a query monitor needs numbers, and this query gives %s: roll it up (rollup count) or read a number from the histogram (| p95)", kind)
		}
	case "absence":
		def(&m.Signal, "metrics")
		f, err := query.Parse(m.Query)
		if err != nil {
			return invalid("query: %v", err)
		}
		if name, _ := f.Metric(); m.Signal == "metrics" && name == "" {
			return invalid("an absence monitor on metrics needs the metric name first, like: cpu service=…")
		}
	case "uptime":
		return s.normalizeUptime(m)
	case "cron":
		return s.normalizeCron(m)
	default:
		return invalid("kind %q: use metric, logs, absence, uptime, cron or query", m.Kind)
	}
	return nil
}

func decode[T any](r *store.Record) (*T, error) {
	var v T
	if err := json.Unmarshal(r.Data, &v); err != nil {
		return nil, fmt.Errorf("record %s/%s is unreadable: %w", r.Kind, r.ID, err)
	}
	return &v, nil
}

func (s *Service) put(ctx context.Context, kind, id, scope, scopeID string, v any) (*store.Record, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	r := &store.Record{Kind: kind, ID: id, Scope: scope, ScopeID: scopeID, Data: b}
	return r, s.Records.PutRecord(ctx, r)
}

// List returns a project's monitors (all projects when projectID is ""), with their states.
func (s *Service) List(ctx context.Context, projectID string) ([]*Monitor, error) {
	f := store.RecordFilter{Kind: KindMonitor}
	if projectID != "" {
		f.Scope, f.ScopeIDs = "project", []string{projectID}
	}
	var out []*Monitor
	ids := []string{}
	if err := eachRecord(ctx, s.Records, f, func(r *store.Record) error {
		m, err := decode[Monitor](r)
		if err != nil {
			s.log().Warn("skipping a monitor", "err", err)
			return nil
		}
		out = append(out, m)
		ids = append(ids, m.ID)
		return nil
	}); err != nil {
		return nil, err
	}
	states, err := s.states(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, m := range out {
		m.State = states[m.ID]
		if m.State == nil {
			m.State = &AlertState{State: StateOK, Since: m.CreatedAt}
		}
		if !m.Enabled {
			m.State.State = StatePaused
		}
	}
	return out, nil
}

func eachRecord(ctx context.Context, rs Records, f store.RecordFilter, fn func(*store.Record) error) error {
	p := store.Page{Limit: 500}
	for {
		l, err := rs.ListRecords(ctx, f, p)
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			if err := fn(r); err != nil {
				return err
			}
		}
		if l.Next == "" {
			return nil
		}
		p.After = l.Next
	}
}

func (s *Service) states(ctx context.Context, projectID string) (map[string]*AlertState, error) {
	f := store.RecordFilter{Kind: KindState}
	if projectID != "" {
		f.Scope, f.ScopeIDs = "project", []string{projectID}
	}
	out := map[string]*AlertState{}
	err := eachRecord(ctx, s.Records, f, func(r *store.Record) error {
		if st, err := decode[AlertState](r); err == nil {
			out[r.ID] = st
		}
		return nil
	})
	return out, err
}

// Get returns one monitor with its state.
func (s *Service) Get(ctx context.Context, id string) (*Monitor, error) {
	r, err := s.Records.GetRecord(ctx, KindMonitor, id)
	if err != nil {
		return nil, err
	}
	m, err := decode[Monitor](r)
	if err != nil {
		return nil, err
	}
	m.State, err = s.state(ctx, m)
	return m, err
}

func (s *Service) state(ctx context.Context, m *Monitor) (*AlertState, error) {
	r, err := s.Records.GetRecord(ctx, KindState, m.ID)
	if errors.Is(err, store.ErrNotFound) {
		st := &AlertState{State: StateOK, Since: m.CreatedAt}
		if !m.Enabled {
			st.State = StatePaused
		}
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st, err := decode[AlertState](r)
	if err == nil && !m.Enabled {
		st.State = StatePaused
	}
	return st, err
}

// Create validates and stores a new monitor.
func (s *Service) Create(ctx context.Context, m *Monitor) error {
	if err := s.followSaved(ctx, m); err != nil {
		return err
	}
	if err := s.Normalize(m); err != nil {
		return err
	}
	existing, err := s.List(ctx, m.ProjectID)
	if err != nil {
		return err
	}
	if max := setMaxMonitors.Get(s.Config, config.Instance); len(existing) >= max {
		return invalid("this project already has %d monitors, the limit (setting monitors.max_per_project); delete one first", max)
	}
	now := time.Now().UTC()
	m.ID, m.CreatedBy, m.CreatedAt, m.UpdatedAt, m.State = domain.NewID("mon"), store.Actor(ctx), now, now, nil
	if _, err := s.put(ctx, KindMonitor, m.ID, "project", m.ProjectID, m); err != nil {
		return err
	}
	m.State, _ = s.state(ctx, m)
	s.emit(ctx, m.ProjectID, "monitor.created", m.ID, m)
	s.poke()
	return nil
}

// Update replaces a monitor's settings (id, project, creation stay).
func (s *Service) Update(ctx context.Context, m *Monitor) error {
	old, err := s.Get(ctx, m.ID)
	if err != nil {
		return err
	}
	if err := s.Prepare(ctx, old, m); err != nil {
		return err
	}
	m.UpdatedAt = time.Now().UTC()
	if _, err := s.put(ctx, KindMonitor, m.ID, "project", m.ProjectID, m); err != nil {
		return err
	}
	if old.Kind != m.Kind || old.Query != m.Query || old.URL != m.URL || old.CheckType != m.CheckType || old.Host != m.Host || old.Port != m.Port || old.Record != m.Record {
		_ = s.resetState(ctx, m) // a different check: its old state means nothing
	}
	m.State, _ = s.state(ctx, m)
	s.emit(ctx, m.ProjectID, "monitor.updated", m.ID, m)
	s.poke()
	return nil
}

// Prepare makes m what Update saves in old's place.
func (s *Service) Prepare(ctx context.Context, old, m *Monitor) error {
	carryCron(old, m)
	m.ID, m.ProjectID = old.ID, old.ProjectID
	if err := s.followSaved(ctx, m); err != nil {
		return err
	}
	if err := s.Normalize(m); err != nil {
		return err
	}
	m.CreatedBy, m.CreatedAt, m.State = old.CreatedBy, old.CreatedAt, nil
	return nil
}

func (s *Service) resetState(ctx context.Context, m *Monitor) error {
	defer s.lock(m.ID)()
	err := s.Records.DeleteRecord(ctx, KindState, m.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// Delete removes a monitor, its state and its history.
func (s *Service) Delete(ctx context.Context, m *Monitor) error {
	if err := s.Records.DeleteRecord(ctx, KindMonitor, m.ID); err != nil {
		return err
	}
	_ = s.resetState(ctx, m)
	_ = eachRecord(ctx, s.Records, store.RecordFilter{Kind: KindEvent, Scope: "monitor", ScopeIDs: []string{m.ID}}, func(r *store.Record) error {
		return s.Records.DeleteRecord(ctx, KindEvent, r.ID)
	})
	s.locks.Delete(m.ID)
	s.emit(ctx, m.ProjectID, "monitor.deleted", m.ID, map[string]string{"id": m.ID})
	return nil
}

// History returns a monitor's events, newest first.
func (s *Service) History(ctx context.Context, monitorIDs []string, after string, limit int) ([]*AlertEvent, string, error) {
	if len(monitorIDs) == 0 {
		return []*AlertEvent{}, "", nil
	}
	l, err := s.Records.ListRecords(ctx, store.RecordFilter{Kind: KindEvent, Scope: "monitor", ScopeIDs: monitorIDs, Newest: true}, store.Page{After: after, Limit: limit})
	if err != nil {
		return nil, "", err
	}
	out := make([]*AlertEvent, 0, len(l.Items))
	for _, r := range l.Items {
		if e, err := decode[AlertEvent](r); err == nil {
			out = append(out, e)
		}
	}
	return out, l.Next, nil
}

func (s *Service) record(ctx context.Context, e *AlertEvent) {
	e.ID, e.Time = domain.NewID("mev"), time.Now().UTC()
	if e.ActorID == "" {
		e.ActorID = store.Actor(ctx)
	}
	if _, err := s.put(ctx, KindEvent, e.ID, "monitor", e.MonitorID, e); err != nil {
		s.log().Warn("recording alert history failed", "monitor", e.MonitorID, "err", err)
	}
}

// Ack acknowledges a firing alert (no repeat notifications until it resolves); on=false removes it.
func (s *Service) Ack(ctx context.Context, m *Monitor, on bool) (*AlertState, error) {
	return s.changeState(ctx, m, func(st *AlertState) (string, error) {
		if !on {
			st.AckBy, st.AckAt = "", time.Time{}
			return "unack", nil
		}
		if st.State != StateFiring && st.State != StateResolving && st.State != StatePending {
			return "", invalid("only an alert that is pending or firing can be acknowledged; this one is %s", st.State)
		}
		st.AckBy, st.AckAt = store.Actor(ctx), time.Now().UTC()
		return "ack", nil
	})
}

// Silence suppresses notifications until a time (zero time: unsilence). Evaluation goes on.
func (s *Service) Silence(ctx context.Context, m *Monitor, until time.Time) (*AlertState, error) {
	return s.changeState(ctx, m, func(st *AlertState) (string, error) {
		if until.IsZero() || !until.After(time.Now()) {
			st.SilencedUntil, st.SilencedBy = time.Time{}, ""
			return "unsilence", nil
		}
		st.SilencedUntil, st.SilencedBy = until.UTC(), store.Actor(ctx)
		return "silence", nil
	})
}

func (s *Service) changeState(ctx context.Context, m *Monitor, fn func(*AlertState) (string, error)) (*AlertState, error) {
	unlock := s.lock(m.ID)
	st, err := s.state(ctx, m)
	if err != nil {
		unlock()
		return nil, err
	}
	kind, err := fn(st)
	if err == nil {
		_, err = s.put(ctx, KindState, m.ID, "project", m.ProjectID, st)
	}
	unlock()
	if err != nil {
		return nil, err
	}
	msg := ""
	if kind == "silence" {
		msg = "until " + st.SilencedUntil.Format(time.RFC3339)
	}
	s.record(ctx, &AlertEvent{MonitorID: m.ID, Kind: kind, Message: msg, Value: st.Value})
	s.emit(ctx, m.ProjectID, "monitor.state", m.ID, map[string]any{"id": m.ID, "state": st})
	return st, nil
}

// Emit publishes a live event on the project's topic (for API-level changes such as unsharing a dashboard).
func (s *Service) Emit(ctx context.Context, projectID, kind, id string, v any) {
	s.emit(ctx, projectID, kind, id, v)
}

// followSaved fills a monitor's query from the saved query it follows.
func (s *Service) followSaved(ctx context.Context, m *Monitor) error {
	if m.SavedQuery == "" {
		return nil
	}
	if m.Kind != "query" {
		return invalid("savedQuery: only query monitors follow a saved query; use kind query")
	}
	if s.SavedQuery == nil {
		return invalid("savedQuery: saved queries are turned off (flags.queries); put the query text in query instead")
	}
	q, err := s.SavedQuery(ctx, m.SavedQuery, m.ProjectID, "", true)
	if err != nil {
		return err
	}
	m.Query = q
	return nil
}
