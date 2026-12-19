package ql

import (
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/telemetry/query"
)

// Field is a name a source understands, in filters and `by`.
type Field struct {
	Name    string   `json:"name"`
	Kild    string   `json:"kild,omitempty" doc:"Where Kild stores it: a label (service) or an attribute (@status)."`
	Label   bool     `json:"label" doc:"Groupable with by."`
	Numeric bool     `json:"numeric" doc:"Compares with > >= < <= and rolls up with sum, avg, histogram…"`
	Unit    string   `json:"unit,omitempty"`
	Values  []string `json:"values,omitempty" doc:"The values it takes, when fixed."`
	Doc     string   `json:"doc"`
	Alias   string   `json:"alias,omitempty" doc:"The RailQL name this Kild name stands for, or the other way round."`
	Missing string   `json:"-"` // set: Kild does not record it, and why
}

// Source is something to query.
type Source struct {
	Name     string  `json:"name"`
	Doc      string  `json:"doc"`
	Fields   []Field `json:"fields"`
	Custom   bool    `json:"custom" doc:"Takes @key for the app's own fields."`
	Message  bool    `json:"message" doc:"Takes \"quoted\" message search."`
	Rollups  bool    `json:"rollups" doc:"Takes rollup …; otherwise it lists rows."`
	Count    string  `json:"countUnit,omitempty" doc:"What count counts."`
	Missing  string  `json:"-"`
	base     []query.Term
	preagg   bool
	rowsOnly string // traces | spans
}

var scopeLabels = []Field{
	{Name: "service", Kild: "service", Label: true, Doc: "The service, by name or id. Wildcards match names: service=api-*."},
	{Name: "environment", Kild: "environment", Label: true, Doc: "The environment id (Kild)."},
	{Name: "deployment", Kild: "deployment", Label: true, Doc: "The deployment id."},
	{Name: "replica", Kild: "replica", Label: true, Doc: "The replica number."},
}

var levelField = Field{Name: "level", Kild: "level", Label: true, Values: []string{"debug", "info", "warn", "error", "fatal"},
	Doc: "The normalised level. Kild also compares severities: level>=warn."}

