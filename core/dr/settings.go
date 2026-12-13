package dr

import (
	"github.com/lu2000luk/kild/core/config"
)

// Settings (instance.yaml, KILD_* or the Settings page).
var (
	SetExportDir = config.NewString("backup.instance.dir", "",
		config.Desc("Instance export folder", "Where server-side instance exports are kept. Empty: <data>/backups/instance. Copy them off this host too (3-2-1 rule)."),
		config.IsAdvanced())
	SetExportKeep = config.NewInt("backup.instance.keep", 7,
		config.Desc("Instance exports to keep", "Older exports are deleted when a new one succeeds. 0 keeps every export."),
		config.Range(0, 1000))
	SetExportSchedule = config.NewString("backup.instance.schedule", "",
		config.Desc("Instance export schedule", "Cron expression (5 fields, server time) for automatic instance exports, e.g. \"0 3 * * *\" for 03:00 daily. Empty: off."))
	SetExportComponentState = config.NewBool("backup.instance.include_component_state", false,
		config.Desc("Include all component state", "Scheduled and dashboard exports include every component's state folder, not only the router's certificates. Caches and telemetry can make exports large."),
		config.IsAdvanced())
	SetScryptLogN = config.NewInt("backup.instance.passphrase_work_factor", 18,
		config.Desc("Passphrase work factor", "scrypt cost (log2 N) for exports that a passphrase also opens. Each step doubles the time to open the export and to guess the passphrase."),
		config.Range(15, maxScryptN), config.IsAdvanced())
	SetSpaceFactor = config.NewFloat("backup.instance.import_space_factor", 3,
		config.Desc("Import disk space factor", "An import needs this many times the export's uncompressed size free on the target disk (staging copy, database, indexes)."),
		config.Range(1, 20), config.IsAdvanced())
)
