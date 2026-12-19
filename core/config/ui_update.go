package config

import "time"

// Settings › Updates (web/src/update). The updater's own settings (channel,
// check interval, source, signature) live with core/update.
// After changing this file run `bun run gen:settings` in web/.

var (
	UIUpdatePoll       = NewDuration("ui.update.poll_interval", time.Second, ui(Desc("Update progress refresh", "While an update runs, its progress is re-read this often. The server restarts during an update, so a few refreshes fail; the screen shows Reconnecting meanwhile."), Range(250, 30000), StepOf(250), UnitOf("ms"), IsAdvanced())...)
	UIUpdateIdlePoll   = NewDuration("ui.update.idle_poll_interval", 5*time.Minute, ui(Desc("Update status refresh", "How often the dashboard re-reads the update status when nothing runs, to notice a release the server found."), Range(10000, 3600000), StepOf(10000), UnitOf("ms"), IsAdvanced())...)
	UIUpdateToast      = NewBool("ui.update.notify", true, ui(Desc("Tell me about new releases", "Show a notice when a newer Kild release is available (admins only). Each version is announced once."))...)
	UIUpdateNotesLines = NewInt("ui.update.notes_lines", 8, ui(Desc("Release notes preview", "Lines of release notes shown before Show all."), Range(2, 100))...)
	UIUpdateReload     = NewDuration("ui.update.reload_delay", 1500*time.Millisecond, ui(Desc("Reload after an update", "When an update or rollback finishes while the dashboard is open, it reloads itself after this long to load the dashboard that came with the new version. 0 reloads at once."), Range(0, 30000), StepOf(250), UnitOf("ms"), IsAdvanced())...)
	UIUpdateHistory    = NewInt("ui.update.history", 8, ui(Desc("Past updates shown", "How many past updates and rollbacks the Updates card lists."), Range(0, 30))...)
)
