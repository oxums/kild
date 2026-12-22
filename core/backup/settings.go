package backup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Settings (backup.*). Defaults follow docs/08: databases are backed up daily
// at 03:00 local time, volumes marked for backup too, encrypted, a week of
// dailies and a month of weeklies kept, a weekly restore test.

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	setEnabled = config.NewBool("backup.enabled", true,
		config.Desc("Backups", "Run scheduled backups. Off: schedules pause (manual backups and restores still work)."), scoped)
	setDefaultDatabases = config.NewBool("backup.defaults.databases", true,
		config.Desc("Back up databases by default", "Databases without their own policy are backed up on the default schedule."), scoped)
	setDefaultVolumes = config.NewBool("backup.defaults.volumes", true,
		config.Desc("Back up marked volumes by default", "Volumes marked for backup (a template's volumes.<name>.backup, or the volume's Backup setting) are backed up on the default schedule."), scoped)
	setSchedule = config.NewString("backup.schedule.default", "0 3 * * *",
		config.Desc("Default backup schedule", "Five-field cron (minute hour day month weekday) or @daily, @hourly… for resources without their own policy."), scoped)
	setHourlySchedule = config.NewString("backup.schedule.hourly", "0 * * * *",
		config.Desc("Hourly backup schedule", "What a database's Backups setting \"hourly\" means."), scoped, config.IsAdvanced())
	setTimezone = config.NewString("backup.schedule.timezone", "Local",
		config.Desc("Backup schedule timezone", "IANA name (Europe/Rome, UTC). Local is the server's timezone."), scoped)
	setTick = config.NewDuration("backup.schedule.tick", time.Minute,
		config.Desc("Schedule check interval", "How often due backups and restore tests are booked."), config.UnitOf("ms"), config.Range(5_000, 3_600_000), config.IsAdvanced())

	setKeepLast = config.NewInt("backup.retention.keep_last", 3,
		config.Desc("Keep the newest", "Backups always kept, newest first, by the default policy."), config.Range(0, 10_000), scoped)
	setKeepHourly = config.NewInt("backup.retention.hourly", 24,
		config.Desc("Hourly backups kept", "The newest backup of each of the last N hours."), config.Range(0, 10_000), scoped)
	setKeepDaily = config.NewInt("backup.retention.daily", 7,
		config.Desc("Daily backups kept", "The newest backup of each of the last N days."), config.Range(0, 10_000), scoped)
	setKeepWeekly = config.NewInt("backup.retention.weekly", 4,
		config.Desc("Weekly backups kept", "The newest backup of each of the last N ISO weeks."), config.Range(0, 10_000), scoped)
	setKeepMonthly = config.NewInt("backup.retention.monthly", 6,
		config.Desc("Monthly backups kept", "The newest backup of each of the last N months."), config.Range(0, 10_000), scoped)
	setPruneEvery = config.NewDuration("backup.retention.interval", time.Hour,
		config.Desc("Retention pass interval", "Besides after every backup, retention runs over every resource this often."), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), config.IsAdvanced())

	setTestEnabled = config.NewBool("backup.restore_test.enabled", true,
		config.Desc("Restore tests", "Restore the latest backup of each database into a throwaway workload on a schedule and check it starts. A backup is not a backup until it has been restored."), scoped)
	setTestSchedule = config.NewString("backup.restore_test.schedule", "0 4 * * 0",
		config.Desc("Restore test schedule", "Cron for restore tests of resources without their own (default: Sundays 04:00)."), scoped)
	setTestVolumes = config.NewBool("backup.restore_test.volumes", false,
		config.Desc("Restore-test volumes too", "Off: only databases get scheduled restore tests (volume archives are checked by file count when restored)."), scoped, config.IsAdvanced())

	setLocalDir = config.NewString("backup.local.dir", "",
		config.Desc("Local backup directory", "Where the built-in local destination writes. Empty: <data dir>/backups."), config.NeedsRestart())
	setChunk = config.NewInt("backup.encryption.chunk_size", 64<<10,
		config.Desc("Encryption chunk size", "Plaintext bytes per authenticated chunk (age uses 64 KiB)."), config.UnitOf("bytes"), config.Range(4<<10, 16<<20), config.IsAdvanced())
	setGzip = config.NewInt("backup.compression.level", 6,
		config.Desc("Compression level", "gzip level: 1 fastest, 9 smallest, 0 none."), config.Range(0, 9), config.IsAdvanced())
	setConcurrency = config.NewInt("backup.concurrency", 2,
		config.Desc("Parallel backups", "Backups and restores running at once on this server."), config.Range(1, 64), config.NeedsRestart())
	setTimeout = config.NewDuration("backup.timeout", 6*time.Hour,
		config.Desc("Backup timeout", "A backup still running after this long is stopped and marked failed."), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), scoped)
	setInterrupted = config.NewDuration("backup.interrupted_after", 15*time.Minute,
		config.Desc("Interrupted backup", "A backup or restore that says it waits or runs, though no job is left to do it, counts as failed after this long. The next one can then start. One whose job is alive, on any Kild server, is never touched."), config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.IsAdvanced())
	setLeftovers = config.NewDuration("backup.local.leftover_age", 8*24*time.Hour,
		config.Desc("Unfinished uploads kept", "A server that crashes leaves half-written files (.upload-…) in a local destination. They are removed once nothing was written to them for this long. No upload takes longer than the largest backup.timeout, 7 days."), config.UnitOf("ms"), config.Range(7*24*3_600_000, 366*24*3_600_000), config.IsAdvanced())
	setRestoreTimeout = config.NewDuration("backup.restore.timeout", 6*time.Hour,
		config.Desc("Restore timeout", "Streaming a backup into the restore workload stops after this long."), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), scoped)
	setStartTimeout = config.NewDuration("backup.workload.start_timeout", 10*time.Minute,
		config.Desc("Restore workload start timeout", "How long the throwaway restore workload may take to start (image pull included)."), config.UnitOf("ms"), config.Range(10_000, 3_600_000), scoped)
	setReadyTimeout = config.NewDuration("backup.restore.ready_timeout", 5*time.Minute,
		config.Desc("Database ready timeout", "How long the database in the restore workload may take to accept connections."), config.UnitOf("ms"), config.Range(5_000, 3_600_000), scoped)
	setPoll = config.NewDuration("backup.poll.interval", 2*time.Second,
		config.Desc("Backup poll interval", "How often workload and readiness checks repeat."), config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced())
	setHelperImage = config.NewString("backup.helper.image", "busybox:1.37",
		config.Desc("Archive helper image", "Image with sh and tar that archives volumes no running workload mounts, and restores archives."), scoped, config.IsAdvanced())
	setTestTimeout = config.NewDuration("backup.destination.test_timeout", 30*time.Second,
		config.Desc("Destination test timeout", "How long Test destination waits for each probe step."), config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setS3PartSize = config.NewInt("backup.s3.part_size", 16<<20,
		config.Desc("S3 part size", "Multipart upload part size for S3 destinations (at least 5 MiB)."), config.UnitOf("bytes"), config.Range(5<<20, 5<<30), config.IsAdvanced())
	setS3Parallel = config.NewInt("backup.s3.max_parallel", 4,
		config.Desc("S3 parallel parts", "Parts of one backup uploaded at once to S3 destinations."), config.Range(1, 64), config.IsAdvanced())
	setLogLines = config.NewInt("backup.logs.max_bytes", 4<<20,
		config.Desc("Backup log size limit", "Largest log kept per backup or restore run; later lines are dropped."), config.UnitOf("bytes"), config.Range(64<<10, 1<<30), config.IsAdvanced())
)

