package pitr

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/store"
)

// facts is what a running Postgres says about itself.
type facts struct {
	Version  int // server_version_num: 170002
	Settings map[string]setting
	Standby  bool
	// WALPerDay is what it wrote per day since its statistics began; -1 unknown.
	WALPerDay   int64
	Tablespaces []string
	Slots       []slotInfo
	Pos         LSN  // the flushed end of its log
	Superuser   bool // the user Kild logs in as
}

type setting struct{ Value, Source string }

type slotInfo struct {
	Name     string
	Active   bool
	PID      string
	Restart  LSN
	Status   string // reserved | extended | unreserved | lost
	Physical bool
}

func (f *facts) num(name string) int64 {
	n, _ := strconv.ParseInt(f.Settings[name].Value, 10, 64) // an unknown setting reads as 0
	return n
}

func (f *facts) slot(name string) *slotInfo {
	for i := range f.Slots {
		if f.Slots[i].Name == name {
			return &f.Slots[i]
		}
	}
	return nil
}

// held is the log the database keeps for one slot.
func (f *facts) held(slot string) int64 {
	if s := f.slot(slot); s != nil && s.Restart > 0 && f.Pos > s.Restart {
		return int64(f.Pos - s.Restart)
	}
	return 0
}

// foreign are the replication slots that are not Kild's.
func (f *facts) foreign() (names []string) {
	for _, s := range f.Slots {
		if !isOurs(s.Name) {
			names = append(names, s.Name)
		}
	}
	return names
}

const settingsSQL = `SELECT name, setting, source FROM pg_settings WHERE name IN ('server_version_num','wal_level','max_wal_senders','max_replication_slots','max_slot_wal_keep_size',` +
	`'wal_segment_size','wal_block_size','max_wal_size','wal_sender_timeout','wal_sender_shutdown_timeout','fsync','synchronous_standby_names','idle_replication_slot_timeout','data_directory','hba_file','shared_preload_libraries','max_prepared_transactions')`

const slotsSQL = `SELECT slot_name, active::text, coalesce(active_pid::text, ''), coalesce(restart_lsn::text, '0/0'), coalesce(wal_status, 'lost'), (slot_type = 'physical')::text FROM pg_replication_slots`

func (m *Manager) facts(ctx context.Context, pc *pgconn.PgConn) (*facts, error) {
	f := &facts{Settings: map[string]setting{}, WALPerDay: -1}
	rs, err := m.rows(ctx, pc, settingsSQL)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		if len(r) == 3 {
			f.Settings[r[0]] = setting{r[1], r[2]}
		}
	}
	if f.Version = int(f.num("server_version_num")); f.Version < 130000 {
		return f, nil // the questions below need 13
	}
	one, err := m.row(ctx, pc, `SELECT pg_is_in_recovery()::text, `+
		`(SELECT coalesce(string_agg(spcname, ', '), '') FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global')), `+
		`CASE WHEN pg_is_in_recovery() THEN '0/0' ELSE pg_current_wal_flush_lsn()::text END, current_setting('is_superuser')`, 4)
	if err != nil {
		return nil, err
	}
	f.Standby = one[0] == "true"
	if one[1] != "" {
		f.Tablespaces = strings.Split(one[1], ", ")
	}
	if f.Pos, err = parseLSN(one[2]); err != nil {
		return nil, err
	}
	f.Superuser = one[3] == "on"
	if f.Version >= 140000 {
		// Under an hour of statistics says too little to promise anything.
		r, err := m.rows(ctx, pc, `SELECT (wal_bytes / extract(epoch FROM now() - stats_reset) * 86400)::bigint::text FROM pg_stat_wal WHERE stats_reset < now() - interval '1 hour'`)
		if err != nil {
			return nil, err
		}
		if len(r) == 1 {
			f.WALPerDay, _ = strconv.ParseInt(r[0][0], 10, 64)
		}
	}
	f.Slots, err = slotsOf(ctx, m.asks(pc))
	return f, err
}

