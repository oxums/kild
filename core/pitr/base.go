package pitr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

// baseScript streams the cluster as a tar. -X none: the log it needs is in the
// archive anyway, and nothing else can be written next to a tar on standard output.
// Postgres 13 puts its manifest into that tar without padding, which busybox
// (Alpine images) refuses to unpack.
const baseScript = `unset PGHOST PGHOSTADDR PGOPTIONS; export PGAPPNAME=` + baseApp + `; [ "$KILD_SU" != on ] || export PGOPTIONS="-c lc_messages=C"; export PGPASSWORD="${POSTGRES_PASSWORD:-$PGPASSWORD}"; B=$(command -v pg_basebackup || ls /usr/lib/postgresql/*/bin/pg_basebackup 2>/dev/null | tail -1); ` +
	`[ -n "$B" ] || { echo "pg_basebackup is not in this image" >&2; exit 127; }; M=; ! "$B" --help | grep -q -e --no-manifest || M=--no-manifest; exec "$B" $M -h 127.0.0.1 -p "${PGPORT:-5432}" -U "${POSTGRES_USER:-${PGUSER:-postgres}}" -w -D - -F tar -X none -c fast -l "kild $KILD_LABEL"`

// baseApp names the connections of a base backup. One whose container backend
// can't stop a command (docker exec) would otherwise keep them after a timeout.
const baseApp = "kild-pitr-base"

// scriptUnlogged lists unlogged tables: their contents are in no log and in no
// base backup, so a restore brings them back empty.
const scriptUnlogged = `unset PGHOST PGHOSTADDR PGOPTIONS; export PGPASSWORD="${POSTGRES_PASSWORD:-$PGPASSWORD}"; U="${KILD_USER:-${POSTGRES_USER:-${PGUSER:-postgres}}}"; ` +
	`q() { psql -X -qAt -w -h 127.0.0.1 -p "${PGPORT:-5432}" -U "$U" -d "$1" -c "$2" </dev/null; }; ` +
	`L=$(q template1 "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate") || exit 1; ` +
	`printf '%s\n' "$L" | while IFS= read -r d; do q "$d" "SELECT current_database() || '.' || oid::regclass FROM pg_class WHERE relpersistence = 'u' AND relkind = 'r' ORDER BY 1 LIMIT 20" || exit 1; done`

func unlogged(ctx context.Context, w *backup.Workload, env map[string]string) (string, error) {
	out, code, stderr, err := w.Output(ctx, scriptUnlogged, env)
	if err == nil && code != 0 {
		err = errors.New(tail(stderr, 3))
	}
	return strings.ReplaceAll(out, "\n", ", "), err
}

// firstBytes keeps the start of a stream: backup_label is the tar's first file.
type firstBytes struct {
	w   io.Writer
	buf []byte
}

func (f *firstBytes) Write(p []byte) (int, error) {
	if room := 8<<10 - len(f.buf); room > 0 {
		f.buf = append(f.buf, p[:min(room, len(p))]...)
	}
	return f.w.Write(p)
}

var (
	reStart    = regexp.MustCompile(`START WAL LOCATION: ([0-9A-F]+/[0-9A-F]+) `)
	reTimeline = regexp.MustCompile(`START TIMELINE: ([0-9]+)`)
)

var errArchiveMode = errors.New("the database waits for its own archive_command")

