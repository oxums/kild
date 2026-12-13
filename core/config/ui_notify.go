package config

import "time"

// Notification inbox, bell and channel settings screens (web/src/notify). The
// server's own notification settings are notify.* with core/notify.
// After changing this file run `bun run gen:settings` in web/.

var (
	UINotifyBellSize  = NewInt("ui.notify.bell_size", 20, ui(Desc("Notifications in the bell", "How many of the latest notifications the top-bar bell lists; View all opens the full inbox."), Range(5, 100))...)
	UINotifyPageSize  = NewInt("ui.notify.page_size", 50, ui(Desc("Notifications per page", "How many notifications the inbox loads at a time; scrolling to the end loads the next page."), Range(10, 200))...)
	UINotifyToast     = NewEnum("ui.notify.toast", "critical", []string{"off", "critical", "all"}, ui(Desc("Toast for new notifications", "Pop a toast when a notification arrives: never, only for critical ones, or for every one. The bell counts them either way."))...)
	UINotifyToastSecs = NewDuration("ui.notify.toast_duration", 8*time.Second, ui(Desc("Notification toast duration", "How long a new-notification toast stays before it fades."), Range(2000, 60000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UINotifyPoll      = NewDuration("ui.notify.poll_interval", 30*time.Second, ui(Desc("Unread count refresh while offline", "While the live connection is down, the bell's unread count is re-fetched this often. Live events update it instantly otherwise."), Range(5000, 600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UINotifyMockEvery = NewDuration("ui.notify.mock_interval", 45*time.Second, ui(Desc("Demo notification interval", "With ?mock=1, a made-up notification arrives this often. 0 turns them off."), Range(0, 600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
)
