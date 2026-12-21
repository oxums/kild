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
	UIQueryAutorun  = NewDuration("ui.query.autorun_delay", time.Second, ui(Desc("Run after typing stops", "The explorer runs the query in the bar once you stop typing for this long, when it has no errors and differs from the one on the chart. Enter and Run still run it at once."), Range(0, 60_000), StepOf(100), UnitOf("ms"), ZeroMeans("Off: only Enter and Run"))...)
	UIQueryMaxLines = NewInt("ui.query.max_lines", 8, ui(Desc("Query bar lines", "The query bar grows with a long query up to this many lines, then scrolls."), Range(1, 40))...)
	UIQuerySuggest  = NewInt("ui.query.suggestions_max", 12, ui(Desc("Suggestions listed", "Most suggestions the query bar lists at once."), Range(3, 50), IsAdvanced())...)
	UIQueryGhost    = NewBool("ui.query.ghost_text", true, ui(Desc("Suggestion preview", "Show the rest of the first suggestion in grey after the caret; Tab takes it."))...)
	UIQueryDocs     = NewBool("ui.query.suggestion_docs", true, ui(Desc("Suggestion details", "Show the selected suggestion's signature, description and an example beside the list."))...)
	UIQueryValues   = NewInt("ui.query.value_suggestions", 20, ui(Desc("Values from your data", "After field= the query bar suggests the values seen most in the last hour (paths, hosts and so on), at most this many. It costs one small query per field."), Range(0, 200), ZeroMeans("Off: only fixed values"), IsAdvanced())...)
	UIQueryRecent   = NewInt("ui.query.recent_suggestions", 5, ui(Desc("Recent queries suggested", "Recent queries listed first when the query bar is empty or you type the start of one."), Range(0, 50), IsAdvanced())...)
	UIQueryAINote   = NewDuration("ui.query.ai_note_duration", 15*time.Second, ui(Desc("AI change note", "How long the note under the query bar stays after the spark button changed the query (what changed, and Undo). Hovering it keeps it; running the query with Enter closes it."), Range(1000, 120_000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UIQueryAIHints  = NewString("ui.query.ai_suggestions", "Make it a heatmap|Group by service|Only 5xx|Compare with a day ago", ui(Desc("AI request suggestions", "One-click requests under the spark button's prompt, separated by |. Empty shows none."))...)
	UIQuerySavedMin = NewInt("ui.query.saved_search_from", 8, ui(Desc("Search saved queries from", "A search field appears beside the saved queries once there are more than this many."), Range(0, 500), ZeroMeans("Always"), IsAdvanced())...)
	UIQueryRequests = NewBool("ui.query.request_charts", true, ui(Desc("Request charts", "Request rate by status class, error share, latency percentiles and the latency heatmap on the Metrics page and each service's Metrics tab."))...)
)
