package config

import "time"

// Settings › Updates screen (web/src/updates): automatic updates of deployed
// apps. The server's settings live in core/autoupdate. After changing this
// file run `bun run gen:settings` in web/.

var (
	UIUpdatesPoll    = NewDuration("ui.updates.poll_interval", 3*time.Second, ui(Desc("Update progress refresh", "While an update is preparing, deploying or soaking, its state is re-fetched this often."), Range(1000, 120000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UIUpdatesRefresh = NewDuration("ui.updates.refresh_interval", time.Minute, ui(Desc("Updates refresh", "How often Settings › Updates re-reads every service's state while it is open."), Range(5000, 3600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UIUpdatesHistory = NewInt("ui.updates.history_shown", 8, ui(Desc("History shown", "Update events listed per service before a Show all button."), Range(1, 100))...)
)
