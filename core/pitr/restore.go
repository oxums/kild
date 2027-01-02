package pitr

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

// Plan implements backup.PITR.
func (m *Manager) Plan(ctx context.Context, envID, resID, chainID string, at time.Time) (*store.Backup, error) {
	// "A minute ago" is usually not uploaded yet: archive what there is first.
	m.Flush(ctx, envID, resID, at)
	return m.Still(ctx, m.st, envID, resID, chainID, at)
}

// Still implements backup.PITR.
func (m *Manager) Still(ctx context.Context, st store.Ops, envID, resID, chainID string, at time.Time) (*store.Backup, error) {
	chains, err := listChains(ctx, st, envID, resID)
	if err != nil {
		return nil, err
	}
	bases, err := listBases(ctx, st, envID, resID)
	if err != nil {
		return nil, err
	}
	_, b, err := pick(chains, bases, chainID, at, time.Now())
	if err != nil {
		return nil, err
	}
	return b.Backup, nil
}

// Flush asks a running archive to reach at, and waits a moment for it.
func (m *Manager) Flush(ctx context.Context, envID, resID string, at time.Time) {
	m.await(ctx, envID, resID, func(w *worker) bool {
		return w.chain != nil && !w.chain.CoveredAt.Before(at) || at.After(time.Now())
	})
}

// catchUp waits, not for long, until everything that is committed now is archived,
// and returns the archive that has it. nil: Kild can't tell.
func (m *Manager) catchUp(ctx context.Context, envID, resID string) (has *Chain) {
	now := time.Now()
	m.await(ctx, envID, resID, func(w *worker) bool {
		if w.skew != nil && !w.proved().Before(now) {
			has = clone(w.chain)
		}
		return has != nil
	})
	return has
}

func (m *Manager) await(ctx context.Context, envID, resID string, reached func(*worker) bool) {
	w := m.worker(envID, resID)
	if w == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, setConnect.Get(m.cfg, config.Instance))
	defer cancel()
	for {
		w.mu.Lock()
		done := w.phase != "streaming" || reached(w)
		w.mu.Unlock()
		if done {
			return
		}
		select {
		case w.now <- struct{}{}:
		default:
		}
		if !pause(ctx, 200*time.Millisecond) {
			return
		}
	}
}

// source is everything a restore reads: the chain, the base and the pieces.
func (m *Manager) source(ctx context.Context, r *store.Restore, b *store.Backup) (*Chain, baseInfo, []piece, backup.Destination, error) {
	none := baseInfo{}
	info, ok := readBase(b)
	if !ok || r.TargetTime == nil {
		return nil, none, nil, nil, backup.NewProblem("backup_not_restorable", "This base backup can't be restored", "It did not finish, or its facts are missing.", "Pick another moment.", nil)
	}
	c, err := getChain(ctx, m.st, info.Chain)
	if errors.Is(err, store.ErrNotFound) {
		return nil, none, nil, nil, backup.NewProblem("backup_gone", "The archive was deleted", "The log that goes with base backup "+b.ID+" is gone.", "Start a restore to another moment, or restore a dump.", err)
	}
	if err != nil {
		return nil, none, nil, nil, err
	}
	// Someone may have chosen it before a failover took it out of the log.
	if info.Timeline != 0 && info.End > c.limit(info.Timeline) {
		return nil, none, nil, nil, backup.NewProblem("backup_not_restorable", "This base backup can't be restored", "The database failed over before what it holds was copied to the new primary, so the log after it does not fit.", "Start a restore to the same moment again: Kild picks another base backup.", nil)
	}
	if i := slices.IndexFunc(c.Cuts, func(x Cut) bool {
		return x.Code == codeFailover && r.TargetTime.After(x.From) && r.TargetTime.Before(x.To)
	}); i >= 0 {
		return nil, none, nil, nil, backup.NewProblem("target_in_gap", "That moment was lost in a failover", c.Cuts[i].Reason, fmt.Sprintf("Restore to the last moment before it (%s) or the first after it (%s).", c.Cuts[i].From.UTC().Format(time.RFC3339), up(c.Cuts[i].To).Format(time.RFC3339)), nil)
	}
	dst, _, err := m.bk.OpenDestination(ctx, c.DestinationID)
	if err != nil {
		return nil, none, nil, nil, err
	}
	all, err := listPieces(ctx, dst, c)
	if err != nil {
		return nil, none, nil, nil, err
	}
	ps, err := needed(c, info, c.live(all), *r.TargetTime)
	return c, info, ps, dst, err
}

// Need implements backup.PITR: the unpacked base, the log as whole segments,
// what Postgres keeps between two restartpoints on top of it (as files of the
// database and as log), and the room the databases next to it must keep. Log
// that is replayed is removed at each restartpoint, so what the data grows by
// takes the place of the log it came from.
func (m *Manager) Need(ctx context.Context, r *store.Restore, b *store.Backup) (int64, error) {
	c, info, ps, _, err := m.source(ctx, r, b)
	if err != nil {
		return 0, err
	}
	log := int64(ps[len(ps)-1].End - info.Start.segStart(c.SegmentSize))
	log = (log + c.SegmentSize - 1) / c.SegmentSize * c.SegmentSize
	most, _ := strconv.ParseInt(b.Meta["max_wal_size"], 10, 64)
	return info.Bytes + log + 2*min(log, max(most, 1024)*mib) + 4*c.SegmentSize + int64(setMinFree.Get(m.cfg, m.chain(ctx, b.ProjectID, r.TargetEnvironmentID))), nil
}

