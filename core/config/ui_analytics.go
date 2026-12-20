package config

// The Analytics tab of a service (web/src/analytics). The server's settings
// live in core/analytics.

var (
	UIAnalyticsRange    = NewEnum("ui.analytics.default_range", "7d", []string{"24h", "7d", "30d", "90d", "12m"}, ui(Desc("Default analytics range", "The period the Analytics tab opens on."))...)
	UIAnalyticsHeight   = NewInt("ui.analytics.chart_height", 160, ui(Desc("Analytics chart height", ""), Range(80, 480), UnitOf("px"))...)
	UIAnalyticsFiltered = NewBool("ui.analytics.show_filtered", false, ui(Desc("Show filtered requests", "Draw the requests the counting filters kept out (bots and your own checks) on the Analytics chart."))...)
	UIColorVisitors     = NewColor("ui.color.visitors", "#4d94f5", ui(Desc("Visitors", "Analytics charts."))...)
	UIColorPageviews    = NewColor("ui.color.pageviews", "#5ec8d8", ui(Desc("Requests (analytics)", "Analytics charts: counted requests."))...)
	UIColorFiltered     = NewColor("ui.color.filtered", "#8b8b90", ui(Desc("Filtered requests", "Analytics charts: what the counting filters kept out."))...)
)
