package config

import "time"

// Service panel, forms, screens and Settings-screen settings (agent P). After
// changing this file run `bun run gen:settings` in web/.

var (
	// ---- service panel ----
	UIPanelHistoryOpen  = NewBool("ui.panel.history_open", true, ui(Desc("Show deployment history", "Failed and old deployments are listed under the divider. Toggling the history in the panel remembers your choice here."))...)
	UIPanelHistoryLimit = NewInt("ui.panel.history_limit", 20, ui(Desc("Deployments in history", "Older deployments are behind a \"Show more\" button."), Range(5, 200))...)
	UIPanelElapsedTick  = NewDuration("ui.panel.elapsed_tick", time.Second, ui(Desc("Build timer refresh", "How often the elapsed time of a running build ticks."), Range(100, 5000), StepOf(100), UnitOf("ms"), IsAdvanced())...)

	// ---- variables ----
	UIVarsRevealHover  = NewBool("ui.variables.reveal_on_hover", true, ui(Desc("Reveal values on hover", "Hovering a masked variable shows its value. Off: click the eye to reveal."))...)
	UIVarsPlatformOpen = NewBool("ui.variables.platform_open", false, ui(Desc("Show Kild variables expanded", "The KILD_ variables group starts open."))...)

	// ---- metrics ----
	UIMetricsChartHeight = NewInt("ui.metrics.chart_height", 132, ui(Desc("Chart height", "Height of each chart in the service panel's Metrics tab."), Range(60, 480), UnitOf("px"))...)
	UIMetricsPageHeight  = NewInt("ui.metrics.page_chart_height", 96, ui(Desc("Metrics page chart height", "Height of each small chart on the Metrics page."), Range(48, 400), UnitOf("px"))...)
	UIMetricsLogHeight   = NewInt("ui.metrics.log_height", 440, ui(Desc("Log explorer height", "Height of the log explorer under the Metrics page's charts."), Range(200, 2000), UnitOf("px"))...)
	UIMetricsLiveTail    = NewBool("ui.metrics.live_tail", true, ui(Desc("Live charts", "Append new samples to open charts as they arrive."))...)
	UIMetricsCursorSync  = NewBool("ui.metrics.cursor_sync", true, ui(Desc("Linked cursors", "Hovering one chart shows the same moment on the others."))...)
	UIMetricsChartStyle  = NewEnum("ui.metrics.chart_style", "area", []string{"area", "line", "step", "bar"}, ui(Desc("Metrics page charts", "How the Metrics page draws a service's charts until you pick a style for that service from its menu: area, line, step or bars."))...)
	UIMetricsZeroFill    = NewBool("ui.metrics.zero_fill", true, ui(Desc("Draw missing points at zero", "A time with no data is drawn at 0 on query charts (counts, rates, shares), so lines run on instead of breaking off. Durations such as p95 latency keep their gap. Off: every missing point is a gap."))...)

	// ---- activity ----
	UIActivityPage = NewInt("ui.activity.page_size", 30, ui(Desc("Activity entries per page", "How many activity entries the feed loads at a time; scroll to the end for older ones."), Range(5, 200))...)

	// ---- icon picker ----
	UIIconsRecent = NewInt("ui.icons.recent", 16, ui(Desc("Recent icons", "How many recently picked icons the picker remembers."), Range(0, 48))...)
	UIIconsPage   = NewInt("ui.icons.page", 240, ui(Desc("Icons drawn at once", "The Icons tab draws this many, then more as you scroll."), Range(60, 2000), IsAdvanced())...)

	// ---- emoji (Twemoji packs, web/src/panel/emoji.ts) ----
	UIEmojiPreload      = NewBool("ui.emoji.preload", true, ui(Desc("Preload emoji", "Download every emoji group in the background, one at a time, so the picker opens instantly. Off: a group downloads the first time one of its emoji is shown."))...)
	UIEmojiPreloadDelay = NewDuration("ui.emoji.preload_delay", 400*time.Millisecond, ui(Desc("Pause between emoji groups", "How long the background preload waits (after the browser is idle) before the next group."), Range(0, 10000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIEmojiFadeIn       = NewDuration("ui.emoji.fade_in", 200*time.Millisecond, ui(Desc("Emoji fade-in", "How long an emoji takes to fade in when its group arrives. 0 shows it at once."), Range(0, 1000), StepOf(10), UnitOf("ms"), IsAdvanced())...)

	// ---- settings screen ----
	UISettingsDebounce = NewDuration("ui.settings.debounce", 350*time.Millisecond, ui(Desc("Save delay for sliders", "Slider changes preview instantly and are saved once you pause this long."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	// A setting opened from a link (/settings#key, docs/18-ui-design.md "Setting links") glows this long, like VS Code's "go to setting" focus.
	UISettingsHighlight = NewDuration("ui.settings.highlight_duration", 1800*time.Millisecond, ui(Desc("Highlight on arrival", "How long a setting or component field opened from a link stays lit up. 0 turns the glow off."), Range(0, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)

	// ---- sign-in and setup ----
	UIAuthWelcome         = NewBool("ui.auth.welcome", true, ui(Desc("Welcome moment", "Show a short welcome after creating the owner account."))...)
	UIAuthWelcomeDuration = NewDuration("ui.auth.welcome_duration", 2400*time.Millisecond, ui(Desc("Welcome length", "How long the welcome stays before the dashboard opens."), Range(500, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
)
