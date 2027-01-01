package ql

import (
	"fmt"
	"sort"
	"strings"
)

// Diagnostic is an error or warning about a query: what is wrong, why, how
// to fix it, and where (byte offsets into the query). Codes follow RailQL's
// (docs.railway.com/observability/railql/errors-and-limits) so the same
// mistake reads the same on both; Kild's own add K_ codes.
type Diagnostic struct {
	Code     string `json:"code" doc:"Stable code: E_ for errors, W_ for warnings, as in RailQL; K_ for Kild's own."`
	Severity string `json:"severity" enum:"error,warning"`
	Message  string `json:"message" doc:"What is wrong, in a sentence."`
	Why      string `json:"why,omitempty" doc:"Why it is a problem."`
	Fix      string `json:"fix,omitempty" doc:"How to fix it."`
	Start    int    `json:"start" doc:"Byte offset of the problem in the query."`
	End      int    `json:"end" doc:"Byte offset just past it."`
	Fixes    []Fix  `json:"fixes,omitempty" doc:"Corrected queries that one click runs."`
}

// Fix is a corrected query.
type Fix struct {
	Label string `json:"label"`
	Query string `json:"query"`
}

// Error is a query that cannot run: one or more error diagnostics.
type Error struct{ Diags []Diagnostic }