// Covers implements backup.PITR.
func (m *Manager) Covers(ctx context.Context, envID, resID string) (time.Time, bool) {
	has := m.catchUp(ctx, envID, resID)
	w := m.worker(envID, resID)
	if w == nil {
		return time.Time{}, false
	}
	bases := w.refresh(ctx)
	w.mu.Lock()
	var usable []baseInfo
	if w.chain != nil {
		usable = basesOf(w.chain, bases)
	}
	// Everything until we asked, or until the server stopped and said that everything was sent.
	// What catchUp proved stays so unless another archive began or a failover took some out. The
	// clocks are not compared again: a slower answer since then would put the proof into doubt.
	streaming := w.phase == "streaming"
	fresh := streaming && has != nil && w.chain != nil && w.chain.ID == has.ID && !w.chain.CoveredAt.Before(has.CoveredAt) || w.complete
	until := time.Time{}
	if w.chain != nil {
		until = w.chain.CoveredAt
	}
	w.mu.Unlock()
	if !fresh || len(usable) == 0 {
		return time.Time{}, false
	}
	if !streaming { // it stopped; one that runs again has changes nobody read yet
		if up, err := m.runs(ctx, envID, resID); up || err != nil {
			return time.Time{}, false
		}
	}
	// Unlogged tables are in no archive: only a dump has them.
	names := usable[len(usable)-1].Backup.Meta["unlogged"]
	if streaming {
		l, err := m.bk.Live(ctx, envID, resID)
		if err != nil {
			return time.Time{}, false
		}
		wl, err := l.Workload(ctx)
		if err != nil {
			return time.Time{}, false
		}
		if names, err = unlogged(ctx, wl, nil); err != nil {
			return time.Time{}, false
		}
	}
	return until, names == ""
}

// PreviewFor implements backup.PITR.
func (m *Manager) PreviewFor(ctx context.Context, projectID, envID string) time.Duration {
	return setPreview.Get(m.cfg, m.chain(ctx, projectID, envID))
}

// The restore runs in a container of the database's own image that only
// sleeps, on the staged volume. Its work is in <volume>/.kild-pitr-<restore>:
// the log segments, Postgres' output and marks for the parts that are done, so
// that a restore that was interrupted goes on instead of starting over.
//
// The restore's id is in the name because a volume can be the data directory
// itself: after a swap, base backups then hold this folder too, and an old
// restore's "done" must never be taken for this one's. A few small files stay
// after a swap; the next restore removes them.

const workDir = ".kild-pitr-"

// shRun finds the tools and becomes the image's postgres user when it is root.
const shRun = `K="$KILD_DATA/` + workDir + `$KILD_RESTORE"; unset PGHOST PGHOSTADDR PGOPTIONS; ` +
	`P=$(command -v postgres || ls /usr/lib/postgresql/*/bin/postgres 2>/dev/null | tail -1); [ -n "$P" ] || { echo "postgres is not in this image" >&2; exit 127; }; ` +
	`as() { if [ "$(id -u)" != 0 ]; then "$@"; elif command -v gosu >/dev/null; then gosu postgres "$@"; elif command -v su-exec >/dev/null; then su-exec postgres "$@"; ` +
	`else setpriv --reuid=postgres --regid=postgres --init-groups "$@"; fi; }; ` +
	`D="${PGDATA:-${KILD_DIR:-$(cat "$K/dir" 2>/dev/null)}}"; case "$D/" in "$KILD_DATA"/*) ;; *) echo "the data directory $D is not on the volume at $KILD_DATA" >&2; exit 3;; esac; `

// Plain turns the data directory it runs in from that of a high-availability
// group's member (core/pgha) back into a plain server's: what Patroni wrote
// goes, and postgresql.conf is the one from before.
const Plain = `[ ! -s postgresql.base.conf ] || mv -f postgresql.base.conf postgresql.conf; ` +
	`rm -f standby.signal recovery.signal patroni.dynamic.json postgresql.conf.backup postgresql.base.conf.backup pg_hba.conf.backup pg_ident.conf.backup postmaster.pid; ` +
	`if [ -f pg_hba.conf ]; then sed '/^# kild-ha begin/,/^# kild-ha end/d' pg_hba.conf >pg_hba.conf.kild && cat pg_hba.conf.kild >pg_hba.conf && rm -f pg_hba.conf.kild; fi; ` +
	`if [ -f postgresql.auto.conf ]; then sed '/^[[:space:]]*\(primary_conninfo\|primary_slot_name\|recovery_target[a-z_]*\|synchronous_standby_names\)[[:space:]]*=/d' postgresql.auto.conf >postgresql.auto.conf.kild && cat postgresql.auto.conf.kild >postgresql.auto.conf && rm -f postgresql.auto.conf.kild; fi; `