var sources = []*Source{
	{Name: "http", Doc: "Every request the router served, one event each.", Rollups: true, Count: "requests", preagg: true,
		base: []query.Term{{Key: "stream", Op: "=", Value: "http"}},
		Fields: append(append([]Field{}, scopeLabels...),
			Field{Name: "method", Kild: "@method", Label: true, Values: []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}, Doc: "The request method."},
			Field{Name: "host", Kild: "@host", Label: true, Doc: "The host the request was sent to."},
			Field{Name: "path", Kild: "@path", Label: true, Doc: "The request path, without the query string."},
			Field{Name: "http_status", Kild: "@status", Label: true, Numeric: true, Doc: "The response status code: http_status>=500."},
			Field{Name: "http_status_class", Kild: "@status_class", Label: true, Values: []string{"1xx", "2xx", "3xx", "4xx", "5xx"}, Doc: "The status class: 2xx, 4xx, 5xx."},
			Field{Name: "total_duration", Kild: "@duration_ms", Numeric: true, Unit: "ms", Doc: "Time from the request to the last byte of the response."},
			Field{Name: "upstream_req_duration", Kild: "@upstream_ms", Numeric: true, Unit: "ms", Doc: "Time the service took to answer."},
			Field{Name: "tx_bytes", Kild: "@bytes_out", Numeric: true, Unit: "B", Doc: "Bytes sent to the client."},
			Field{Name: "rx_bytes", Kild: "@bytes_in", Numeric: true, Unit: "B", Doc: "Bytes received from the client."},
			Field{Name: "src_ip", Kild: "@remote_addr", Label: true, Doc: "The client's address."},
			Field{Name: "client_ua", Kild: "@user_agent", Label: true, Doc: "The client's User-Agent."},
			Field{Name: "trace_id", Kild: "@trace_id", Label: true, Doc: "The request's trace (Kild)."},
			Field{Name: "route_id", Kild: "@route_id", Label: true, Doc: "The route that matched (Kild)."},
			Field{Name: "rule_id", Kild: "@rule_id", Label: true, Doc: "The router rule that answered, if any (Kild)."},
			levelField,
			Field{Name: "status", Kild: "@status", Label: true, Numeric: true, Alias: "http_status", Doc: "Kild's name for http_status."},
			Field{Name: "duration_ms", Kild: "@duration_ms", Numeric: true, Unit: "ms", Alias: "total_duration", Doc: "Kild's name for total_duration."},
			Field{Name: "upstream_ms", Kild: "@upstream_ms", Numeric: true, Unit: "ms", Alias: "upstream_req_duration", Doc: "Kild's name for upstream_req_duration."},
			Field{Name: "bytes_out", Kild: "@bytes_out", Numeric: true, Unit: "B", Alias: "tx_bytes", Doc: "Kild's name for tx_bytes."},
			Field{Name: "bytes_in", Kild: "@bytes_in", Numeric: true, Unit: "B", Alias: "rx_bytes", Doc: "Kild's name for rx_bytes."},
			Field{Name: "request_id", Missing: "Kild's router does not record request ids: use trace_id"},
			Field{Name: "upstream_address", Missing: "Kild's router does not record the upstream address"},
			Field{Name: "upstream_errors", Missing: "Kild's router does not record upstream errors: filter http_status>=500"},
			Field{Name: "response_details", Missing: "Kild's router does not record response details"},
			Field{Name: "upstream_proto", Missing: "Kild's router does not record protocols"},
			Field{Name: "downstream_proto", Missing: "Kild's router does not record protocols"},
		)},
	{Name: "logs", Doc: "Your services' log lines (stdout, stderr, OTLP logs and Kild's own notes).", Rollups: true, Custom: true, Message: true, Count: "lines",
		base: []query.Term{{Key: "stream", Op: "!=", Value: "http"}, {Key: "stream", Op: "!=", Value: "build"}},
		Fields: append(append([]Field{}, scopeLabels...), levelField,
			Field{Name: "stream", Kild: "stream", Label: true, Values: []string{"stdout", "stderr", "system"}, Doc: "Where the line came from (Kild)."},
			Field{Name: "message", Kild: "_msg", Doc: "The line's text: message:~\"timeout\"."})},
	{Name: "build_logs", Doc: "Build output.", Rollups: true, Custom: true, Message: true, Count: "lines",
		base: []query.Term{{Key: "stream", Op: "=", Value: "build"}},
		Fields: append(append([]Field{}, scopeLabels...), levelField,
			Field{Name: "message", Kild: "_msg", Doc: "The line's text."},
			Field{Name: "snapshot", Missing: "Kild builds have no snapshot id: filter by deployment"})},
	{Name: "traces", Doc: "Traces, one row each (the Traces page).", Count: "traces", rowsOnly: "traces",
		Fields: []Field{{Name: "service", Kild: "service", Label: true, Doc: "A service that sent a span of the trace."},
			{Name: "status", Kild: "status", Label: true, Values: []string{"ok", "error"}, Doc: "error when any span failed."},
			{Name: "duration", Kild: "duration", Numeric: true, Unit: "ms", Doc: "First span start to last span end."},
			{Name: "name", Kild: "name", Label: true, Doc: "A span name."}}},
	{Name: "spans", Doc: "Spans; spans{trace_id=…} draws one trace.", Count: "spans", rowsOnly: "spans",
		Fields: []Field{{Name: "trace_id", Kild: "trace_id", Label: true, Doc: "The trace to draw."}}},
	{Name: "dns", Missing: "Kild does not record DNS lookups"},
	{Name: "flows", Missing: "Kild does not record network flows"},
}

func sourceByName(n string) *Source {
	for _, s := range sources {
		if s.Name == n {
			return s
		}
	}
	return nil
}

