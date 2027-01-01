package api

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings for the traces, dashboards and monitors screens (web/src/traces,
// dashboards, monitors). After changing this file run `bun run gen:settings` in web/.

func obsUI(group string, o ...config.Option) []config.Option {
	return append([]config.Option{config.ClientVisible(), config.In(config.ScopeUser), config.GroupOf(group)}, o...)
}

// The server never reads these: they are client settings, registered here next to the feature.
var (
	_ = config.NewEnum("ui.traces.default_range", "1h", []string{"5m", "15m", "1h", "6h", "24h", "7d"}, obsUI("traces",
		config.Desc("Default trace range", "How far back the trace search looks when you open it."))...)
	_ = config.NewInt("ui.traces.page_size", 50, obsUI("traces",
		config.Desc("Traces per page", "How many traces the search loads at a time (the server caps it at traces.search.max)."),
		config.Range(10, 500))...)
	_ = config.NewInt("ui.traces.row_height", 26, obsUI("traces",
		config.Desc("Waterfall row height", "Height of one span row in the trace waterfall."),
		config.Range(18, 48), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewInt("ui.traces.name_width", 320, obsUI("traces",
		config.Desc("Span name column", "Width of the span name column in the trace waterfall."),
		config.Range(160, 800), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewInt("ui.traces.logs_height", 220, obsUI("traces",
		config.Desc("Trace logs pane", "Height of the pane with a trace's log lines under the waterfall."),
		config.Range(80, 800), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewInt("ui.traces.logs_limit", 200, obsUI("traces",
		config.Desc("Log lines with a trace", "Most log lines loaded with a trace."),
		config.Range(10, 1000))...)
	_ = config.NewDuration("ui.traces.follow_interval", 5*time.Second, obsUI("traces",
		config.Desc("Follow runs in progress", "While a run of a workflow goes on, its trace and the list of traces are read again this often."),
		config.Range(1000, 600_000), config.StepOf(1000), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewInt("ui.dashboards.row_height", 80, obsUI("dashboards",
		config.Desc("Dashboard row height", "Height of one row of the dashboard grid; panel heights are counted in rows."),
		config.Range(40, 200), config.UnitOf("px"))...)
	_ = config.NewInt("ui.dashboards.graph_min_height", 96, obsUI("dashboards",
		config.Desc("Smallest graph in a panel", "A panel's height is shared by the graphs of its query. When each would get less than this, the panel scrolls instead."), config.UnitOf("px"), config.Range(48, 400), config.IsAdvanced())...)
	_ = config.NewString("ui.dashboards.refresh_presets", "0, 10, 30, 60, 300", obsUI("dashboards",
		config.Desc("Auto-refresh choices", "The refresh intervals offered on a dashboard, in seconds, comma-separated; 0 is off."), config.IsAdvanced())...)
	_ = config.NewInt("ui.dashboards.list_limit", 30, obsUI("dashboards",
		config.Desc("Rows in list panels", "How many log lines or traces a logs or traces panel shows."),
		config.Range(5, 200))...)
	_ = config.NewString("ui.dashboards.palette", "blue=#4d94f5, orange=#f2a65a, purple=#a372f6, green=#b5e461, pink=#f472b6, yellow=#f5c451, teal=#3fb8ad, red=#f26b6b", obsUI("dashboards",
		config.Desc("Chart colours", "Series colours in the order they are assigned, as name=#hex, comma-separated. Red is never assigned automatically: it means errors."), config.IsAdvanced())...)
	_ = config.NewInt("ui.dashboards.donut_slices", 6, obsUI("dashboards",
		config.Desc("Donut slices", "Most slices a donut panel draws, the largest first; the rest merge into one Other slice."),
		config.Range(2, 12))...)
	_ = config.NewInt("ui.dashboards.donut_thickness", 28, obsUI("dashboards",
		config.Desc("Donut ring thickness", "How thick a donut panel's ring is, as a share of its radius."),
		config.Range(10, 60), config.UnitOf("%"), config.IsAdvanced())...)
	_ = config.NewInt("ui.monitors.history_page", 50, obsUI("monitors",
		config.Desc("History per page", "How many alert history entries load at a time."),
		config.Range(10, 500), config.IsAdvanced())...)
	_ = config.NewString("ui.monitors.silence_presets", "1, 4, 24", obsUI("monitors",
		config.Desc("Silence choices", "The silence durations offered on an alert, in hours, comma-separated."))...)
	_ = config.NewDuration("ui.monitors.clock", 15*time.Second, obsUI("monitors",
		config.Desc("Relative time refresh", "How often \"fired 3 min ago\" and similar times on the monitors screen update."),
		config.Range(1000, 300000), config.StepOf(1000), config.UnitOf("ms"), config.IsAdvanced())...)
)