// Base implements backup.PITR.
func (m *Manager) Base(ctx context.Context, l *backup.Live, b *store.Backup, h *backup.Header, open func() (*backup.Sink, error), logf func(string, ...any)) (backup.WriteResult, error) {
	none := backup.WriteResult{}
	ch, err := getChain(ctx, m.st, h.Meta["chain"])
	if errors.Is(err, store.ErrNotFound) || err == nil && ch.EndedAt != nil {
		return none, backup.NewProblem("chain_ended", "The archive this base backup was for has ended", "Without the log that goes with it, a base backup can't be restored.",
			"Nothing to do: the archive that is running now takes its own.", err)
	}
	if err != nil {
		return none, err
	}
	w, err := l.Workload(ctx)
	if err != nil {
		return none, err
	}
	pc, err := m.connect(ctx, l, "kild-pitr", false)
	if err != nil {
		return none, err
	}
	f, err := m.facts(ctx, pc)
	if err == nil {
		_, err = m.rows(ctx, pc, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = '"+baseApp+"'") // left by one that was given up
	}
	closeConn(ctx, pc) // not held for as long as the backup runs
	if err != nil {
		return none, err
	}
	logf("Postgres %s, archive %s", versionText(f.Version), ch.ID)
	sink, err := open()
	if err != nil {
		return none, err
	}
	xctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	head := &firstBytes{w: sink}
	code, stderr, err := w.Exec(xctx, baseScript, map[string]string{"KILD_LABEL": b.ID, "KILD_SU": map[bool]string{true: "on"}[f.Superuser]}, nil, head, func(line string) {
		logf("| %s", line)
		// With archive_mode = on Postgres waits, forever if need be, until the
		// user's own archive_command took the log. Kild does not need that.
		if strings.Contains(line, "still waiting for all required WAL segments to be archived") {
			cancel(errArchiveMode)
		}
	})
	if errors.Is(context.Cause(xctx), errArchiveMode) {
		err = backup.NewProblem("archive_command", "The database's own archive_command does not finish", "archive_mode is on in "+l.Name+", so Postgres ends a base backup only after its archive_command stored the log, and that is not happening.",
			"Look at its log for the archive_command's error (SELECT last_failed_wal, last_failed_time FROM pg_stat_archiver;) and fix it, or turn archive_mode off if nothing uses it. Kild's archive does not need it.", errArchiveMode)
	}
	if err == nil && code != 0 {
		err = baseFailed(l, code, stderr)
	}
	if err != nil {
		sink.Abort(err)
		return none, err
	}
	start, tli := reStart.FindSubmatch(head.buf), reTimeline.FindSubmatch(head.buf)
	if start == nil || tli == nil {
		err := errors.New("the base backup does not begin with Postgres' backup_label")
		sink.Abort(err)
		return none, err
	}
	// Read after pg_basebackup ended: at or after the backup's own end, and later
	// than every commit in it. The log needed goes to the position read after the
	// clock, flushed or not: with synchronous_commit = off a commit someone was
	// told of may not be flushed yet, and this moment must have it.
	pc, err = m.connect(ctx, l, "kild-pitr", false)
	if err != nil {
		sink.Abort(err)
		return none, err
	}
	p, err := m.probe(ctx, pc, f.num("wal_block_size"), ch.SegmentSize)
	closeConn(ctx, pc)
	if err != nil {
		sink.Abort(err)
		return none, err
	}
	// A group that failed over is ahead of its archive, which follows.
	if n, _ := strconv.ParseUint(string(tli[1]), 10, 32); uint32(n) < ch.Timeline || uint32(n) > ch.Timeline && !l.Group {
		err := fmt.Errorf("the database is on timeline %s and its archive on %d", tli[1], ch.Timeline)
		sink.Abort(err)
		return none, err
	}
	h.EngineVer = versionText(f.Version)
	for k, v := range map[string]string{"start_lsn": string(start[1]), "end_lsn": p.pos.String(), "end_time": p.clock.Format(time.RFC3339Nano), "timeline": string(tli[1]),
		"segment_size": strconv.FormatInt(ch.SegmentSize, 10), "data_dir": f.Settings["data_directory"].Value,
		"max_wal_size": strconv.FormatInt(f.num("max_wal_size"), 10), "shared_preload_libraries": f.Settings["shared_preload_libraries"].Value, "max_prepared_transactions": f.Settings["max_prepared_transactions"].Value} {
		h.Meta[k] = v
	}
	if env, err := l.Vars(ctx); err == nil {
		if cfg, _, err := login(env, "", false); err == nil {
			h.Meta["user"] = cfg.User
		}
	}
	h.Meta["libc"], _, _, _ = w.Output(ctx, backup.ScriptLibc, nil) // only to compare: "" is not compared
	if h.Meta["unlogged"], err = unlogged(ctx, w, nil); err != nil {
		logf("Its unlogged tables are not known: %v", err)
	}
	logf("Log from %s to %s goes with it", start[1], p.pos)
	return sink.Close()
}

func baseFailed(l *backup.Live, code int32, stderr string) error {
	tail := stderr
	if i := strings.LastIndexByte(strings.TrimSpace(tail), '\n'); i >= 0 && len(tail) > 600 {
		tail = tail[len(tail)-600:]
	}
	switch {
	case code == 127:
		return backup.NewProblem("no_pg_basebackup", l.Name+"'s image has no pg_basebackup", tail, "Use an image that has it, such as the official postgres images.", nil)
	case strings.Contains(stderr, "pg_hba.conf"):
		return backup.NewProblem("replication_refused", l.Name+" refuses replication connections", tail, "Add a line that allows replication from 127.0.0.1/32 to its pg_hba.conf and reload it.", nil)
	case strings.Contains(stderr, "checksum"):
		return backup.NewProblem("data_damaged", l.Name+" has damaged data", "Postgres found pages whose checksum is wrong. "+tail,
			"Check the host's disk, and restore from a dump or an earlier moment. The base backup was not kept.", nil)
	}
	return backup.NewProblem("base_failed", fmt.Sprintf("pg_basebackup failed (exit code %d)", code), tail, "Fix what it says, then take one with `kild backup pitr base <database>`. Kild also tries again by itself.", nil)
}

// BaseDone implements backup.PITR: it counts failures in a row, tells people
// about the first, and removes the rows of older failures.
func (m *Manager) BaseDone(ctx context.Context, b *store.Backup) {
	if w := m.worker(b.EnvironmentID, b.ResourceID); w != nil {
		w.set(func() { w.stale = true })
		defer func() { // so that the base becomes usable now, not with the next tick
			select {
			case w.now <- struct{}{}:
			default:
			}
		}()
	}
	conf, err := m.updateConfig(ctx, b.EnvironmentID, b.ResourceID, func(c *Config) {
		if b.State == store.BackupFailed {
			c.BaseFails++
		} else {
			c.BaseFails = 0
		}
	})
	if err != nil {
		m.log.Warn("the outcome of a base backup was not counted", "backup", b.ID, "err", err)
		return
	}
	if b.State != store.BackupFailed {
		return
	}
	bases, err := listBases(ctx, m.st, b.EnvironmentID, b.ResourceID)
	if err != nil {
		return
	}
	if b.Error != nil {
		why, rest := b.Error.What+". "+b.Error.Why+" "+b.Error.Fix, " Restores to a moment keep working from the previous one; the next try starts by itself."
		none := false
		if ch, err := getChain(ctx, m.st, conf.ChainID); err == nil && len(basesOf(ch, bases)) == 0 {
			none, rest = true, " The archive has no other one, so no moment in it can be restored until one succeeds. The next try starts by itself."
		}
		about := &Chain{ProjectID: b.ProjectID, EnvironmentID: b.EnvironmentID, ResourceID: b.ResourceID}
		switch {
		case none && conf.BaseFails == int(setBaseWarn.Get(m.cfg, config.Instance)):
			m.notify(ctx, about, "backup.failed", "error", b.ResourceName+" still can't be restored to a moment", noBaseYet(conf)+" The last one: "+why)
		case conf.BaseFails == 1:
			m.notify(ctx, about, "backup.failed", "error", "Base backup of "+b.ResourceName+" failed", why+rest)
		}
	}
	for _, x := range bases {
		if x.State == store.BackupFailed && x.ID != b.ID {
			if err := m.bk.Delete(ctx, x); err != nil {
				m.log.Warn("an old failed base backup was not removed", "backup", x.ID, "err", err)
			}
		}
	}
}

// noBaseYet says what an archive costs that has nothing to restore from.
func noBaseYet(c *Config) string {
	return fmt.Sprintf("%d base backups in a row failed and the archive has none, so it takes room and nothing can be restored from it. Kild keeps trying. Open the last failed one to see why, or turn the archive off: kild backup pitr off %s.", c.BaseFails, c.Name)
}

// refresh reads the worker's base backups again when something changed.
func (w *worker) refresh(ctx context.Context) []*store.Backup {
	w.reading.Lock()
	defer w.reading.Unlock()
	w.mu.Lock()
	bases, stale := w.bases, w.stale
	w.stale = false
	w.mu.Unlock()
	if !stale {
		return bases
	}
	bases, err := listBases(ctx, w.m.st, w.env, w.res)
	w.set(func() {
		if err != nil {
			w.stale = true // next time
			bases = w.bases
			return
		}
		w.bases = bases
	})
	return bases
}

// baseIfDue books the chain's next base backup.
func (w *worker) baseIfDue(ctx context.Context, l *backup.Live, ch *Chain) {
	bases := w.refresh(ctx)
	c := w.m.chain(ctx, ch.ProjectID, ch.EnvironmentID)
	every, retry := setBaseEvery.Get(w.m.cfg, c), setBaseRetry.Get(w.m.cfg, c)
	if slices.ContainsFunc(bases, func(b *store.Backup) bool { return b.State == store.BackupFailed }) {
		// One that can't finish reads the whole database each time: try less and less often.
		if conf, err := getConfig(ctx, w.m.st, w.env, w.res); err == nil {
			retry = slower(retry, every, conf.BaseFails)
		}
	}
	// One that is gone from the destination is as good as none: take the next one now.
	// After a failover too: older ones make a restore replay both sides of it.
	note := ""
	if ch.needsBase(bases) {
		note = "After a failover"
	}
	bases = slices.DeleteFunc(slices.Clone(bases), func(b *store.Backup) bool {
		return slices.Contains(ch.Gone, b.ID) || note != "" && b.State == store.BackupSucceeded
	})
	if !baseDue(ch.ID, bases, time.Now(), every, retry, inHours(setBaseWindow.Get(w.m.cfg, c), time.Now().In(backup.Timezone(w.m.cfg, c)))) {
		return
	}
	if _, err := w.m.takeBase(store.WithActor(ctx, "system"), ch, backup.TriggerSchedule, note); err != nil && ctx.Err() == nil {
		w.m.log.Warn("a base backup was not started", "resource", l.ResourceID, "err", err)
	}
}

func (m *Manager) takeBase(ctx context.Context, ch *Chain, trigger, note string) (*store.Backup, error) {
	b, _, err := m.bk.BackupNow(ctx, backup.Request{EnvironmentID: ch.EnvironmentID, ResourceID: ch.ResourceID, DestinationID: ch.DestinationID, ChainID: ch.ID, Trigger: trigger, Note: note})
	if w := m.worker(ch.EnvironmentID, ch.ResourceID); w != nil {
		w.set(func() { w.stale = true })
	}
	return b, err
}

// slower doubles the pause with every failure in a row, up to the normal interval.
func slower(retry, every time.Duration, fails int) time.Duration {
	return min(retry<<min(max(fails-1, 0), 10), max(every, retry))
}

// baseDue decides from the rows alone. bases are oldest first. One from the
// future was made while the clock was ahead, and says nothing about the next.
// Nor does a failure of an older chain: a restore or a move ended it, and the
// new one can restore nothing before its first base.
func baseDue(chainID string, bases []*store.Backup, now time.Time, every, retry time.Duration, hours bool) bool {
	var ok, failed time.Time
	for _, b := range bases {
		switch {
		case b.State == store.BackupQueued || b.State == store.BackupRunning:
			return false // also one of an older chain: it ends by itself first
		case b.State == store.BackupFailed && b.Meta["chain"] == chainID && b.FinishedAt != nil && !b.FinishedAt.After(now):
			failed = *b.FinishedAt
		case b.State == store.BackupSucceeded && b.Meta["chain"] == chainID && b.StartedAt != nil && !b.StartedAt.After(now):
			ok = *b.StartedAt
		}
	}
	if now.Sub(failed) < retry {
		return false
	}
	return ok.IsZero() || hours && now.Sub(ok) >= every
}

// inHours reports whether now is inside "01:00-05:00" (over midnight works
// too). Empty, malformed or without a length is always: a typo must not stop base backups.
func inHours(window string, now time.Time) bool {
	a, b, ok := strings.Cut(window, "-")
	from, err1 := time.Parse("15:04", strings.TrimSpace(a))
	to, err2 := time.Parse("15:04", strings.TrimSpace(b))
	if !ok || err1 != nil || err2 != nil {
		return true
	}
	at := func(t time.Time) int { return t.Hour()*60 + t.Minute() }
	n, f, t := at(now), at(from), at(to)
	if f < t {
		return n >= f && n < t
	}
	return n >= f || n < t // from == to is always
}

// Prune implements backup.PITR. It keeps the newest base backup from before
// the window that can be restored and every later one, the log from the oldest
// kept one on, and pinned base backups with their own log. Archives that ended
// before the window go as a whole. Base backups an open restore uses are kept,
// and so is everything after them.
//
// It deletes only what it is sure about: whatever can't be read, listed or
// decided stays until the next pass.
func (m *Manager) Prune(ctx context.Context, envID, resID string) error {
	chains, err := listChains(ctx, m.st, envID, resID)
	if err != nil {
		return err
	}
	bases, err := listBases(ctx, m.st, envID, resID)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range bases { // half deleted, and nothing else of its archive is left
		if backup.Removing(b) && !slices.ContainsFunc(chains, func(c *Chain) bool { return c.ID == b.Meta["chain"] }) {
			errs = append(errs, m.bk.Delete(ctx, b))
		}
	}
	if len(chains) == 0 {
		return errors.Join(errs...)
	}
	cutoff, err := m.cutoff(ctx, envID, resID)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, c := range chains {
		errs = append(errs, m.pruneChain(ctx, c, cutoff))
	}
	if w := m.worker(envID, resID); w != nil {
		w.set(func() { w.stale = true })
	}
	return errors.Join(errs...)
}

// cutoff is where the database's window begins; zero keeps everything.
func (m *Manager) cutoff(ctx context.Context, envID, resID string) (time.Time, error) {
	conf, err := getConfig(ctx, m.st, envID, resID)
	if err != nil {
		return time.Time{}, ignoreNotFound(err)
	}
	if _, err := m.bk.Live(ctx, envID, resID); err != nil { // deleted: its backups stay until someone deletes them, as dumps do
		return time.Time{}, ignoreNotFound(err)
	}
	window := time.Duration(conf.WindowMs) * time.Millisecond
	if window <= 0 {
		c, err := m.bk.SureChain(ctx, conf.ProjectID, envID, setWindow.Key)
		if err != nil {
			return time.Time{}, err
		}
		window = setWindow.Get(m.cfg, c)
	}
	return m.now().Add(-window), nil
}

// now is our clock for retention, and never later than the time that really
// passed since Kild started. Someone who sets the host's clock a year ahead
// would otherwise expire every archive with the next pass. A clock that was
// right all along runs with it; one that was behind, or a host that slept,
// makes retention late until Kild starts again, which only keeps more.
func (m *Manager) now() time.Time {
	wall, passed := m.wall().Round(0), m.started.Add(time.Since(m.started)).Round(0)
	ahead := wall.Sub(passed)
	if ahead <= 0 {
		return wall
	}
	if ahead > setClockStep.Get(m.cfg, config.Instance) && m.clockTold.CompareAndSwap(false, true) {
		m.log.Warn("the host's clock is ahead of the time that passed since Kild started: it was set forward, or the host slept. "+
			"Retention of archives goes by the time that passed, so that nothing is deleted too early. If the clock is right now, restart Kild",
			"ahead", ahead.Round(time.Second).String())
	}
	return passed
}

func (m *Manager) window(ctx context.Context, c *Config) time.Duration {
	if c.WindowMs > 0 {
		return time.Duration(c.WindowMs) * time.Millisecond
	}
	return setWindow.Get(m.cfg, m.chain(ctx, c.ProjectID, c.EnvironmentID))
}

// Archived implements backup.PITR.
func (m *Manager) Archived(ctx context.Context) ([]backup.Archived, error) {
	var out []backup.Archived
	for after := ""; ; {
		page, err := m.st.ListRecords(ctx, store.RecordFilter{Kind: KindChain}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, r := range page.Items {
			var c Chain
			if err := json.Unmarshal(r.Data, &c); err != nil {
				return nil, fmt.Errorf("archive record %s is damaged: %w", r.ID, err)
			}
			if a := (backup.Archived{EnvironmentID: c.EnvironmentID, ResourceID: c.ResourceID}); !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
		if page.Next == "" {
			return out, nil
		}
		after = page.Next
	}
}

// kept is what retention keeps of a chain.
type kept struct {
	drop   []baseInfo // base backups to delete
	from   LSN        // log from here on stays
	since  time.Time  // when the oldest base backup that stays ended
	pinned []baseInfo // before from: each keeps its own log
	whole  bool       // nothing of the chain is needed any more
}

// retain decides what stays, from the rows alone.
func retain(c *Chain, bases []*store.Backup, used map[string]bool, cutoff time.Time) kept {
	k := kept{from: c.KeepFrom}
	var all []baseInfo
	waiting := false // one is running
	for _, b := range bases {
		if b.Meta["chain"] != c.ID {
			continue
		}
		if i, ok := readBase(b); ok {
			all = append(all, i)
		} else if b.State != store.BackupFailed {
			waiting = true
		}
	}
	slices.SortFunc(all, func(a, b baseInfo) int { return a.EndTime.Compare(b.EndTime) })
	// Every base backup from edge on stays. One that can't be restored is no
	// edge: what it needs may never come back, so an older one is still needed.
	var edge time.Time
	for _, b := range basesOf(c, bases) {
		if !b.EndTime.After(cutoff) {
			edge = b.EndTime
		}
	}
	expired := c.EndedAt != nil && c.EndedAt.Before(cutoff)
	for _, b := range all {
		if used[b.ID] && b.Start.segStart(c.SegmentSize) >= c.KeepFrom { // its restore may read any log after it
			expired = false
			if b.EndTime.Before(edge) {
				edge = b.EndTime
			}
		}
	}
	var stay []baseInfo
	for _, b := range all {
		switch {
		case !expired && !b.EndTime.Before(edge) && b.Start.segStart(c.SegmentSize) >= c.KeepFrom:
			stay = append(stay, b)
		case b.Pinned || used[b.ID]:
			k.pinned = append(k.pinned, b)
		default:
			k.drop = append(k.drop, b)
		}
	}
	switch {
	case len(stay) > 0:
		k.from, k.since = stay[0].Start, stay[0].EndTime
		for _, b := range stay {
			k.from = min(k.from, b.Start)
		}
		k.from = max(k.from.segStart(c.SegmentSize), c.KeepFrom)
	case c.EndedAt != nil && !waiting: // no base backup can use its log
		k.from = c.End
		k.whole = len(k.pinned) == 0
	}
	return k
}

// cuts are those of c that still say something: a cut goes with the time it is
// about, but not one at the archive's end, nor one through a pinned base backup.
func (k kept) cuts(c *Chain) []Cut {
	return slices.DeleteFunc(slices.Clone(c.Cuts), func(x Cut) bool {
		return !x.To.IsZero() && !x.To.After(k.since) && !slices.ContainsFunc(k.pinned, func(b baseInfo) bool { return x.breaks(b, c.SegmentSize) })
	})
}

// readBy are the states in which a restore still reads its base backup and the log.
var readBy = backup.ReadingStates

// pruneChain looks at the destination once, writes down what is missing there,
// and deletes what the window does not need any more.
func (m *Manager) pruneChain(ctx context.Context, c *Chain, cutoff time.Time) error {
	dst, _, err := m.bk.OpenDestination(ctx, c.DestinationID)
	if errors.Is(err, store.ErrNotFound) && c.EndedAt != nil {
		// Someone removed the destination, which is refused while a backup is there. Nothing can read this log again.
		bases, lerr := listBases(ctx, m.st, c.EnvironmentID, c.ResourceID)
		if lerr != nil || slices.ContainsFunc(bases, func(b *store.Backup) bool { return b.Meta["chain"] == c.ID }) {
			return errors.Join(err, lerr)
		}
		return ignoreNotFound(m.st.DeleteRecord(ctx, KindChain, c.ID))
	}
	if err != nil {
		return err
	}
	s, err := m.archive(ctx, dst, c)
	if err != nil {
		return ignoreNotFound(err)
	}
	if c = s.chain; !s.whole && c.EndedAt == nil {
		if up, err := m.runs(ctx, c.EnvironmentID, c.ResourceID); ignoreNotFound(err) != nil {
			return err
		} else if !up && !s.empty { // no session until it runs again, which can be weeks: people hear of it now
			return m.mend(ctx, c, s, true)
		}
		// Its next session finds the same: it waits for a disk that is not mounted,
		// or ends the archive and starts a new one. Until then nothing is deleted.
		m.halt(c.EnvironmentID, c.ResourceID)
		m.kick()
		return nil
	}
	if err := m.mend(ctx, c, s, true); err != nil {
		return err
	}
	if s.empty { // a disk that is not mounted sooner than a deletion: what it holds would stay there for ever, with nothing pointing to it
		return nil
	}
	ids := []string{}
	for _, b := range s.bases {
		switch {
		case b.Meta["chain"] != c.ID:
		case backup.Removing(b): // something stopped it half way
			if err := m.bk.Delete(ctx, b); err != nil {
				return fmt.Errorf("delete base backup %s: %w", b.ID, err)
			}
		default:
			ids = append(ids, b.ID)
		}
	}
	used, err := backup.OpenRestores(ctx, m.st, ids, readBy)
	if err != nil {
		return err
	}
	if at := s.newest(m.wall()); c.EndedAt != nil && at.After(*c.EndedAt) {
		// It ended while our clock was behind, so its end is too long ago.
		x := *c
		x.EndedAt, c = &at, &x
	}
	k := retain(c, s.bases, used, cutoff)
	// Base backups first, then the position, then the log: whatever stops this
	// half way, nothing that is still offered misses its log. Someone may have
	// pinned one or started a restore since: then the next pass decides again.
	for _, b := range k.drop {
		if gone, err := m.bk.Expire(ctx, b.ID, readBy); err != nil {
			return fmt.Errorf("delete base backup %s: %w", b.ID, err)
		} else if !gone {
			return nil
		}
	}
	if k.from > c.KeepFrom {
		if moved, err := m.moveKeepFrom(ctx, c, k); err != nil || !moved {
			return err
		}
	}
	for _, p := range s.pieces { // also what an earlier pass did not get to
		if p.End > k.from && !k.whole {
			continue
		}
		if slices.ContainsFunc(k.pinned, func(b baseInfo) bool { return p.End > b.Start.segStart(c.SegmentSize) && p.Start < b.End }) {
			continue
		}
		if err := dst.Delete(ctx, p.Key); err != nil && !errors.Is(err, backup.ErrObjectNotFound) {
			return fmt.Errorf("delete old log: %w", err)
		}
	}
	if k.whole {
		return ignoreNotFound(m.st.DeleteRecord(ctx, KindChain, c.ID))
	}
	return nil
}

// moveKeepFrom gives up the log before k.from. A pinned base backup that the
// window passes keeps only its own log from then on, so nothing moves when a
// restore from it started since. Starting one looks at KeepFrom in its own
// write (Still), so one of the two always sees the other.
func (m *Manager) moveKeepFrom(ctx context.Context, c *Chain, k kept) (moved bool, err error) {
	var passed []string
	for _, b := range k.pinned {
		if b.Start.segStart(c.SegmentSize) >= c.KeepFrom {
			passed = append(passed, b.ID)
		}
	}
	m.recMu.Lock()
	defer m.recMu.Unlock()
	err = m.st.Tx(ctx, func(tx store.Tx) error {
		moved = false
		used, err := backup.OpenRestores(ctx, tx, passed, readBy)
		if err != nil || len(used) > 0 {
			return err
		}
		x, err := getChain(ctx, tx, c.ID)
		if err != nil {
			return err
		}
		x.KeepFrom, x.Cuts = max(x.KeepFrom, k.from), k.cuts(x)
		moved = true
		return putChain(ctx, tx, x)
	})
	return moved && err == nil, err
}