func (s *Source) field(name string) *Field {
	for i := range s.Fields {
		if s.Fields[i].Name == name {
			return &s.Fields[i]
		}
	}
	return nil
}

// Metric kinds, as OpenTelemetry names them.
const (
	KindCounter   = "counter"
	KindUpDown    = "updown"
	KindGauge     = "gauge"
	KindHistogram = "histogram"
	KindRows      = "rows"
)

// Metric describes a metric name.
type Metric struct {
	Name string `json:"name"`
	Kind string `json:"kind" enum:"counter,updown,gauge,histogram"`
	Unit string `json:"unit,omitempty"`
	Doc  string `json:"doc"`
	// Alias: the RailQL name a Kild metric answers to, or the Kild name behind a RailQL one.
	Alias string `json:"alias,omitempty"`
	// Kild stores it as a per-second rate (bytes/s, cores): as a counter its
	// per-step value is rate × step.
	perSecond bool
	// Kild stores it as a running total: per-step values are increases.
	cumulative bool
	// Kild stores it as counts per interval (pre-aggregated request metrics).
	delta  bool
	stored string // the stored name
}

var metrics = []Metric{
	{Name: "cpu", Kind: KindUpDown, Unit: "cores", Doc: "CPU in use, in cores."},
	{Name: "memory", Kind: KindUpDown, Unit: "B", Doc: "Memory in use."},
	{Name: "memory_limit", Kind: KindGauge, Unit: "B", Doc: "The memory limit."},
	{Name: "net_rx_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Network received, bytes per second."},
	{Name: "net_tx_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Network sent, bytes per second."},
	{Name: "io_read_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Disk reads, bytes per second."},
	{Name: "io_write_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Disk writes, bytes per second."},
	{Name: "pids", Kind: KindUpDown, Doc: "Processes running."},
	{Name: "oom_kills", Kind: KindGauge, Doc: "Out-of-memory kills."},
	{Name: "uptime_up", Kind: KindGauge, Doc: "1 when an uptime monitor's check passed."},
	{Name: "uptime_latency_ms", Kind: KindGauge, Unit: "ms", Doc: "An uptime check's response time."},
	{Name: "invocations_total", Kind: KindCounter, cumulative: true, Unit: "invocations", Doc: "Function invocations."},
	{Name: "invocation_errors_total", Kind: KindCounter, cumulative: true, Unit: "invocations", Doc: "Failed function invocations."},
	{Name: PreaggRequests, Kind: KindCounter, delta: true, Unit: "requests", Doc: "Requests per interval, by service, status_class and method (pre-aggregated from http, kept with metrics)."},
	{Name: "railway.cpu.time", Kind: KindCounter, Unit: "s", Alias: "cpu", perSecond: true, stored: "cpu", Doc: "CPU time (Kild's cpu, in cores, as a counter: | rate gives cores)."},
	{Name: "railway.memory.usage", Kind: KindUpDown, Unit: "B", Alias: "memory", stored: "memory", Doc: "Memory in use (Kild's memory)."},
	{Name: "railway.memory.limit", Kind: KindGauge, Unit: "B", Alias: "memory_limit", stored: "memory_limit", Doc: "Memory limit (Kild's memory_limit)."},
	{Name: "railway.network.rx", Kind: KindCounter, Unit: "B", Alias: "net_rx_bps", perSecond: true, stored: "net_rx_bps", Doc: "Bytes received (Kild's net_rx_bps as a counter)."},
	{Name: "railway.network.tx", Kind: KindCounter, Unit: "B", Alias: "net_tx_bps", perSecond: true, stored: "net_tx_bps", Doc: "Bytes sent (Kild's net_tx_bps as a counter)."},
}

// Pre-aggregated request metrics (core/telemetry/requests.go writes them).
const (
	PreaggRequests = "kild_http_requests"
	PreaggBuckets  = "kild_http_duration_ms_bucket"
)

