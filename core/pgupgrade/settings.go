package pgupgrade

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings (pgupgrade.*).

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	// SetEnabled is the feature.
	SetEnabled = config.NewBool("pgupgrade.enabled", true,
		config.Desc("Guided Postgres upgrades", "Move a Postgres database to a newer major version with its data: a check, a rehearsal on a copy, a comparison, and a way back. Off: no new ones start; one that runs is finished, and going back still works."), config.ClientVisible())
	setDumpMax = config.NewInt("pgupgrade.dump_max_bytes", 20<<30,
		config.Desc("Dump and restore up to", "Databases up to this size are upgraded with a dump and a restore, which rebuilds everything. Larger ones use pg_upgrade on a copy where both images fit together, which is much faster."), config.UnitOf("bytes"), config.Range(0, 1<<50), scoped)
	setWindow = config.NewDuration("pgupgrade.revert.window", 7*24*time.Hour,
		config.Desc("Time to go back after an upgrade", "How long the volume with the old version's data is kept after an upgrade. Until then you can go back; after it the volume is deleted."), config.UnitOf("ms"), config.Range(60_000, 366*24*3_600_000), scoped)
	setAnalyze = config.NewBool("pgupgrade.analyze", true,
		config.Desc("Collect statistics before the switch", "Run ANALYZE on the upgraded copy before it goes live. Off: writes stop for less time, and queries may be slow until autovacuum has done it."), scoped)
	setTimeout = config.NewDuration("pgupgrade.timeout", 6*time.Hour,
		config.Desc("Upgrade timeout", "How long a rehearsal, or an upgrade, may take in all. After it everything is undone and the old version goes on."), config.UnitOf("ms"), config.Range(60_000, 31*24*3_600_000), scoped)
	setStopLimit = config.NewDuration("pgupgrade.writes_stop_limit", 0,
		config.Desc("Longest stop of an upgrade", "When the database has been stopped for longer than this and the new version is not ready, Kild gives up and starts the old one again. 0: three times what the rehearsal took, at least 10 minutes. Without a rehearsal: as long as pgupgrade.timeout."), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), scoped)
	setStale = config.NewDuration("pgupgrade.rehearsal.max_age", 7*24*time.Hour,
		config.Desc("Rehearsal valid for", "An upgrade needs a rehearsal that is not older than this, so that its time estimate still means something. The upgrade itself always copies the data again. Whoever starts one can choose to do without a rehearsal."), config.UnitOf("ms"), config.Range(60_000, 366*24*3_600_000), scoped)
	setHashMax = config.NewInt("pgupgrade.compare.max_bytes", 10<<30,
		config.Desc("Compare contents up to", "Tables up to this size are compared by what every row holds. Of larger ones the rows are counted. 0: only count."), config.UnitOf("bytes"), config.Range(0, 1<<50), scoped)
	setJobs = config.NewInt("pgupgrade.jobs", 0,
		config.Desc("Parallel work in an upgrade", "How many tables are dumped, restored, indexed and analyzed at the same time. 0: half of the processors, at most 4."), config.Range(0, 64), scoped)
	setMemory = config.NewInt("pgupgrade.memory", 256<<20,
		config.Desc("Memory for an upgrade", "Shared buffers, and memory for each index build, of the servers that work on the copy next to the live one."), config.UnitOf("bytes"), config.Range(16<<20, 1<<40), scoped, config.IsAdvanced())
	setStart = config.NewDuration("pgupgrade.start_timeout", 10*time.Minute,
		config.Desc("Start wait of an upgrade", "How long a server on the copy may take to start or to stop, and the running database to stop. How long the new version may take after the switch is its own health check."), config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), scoped, config.IsAdvanced())
	setRetry = config.NewDuration("pgupgrade.retry.max", 30*time.Second,
		config.Desc("Longest wait before an upgrade goes on", "When something outside breaks an upgrade off (a machine that does not answer, a driver that restarts), it is tried again after a second, then after twice as long each time, up to this."), config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced())
	setPad = config.NewInt("pgupgrade.estimate.padding", 50,
		config.Desc("Estimate margin", "How much longer than the rehearsal an upgrade may take before the dashboard says it takes longer than expected, in percent."), config.Range(0, 1000), config.IsAdvanced())
	setOverhead = config.NewDuration("pgupgrade.estimate.switch", 10*time.Second,
		config.Desc("Time of the switch itself", "Added to what the rehearsal took: stopping the old version and starting the new one can't be rehearsed."), config.UnitOf("ms"), config.Range(0, 3_600_000), scoped, config.IsAdvanced())
	setExpire = config.NewDuration("pgupgrade.cleanup_interval", 10*time.Minute,
		config.Desc("Old version cleanup interval", "How often Kild looks for old volumes whose time to go back is over."), config.UnitOf("ms"), config.Range(1_000, 24*3_600_000), config.IsAdvanced())
)