// memberToPlain does that to a backup taken from a group, whatever it is
// restored into. As a single Postgres it would wait for the group's replicas at
// every commit (Patroni writes synchronous_standby_names into postgresql.conf),
// and a group would start with the shared settings of the older one.
const memberToPlain = `if grep -q "^# kild-ha begin" pg_hba.conf 2>/dev/null; then ` + Plain + `fi; `

const (
	scriptState = shRun + `[ -e "$K/base.ok" ] && echo base; [ -e "$K/wal.ok" ] && echo "wal=$(cat "$K/wal.ok")"; [ -e "$K/done" ] && echo done; ` +
		`[ ! -e "$D/recovery.signal" ] && grep -q "ready to accept connections" "$K/log" 2>/dev/null && echo finished; grep -q "recovery_target_time=[0-9]" "$K/run.sh" 2>/dev/null && echo target; exit 0`

	// Unpacked as the postgres user, so the files belong to this image's user
	// whatever number it had where the backup was taken.
	scriptUnpack = shRun + `set -e; mkdir -p "$K" "$D"; rm -f "$K"/*.ok; find "$D" -mindepth 1 -maxdepth 1 ! -name "` + workDir + `$KILD_RESTORE" -exec rm -rf {} +; ` +
		`if [ "$(id -u)" = 0 ]; then chown postgres "$K" "$D"; fi; as chmod 700 "$D"; cd "$D"; as tar -xpf -; ` + memberToPlain + `for x in "$D"/` + workDir + `*; do [ "$x" = "$K" ] || rm -rf "$x"; done; [ -s "$D/PG_VERSION" ] || { echo "the base backup holds no PG_VERSION" >&2; exit 1; }; printf '%s\n' "$D" | as tee "$K/dir" >/dev/null; as touch "$K/base.ok"`

	scriptLog = shRun + `set -e; as rm -rf "$K/wal"; as mkdir "$K/wal"; cd "$K/wal"; as tar -xf -; printf '%s\n' "$KILD_END" | as tee "$K/wal.ok" >/dev/null`

	// Settings go on the command line: they win over whatever the restored
	// files say, and nothing of them stays behind. KILD_ARGS is made by argsFor.
	// The folder of the socket is made by the image's entrypoint, which doesn't
	// run here, and containerd starts every container with an empty /run.
	scriptStart = shRun + `set -e; if [ -s "$D/postmaster.pid" ] && as kill -0 "$(head -1 "$D/postmaster.pid")" 2>/dev/null; then echo running; exit 0; fi; ` +
		`as rm -f "$D/postmaster.pid" "$K/exit"; ` +
		`if [ "$KILD_RECOVER" = 1 ]; then as rm -f "$K/log"; printf '%s\n' "$KILD_HBA" | as tee "$K/hba.conf" >/dev/null; printf '%s\n' "$KILD_GET" | as tee "$K/get.sh" >/dev/null; printf '%s\n' "$KILD_CLEAN" | as tee "$K/clean.sh" >/dev/null; ` +
		`printf '%s\n' "$KILD_ARGS" | as tee "$K/run.sh" >/dev/null; as touch "$D/recovery.signal"; fi; ` +
		`[ "$(id -u)" != 0 ] || { mkdir -p /var/run/postgresql && chown postgres /var/run/postgresql; } || :; ` +
		`export K D P; S=$(command -v setsid || true); { as $S sh "$K/run.sh"; } >/dev/null 2>&1 </dev/null & exit 0` // without the braces dash keeps this command's output open until Postgres ends

	// The state, the free space in kB, where the newest timeline began (Postgres
	// writes that down when it ends a recovery: "1<tab>0/3000148<tab>before <time>"), the log.
	scriptPoll = shRun + `[ -e "$K/exit" ] && echo "exit $(cat "$K/exit")" || echo up; set -- $(df -Pk "$KILD_DATA" 2>/dev/null | tail -n 1); echo "$4"; ` +
		`H=$(ls "$D"/pg_wal/*.history 2>/dev/null | sort | tail -n 1); L=; [ -z "$H" ] || L=$(grep "^[0-9]" "$H" | tail -n 1); printf '%s\n' "$L"; tail -c 60000 "$K/log" 2>/dev/null; exit 0`

	scriptReady = shRun + `as touch "$K/done"; as rm -rf "$K/wal"`

	// A data directory that was cloned while Postgres ran on the original: the
	// lock file in it names a process that is not here, and may look as if it was.
	scriptOpen = shRun + `set -e; [ -s "$D/PG_VERSION" ] || { echo "there is no database in $D" >&2; exit 1; }; ` +
		`for x in "$KILD_DATA"/` + workDir + `* "$D"/` + workDir + `*; do rm -rf "$x"; done; mkdir -p "$K"; [ "$(id -u)" != 0 ] || chown postgres "$K"; ` +
		`cd "$D"; ` + memberToPlain + `rm -f "$D/postmaster.pid"; printf '%s\n' "$D" | as tee "$K/dir" >/dev/null; ` +
		`printf '%s\n' "$KILD_HBA" | as tee "$K/hba.conf" >/dev/null; printf '%s\n' "$KILD_ARGS" | as tee "$K/run.sh" >/dev/null`

	scriptClose = shRun + `rm -rf "$K"`

	scriptStop = shRun + `if [ -s "$D/postmaster.pid" ] && as kill -0 "$(head -1 "$D/postmaster.pid")" 2>/dev/null; then C=$(command -v pg_ctl || echo "$(dirname "$P")/pg_ctl"); as "$C" -D "$D" -m fast -w -t 120 stop; fi`

	scriptUp = shRun + `I=$(command -v pg_isready || echo "$(dirname "$P")/pg_isready"); "$I" -q -h 127.0.0.1 -p "${PGPORT:-5432}" -d postgres && echo up; exit 0`

	hba = "local all all trust\nhost all all 127.0.0.1/32 trust\nhost all all ::1/128 trust"

	// Postgres runs it at each restartpoint with the oldest segment it could still need.
	// The histories stay: Postgres reads them again at the end.
	cleanSegments = `cd "$(dirname "$0")/wal" && [ -e "$1" ] || exit 0; for f in *; do [ "$f" != "$1" ] || exit 0; case "$f" in *.history) ;; *) rm -f "$f";; esac; done`

	// The answer decides what Postgres does: 1 is "no such segment", the
	// normal end of the log; above 125 is "stop", so that a failed copy can
	// never look like the end of the log and finish a restore too early.
	getSegment = `F="$(dirname "$0")/wal/$1"; [ -f "$F" ] || exit 1; cp "$F" "$2" || exit 255`
)

