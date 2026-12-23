package config

import "time"

// Sandboxes tab (web/src/sandboxes, D90). The server's sandbox settings live
// with core/sandbox. After changing this file run `bun run gen:settings` in web/.

var (
	UISandboxExtend       = NewString("ui.sandboxes.extend_minutes", "10, 60, 240", ui(Desc("Time to add", "The choices of \"Add time\" on a sandbox, in minutes added to its extra time (comma-separated). The first is the one-click button on its Info tab (\"Add 10 min\")."))...)
	UISandboxTick         = NewDuration("ui.sandboxes.countdown_tick", time.Second, ui(Desc("Countdown refresh", "How often the time left on sandboxes updates."), Range(250, 60000), UnitOf("ms"), IsAdvanced())...)
	UISandboxOutput       = NewInt("ui.sandboxes.output_bytes", 1<<20, ui(Desc("Command output kept", "How much of a command's output the Run view keeps on screen; older output scrolls away."), Range(4096, 64<<20), UnitOf("bytes"), IsAdvanced())...)
	UISandboxHistory      = NewInt("ui.sandboxes.history", 50, ui(Desc("Command history", "Commands the Run view remembers per sandbox (Up and Down recall them)."), Range(0, 1000))...)
	UISandboxSoonWarn     = NewDuration("ui.sandboxes.timeout_warning", 5*time.Minute, ui(Desc("Timeout warning", "Time left below which a sandbox's countdown turns to a warning."), Range(0, 3600000), UnitOf("ms"))...)
	UISandboxPortsPoll    = NewDuration("ui.sandboxes.ports_poll", 3*time.Second, ui(Desc("Listening ports check", "How often the Ports tab looks for ports listening inside a running sandbox, to suggest exposing them. 0: only when the tab opens."), Range(0, 600000), UnitOf("ms"), IsAdvanced())...)
	UISandboxPoolSlider   = NewInt("ui.sandboxes.pool_slider_max", 10, ui(Desc("Machines ready: end of the slider", "The most the slider of the warm pool goes to. More can be typed, up to what sandbox.pool.running allows."), Range(1, 100), IsAdvanced())...)
	UISandboxTemplates    = NewInt("ui.sandboxes.pool_templates", 4, ui(Desc("Templates shown", "How many templates the warm pool lists before \"Show all\"."), Range(1, 100), IsAdvanced())...)
	UISandboxPoolRefresh  = NewDuration("ui.sandboxes.pool_refresh", time.Second, ui(Desc("Warm pool refresh", "The warm pool is read again at most this often while it changes."), Range(100, 60000), UnitOf("ms"), IsAdvanced())...)
	UISandboxDefaultTab   = NewEnum("ui.sandboxes.default_tab", "terminal", []string{"terminal", "run", "metrics", "info"}, ui(Desc("Opens on", "The tab a sandbox opens on."))...)
	UISandboxMetricsRange = NewEnum("ui.sandboxes.metrics_range", "5m", []string{"1m", "5m", "10m", "30m", "1h"}, ui(Desc("Metrics range", "How far back a sandbox's Metrics tab looks when it opens."))...)
)