// dataSize looks at every file of every database, which can take long on a big
// one: it is not part of facts, and 0 is not known.
func (m *Manager) dataSize(ctx context.Context, pc *pgconn.PgConn) int64 {
	r, err := m.row(ctx, pc, `SELECT coalesce(sum(pg_database_size(oid)), 0)::bigint::text FROM pg_database`, 1)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(r[0], 10, 64)
	return n
}

func slotsOf(ctx context.Context, ask asker) ([]slotInfo, error) {
	rs, err := ask(ctx, slotsSQL)
	if err != nil {
		return nil, err
	}
	var out []slotInfo
	for _, r := range rs {
		if len(r) != 6 {
			return nil, errors.New("the database's list of replication slots has an unknown form")
		}
		pos, err := parseLSN(r[3])
		if err != nil {
			return nil, err
		}
		out = append(out, slotInfo{Name: r[0], Active: r[1] == "true", PID: r[2], Restart: pos, Status: r[4], Physical: r[5] == "true"})
	}
	return out, nil
}

// check refuses a server that cannot be archived, with the exact lines to change.
func check(name string, f *facts) *backup.Problem {
	restart := "Then restart the database (it needs a restart, not a reload), and turn this on again."
	switch {
	case f.Version < 130000:
		return backup.NewProblem("version_too_old", name+" runs Postgres "+versionText(f.Version), "Point-in-time recovery needs Postgres 13 or later: older ones cannot limit the log a slot keeps, so an outage could fill the disk.",
			"Upgrade it (Settings, Image, or kild db upgrade "+name+" --image postgres:18), or keep using scheduled dumps.", nil)
	case f.Standby:
		return backup.NewProblem("is_standby", name+" is a standby", "It replays another server's log and writes none of its own.", "Turn point-in-time recovery on for its primary.", nil)
	case f.Settings["wal_level"].Value == "minimal":
		return backup.NewProblem("wal_level", "wal_level is minimal", name+" writes too little to its log to rebuild it from there.",
			"Run in it, one at a time: ALTER SYSTEM SET wal_level = 'replica'; ALTER SYSTEM SET max_wal_senders = 10; "+restart, nil)
	case f.num("max_wal_senders") < 2:
		return backup.NewProblem("max_wal_senders", fmt.Sprintf("max_wal_senders is %d", f.num("max_wal_senders")), "The archive and its base backups need two replication connections to "+name+".", "Run in it: ALTER SYSTEM SET max_wal_senders = 10; "+restart, nil)
	case int64(len(f.Slots)) >= f.num("max_replication_slots") && !hasOurs(f):
		return backup.NewProblem("max_replication_slots", name+" has no free replication slot", fmt.Sprintf("%d of max_replication_slots = %d are in use.", len(f.Slots), f.num("max_replication_slots")),
			"Drop one nobody needs (SELECT slot_name, active FROM pg_replication_slots;), or run in it: ALTER SYSTEM SET max_replication_slots = 10; "+restart, nil)
	case len(f.Tablespaces) > 0:
		return backup.NewProblem("tablespaces", name+" has extra tablespaces", "A base backup is streamed as one archive, which Postgres only allows without extra tablespaces. It has: "+strings.Join(f.Tablespaces, ", ")+".",
			"Move their tables back (ALTER TABLE ALL IN TABLESPACE … SET TABLESPACE pg_default;) and drop them, or keep using scheduled dumps, which work with tablespaces.", nil)
	case f.Settings["fsync"].Value == "off":
		return backup.NewProblem("fsync_off", "fsync is off in "+name, "After a crash its files and its log may disagree, and so would every restore.", "Run in it, one at a time: ALTER SYSTEM SET fsync = 'on'; SELECT pg_reload_conf();", nil)
	}
	return nil
}

func hasOurs(f *facts) bool {
	for _, s := range f.Slots {
		if strings.HasPrefix(s.Name, slotPrefix) {
			return true
		}
	}
	return false
}

func versionText(n int) string {
	if n >= 100000 {
		return fmt.Sprintf("%d.%d", n/10000, n%10000)
	}
	return fmt.Sprintf("%d.%d", n/10000, n/100%100)
}