func sh(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// argsFor is the script that runs Postgres until it ends. timeline is the one
// that has the moment; at nil replays to the end of the log.
func argsFor(work string, memory int64, b *store.Backup, timeline string, at *time.Time) string {
	set := [][2]string{
		{"listen_addresses", "127.0.0.1"}, {"hba_file", work + "/hba.conf"}, {"ssl", "off"},
		{"logging_collector", "off"}, {"log_destination", "stderr"}, {"log_min_messages", "warning"}, {"log_line_prefix", ""}, {"lc_messages", "C"},
		{"shared_buffers", strconv.FormatInt(memory>>10, 10) + "kB"},
		// A copy must not act on the world: no jobs, no subscriptions, no archive
		// of the user's own, no waiting for replicas it does not have.
		{"max_worker_processes", "0"}, {"max_logical_replication_workers", "0"}, {"archive_mode", "off"}, {"synchronous_standby_names", ""}, {"hot_standby", "off"},
		{"primary_conninfo", ""}, {"primary_slot_name", ""},
		// Without recovery.signal, when the copy is started again, Postgres ignores these.
		{"restore_command", `sh "` + work + `/get.sh" "%f" "%p"`}, {"archive_cleanup_command", `sh "` + work + `/clean.sh" "%r"`}, {"recovery_end_command", ""}, {"recovery_min_apply_delay", "0"},
		{"recovery_target_timeline", timeline}, {"recovery_target_action", "promote"}, {"recovery_target_inclusive", "off"}, // what was committed before the moment
	}
	if v := b.Meta["shared_preload_libraries"]; v != "" { // may come from the service's start command
		set = append(set, [2]string{"shared_preload_libraries", v})
	}
	if v := b.Meta["max_prepared_transactions"]; v != "" && v != "0" {
		set = append(set, [2]string{"max_prepared_transactions", v})
	}
	// Leftovers of an earlier recovery would be a second target; the time goes last.
	set = append(set, [][2]string{{"recovery_target", ""}, {"recovery_target_name", ""}, {"recovery_target_xid", ""}, {"recovery_target_lsn", ""}, {"recovery_target_time", ""}}...)
	if at != nil {
		set[len(set)-1][1] = at.UTC().Format("2006-01-02 15:04:05.999999") + "+00"
	}
	var b2 strings.Builder
	b2.WriteString(`"$P" -D "$D" -p "${PGPORT:-5432}"`) // where the tools look for the database's own server
	for _, kv := range set {
		b2.WriteString(" -c " + sh(kv[0]+"="+kv[1]))
	}
	b2.WriteString(` >>"$K/log" 2>&1; echo $? >"$K/exit"`)
	return b2.String()
}

const (
	msgEnded  = "recovery ended before configured recovery target was reached"
	msgReady  = "database system is ready to accept connections"
	msgTarget = "recovery stopping "
	msgSeg    = `restored log file "`
)

// stopTime reads why a recovery ended: "before 2026-12-21 14:02:00.123456+01",
// in the time zone the copy is set to (timestamptz_to_str).
func stopTime(why string) (time.Time, error) {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(why, "before"), "after"))
	for _, zone := range []string{"-07", "-07:00", "-07:00:00"} {
		if t, err := time.Parse("2006-01-02 15:04:05"+zone, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("no time in %q", why)
}

type replay struct {
	m   *Manager
	run backup.RestoreRun
	env map[string]string // KILD_DATA, KILD_RESTORE, KILD_DIR
	tli string            // recovery_target_timeline
}

func (p *replay) out(ctx context.Context, script string, more map[string]string) (string, error) {
	env := maps.Clone(p.env)
	maps.Copy(env, more)
	out, code, stderr, err := p.run.Workload.Output(ctx, script, env)
	if err == nil && code != 0 {
		err = stepFailed(code, stderr)
	}
	return out, err
}

func stepFailed(code int32, stderr string) error {
	if strings.Contains(stderr, "No space left") {
		return backup.NewProblem("disk_full", "The disk filled up during the restore", stderr, "Free space on the host or give the volume more room, then resume.", nil)
	}
	return backup.NewProblem("restore_failed", fmt.Sprintf("A step of the restore failed (exit code %d)", code), stderr, "Read the full output with `kild backup restores logs <id>`, fix the cause, then resume.", nil)
}

// Restore implements backup.PITR.
func (m *Manager) Restore(ctx context.Context, run backup.RestoreRun) (string, error) {
	r, b := run.Restore, run.Base
	c, info, pieces, dst, err := m.source(ctx, r, b)
	if err != nil {
		return "", err
	}
	p := &replay{m: m, run: run, env: map[string]string{"KILD_DATA": strings.TrimRight(run.MountPath, "/"), "KILD_RESTORE": backup.SafeKey(r.ID), "KILD_DIR": b.Meta["data_dir"]}}
	state, err := p.out(ctx, scriptState, nil)
	if err != nil {
		return "", err
	}
	have := strings.Fields(state)
	if i := slices.IndexFunc(have, func(s string) bool { return strings.HasPrefix(s, "wal=") }); i >= 0 {
		// The archive may have grown since the log was fetched: only what is here counts.
		if n := slices.IndexFunc(pieces, func(x piece) bool { return "wal="+x.End.String() == have[i] }); n >= 0 {
			pieces, have[i] = pieces[:n+1], "wal"
		}
	}
	last := pieces[len(pieces)-1]
	lastSeg := segmentName(last.Tli, (last.End - 1).segStart(c.SegmentSize), c.SegmentSize)
	if p.tli = "current"; last.Tli != info.Timeline {
		p.tli = strconv.FormatUint(uint64(last.Tli), 10)
	}
	if !slices.Contains(have, "done") && slices.Contains(have, "finished") {
		// Kild stopped after Postgres finished and before it wrote that down.
		// The log still says whether the copy is complete; if not, start over.
		x, err := p.poll(ctx)
		if err != nil {
			return "", err
		}
		if p.prove(c, pieces, x, slices.Contains(have, "target"), lastSeg) == nil {
			have = append(have, "done")
			_, err = p.out(ctx, scriptReady, nil)
		} else {
			have = nil
			_, err = p.out(ctx, scriptStop, nil)
		}
		if err != nil {
			return "", err
		}
	}
	if slices.Contains(have, "done") {
		return "Replayed the log to " + r.TargetTime.UTC().Format(time.RFC3339Nano), m.reopen(ctx, p)
	}
	if slices.ContainsFunc(have, func(s string) bool { return strings.HasPrefix(s, "wal=") }) {
		// The archive gave up the log that is here, in a failover since.
		have = nil
		if _, err := p.out(ctx, scriptStop, nil); err != nil {
			return "", err
		}
	}
	if !slices.Contains(have, "base") {
		run.Progress("Unpacking the base backup from " + info.EndTime.UTC().Format(time.RFC3339))
		src, err := m.bk.Open(ctx, dst, b.ObjectKey)
		if err != nil {
			return "", err
		}
		// execIn cancels the command when reading fails, so tar never sees a
		// clean end of a damaged backup and base.ok is not written.
		code, stderr, err := run.Workload.Exec(ctx, scriptUnpack, p.env, src, nil, run.Line)
		if err == nil && code != 0 {
			err = stepFailed(code, stderr)
		}
		if err == nil {
			_, err = io.Copy(io.Discard, src) // tar may stop before the checksum at the end
		}
		_ = src.Close()
		if err != nil {
			_, _ = p.out(context.WithoutCancel(ctx), shRun+`rm -f "$K/base.ok"`, nil)
			return "", err
		}
	}
	if !slices.Contains(have, "wal") {
		if err := p.fetch(ctx, c, info, pieces, dst); err != nil {
			return "", err
		}
	}
	run.Logf("Replaying the log to %s, up to segment %s", r.TargetTime.UTC().Format(time.RFC3339Nano), lastSeg)
	limit := setRecovery.Get(m.cfg, m.chain(ctx, b.ProjectID, r.TargetEnvironmentID))
	if m.recoveryLimit > 0 {
		limit = m.recoveryLimit
	}
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	msg, reached, err := p.recover(rctx, c, pieces, lastSeg)
	if errors.Is(rctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		// Stopped cleanly, Postgres goes on from its last restartpoint.
		_, _ = p.out(context.WithoutCancel(ctx), scriptStop, nil)
		return "", backup.NewProblem("recovery_timeout", "Replaying the log took longer than "+limit.String(), "It had reached "+reached+". What is done so far is kept.",
			"Raise pitr.recovery.timeout, then resume: it goes on from there. A moment closer after a base backup needs less log.", nil) // not err: a deadline would be taken for backup.restore.timeout
	}
	if err != nil {
		return "", err
	}
	// The target's user may be another one than where the backup was taken: the
	// step after this one sets its password.
	if u := b.Meta["user"]; u != "" {
		const role = `U="${POSTGRES_USER:-postgres}"; [ "$U" = "$KILD_USER" ] && exit 0; psql -X -q -v ON_ERROR_STOP=1 -v u="$U" -U "$KILD_USER" -d postgres <<'SQL'` + "\n" +
			`SELECT format('CREATE ROLE %I LOGIN SUPERUSER', :'u') WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'u') \gexec` + "\nSQL\n"
		if _, err := p.out(ctx, `unset PGHOST PGHOSTADDR; `+role, map[string]string{"KILD_USER": u}); err != nil {
			return "", err
		}
	}
	if _, err := p.out(ctx, scriptReady, nil); err != nil {
		return "", err
	}
	names, err := unlogged(ctx, run.Workload, map[string]string{"KILD_USER": b.Meta["user"]})
	switch {
	case err != nil:
		run.Logf("Unlogged tables could not be listed: %v", err)
	case names != "":
		msg += ". These unlogged tables are empty, because Postgres keeps them out of its log: " + names
	}
	return msg, nil
}

// fetch puts the log the recovery needs on the staged volume, as whole segments.
func (p *replay) fetch(ctx context.Context, c *Chain, info baseInfo, pieces []piece, dst backup.Destination) error {
	var files map[string]string
	if len(c.Forks) > 0 {
		var err error
		if files, err = p.m.histories(ctx, dst, c); err != nil {
			return err
		}
		if to := pieces[len(pieces)-1].Tli; to != info.Timeline && files[historyName(to)] == "" {
			return backup.NewProblem("archive_incomplete", "A part of the archive is missing", fmt.Sprintf("The database failed over between the base backup and that moment, and the file that says where (history of timeline %d) is not at the destination.", to),
				fmt.Sprintf("Restore to a moment after a later base backup. Check whether something deletes objects under %s (a lifecycle rule on the bucket).", c.Prefix), nil)
		}
	}
	p.run.Logf("Fetching %d pieces of log (%s to %s)", len(pieces), info.Start, pieces[len(pieces)-1].End)
	pr, pw := io.Pipe()
	n := 0
	go func() {
		err := writeFiles(pw, files)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_, err = writeSegments(pw, c.SegmentSize, info.Start, pieces, func(x piece) (io.ReadCloser, error) { return p.m.bk.Open(ctx, dst, x.Key) },
			func(x piece) {
				if n++; n%20 == 0 || n == len(pieces) {
					p.run.Progress(fmt.Sprintf("Fetching the log: %d of %d pieces, until %s", n, len(pieces), clockText(x.Clock)))
				}
			})
		_ = pw.CloseWithError(err)
	}()
	env := maps.Clone(p.env)
	env["KILD_END"] = pieces[len(pieces)-1].End.String()
	code, stderr, err := p.run.Workload.Exec(ctx, scriptLog, env, pr, nil, p.run.Line)
	_ = pr.CloseWithError(errors.New("the command ended"))
	if err == nil && code != 0 {
		err = stepFailed(code, stderr)
	}
	return err
}

// writeFiles begins a tar stream that writeSegments goes on with.
func writeFiles(w io.Writer, files map[string]string) error {
	tw := tar.NewWriter(w)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(files[name])), Format: tar.FormatUSTAR}); err != nil {
			return err
		}
		if _, err := io.WriteString(tw, files[name]); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func clockText(t time.Time) string {
	if t.IsZero() {
		return "the base backup"
	}
	return t.UTC().Format(time.RFC3339)
}

