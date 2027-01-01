package ql

// Result is a query's answer.
type Result struct {
	Kind    string `json:"kind" enum:"rows,traces,spans,counter,updown,gauge,histogram" doc:"What came back: event rows, trace or span rows, numeric series of an OpenTelemetry kind, or histograms (a heatmap)."`
	Unit    string `json:"unit,omitempty" doc:"The values' unit: ms, B, requests/s, %…"`
	StartMs int64  `json:"startMs"`
	EndMs   int64  `json:"endMs"`
	StepMs  int64  `json:"stepMs" doc:"Time between points; each point covers [t, t+step)."`
	// IncompleteFromMs: points at or after it are still filling up (the range ends now).
	IncompleteFromMs int64        `json:"incompleteFromMs,omitempty"`
	Series           []SeriesOut  `json:"series" doc:"Numeric results, one per label set."`
	Buckets          []BucketOut  `json:"buckets,omitempty" doc:"Histogram results: the bucket bounds, low to high."`
	Heat             []HeatOut    `json:"heat,omitempty" doc:"Histogram results: counts per point and bucket, per label set."`
	Stats            *Stats       `json:"stats,omitempty" doc:"Histogram results: count, avg, p50, p90, p99 and max over the whole range."`
	Rows             []RowOut     `json:"rows,omitempty" doc:"Event rows, newest first."`
	Traces           []TraceOut   `json:"traces,omitempty"`
	Spans            []SpanOut    `json:"spans,omitempty"`
	Truncated        bool         `json:"truncated,omitempty" doc:"More rows matched than telemetry.query.max_rows."`
	Warnings         []Diagnostic `json:"warnings"`
	Plan             Plan         `json:"plan"`
	Labels           []string     `json:"labels" doc:"The label names the series carry."`
	// Graphs is only there for a query that uses ; & as or compare.
	Graphs []Graph `json:"graphs,omitempty" doc:"The graphs of a query with several (;), a name (as) or a comparison (compare), top to bottom, all on the same time axis. Absent for every other query. The fields beside it repeat the first graph that could be read."`
}

// Graph is one graph of a query with several.
type Graph struct {
	Name   string       `json:"name,omitempty" doc:"What as called it."`
	Query  string       `json:"query" doc:"The text of this graph alone: it runs by itself."`
	Parts  []int        `json:"parts" nullable:"false" doc:"Which queries of the text it draws, counted from 0 over every ; and &."`
	Errors []Diagnostic `json:"errors,omitempty" doc:"Why this graph, or a line of it, could not be read. The other graphs are not affected."`
	Result *Result      `json:"result,omitempty" doc:"What to draw: the answer this graph's query gives by itself. Absent when nothing of it could be read."`
}

// SeriesOut is one line: [time ms, value] pairs, oldest first, missing points left out.
type SeriesOut struct {
	Labels map[string]string `json:"labels"`
	Points [][2]float64      `json:"points"`
	Name   string            `json:"name,omitempty" doc:"The query it comes from, by its name (as) or its metric, when a graph draws several or gives a name."`
	Part   int               `json:"part,omitempty" doc:"Which query of the text it comes from, counted from 0 over every ; and &."`
	// CompareMs: the points are this much older than their times say.
	CompareMs int64 `json:"compareMs,omitempty" doc:"Set by compare: the same line this many milliseconds earlier, moved onto the graph's time."`
}

// BucketOut is a histogram bucket's bounds.
type BucketOut struct {
	Lo float64 `json:"lo"`
	Hi float64 `json:"hi" doc:"0 for the open-ended last bucket."`
}

// HeatOut is one histogram series: per point (aligned with times), the count in each bucket.
type HeatOut struct {
	Labels map[string]string `json:"labels"`
	Times  []int64           `json:"times"`
	Counts [][]float64       `json:"counts"`
}

// Stats summarise a distribution over the whole range.
type Stats struct {
	Count float64  `json:"count"`
	Avg   *float64 `json:"avg"`
	P50   *float64 `json:"p50"`
	P90   *float64 `json:"p90"`
	P99   *float64 `json:"p99"`
	Max   *float64 `json:"max"`
	Exact bool     `json:"exact" doc:"Computed from every event; false: estimated from histogram buckets."`
}

// RowOut is an event: a request or a log line.
type RowOut struct {
	TimeMs  int64             `json:"timeMs"`
	Level   string            `json:"level,omitempty"`
	Message string            `json:"message"`
	TraceID string            `json:"traceId,omitempty"`
	Labels  map[string]string `json:"labels"`
	Fields  map[string]string `json:"fields" doc:"The source's fields under their RailQL names (http: method, path, http_status, total_duration…), and custom keys as @key."`
}

// TraceOut is a trace row.
type TraceOut struct {
	TraceID    string   `json:"traceId"`
	RootName   string   `json:"rootName"`
	Service    string   `json:"service"`
	ResourceID string   `json:"resourceId,omitempty"`
	StartMs    int64    `json:"startMs"`
	DurationUs int64    `json:"durationUs"`
	Spans      int      `json:"spans"`
	Error      bool     `json:"error"`
	Services   []string `json:"services"`
	Workflow   string   `json:"workflow,omitempty" doc:"The trace is a run of this workflow."`
	Running    bool     `json:"running,omitempty" doc:"The run was not over when Kild last heard of it: durationUs is what is known so far, not how long it took."`
}

// SpanOut is a span row.
type SpanOut struct {
	TraceID      string `json:"traceId"`
	SpanID       string `json:"spanId"`
	ParentSpanID string `json:"parentSpanId,omitempty"`
	Name         string `json:"name"`
	Service      string `json:"service"`
	StartUs      int64  `json:"startUs"`
	DurationUs   int64  `json:"durationUs"`
	Error        bool   `json:"error"`
	Running      bool   `json:"running,omitempty" doc:"It was not over when Kild last heard of it, so durationUs is not how long it took."`
}

// Plan is how the query ran: one step per store call.
type Plan struct {
	Source string     `json:"source" enum:"raw,preaggregated,metrics,mixed,none" doc:"raw: from log records. preaggregated: from the per-interval request metrics. metrics: from the metrics store."`
	Note   string     `json:"note,omitempty" doc:"Why that source was picked."`
	Steps  []PlanStep `json:"steps"`
	TookMs int64      `json:"tookMs"`
}

// PlanStep is one store call.
type PlanStep struct {
	What   string `json:"what" doc:"The part of the query it answers."`
	Call   string `json:"call" doc:"The store call: LogStats, QueryMetrics, SearchLogs…"`
	Native string `json:"native" doc:"The store's own query (LogsQL, MetricsQL)."`
	Filter string `json:"filter" doc:"The Kild filter sent to the store."`
	StepMs int64  `json:"stepMs"`
	Series int    `json:"series" doc:"Series or rows that came back."`
	TookMs int64  `json:"tookMs"`
}