func metricByName(n string) (Metric, bool) {
	for _, m := range metrics {
		if m.Name == n {
			if m.stored == "" {
				m.stored = m.Name
			}
			return m, true
		}
	}
	if strings.HasSuffix(n, "_total") {
		return Metric{Name: n, Kind: KindCounter, cumulative: true, stored: n}, false
	}
	return Metric{Name: n, Kind: KindUpDown, stored: n}, false // an OTLP metric: unknown, treated as additive
}

// Functions and stages, for autocomplete and help.
var (
	rollupFns = []string{"count", "sum", "avg", "min", "max", "first", "last", "count_distinct", "histogram"}
	stageDocs = map[string]string{
		"sum": "Add series per step (by or without labels).", "avg": "Average series per step; on a histogram, each one's mean.", "min": "Smallest per step.", "max": "Largest per step.",
		"merge": "Merge histograms (by or without labels).", "p50": "50th percentile of a histogram.", "p75": "75th percentile.", "p90": "90th percentile.", "p95": "95th percentile.", "p99": "99th percentile.",
		"quantile": "quantile(0.999): any percentile.", "count": "Events per step of a histogram.", "count_series": "How many series have data per step.",
		"rate": "Per second; rate per 1h per hour.", "cumsum": "Running total from the start of the range.", "to": "Convert: to GiB, to s, to %.",
		"top": "Kild: keep the N largest series (top 5).", "bottom": "Kild: keep the N smallest series.", "fill": "Kild: fill missing steps with a number (fill 0).",
	}
)

// SchemaView is the language for editors: sources with their fields, metric
// names, rollups, stages, units and codes.
type SchemaView struct {
	Sources  []Source   `json:"sources"`
	Metrics  []Metric   `json:"metrics"`
	Rollups  []string   `json:"rollups"`
	Stages   []StageDoc `json:"stages"`
	Units    []string   `json:"units"`
	Codes    []CodeInfo `json:"codes"`
	Examples []Example  `json:"examples"`
}

// StageDoc is a pipe stage.
type StageDoc struct {
	Name string `json:"name"`
	Doc  string `json:"doc"`
}

// Example is a query to learn from.
type Example struct {
	Title string `json:"title"`
	Query string `json:"query"`
}

// Examples are shown in help and as the first suggestions.
var Examples = []Example{
	{"Requests per second by status class", "http rollup count by http_status_class | rate"},
	{"p95 latency", "http rollup histogram(total_duration) | p95"},
	{"p95 latency by service", "http rollup histogram(total_duration) by service | p95"},
	{"p95 of 5xx", "http{http_status>=500} rollup histogram(total_duration) | p95"},
	{"5xx share", "((http{http_status>=500} rollup count) / (http rollup count)) | to %"},
	{"Latency heatmap of GET", "http{method=GET} rollup histogram(total_duration)"},
	{"Slow requests", "http{total_duration>2s}"},
	{"Error logs per second by service", "logs{level=error} rollup count by service | rate"},
	{"Memory by service", "metric memory | sum by service"},
	{"Memory use against the limit", "((metric memory) / (metric memory_limit)) | to % | max by service"},
	{"Requests compared to a day ago (Kild)", "(http rollup count) / (http rollup count offset 1d)"},
	{"Failed traces", "traces{status=error}"},
}

// Schema describes the language.
func Schema() SchemaView {
	v := SchemaView{Rollups: rollupFns, Units: unitNames(), Codes: Codes(), Examples: Examples}
	for _, s := range sources {
		if s.Missing != "" {
			continue
		}
		c := *s
		c.Fields = nil
		for _, f := range s.Fields {
			if f.Missing == "" {
				c.Fields = append(c.Fields, f)
			}
		}
		v.Sources = append(v.Sources, c)
	}
	v.Metrics = append(v.Metrics, metrics...)
	for n, d := range stageDocs {
		v.Stages = append(v.Stages, StageDoc{n, d})
	}
	sort.Slice(v.Stages, func(i, j int) bool { return v.Stages[i].Name < v.Stages[j].Name })
	return v
}
