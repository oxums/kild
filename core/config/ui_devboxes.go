package config

import "time"

// Dev boxes page (web/src/devboxes, D212). The server's dev box settings live
// with core/coding (devbox.*).

var (
	UIDevboxTick        = NewDuration("ui.devboxes.countdown_tick", time.Second, ui(Desc("Countdown refresh", "How often the time until an idle dev box stops updates."), Range(250, 60000), UnitOf("ms"), IsAdvanced())...)
	UIDevboxIdleWarn    = NewDuration("ui.devboxes.idle_warning", 5*time.Minute, ui(Desc("Idle stop warning", "Time left below which a dev box's idle countdown turns to a warning."), Range(0, 3600000), UnitOf("ms"))...)
	UIDevboxListRefresh = NewDuration("ui.devboxes.list_refresh", 30*time.Second, ui(Desc("List refresh", "While a dev box runs, how often the list is asked again for idle timers (they change without events). 0: only on events."), Range(0, 600000), UnitOf("ms"), IsAdvanced())...)
	UIDevboxLogRefresh  = NewDuration("ui.devboxes.log_refresh", 2*time.Second, ui(Desc("Setup log refresh", "How often the open dev box's setup log is fetched while it boots or sets up. 0: only when its step changes."), Range(0, 60000), UnitOf("ms"), IsAdvanced())...)
	UIDevboxOwnerFilter = NewEnum("ui.devboxes.owner_filter", "mine", []string{"mine", "all"}, ui(Desc("Shows first", "Whose dev boxes the page lists when it opens: yours or everyone's."))...)
	UIDevboxDefaultPane = NewEnum("ui.devboxes.default_pane", "overview", []string{"overview", "shell"}, ui(Desc("Opens on", "The view a dev box opens on; Shell only when it is yours and running."))...)
)