// Chain is the settings chain of an environment: the server's, its
// workspace's, its project's and its own. The error says that the workspace is
// not known. The chain is then good enough for a timeout, and never for
// deleting something: use SureChain there.
func (s *Service) Chain(ctx context.Context, projectID, envID string) (config.Chain, error) {
	c := config.Chain{{Scope: config.ScopeInstance}}
	var err error
	if projectID != "" {
		ws, known := s.workspaces.Load(projectID) // a project never changes its workspace
		if !known {
			var p *domain.Project
			if p, err = s.st.GetProject(ctx, projectID); err == nil {
				ws = p.WorkspaceID
				s.workspaces.Store(projectID, ws)
			} else if errors.Is(err, store.ErrNotFound) {
				err = nil
			}
		}
		if ws, _ := ws.(string); ws != "" {
			c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: ws})
		}
		c = append(c, config.Ref{Scope: config.ScopeProject, ID: projectID})
	}
	if envID != "" {
		c = append(c, config.Ref{Scope: config.ScopeEnvironment, ID: envID})
	}
	return c, err
}

// settings is Chain where a missing workspace does no harm.
func (s *Service) settings(ctx context.Context, projectID, envID string) config.Chain {
	c, _ := s.Chain(ctx, projectID, envID)
	return c
}

// SureChain is Chain for retention. The resolver goes on with a lower layer
// when a stored value can't be read, and the default may be shorter than what
// someone chose. So this fails unless the stored values of these settings can
// be read now and the resolver uses them.
func (s *Service) SureChain(ctx context.Context, projectID, envID string, keys ...string) (config.Chain, error) {
	c, err := s.Chain(ctx, projectID, envID)
	if err != nil {
		return nil, unsure(keys, err)
	}
	rows, err := s.st.ListOverrides(ctx, c)
	if err != nil {
		return nil, unsure(keys, err)
	}
	for _, key := range keys {
		d, _ := config.Lookup(key)
		for _, ref := range slices.Backward(c) { // the narrowest one counts
			if !d.Allows(ref.Scope) || !slices.ContainsFunc(rows, func(o config.Override) bool { return o.Key == key && o.Ref == ref }) {
				continue
			}
			got := s.cfg.Resolve(key, c)
			if (got.Ref == nil || *got.Ref != ref) && (ref.Scope != config.ScopeInstance || got.Locked == "") {
				return nil, unsure([]string{key}, errors.New("the value stored for this "+string(ref.Scope)+" is not the one in use"))
			}
			break
		}
	}
	return c, nil
}

func unsure(keys []string, err error) error {
	return problemf("retention_unknown", "How long to keep backups is not certain, so nothing was deleted or changed", "Kild could not read "+strings.Join(keys, ", ")+" ("+err.Error()+").",
		"Try again; retention does so by itself. If this stays, set the value again (kild config set "+keys[0]+" <value>) and check the server's database (kild doctor).", err)
}