// warnings are things that work but deserve a sentence.
func warnings(f *facts, keep Keep) []string {
	var out []string
	if names := f.foreign(); len(names) > 0 && keep.Source == "kild" {
		out = append(out, "The limit on kept log ("+backup.HumanBytes(keep.Bytes)+") also applies to the replication slots "+strings.Join(names, ", ")+": one that falls further behind is lost.")
	}
	if v := f.Settings["synchronous_standby_names"].Value; strings.Contains(v, "*") {
		out = append(out, "synchronous_standby_names contains *: commits could wait for Kild's archive as if it were a replica. Name your standbys instead.")
	}
	if f.Settings["idle_replication_slot_timeout"].Value != "" && f.num("idle_replication_slot_timeout") > 0 {
		out = append(out, "idle_replication_slot_timeout is on: when Kild is away for longer than that, Postgres ends the archive and a new one starts.")
	}
	if v := f.Settings["max_slot_wal_keep_size"]; v.Value == "-1" && v.Source != "default" {
		out = append(out, "max_slot_wal_keep_size is set to unlimited in this database: while the archive is behind, only Kild's own check keeps its log from filling the disk, and only while Kild runs. Give it a limit, such as 10GB.")
	}
	if f.Version < 130005 || f.Version >= 140000 && f.Version < 140001 {
		out = append(out, "Postgres "+versionText(f.Version)+" has a fixed bug that can damage the log after a crash. Update to the newest minor version.")
	}
	return out
}

// tools checks what only a look inside the container shows.
func tools(ctx context.Context, w *backup.Workload, name string) error {
	_, code, _, err := w.Output(ctx, `command -v pg_basebackup >/dev/null || ls /usr/lib/postgresql/*/bin/pg_basebackup >/dev/null 2>&1`, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return backup.NewProblem("no_pg_basebackup", name+"'s image has no pg_basebackup", "Base backups run it inside the database's container, and every Postgres server package ships it, but this image removed it.",
			"Use an image that has it (the official postgres images do, and pgvector, PostGIS and TimescaleDB), or keep using scheduled dumps.", nil)
	}
	return nil
}

// Keep is the limit on the log Postgres keeps for the archive.
type Keep struct {
	Bytes  int64  `json:"bytes" doc:"max_slot_wal_keep_size. 0: unlimited."`
	Source string `json:"source" enum:"kild,yours" doc:"kild: Kild chose it. yours: it was set in the database and is kept."`
}

const mib = 1 << 20

// KeepMB is the max_slot_wal_keep_size Kild sets, in MB. free 0 is unknown;
// held is log the archive's slot keeps already, which counts as room.
func KeepMB(want, size, used, free, held int64) (int64, *backup.Problem) {
	if size <= 0 { // no limit of its own: the disk it is on
		size = used + free
	}
	n := max(want, 64*mib)
	if want == 0 {
		n = max(size/10, 1<<30)
	}
	if free > 0 {
		n = min(n, (free+held)/2)
	}
	if n < 64*mib {
		return 0, backup.NewProblem("disk_low", "Too little disk space for point-in-time recovery", fmt.Sprintf("The database's disk has %s free. While the archive is behind, Postgres keeps its log there, and Kild lets it use at most half.", backup.HumanBytes(free)),
			"Free at least "+backup.HumanBytes(128*mib)+" on the host or give the volume more room, then try again.", nil)
	}
	return n / mib, nil
}

// keepNow is max_slot_wal_keep_size as it applies now, in MB.
func keepNow(ctx context.Context, ask asker) (int64, error) {
	r, err := ask(ctx, "SELECT setting FROM pg_settings WHERE name = 'max_slot_wal_keep_size'")
	if err != nil || len(r) != 1 || len(r[0]) != 1 {
		return 0, errors.Join(err, errors.New("the database does not say what max_slot_wal_keep_size is"))
	}
	return strconv.ParseInt(r[0][0], 10, 64)
}