// recover runs Postgres until it finished replaying. It only returns without
// an error when prove says that nothing before the moment is missing.
func (p *replay) recover(ctx context.Context, c *Chain, pieces []piece, lastSeg string) (msg, reached string, err error) {
	at := p.run.Restore.TargetTime
	reached = "the base backup"
	if _, err := p.out(ctx, scriptStop, nil); err != nil { // one that ran when Kild stopped
		return "", reached, err
	}
	if err := p.m.replay(ctx, p, at); err != nil {
		return "", reached, err
	}
	target := true
	least := int64(setMinFree.Get(p.m.cfg, p.m.chain(ctx, c.ProjectID, p.run.Restore.TargetEnvironmentID)))
	for {
		if !pause(ctx, backup.PollInterval(p.m.cfg)) {
			return "", reached, ctx.Err()
		}
		x, err := p.poll(ctx)
		if err != nil {
			return "", reached, err
		}
		log := x.log
		seg := lastRestored(log)
		if t := segmentTime(c, pieces, seg); t != "" {
			reached = t
			p.run.Progress("Replaying the log: at " + t)
		}
		switch {
		case x.exited && target && strings.Contains(log, msgEnded) && seg == lastSeg:
			// The log holds nothing later than the moment: the same data without a target.
			p.run.Logf("No commit after the moment is in the archive: replaying to its end")
			target = false
			if err := p.m.replay(ctx, p, nil); err != nil {
				return "", reached, err
			}
		case x.exited:
			p.run.Line(tail(log, 20))
			if strings.Contains(log, msgEnded) {
				return "", reached, backup.NewProblem("archive_damaged", "Postgres stopped reading the log too early", fmt.Sprintf("It ended at %s and the archive goes on to segment %s. The restore was stopped, because the copy would have missed data.", reached, lastSeg),
					"Pick a moment before "+reached+", or restore a dump (kild backup list). The log of this restore says what Postgres found.", nil)
			}
			return "", reached, backup.NewProblem("recovery_failed", "Postgres could not replay the log", tail(log, 3), "Read the full output with `kild backup restores logs <id>`, fix the cause, then resume.", nil)
		case strings.Contains(log, msgReady):
			p.run.Line(tail(log, 12))
			if err := p.prove(c, pieces, x, target, lastSeg); err != nil {
				_, _ = p.out(context.WithoutCancel(ctx), scriptStop, nil)
				return "", reached, err
			}
			return "Replayed the log to " + at.UTC().Format(time.RFC3339Nano), reached, nil
		case x.free > 0 && x.free < least: // the live database may be on the same disk
			_, _ = p.out(context.WithoutCancel(ctx), scriptStop, nil)
			return "", reached, backup.NewProblem("disk_low", "The restore was stopped before the disk filled up", fmt.Sprintf("%s is free, less than pitr.min_free (%s). It had reached %s. What is done so far is kept.", backup.HumanBytes(x.free), backup.HumanBytes(least), reached),
				"Free space on the host or give the volume more room, then resume: it goes on from there.", nil)
		}
	}
}

