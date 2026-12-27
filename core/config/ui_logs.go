package config

import "time"

// Log view settings (search, level and time filters, sharing). The server's
// share and filter settings are logs.* in core/api. After changing this file
// run `bun run gen:settings` in web/.

var (
	UILogsSearchDebounce = NewDuration("ui.logs.search_debounce", 120*time.Millisecond, ui(Desc("Log search delay", "Typing in a log search waits this long before filtering, so long logs never block the keyboard."), Range(0, 2000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UILogsTimestamps     = NewEnum("ui.logs.timestamps", "time", []string{"time", "datetime", "relative", "off"}, ui(Desc("Log timestamps", "The time column in log views: wall clock, full date and time, time ago, or hidden."))...)
	UILogsWrap           = NewBool("ui.logs.wrap", true, ui(Desc("Wrap long log lines", "Off keeps each line on one row and scrolls sideways."))...)
	UILogsLineNumbers    = NewBool("ui.logs.line_numbers", true, ui(Desc("Log line numbers", ""))...)
	UILogsStderrLevel    = NewEnum("ui.logs.stderr_level", "error", []string{"error", "warn", "info"}, ui(Desc("Level of plain stderr lines", "Lines on stderr that carry no level of their own (no JSON level, no logfmt level=, no ERROR/WARN word) count as this level. The server's log filters use the instance value."))...)
	UILogsOlderPage      = NewInt("ui.logs.older_page", 500, ui(Desc("Older lines per fetch", "Scrolling to the top of a log asks the server for this many older matching lines."), Range(50, 10000), IsAdvanced())...)
	UILogsTimePresets    = NewString("ui.logs.time_presets", "5m,15m,1h,24h", ui(Desc("Log time presets", "Comma-separated durations offered in the time filter (s, m, h, d), besides This deployment and Custom."), IsAdvanced())...)
	UILogsRedactDefault  = NewBool("ui.logs.redact_default", true, ui(Desc("Redact secrets when sharing logs", "Whether the redact switch starts on when uploading logs to a paste service. Masks the environment's secret variable values and common token patterns."))...)
	UILogsRowHeight      = NewInt("ui.logs.row_height", 18, ui(Desc("Log row height", "Height of one log line in pixels."), Range(14, 32), UnitOf("px"), IsAdvanced())...)
	UILogsStickThreshold = NewInt("ui.logs.stick_threshold", 24, ui(Desc("Follow output distance", "Within this many pixels of the bottom, a log keeps scrolling with new lines."), Range(0, 400), UnitOf("px"), IsAdvanced())...)
	UILogsColorize       = NewBool("ui.logs.colorize", true, ui(Desc("Color log lines", "Tints level words (INFO, WARN, ERROR), HTTP status codes, build steps, cache hits, durations and hashes, like a terminal does."))...)
	UILogsMarkers        = NewBool("ui.logs.markers", true, ui(Desc("Draw log line markers", "Lines that start with a [kild:…] marker get its colour, a stopwatch on steps, a countdown on waits, a time-left bar on health checks a skull on kills and a check mark on finished builds. Off shows them as plain lines (the tag stays hidden)."))...)
	UILogsMarkerTick     = NewDuration("ui.logs.marker_tick", 100*time.Millisecond, ui(Desc("Log timer refresh", "How often a running step's stopwatch and a wait's countdown redraw."), Range(50, 2000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UILogsFoldProgress   = NewBool("ui.logs.fold_progress", true, ui(Desc("Fold progress lines", "In build logs, a progress line (a bar, a rate, a percentage) replaces the earlier one of the same shape, the way a terminal redraws it, instead of piling up a copy every few seconds."))...)
	UILogsMaxHighlights  = NewInt("ui.logs.max_matches", 100000, ui(Desc("Most search matches counted", "A search stops counting matches past this many, so a pattern like . on a huge log stays fast."), Range(100, 1000000), IsAdvanced())...)
)