func (e *Error) Error() string {
	var parts []string
	for _, d := range e.Diags {
		s := d.Code + ": " + d.Message
		if d.Fix != "" {
			s += " " + d.Fix
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// CodeInfo describes an error or warning code for the reference.
type CodeInfo struct {
	Code    string `json:"code"`
	Title   string `json:"title"`
	Why     string `json:"why"`
	Fix     string `json:"fix"`
	Railway bool   `json:"railway" doc:"RailQL has the same code."`
}

// codes is every code, with why it happens and the general fix. Diagnostics
// carry a specific message and fix; these back the reference page and help.
var codes = map[string]CodeInfo{
	"E_SYNTAX":                  {Title: "The query does not parse", Why: "A word or symbol is not where the grammar allows it.", Fix: "Compare with the shape: source{filter} rollup fn(field) by label over 5min | stage."},
	"E_FILTER_SYNTAX":           {Title: "The filter does not parse", Why: "A quote or parenthesis is not closed, or a comparison has no value.", Fix: "Close every \" and ( and give each comparison a value: service=api."},
	"E_FILTER_AMBIGUOUS":        {Title: "AND and OR are mixed at one level", Why: "a b OR c could mean (a b) OR c or a (b OR c).", Fix: "Add parentheses to say which."},
	"E_FILTER_OPERATOR":         {Title: "The operator does not fit the field", Why: "Number comparisons (> >= < <=) need a numeric field; text operators need text.", Fix: "Use = or : on text fields and > < on numbers."},
	"E_FREETEXT_IN_FILTER":      {Title: "Message search on a source with no messages", Why: "Only logs and build_logs have message text.", Fix: "Compare a field instead, like path:/checkout or name:~\"checkout\"."},
	"E_UNKNOWN_SOURCE":          {Title: "Unknown source", Why: "Kild has the sources logs, build_logs, http, spans, traces, workflow_runs, workflow_steps and metric <name>, and names such as failed_workflows.", Fix: "Start with one of them."},
	"E_UNKNOWN_FIELD":           {Title: "Unknown field", Why: "The source has no field or label by that name.", Fix: "Pick one from autocomplete, or read your app's own keys with @name on logs and build_logs."},
	"E_UNKNOWN_LABEL":           {Title: "Not a label", Why: "by groups by labels (service, method, http_status_class); measurements like total_duration are rolled up instead.", Fix: "Group by a label, and read the measurement with histogram(F) or avg(F)."},
	"W_UNKNOWN_METRIC":          {Title: "Not a built-in metric", Why: "Kild knows its own metrics; any other name only has data if a service sends it over OTLP.", Fix: "Check the name, or pick the suggested one."},
	"E_UNKNOWN_VALUE":           {Title: "Value not valid here", Why: "The label takes a fixed set of values, or no service has that name.", Fix: "Pick one of the listed values."},
	"E_UNKNOWN_UNIT":            {Title: "Unknown unit", Why: "Units are ms s min h d, B kB MB GB KiB MiB GiB, and %. Minutes are min: m is not a unit.", Fix: "Write 5min, 2s, 8GiB."},
	"E_UNIT_MISMATCH":           {Title: "Units do not match", Why: "Adding bytes to seconds, or converting time to bytes, has no meaning.", Fix: "Combine values of the same kind, or drop the unit."},
	"E_UNIT_NOT_CONVERTIBLE":    {Title: "Cannot convert to that unit", Why: "to <unit> only converts within one dimension (time, bytes, ratio).", Fix: "Pick a unit of the same kind, like to s for milliseconds or to % for a ratio."},
	"E_FIELD_REQUIRED":          {Title: "The rollup needs a field", Why: "sum, avg, min, max, first, last, count_distinct and histogram read a field.", Fix: "Name it in parentheses: rollup histogram(total_duration)."},
	"E_FIELD_NOT_NUMERIC":       {Title: "The field is not a number", Why: "sum, avg, min, max and histogram need numbers.", Fix: "Use count, or count_distinct for text fields."},
	"E_STAGE_TYPE":              {Title: "The stage does not fit its input", Why: "Each stage takes certain series: percentiles need a histogram, stages need series rather than rows.", Fix: "Add the rollup or stage the message suggests."},
	"E_ROLLUP_ON_COUNTER":       {Title: "This rollup does not fit a counter", Why: "Counters are summed per step.", Fix: "Leave the rollup out (sum is the default)."},
	"E_SUM_OF_GAUGE":            {Title: "Sum of a gauge", Why: "A gauge (a limit, a temperature) is not additive: summing two limits means nothing.", Fix: "Use avg, min or max."},
	"E_RATE_ON_NON_COUNTER":     {Title: "rate on something that is not a counter", Why: "rate divides a count per step by the step; gauges and rates already are levels.", Fix: "Drop | rate, or rate a count: rollup count | rate."},
	"E_CUMSUM_ON_NON_COUNTER":   {Title: "cumsum on something that is not a counter", Why: "A running total only makes sense over counts.", Fix: "Use it after rollup count or sum."},
	"E_MERGE_ON_SCALAR":         {Title: "merge on numbers", Why: "merge combines histograms.", Fix: "Use sum, avg, min or max to combine numeric series."},
	"E_EXTRACT_GROUPED":         {Title: "A percentile with by", Why: "Percentiles are read from each histogram; grouping comes first.", Fix: "Merge first: | merge by service | p95."},
	"E_REGROUP_NOT_SUBSET":      {Title: "Grouping by a label the series no longer have", Why: "Earlier stages kept only some labels.", Fix: "Add the label to the rollup's by list."},
	"E_WINDOW_ON_STAGE":         {Title: "over after a stage", Why: "The window belongs to the rollup.", Fix: "Move over 5min before the first |."},
	"E_WITHOUT_ON_ROLLUP":       {Title: "without on a rollup", Why: "A rollup names the labels it keeps with by.", Fix: "Group with by, then drop labels in a stage: | sum without replica."},
	"E_LABELS_INCOMPATIBLE":     {Title: "The two sides of the arithmetic do not pair up", Why: "One side's labels must be a subset of the other's to match series.", Fix: "Group both sides by the same labels."},
	"E_ROWS_IN_ARITH":           {Title: "Rows in arithmetic", Why: "Only series can be added or divided.", Fix: "Roll the rows up first: (http{…} rollup count)."},
	"E_HIST_IN_ARITH":           {Title: "A histogram in arithmetic", Why: "Distributions cannot be divided.", Fix: "Extract a number first: (… | p95)."},
	"E_PAREN_PIPELINE":          {Title: "A staged query in arithmetic needs parentheses", Why: "It is unclear whether the stage applies to one side or the result.", Fix: "Wrap the side, or the whole expression, in parentheses."},
	"E_QUERY_TOO_LONG":          {Title: "Query too long", Why: "Queries are limited to keep the store responsive (setting telemetry.query.max_length).", Fix: "Shorten it or raise the setting."},
	"E_TOO_MANY_SOURCES":        {Title: "Too many sources", Why: "Each source is a store query (setting telemetry.query.max_sources).", Fix: "Split the query or raise the setting."},
	"E_QUERY_TOO_LARGE":         {Title: "The answer would be too large", Why: "A line has a point at every step, so a short step over a long range makes millions of them.", Fix: "Ask for a longer step or a shorter range."},
	"E_SERIES_LIMIT":            {Title: "Too many series", Why: "The grouping makes more lines than a chart can show (setting telemetry.query.max_series).", Fix: "Group by fewer labels, narrow the filter, or raise the setting."},
	"E_QUERY_TIMEOUT":           {Title: "The query took too long", Why: "It reads too much data for the time limit (setting telemetry.query.timeout).", Fix: "Narrow the range or the filter."},
	"E_RANGE_BEFORE_RETENTION":  {Title: "The range ends before the oldest data", Why: "Data older than the store's retention is deleted.", Fix: "Pick a more recent range, or keep data longer in the store's settings."},
	"E_NOT_SUPPORTED":           {Title: "Kild cannot do this yet", Why: "The source or feature exists in RailQL but Kild has no data or engine for it.", Fix: "The message names what to use instead."},
	"E_TOO_MANY_GRAPHS":         {Title: "Too many graphs", Why: "Every graph of a query is read on each refresh (setting telemetry.query.max_graphs).", Fix: "Remove some graphs, put lines of one kind of unit in one graph with &, or raise the setting."},
	"E_ONE_GRAPH":               {Title: "Several graphs where one number is needed", Why: "A monitor, a release check, a log-based metric and a number panel watch or show one value, so they cannot tell which graph or which day is meant.", Fix: "Keep one graph: drop the parts after ; or &, and | compare."},
	"E_COMPARE":                 {Title: "Nothing to compare here", Why: "compare draws the same line from earlier in the same graph; lists of events and heatmaps have no line.", Fix: "Compare numbers: roll the rows up (rollup count) or read a percentile (| p95) first."},
	"E_GRAPH_FAILED":            {Title: "One graph could not be read", Why: "The telemetry store failed on this graph; the others are shown.", Fix: "Run the query again, and look at the store in Settings → Components if it stays."},
	"W_DIFFERENT_UNITS":         {Title: "Different units do not share a graph", Why: "Two scales in one graph make lines cross where nothing happens.", Fix: "Write ; instead of &: the graphs stand under each other on one time axis."},
	"E_NO_STORE":                {Title: "No telemetry store", Why: "Queries run on the active o/* component.", Fix: "Start o/victoria (or o/fake in development) in Settings → Components."},
	"W_RANGE_CLAMPED":           {Title: "The range was shortened to the data kept", Why: "Older data was deleted by retention.", Fix: "Keep data longer in the store's settings for longer ranges."},
	"W_EXPENSIVE_FILTER":        {Title: "An expensive filter", Why: "A message search alone reads every line in the range.", Fix: "Add a label such as service=api."},
	"W_AGGREGATE_OF_EXTRACTION": {Title: "Averaging percentiles", Why: "The average of p95s is not the p95 of the whole.", Fix: "Merge the histograms first: | merge | p95."},
	"W_WINDOW_WIDENED":          {Title: "The window was widened", Why: "A window shorter than the step, or not a multiple of it, is rounded up to whole steps.", Fix: "Use a longer window or a shorter range."},
	"W_UNIT_ARITHMETIC":         {Title: "Arithmetic that looks like a unit conversion", Why: "| / 1024 divides the number but the series stays in bytes.", Fix: "Use | to KiB."},
	"W_WILDCARD_IN_CONTAINS":    {Title: "* in a contains comparison is a literal star", Why: ": and :~ look for the text as written.", Fix: "Use = for wildcards."},
	stepsTogether:               {Title: "Some steps share a line", Why: "A workflow makes up a name for each step, like one per item, and a line for each of them would fill the metric store (setting workflows.metrics.max_steps).", Fix: "Give steps a fixed name in the code, or raise the setting."},
	"W_ALREADY_RATE":            {Title: "Already a rate", Why: "Kild stores this metric per second, so rate changes nothing.", Fix: "Drop | rate."},
	"E_ADMIN_ONLY":              {Title: "Only instance admins read this metric", Why: "host_* and build_cache_bytes describe the machine and components every project shares, so project members do not see them.", Fix: "Ask an instance owner or admin to run it, or to make you an admin in Settings › Users."},
	"K_PREAGGREGATED":           {Title: "Answered from pre-aggregated request metrics", Why: "The range reaches past log retention or is long, so the per-minute request metrics are read instead of raw logs.", Fix: "For exact per-request detail, pick a range within log retention."},
}

// kildOnly are codes RailQL does not have (it may warn without a code).
var kildOnly = map[string]bool{"E_TOO_MANY_GRAPHS": true, "E_ONE_GRAPH": true, "E_COMPARE": true, "E_GRAPH_FAILED": true, "W_DIFFERENT_UNITS": true,
	"E_ADMIN_ONLY": true, "E_FIELD_NOT_NUMERIC": true, "E_NOT_SUPPORTED": true, "E_NO_STORE": true, "W_WINDOW_WIDENED": true,
	"W_UNIT_ARITHMETIC": true, "W_WILDCARD_IN_CONTAINS": true, "W_ALREADY_RATE": true, "W_UNKNOWN_METRIC": true, stepsTogether: true}

// Codes lists every code, sorted.
func Codes() []CodeInfo {
	out := make([]CodeInfo, 0, len(codes))
	for c, info := range codes {
		info.Code = c
		info.Railway = !strings.HasPrefix(c, "K_") && !kildOnly[c]
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

func diag(code string, start, end int, msg, fix string, fixes ...Fix) Diagnostic {
	sev := "error"
	if strings.HasPrefix(code, "W_") || strings.HasPrefix(code, "K_") {
		sev = "warning"
	}
	return Diagnostic{Code: code, Severity: sev, Message: msg, Why: codes[code].Why, Fix: fix, Start: start, End: end, Fixes: fixes}
}

func errf(code string, start, end int, fix string, format string, a ...any) *Error {
	return &Error{Diags: []Diagnostic{diag(code, start, end, fmt.Sprintf(format, a...), fix)}}
}

// replace returns q with q[start:end] replaced by s.
func replace(q string, start, end int, s string) string { return q[:start] + s + q[end:] }
