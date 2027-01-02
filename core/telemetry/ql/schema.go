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
	Name     string         `json:"name"`
	Doc      string         `json:"doc"`
	Fields   []Field        `json:"fields"`
	Custom   bool           `json:"custom" doc:"Takes @key for the app's own fields."`
	Message  bool           `json:"message" doc:"Takes \"quoted\" message search."`
	Rollups  bool           `json:"rollups" doc:"Takes rollup …; otherwise it lists rows."`
	Count    string         `json:"countUnit,omitempty" doc:"What count counts."`
	Options  []SourceOption `json:"options,omitempty" doc:"Words written in the filter that change what the source reads: http{include_previews}."`
	Missing  string         `json:"-"`
	base     []query.Term
	preagg   bool
	rowsOnly string // traces | spans
}

// SourceOption is a bare word in a source's filter, beside its terms, that
// brings in events the source leaves out by default (D310), like
// Elasticsearch's hidden indices that wildcards skip unless asked.
type SourceOption struct {
	Name    string     `json:"name"`
	Doc     string     `json:"doc"`
	Example string     `json:"example"`
	field   string     // comparing this field opts in too: http{preview=true}
	exclude query.Term // what the source leaves out without the option
}

// option is the source's option named w (any case), or nil.
func (s *Source) option(w string) *SourceOption {
	for i := range s.Options {
		if strings.EqualFold(s.Options[i].Name, w) {
			return &s.Options[i]
		}
	}
	return nil
}

// OptIncludePreviews brings requests to static sites' deployment previews into http.
const OptIncludePreviews = "include_previews"

var scopeLabels = []Field{
	{Name: "service", Kild: "service", Label: true, Doc: "The service, by name or id. Wildcards match names: service=api-*."},
	{Name: "environment", Kild: "environment", Label: true, Doc: "The environment id (Kild)."},
	{Name: "deployment", Kild: "deployment", Label: true, Doc: "The deployment id."},
	{Name: "replica", Kild: "replica", Label: true, Doc: "The replica number."},
}

var levelField = Field{Name: "level", Kild: "level", Label: true, Values: []string{"debug", "info", "warn", "error", "fatal"},
	Doc: "The normalised level. Kild also compares severities: level>=warn."}

var sources = []*Source{
	{Name: "http", Doc: "Every request the router served, one event each. Requests to static sites' deployment previews are left out: http{include_previews} brings them in.", Rollups: true, Count: "requests", preagg: true,
		base: []query.Term{{Key: "stream", Op: "=", Value: "http"}},
		Options: []SourceOption{{Name: OptIncludePreviews, Example: "http{include_previews} rollup count by preview",
			Doc:   "Also read requests to static sites' deployment previews (<deployment>--<site> hosts), which http leaves out so charts, alerts and rollups show real traffic. Filtering on preview brings them in too: http{preview=true} is preview traffic only (Kild).",
			field: "preview", exclude: query.Term{Attr: true, Key: "preview", Op: "=", Value: "true", Not: true}}},
		Fields: append(append([]Field{}, scopeLabels...),
			Field{Name: "method", Kild: "@method", Label: true, Values: []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}, Doc: "The request method."},
			Field{Name: "host", Kild: "@host", Label: true, Doc: "The domain the request was sent to: host=api.example.com."},
			Field{Name: "path", Kild: "@path", Label: true, Doc: "The request path, without the query string."},
			Field{Name: "query", Kild: "@query", Label: true, Doc: "The query string, credential values (token, key, sig…) replaced by REDACTED. One arg: query:\"page=2\" (Kild)."},
			Field{Name: "ingress", Kild: "@ingress", Label: true, Values: []string{"caddy", "nginx", "traefik", "envoy", "fake"}, Doc: "The router (proxy) that served the request (Kild)."},
			Field{Name: "http_status", Kild: "@status", Label: true, Numeric: true, Doc: "The response status code: http_status>=500."},
			Field{Name: "http_status_class", Kild: "@status_class", Label: true, Values: []string{"1xx", "2xx", "3xx", "4xx", "5xx"}, Doc: "The status class: 2xx, 4xx, 5xx."},
			Field{Name: "total_duration", Kild: "@duration_ms", Numeric: true, Unit: "ms", Doc: "Time from the request to the last byte of the response."},
			Field{Name: "upstream_req_duration", Kild: "@upstream_ms", Numeric: true, Unit: "ms", Doc: "Time the service took to answer."},
			Field{Name: "tx_bytes", Kild: "@bytes_out", Numeric: true, Unit: "B", Doc: "Bytes sent to the client."},
			Field{Name: "rx_bytes", Kild: "@bytes_in", Numeric: true, Unit: "B", Doc: "Bytes received from the client."},
			Field{Name: "src_ip", Kild: "@remote_addr", Label: true, Doc: "The client's address."},
			Field{Name: "client_ua", Kild: "@user_agent", Label: true, Doc: "The client's User-Agent."},
			Field{Name: "referer", Kild: "@referer", Label: true, Doc: "The Referer header, credential values in its query replaced by REDACTED; empty: none (Kild)."},
			Field{Name: "country", Kild: "@country", Label: true, Doc: "Two-letter country code from the router's GeoIP database; empty: unknown (Kild)."},
			Field{Name: "trace_id", Kild: "@trace_id", Label: true, Doc: "The request's trace (Kild)."},
			Field{Name: "route_id", Kild: "@route_id", Label: true, Doc: "The route that matched (Kild)."},
			Field{Name: "rule_id", Kild: "@rule_id", Label: true, Doc: "The router rule that answered, if any (Kild)."},
			Field{Name: "preview", Kild: "@preview", Label: true, Values: []string{"true", "false"}, Doc: "true for a request to a static site's deployment preview. http leaves those out unless the filter says include_previews or compares preview: http{preview=true} (Kild)."},
			levelField,
			Field{Name: "domain", Kild: "@host", Label: true, Alias: "host", Doc: "Another name for host."},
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
			{Name: "name", Kild: "name", Label: true, Doc: "A span name."},
			{Name: "workflow", Kild: "workflow", Label: true, Doc: "Runs of this workflow: traces{workflow=checkout}."}}},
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
	delta bool
	// Kild stores seconds per interval: over the length of the window they are an average.
	overWindow bool
	stored     string // the stored name
	scope      string // "": the project's (scoped); scopeInstance or scopeAdmin: the instance's own, read without the project scope
}