// polled is what scriptPoll says.
type polled struct {
	exited bool
	free   int64  // bytes left on the disk, 0 unknown
	tli    string // the timeline the recovery left, how far it had read it, and why it stopped
	end    LSN
	why    string
	log    string
}

func (p *replay) poll(ctx context.Context) (polled, error) {
	out, err := p.out(ctx, scriptPoll, nil)
	f := append(strings.SplitN(out, "\n", 4), "", "", "")
	x := polled{exited: strings.HasPrefix(f[0], "exit"), log: f[3]}
	if kb, err := strconv.ParseInt(strings.TrimSpace(f[1]), 10, 64); err == nil {
		x.free = kb << 10
	}
	if h := strings.SplitN(f[2], "\t", 3); len(h) == 3 {
		if end, err := parseLSN(h[1]); err == nil {
			x.tli, x.end, x.why = h[0], end, h[2]
		}
	}
	return x, err
}

// prove returns nil only for a complete recovery. Postgres must say that it
// stopped at a commit after the moment or, with no target set, that it read
// the last segment. And where it stopped must be behind everything that was
// written before the moment: Postgres believes the time in each commit, and
// one commit made while the clock was wrong would end the recovery too early.
// Such a commit also gives itself away: it lies before log of a time that is
// earlier than its own.
func (p *replay) prove(c *Chain, pieces []piece, x polled, target bool, lastSeg string) error {
	said := lastRestored(x.log) == lastSeg
	if target {
		said = strings.Contains(x.log, msgTarget+"before") || strings.Contains(x.log, msgTarget+"after")
	}
	stop, err := stopTime(x.why)
	if !said || target && err != nil || x.end == 0 || x.tli != strconv.FormatUint(uint64(pieces[len(pieces)-1].Tli), 10) {
		return backup.NewProblem("recovery_unproven", "Kild can't prove that this restore is complete", "Postgres opened the copy without saying that it reached the moment or the end of the log.",
			"Read `kild backup restores logs <id>` and report it. Restore a dump instead (kild backup list).", nil)
	}
	at, good := *p.run.Restore.TargetTime, "the base backup's moment"
	if last := pieces[len(pieces)-1]; target && last.Clock.Before(at) && c.CoveredPos <= last.End {
		// The last piece may end long after its own position: what the archive says about all of it counts as well.
		pieces = append(slices.Clip(pieces), piece{Pos: c.CoveredPos, Clock: c.CoveredAt})
	}
	for _, q := range pieces {
		clock := q.Clock.Add(time.Millisecond) // names hold whole milliseconds
		switch {
		case q.Clock.IsZero():
		case x.end >= q.Pos:
			if target && !q.Clock.Before(at) {
				return nil // it holds all that was written until then, whatever the commit it stopped at says
			}
			good = q.Clock.UTC().Format(time.RFC3339)
		case target && clock.After(at) && !stop.After(clock): // made after the moment, as far as anyone can tell
		case target:
			stamp := up(stop).Format(time.RFC3339)
			return backup.NewProblem("clock_jumped", "The database's clock was wrong for a while, and the copy would miss data", fmt.Sprintf("Postgres stopped at a commit stamped %s that was made before %s, and more may have been committed after it. The restore was stopped.", stamp, up(clock).Format(time.RFC3339)),
				"Restore to a moment after "+stamp+", or to "+good+" or earlier. Or restore a dump (kild backup list).", nil)
		default:
			return backup.NewProblem("archive_damaged", "Postgres stopped reading the log too early", fmt.Sprintf("It ended at %s and the archive goes on to %s. The restore was stopped, because the copy would have missed data.", x.end, pieces[len(pieces)-1].End),
				"Pick a moment before "+good+", or restore a dump (kild backup list). The log of this restore says what Postgres found.", nil)
		}
	}
	return nil
}