// setKeep limits the log a slot may keep, unless the user already chose a
// limit, and returns the limit that applies. ch is the open archive, or nil.
func (m *Manager) setKeep(ctx context.Context, pc *pgconn.PgConn, l *backup.Live, f *facts, conf *Config, ch *Chain) (Keep, error) {
	cur, now := f.Settings["max_slot_wal_keep_size"], f.num("max_slot_wal_keep_size")
	ours := slices.Contains(conf.Keeps, now)
	if cur.Source != "default" && !ours {
		return Keep{Bytes: max(now, 0) * mib, Source: "yours"}, nil
	}
	used, size, free, err := m.usage(ctx, l)
	if err != nil {
		return Keep{}, err
	}
	held := int64(0)
	if ch != nil {
		held = f.held(ch.Slot)
	}
	n, p := KeepMB(int64(setRetained.Get(m.cfg, m.chain(ctx, l.ProjectID, l.EnvironmentID))), size, used, free, held)
	if p != nil {
		return Keep{}, p
	}
	if ours && (n > now*9/10 && n < now*11/10 || n < now && len(f.foreign()) > 0) {
		// The free space moves all the time; and slots of the user's own were
		// accepted with this limit, so it does not shrink under them.
		return Keep{Bytes: now * mib, Source: "kild"}, nil
	}
	// Written down first: after a crash in between it must not look like the user's.
	if _, err := m.updateConfig(ctx, conf.EnvironmentID, conf.ResourceID, func(c *Config) {
		c.Keeps = append(slices.DeleteFunc(c.Keeps, func(x int64) bool { return x == n }), n)
	}); err != nil {
		return Keep{}, err
	}
	if _, err := m.rows(ctx, pc, fmt.Sprintf("ALTER SYSTEM SET max_slot_wal_keep_size = '%dMB'", n)); pgCode(err) == "42501" {
		return Keep{}, backup.NewProblem("no_superuser", "Kild may not limit the log "+l.Name+" keeps", "While the archive is behind, Postgres keeps its log, and without a limit that could fill the disk. The user in the database's variables may not set one. "+pgMessage(err),
			fmt.Sprintf("Run in it as a superuser, one at a time: ALTER SYSTEM SET max_slot_wal_keep_size = '%dMB'; SELECT pg_reload_conf(); Kild then leaves your limit alone.", n), err)
	} else if err != nil {
		return Keep{}, fmt.Errorf("limit the log the archive may keep: %w", err)
	}
	if _, err := m.rows(ctx, pc, "SELECT pg_reload_conf()"); err != nil {
		return Keep{}, err
	}
	for try := 0; ; try++ { // the reload arrives a moment later, or not at all
		now, err := keepNow(ctx, m.asks(pc))
		if err != nil {
			return Keep{}, err
		}
		if now == n {
			return Keep{Bytes: n * mib, Source: "kild"}, nil
		}
		if try == 30 || !pause(ctx, 100*time.Millisecond) {
			why := ""
			if r, err := m.rows(ctx, pc, "SELECT sourcefile || ' line ' || sourceline || ': ' || error FROM pg_file_settings WHERE error IS NOT NULL LIMIT 1"); err == nil && len(r) == 1 {
				why = " " + r[0][0] + "."
			}
			return Keep{Bytes: max(now, 0) * mib, Source: "yours"}, backup.NewProblem("limit_not_applied", l.Name+" did not take the limit on kept log", fmt.Sprintf("Kild set max_slot_wal_keep_size to %d MB, so that an archive that is behind can't fill the disk, and the database still uses %d.", n, now)+why,
				"Correct its postgresql.conf (SELECT * FROM pg_file_settings WHERE error IS NOT NULL; shows what is wrong), then run SELECT pg_reload_conf(); in it.", nil)
		}
	}
}

// asError keeps a failure for the status.
func asError(err error, what string) *store.BackupError {
	p := backup.AsProblem(err, "archive_failed", what)
	if p == nil {
		return nil
	}
	fix := p.Fix
	if p.Code == "archive_failed" {
		fix = "Kild tries again by itself. If it stays, look at the database's logs and test the destination (Settings, Backups)."
	}
	return &store.BackupError{Code: p.Code, What: p.What, Why: p.Why, Fix: fix}
}
