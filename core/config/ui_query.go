package config

import "time"

// The query explorer at the top of the Metrics page and the request charts (D155).
var (
	UIQueryShow     = NewBool("ui.query.explorer", true, ui(Desc("Query explorer", "Show the query bar and chart at the top of the Metrics page."))...)
	UIQueryDefault  = NewString("ui.query.default", "http rollup count by http_status_class | rate", ui(Desc("Default query", "What the explorer runs when the address names no query."))...)
	UIQueryRange    = NewEnum("ui.query.default_range", "1h", []string{"15m", "1h", "6h", "24h", "7d", "30d"}, ui(Desc("Default explorer range", ""))...)
	UIQueryChips    = NewString("ui.query.chips", "p95 latency: http rollup histogram(total_duration) | p95; p95 by service: http rollup histogram(total_duration) by service | p95; p95 of 5xx: http{http_status>=500} rollup histogram(total_duration) | p95; 5xx share: ((http{http_status>=500} rollup count) / (http rollup count)) | to %; Errors by service: logs{level>=error} rollup count by service", ui(Desc("Suggested queries", "The chips under the query bar, as Title: query, separated by semicolons. Saved queries are added after them."), IsAdvanced())...)
	UIQueryLines    = NewString("ui.query.percentile_lines", "p50, p99", ui(Desc("Lines over the heatmap", "Percentile lines drawn over a latency heatmap at first (p50, p90, p95, p99, avg), comma-separated. Toggle them above the chart."))...)
	UIQueryLiveMin  = NewDuration("ui.query.live_min_interval", 5*time.Second, ui(Desc("Live refresh at most every", "A live query is run again once per step, but not more often than this."), Range(1000, 600_000), UnitOf("ms"), IsAdvanced())...)
	UIQueryCheck    = NewDuration("ui.query.check_delay", 250*time.Millisecond, ui(Desc("Check while typing after", "Pause in typing before the query is checked and errors are underlined."), Range(0, 5000), UnitOf("ms"), IsAdvanced())...)
	UIQueryHeight   = NewInt("ui.query.chart_height", 240, ui(Desc("Explorer chart height", ""), Range(120, 800), UnitOf("px"))...)
	UIQueryHistory  = NewInt("ui.query.history_max", 50, ui(Desc("Queries remembered", "Recent queries kept in this browser for the query bar's history (arrow up)."), Range(0, 1000), IsAdvanced())...)
	UIQueryRequests = NewBool("ui.query.request_charts", true, ui(Desc("Request charts", "Request rate by status class, error share, latency percentiles and the latency heatmap on the Metrics page and each service's Metrics tab."))...)
)