// replay starts Postgres on the staged data directory to replay the log.
func (m *Manager) replay(ctx context.Context, p *replay, at *time.Time) error {
	_, err := p.out(ctx, scriptStart, map[string]string{"KILD_HBA": hba, "KILD_GET": getSegment, "KILD_CLEAN": cleanSegments, "KILD_RECOVER": "1",
		"KILD_ARGS": argsFor(p.env["KILD_DATA"]+"/"+workDir+p.env["KILD_RESTORE"], int64(setMemory.Get(m.cfg, m.chain(ctx, p.run.Base.ProjectID, p.run.Restore.TargetEnvironmentID))), p.run.Base, p.tli, at)})
	return err
}

// reopen starts Postgres again on a copy that finished its recovery, and waits for it.
func (m *Manager) reopen(ctx context.Context, p *replay) error {
	return m.up(ctx, p, 4*setConnect.Get(m.cfg, config.Instance), "Try again. If it stays, abort this restore and start a new one.")
}

// up starts Postgres on a copy's data directory and waits until it answers.
func (m *Manager) up(ctx context.Context, p *replay, limit time.Duration, fix string) error {
	if _, err := p.out(ctx, scriptStart, nil); err != nil {
		return err
	}
	for end := time.Now().Add(limit); ; {
		up, err := p.out(ctx, scriptUp, nil)
		if err != nil || up == "up" {
			return err
		}
		x, err := p.poll(ctx)
		if err != nil {
			return err
		}
		if x.exited || time.Now().After(end) {
			return backup.NewProblem("copy_not_ready", "The restored copy did not start", tail(x.log, 3), fix, nil)
		}
		if !pause(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// StartCopy implements backup.PITR.
func (m *Manager) StartCopy(ctx context.Context, w *backup.Workload, mount, restoreID string) error {
	p := &replay{m: m, run: backup.RestoreRun{Workload: w}, env: map[string]string{"KILD_DATA": strings.TrimRight(mount, "/"), "KILD_RESTORE": backup.SafeKey(restoreID)}}
	return m.reopen(ctx, p)
}

// Try implements backup.PITR.
func (m *Manager) Try(ctx context.Context, l *backup.Live, w *backup.Workload, id string, set map[string]string, check func() error) error {
	p := &replay{m: m, run: backup.RestoreRun{Workload: w}, env: map[string]string{"KILD_DATA": strings.TrimRight(l.MountPath, "/"), "KILD_RESTORE": backup.SafeKey(id)}}
	c := m.chain(ctx, l.ProjectID, l.EnvironmentID)
	args := argsFor(p.env["KILD_DATA"]+"/"+workDir+p.env["KILD_RESTORE"], int64(setMemory.Get(m.cfg, c)), &store.Backup{Meta: set}, "current", nil)
	if _, err := p.out(ctx, scriptOpen, map[string]string{"KILD_HBA": hba, "KILD_ARGS": args}); err != nil {
		return err
	}
	// It replays what was written after its last checkpoint, which can be a lot.
	if err := m.up(ctx, p, setRecovery.Get(m.cfg, c), "Pick another moment. The log of this run says what Postgres found."); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if _, err := p.out(ctx, scriptStop, nil); err != nil {
		return err
	}
	_, err := p.out(ctx, scriptClose, nil)
	return err
}

// StopCopy implements backup.PITR.
func (m *Manager) StopCopy(ctx context.Context, w *backup.Workload, mount, restoreID string) error {
	p := &replay{m: m, run: backup.RestoreRun{Workload: w}, env: map[string]string{"KILD_DATA": strings.TrimRight(mount, "/"), "KILD_RESTORE": backup.SafeKey(restoreID)}}
	ctx, cancel := context.WithTimeout(ctx, 10*setConnect.Get(m.cfg, config.Instance)) // pg_ctl itself waits up to 2 minutes
	defer cancel()
	_, err := p.out(ctx, scriptStop, nil)
	return err
}

// lastRestored is the last segment Postgres read. It also asks for history files, at the end too.
func lastRestored(log string) string {
	for {
		i := strings.LastIndex(log, msgSeg)
		if i < 0 {
			return ""
		}
		if name, _, _ := strings.Cut(log[i+len(msgSeg):], `"`); !strings.HasSuffix(name, ".history") {
			return name
		}
		log = log[:i]
	}
}

// segmentTime is the newest clock among the pieces of a segment, for progress.
func segmentTime(c *Chain, pieces []piece, seg string) string {
	for _, p := range slices.Backward(pieces) {
		if seg != "" && !p.Clock.IsZero() && segmentName(p.Tli, p.Start.segStart(c.SegmentSize), c.SegmentSize) == seg {
			return p.Clock.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// ParseTarget reads a moment of the API or a command: RFC 3339 with its offset.
// A time without one is refused, because it means two moments in the hour that
// repeats when the clocks go back.
func ParseTarget(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, backup.NewProblem("bad_target_time", "That is not a moment", fmt.Sprintf("%q has no offset or is not a date and time.", s), "Write it with its offset, such as 2026-12-21T14:02:00+01:00 or 2026-12-21T13:02:00Z.", err)
	}
	return t, nil
}