// Metrics of the instance itself carry no project label.
const (
	scopeInstance = "instance" // anyone who can query reads it
	scopeAdmin    = "admin"    // instance admins only (Options.Admin)
)

var metrics = []Metric{
	{Name: "cpu", Kind: KindUpDown, Unit: "cores", Doc: "CPU in use, in cores. Labels: service, replica, deployment, environment, project, backend, kind (service or sandbox): metric cpu{kind=sandbox} | sum is every sandbox's CPU."},
	{Name: "cpu_limit", Kind: KindGauge, Unit: "cores", Doc: "The CPU limit in cores; only workloads with one have it."},
	{Name: "cpu_percent", Kind: KindGauge, Unit: "%", Doc: "CPU in use over the CPU limit; with no limit, over the cores of the host it runs on."},
	{Name: "memory", Kind: KindUpDown, Unit: "B", Doc: "Memory in use."},
	{Name: "memory_limit", Kind: KindGauge, Unit: "B", Doc: "The memory limit."},
	{Name: "memory_swap", Kind: KindUpDown, Unit: "B", Doc: "Memory the kernel moved to disk, beside memory; only for a service that had some there. Docker does not report it."},
	{Name: "memory_percent", Kind: KindGauge, Unit: "%", Doc: "Memory in use over the memory limit; with no limit, over the memory of the host it runs on."},
	{Name: "gpu_percent", Kind: KindGauge, Unit: "%", Doc: "How much of the time a service's GPU was busy. One line per card (gpu label), like all gpu_ metrics."},
	{Name: "gpu_memory", Kind: KindUpDown, Unit: "B", Doc: "The GPU's own memory in use."},
	{Name: "gpu_memory_total", Kind: KindGauge, Unit: "B", Doc: "The GPU's own memory; missing where its driver does not say it (Intel)."},
	{Name: "gpu_temperature", Kind: KindGauge, Unit: "°C", Doc: "How hot the GPU is."},
	{Name: "net_rx_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Network received, bytes per second."},
	{Name: "net_tx_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Network sent, bytes per second."},
	{Name: "io_read_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Disk reads, bytes per second."},
	{Name: "io_write_bps", Kind: KindUpDown, Unit: "B/s", Doc: "Disk writes, bytes per second."},
	{Name: "pids", Kind: KindUpDown, Doc: "Processes running."},
	{Name: "oom_kills", Kind: KindGauge, Doc: "Out-of-memory kills."},
	{Name: "volume_used", Kind: KindUpDown, Unit: "B", Doc: "Bytes a volume holds, as its driver measures them (service is the volume)."},
	{Name: "volume_size", Kind: KindGauge, Unit: "B", Doc: "A volume's size, or its group's shared size; only sized volumes have it."},
	{Name: "volume_percent", Kind: KindGauge, Unit: "%", Doc: "How full a sized volume is: volume_used over volume_size."},
	{Name: "services_running", Kind: KindUpDown, Unit: "services", Doc: "Services with a running deployment, by environment, project and backend (the container backend that reported them; empty until one did)."},
	{Name: "builds_active", Kind: KindUpDown, Unit: "builds", Doc: "Deployments building now, by environment and project."},
	{Name: "deployments", Kind: KindUpDown, Unit: "services", Doc: "Services by the state of their newest deployment (state label: queued, building, active, failed…)."},
	{Name: "deployment_revision", Kind: KindGauge, Doc: "The number (#) of a service's live deployment: steps up when a new one goes live."},
	{Name: "sandboxes", Kind: KindUpDown, Unit: "sandboxes", Doc: "Sandboxes by state (running, paused, stopped…), as Kild last recorded it."},
	{Name: "sandbox_snapshots", Kind: KindUpDown, Unit: "snapshots", Doc: "Saved sandbox snapshots."},
	{Name: "sandbox_snapshot_bytes", Kind: KindUpDown, Unit: "B", Doc: "Disk the sandbox snapshots take."},
	{Name: "kild_info", Kind: KindGauge, scope: scopeInstance, Doc: "1, labelled with the running Kild version: metric kild_info rollup last by version shows when it changed."},
	{Name: "build_cache_bytes", Kind: KindUpDown, Unit: "B", scope: scopeAdmin, Doc: "Instance admins: bytes in each build cache component (instance label)."},
	{Name: "host_cpu", Kind: KindUpDown, Unit: "cores", scope: scopeAdmin, Doc: "Instance admins: CPU in use on the machine Kild runs on (node label: its hostname)."},
	{Name: "host_cpu_cores", Kind: KindGauge, Unit: "cores", scope: scopeAdmin, Doc: "Instance admins: the machine's cores."},
	{Name: "host_cpu_percent", Kind: KindGauge, Unit: "%", scope: scopeAdmin, Doc: "Instance admins: the machine's CPU in use over its cores."},
	{Name: "host_memory", Kind: KindUpDown, Unit: "B", scope: scopeAdmin, Doc: "Instance admins: the machine's memory in use (total minus available)."},
	{Name: "host_memory_total", Kind: KindGauge, Unit: "B", scope: scopeAdmin, Doc: "Instance admins: the machine's memory."},
	{Name: "host_memory_percent", Kind: KindGauge, Unit: "%", scope: scopeAdmin, Doc: "Instance admins: the machine's memory in use over its total."},
	{Name: "host_disk_used", Kind: KindUpDown, Unit: "B", scope: scopeAdmin, Doc: "Instance admins: bytes used on the disk that holds Kild's data directory."},
	{Name: "host_disk_size", Kind: KindGauge, Unit: "B", scope: scopeAdmin, Doc: "Instance admins: the size of that disk."},
	{Name: "host_disk_percent", Kind: KindGauge, Unit: "%", scope: scopeAdmin, Doc: "Instance admins: how full that disk is."},
	{Name: "host_net_rx_bps", Kind: KindUpDown, Unit: "B/s", scope: scopeAdmin, Doc: "Instance admins: bytes per second received on the machine's physical interfaces."},
	{Name: "host_net_tx_bps", Kind: KindUpDown, Unit: "B/s", scope: scopeAdmin, Doc: "Instance admins: bytes per second sent on the machine's physical interfaces."},
	{Name: "uptime_up", Kind: KindGauge, Doc: "1 when an uptime monitor's check passed."},
	{Name: "uptime_latency_ms", Kind: KindGauge, Unit: "ms", Doc: "An uptime check's response time."},
	{Name: "invocations_total", Kind: KindCounter, cumulative: true, Unit: "invocations", Doc: "Function invocations."},
	{Name: "invocation_errors_total", Kind: KindCounter, cumulative: true, Unit: "invocations", Doc: "Failed function invocations."},
	{Name: "http_invocations_total", Kind: KindCounter, cumulative: true, Unit: "invocations", Doc: "Function invocations by an HTTP request (the rest are schedules and queues)."},
	{Name: "static_requests_total", Kind: KindCounter, cumulative: true, Unit: "requests", Doc: "Requests to a static site's live deployment that kild static-serve answered (previews are static_preview_requests_total)."},
	{Name: "static_request_errors_total", Kind: KindCounter, cumulative: true, Unit: "requests", Doc: "Requests to a static site's live deployment answered with a 5xx status."},
	{Name: "static_preview_requests_total", Kind: KindCounter, cumulative: true, Unit: "requests", Doc: "Requests to a static site's deployment previews (<deployment>--<site> hosts), counted apart from its live traffic."},
	{Name: "static_preview_request_errors_total", Kind: KindCounter, cumulative: true, Unit: "requests", Doc: "Requests to a static site's deployment previews answered with a 5xx status."},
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
		if strings.EqualFold(m.Name, n) { // CPU is cpu; an app's own name keeps its case
			if m.stored == "" {
				m.stored = m.Name
			}
			return m, true
		}
	}
	if strings.HasPrefix(n, LogMetricPrefix) { // log-based metrics (D213): counts or sums per interval, like request metrics
		return Metric{Name: n, Kind: KindCounter, delta: true, stored: n, Doc: "A log-based metric: lines (or a field's sum) per interval."}, true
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
		"top": "kQL: keep the N largest series (top 5).", "bottom": "kQL: keep the N smallest series.", "fill": "kQL: fill missing steps with a number (fill 0).",
	}
)

