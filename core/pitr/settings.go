package pitr

import (
	"context"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings (pitr.*).

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	// SetEnabled is the feature; every database has its own switch, off at first.
	SetEnabled = config.NewBool("pitr.enabled", true,
		config.Desc("Point-in-time recovery", "Allow databases to keep a continuous archive, so they can be restored to any second. Every Postgres database has its own switch in its Backups. Off: every archive ends and its replication slot is removed; what is archived can still be restored."), config.ClientVisible())
	setWindow = config.NewDuration("pitr.window", 7*24*time.Hour,
		config.Desc("Recovery window", "How far back a database with point-in-time recovery can be restored."), config.UnitOf("ms"), config.Range(3_600_000, 366*24*3_600_000), scoped)
	setFlush = config.NewDuration("pitr.flush_interval", time.Minute,
		config.Desc("Archive interval", "How often new changes are uploaded, and so how much could be lost if the whole host is lost."), config.UnitOf("ms"), config.Range(1_000, 3_600_000), scoped)
	setBaseEvery = config.NewDuration("pitr.base.interval", 24*time.Hour,
		config.Desc("Base backup interval", "How often a full base backup is taken. More often: faster restores, more storage."), config.UnitOf("ms"), config.Range(3_600_000, 31*24*3_600_000), scoped)
	setBaseWindow = config.NewString("pitr.base.window", "",
		config.Desc("Base backup hours", "When scheduled base backups may start, such as 01:00-05:00 in the backup timezone. Empty: any time. The first one of an archive never waits."), scoped)
	setBaseRetry = config.NewDuration("pitr.base.retry", 15*time.Minute,
		config.Desc("Base backup retry", "How long after a failed base backup the next one starts."), config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), scoped, config.IsAdvanced())
	setBaseWarn = config.NewInt("pitr.base.warn_after", 5,
		config.Desc("Base backups that may fail", "Notify, and warn in the Backups tab, when this many base backups in a row failed and the archive has none to restore from. Its log is kept all the same."), config.Range(1, 1_000), config.IsAdvanced())
	setRetained = config.NewInt("pitr.max_retained", 0,
		config.Desc("Log kept while the archive is behind", "Most log Postgres keeps on its own disk when Kild or the destination is down (max_slot_wal_keep_size). Above it the archive has a gap, and the database keeps running. At least 64 MiB. 0: 10% of the volume, at least 1 GiB, and never more than half of the free space."), config.UnitOf("bytes"), config.Range(0, 1<<50), scoped)
	setMinFree = config.NewInt("pitr.min_free", 512<<20,
		config.Desc("Free space kept for the database", "When the archive is behind and the database's disk has less than this left, Kild gives up the archive and frees the log: losing some history is better than a full disk."), config.UnitOf("bytes"), config.Range(0, 1<<50), scoped, config.IsAdvanced())
	setDiskCheck = config.NewDuration("pitr.disk_check_interval", 30*time.Second,
		config.Desc("Disk check interval", "How often Kild looks at the database's disk while the archive is behind."), config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setLagWarn = config.NewDuration("pitr.lag_warn", 5*time.Minute,
		config.Desc("Archive lag warning", "Notify when the archive is this far behind the database."), config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), scoped)
	setStatusEvery = config.NewDuration("pitr.status_interval", 5*time.Second,
		config.Desc("Archive status interval", "How often the dashboard hears how far the archive reaches."), config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setMaxStreams = config.NewInt("pitr.max_streams", 64,
		config.Desc("Databases archived at once", "Most databases this server keeps a continuous archive of."), config.Range(1, 10_000))
	setSpoolDir = config.NewString("pitr.spool.dir", "",
		config.Desc("Archive spool directory", "Where changes wait between the database and the destination. Kild makes a folder kild-pitr-spool in it, and empties that folder when it starts. Empty: <data dir>/pitr-spool."), config.NeedsRestart(), config.IsAdvanced())
	setSpoolMax = config.NewInt("pitr.spool.max", 64<<20,
		config.Desc("Archive spool size", "Most a database's changes may take there while the destination is slow or down. After that Postgres keeps them (see Log kept while the archive is behind)."), config.UnitOf("bytes"), config.Range(16<<20, 1<<40), scoped, config.IsAdvanced())
	setPiece = config.NewInt("pitr.piece.max", 16<<20,
		config.Desc("Archive piece size", "Largest piece of log uploaded at once."), config.UnitOf("bytes"), config.Range(1<<20, 1<<30), config.IsAdvanced())
	setBackoff = config.NewDuration("pitr.retry.max_backoff", time.Minute,
		config.Desc("Archive retry backoff", "Longest wait between two attempts to reach a database or a destination."), config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced())
	setCheck = config.NewDuration("pitr.check_interval", 15*time.Second,
		config.Desc("Sleeping database check", "How often Kild looks whether a sleeping or stopped database runs again. It never wakes one."), config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced())
	setConnect = config.NewDuration("pitr.connect_timeout", 15*time.Second,
		config.Desc("Archive connect timeout", "How long connecting to a database, or one short question to it, may take."), config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setKeepalive = config.NewDuration("pitr.keepalive_interval", 10*time.Second,
		config.Desc("Archive keepalive", "How often Kild tells the database it is still reading. Must be well under the database's wal_sender_timeout (60 s)."), config.UnitOf("ms"), config.Range(1_000, 30_000), config.IsAdvanced())
	setUpload = config.NewDuration("pitr.upload_timeout", 5*time.Minute,
		config.Desc("Archive upload timeout", "How long uploading one piece may take before it is tried again."), config.UnitOf("ms"), config.Range(5_000, 24*3_600_000), config.IsAdvanced())
	setClockStep = config.NewDuration("pitr.clock_step", time.Second,
		config.Desc("Clock step tolerated", "When the database's clock jumps back by more than this, a new archive starts, so that no moment means two different times."), config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setRecovery = config.NewDuration("pitr.recovery.timeout", 2*time.Hour,
		config.Desc("Recovery timeout", "How long Postgres may replay the log during a restore. After that the restore stops, keeps what it has, and can be resumed."), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), scoped)
	setMemory = config.NewInt("pitr.recovery.memory", 128<<20,
		config.Desc("Restored copy's memory", "shared_buffers of the copy a restore starts next to the live database."), config.UnitOf("bytes"), config.Range(1<<20, 1<<40), scoped, config.IsAdvanced())
	setPreview = config.NewDuration("pitr.preview.ttl", 24*time.Hour,
		config.Desc("Restored copy lifetime", "How long a restored copy keeps running to look at. Then it stops; its data stays until you swap or discard it."), config.UnitOf("ms"), config.Range(60_000, 31*24*3_600_000), scoped)
)

// chain is the settings chain of an environment, for anything but deleting:
// it leaves the workspace out when that can't be read (backup.SureChain).
func (m *Manager) chain(ctx context.Context, projectID, envID string) config.Chain {
	c, _ := m.bk.Chain(ctx, projectID, envID)
	return c
}
