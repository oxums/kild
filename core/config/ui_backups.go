package config

import "time"

// Backups, restore and instance export screens (web/src/backups). The server's
// own backup settings (retention defaults, destinations) live with core/backup.
// After changing this file run `bun run gen:settings` in web/.

var (
	UIBackupsPageSize        = NewInt("ui.backups.page_size", 30, ui(Desc("Backups per page", "How many backups the timeline loads at a time; scrolling to the end loads the next page."), Range(5, 200))...)
	UIBackupsSchedulePresets = NewString("ui.backups.schedule_presets", "0 * * * *, 0 */6 * * *, 0 3 * * *, 0 3 * * 0, 0 3 1 * *", ui(Desc("Backup schedule presets", "Cron expressions offered as chips in the backup policy editor, separated by commas. Their names are written from the expression."))...)
	UIBackupsNextRuns        = NewInt("ui.backups.next_runs", 3, ui(Desc("Upcoming backups shown", "How many next run times the policy editor lists under the schedule."), Range(0, 10))...)
	UIBackupsRetentionMax    = NewInt("ui.backups.retention_max", 400, ui(Desc("Largest retention count", "The highest value the retention steppers go to, per tier."), Range(10, 10000), IsAdvanced())...)
	UIBackupsPoll            = NewDuration("ui.backups.poll_interval", 5*time.Second, ui(Desc("Backup refresh while offline", "While the live connection is down, running backups, restores and exports are re-fetched this often. Live events update them instantly otherwise."), Range(1000, 120000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UIBackupsStaleAfter      = NewDuration("ui.backups.stale_after", 48*time.Hour, ui(Desc("Backup is stale after", "A resource with backups on whose newest good backup is older than this is flagged in the policy overview and on its backups screen."), Range(3600000, 2592000000), StepOf(3600000), UnitOf("ms"))...)
	UIBackupsFailureWindow   = NewDuration("ui.backups.failure_window", 7*24*time.Hour, ui(Desc("Recent failures window", "Settings › Backups lists failed backups and restore tests from this far back."), Range(3600000, 7776000000), StepOf(3600000), UnitOf("ms"), IsAdvanced())...)
	UIBackupsExportVolumes   = NewBool("ui.backups.export_volumes", false, ui(Desc("Include volumes in instance exports", "Whether the volume data switch starts on when exporting the instance. Volumes make the file much larger; the system database and config always go in."))...)
	UIBackupsExportSecrets   = NewBool("ui.backups.export_secrets", true, ui(Desc("Include config secrets in instance exports", "Whether the config secrets switch starts on when exporting the instance. They stay encrypted with the master key, which is never in the export."))...)
	UIBackupsLogTail         = NewInt("ui.backups.log_lines", 5000, ui(Desc("Backup log lines kept", "The most lines a backup's log view keeps; older lines drop off the top."), Range(100, 100000), IsAdvanced())...)
	UIBackupsMockSpeed       = NewFloat("ui.backups.mock_speed", 1, ui(Desc("Demo backup speed", "How fast backups and restores run with ?mock=1. 2 runs them twice as fast."), Range(0.1, 20), StepOf(0.1), IsAdvanced())...)
)