// SchemaView is the language for editors: sources with their fields, metric
// names, rollups, stages, units and codes.
type SchemaView struct {
	Ready    []*Ready   `json:"ready" nullable:"false" doc:"Queries that have a name, to pick and graph at once: failed_workflows by workflow."`
	Sources  []Source   `json:"sources"`
	Metrics  []Metric   `json:"metrics"`
	Rollups  []string   `json:"rollups"`
	Stages   []StageDoc `json:"stages"`
	Combine  []StageDoc `json:"combine" doc:"What kQL writes between and after whole queries: ; and & for several graphs, as and compare."`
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

// combineDocs are the words and symbols that work on whole graphs (graphs.go).
var combineDocs = []StageDoc{
	{";", "The next graph, under this one on the same time axis: metric cpu ; metric memory. Different units need it."},
	{"&", "Another line in the same graph, for values of one kind of unit: metric memory & metric memory_limit."},
	{"compare", "The same line from earlier, dashed, in the same graph: | compare 1d, or several: | compare 1d, 7d. It comes last."},
	{"as", `A name for the graph, or for its line: metric memory as "Memory".`},
}

// Examples are shown in help and as the first suggestions.
var Examples = []Example{
	{"Failed runs by workflow (kQL)", "failed_workflows by workflow"},
	{"Share of workflow runs that fail (kQL)", "(failed_workflows / ended_workflows) | to %"},
	{"Workflows and steps in progress (kQL)", "running_workflows ; running_steps"},
	{"p95 of each step (kQL)", "step_duration by step | p95"},
	{"How long runs wait before they begin (kQL)", "workflow_delay | p95"},
	{"What failed runs say (kQL)", "workflow_runs{status=failed}"},
	{"Requests per second by status class", "http rollup count by http_status_class | rate"},
	{"p95 latency", "http rollup histogram(total_duration) | p95"},
	{"p95 latency by service", "http rollup histogram(total_duration) by service | p95"},
	{"p95 of 5xx", "http{http_status>=500} rollup histogram(total_duration) | p95"},
	{"5xx share", "((http{http_status>=500} rollup count) / (http rollup count)) | to %"},
	{"Latency heatmap of GET", "http{method=GET} rollup histogram(total_duration)"},
	{"Slow requests", "http{total_duration>2s}"},
	{"Error logs per second by service", "logs{level=error} rollup count by service | rate"},
	{"CPU and memory (kQL)", `metric cpu | sum as "CPU" ; metric memory | sum as "Memory"`},
	{"Requests today and a day ago (kQL)", "http rollup count | rate | compare 1d"},
	{"Memory and its limit in one graph (kQL)", "metric memory | max & metric memory_limit | max"},
	{"Memory by service", "metric memory | sum by service"},
	{"Memory use against the limit", "metric memory_percent | max by service"},
	{"CPU use against the limit", "metric cpu_percent | max by service"},
	{"Volumes filling up", "metric volume_percent | max by service"},
	{"Every sandbox's memory", "metric memory{kind=sandbox} | sum"},
	{"Running services by backend", "metric services_running | sum by backend"},
	{"When each deployment went live", "metric deployment_revision | max by service"},
	{"Requests as a share of a day ago (kQL)", "(http rollup count) / (http rollup count offset 1d)"},
	{"Failed traces", "traces{status=error}"},
	{"Deployment preview traffic (kQL)", "http{preview=true} rollup count by host | rate"},
}

// Schema describes the language.
func Schema() SchemaView {
	v := SchemaView{Ready: ready, Rollups: rollupFns, Units: unitNames(), Combine: combineDocs, Codes: Codes(), Examples: Examples}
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
