package pitr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

func decodeConfig(r *store.Record) (*Config, error) {
	var c Config
	return &c, json.Unmarshal(r.Data, &c)
}

// worker archives one database.
type worker struct {
	m        *Manager
	env, res string
	project  string
	cancel   context.CancelFunc
	done     chan struct{}
	now      chan struct{} // archive what there is right now
	patient  bool          // a stopping server waits until the stream has everything
	clock    probe         // the last one that was fine, of the chain and member clockOf
	clockOf  string
	kept     string // the slot its group was told about

	reading sync.Mutex // one reads bases at a time: a slower one would put an older list over a newer. Taken before mu

	mu       sync.Mutex
	phase    string // connecting | streaming | asleep | stopped
	since    time.Time
	prob     *store.BackupError
	keep     Keep
	warn     []string
	chain    *Chain          // a copy
	bases    []*store.Backup // newest last
	skew     *time.Duration  // our clock minus the database's, once it was asked
	stale    bool            // bases must be read again
	complete bool            // the database stopped, and all it wrote is archived
	told     *bool           // what people were last told: behind or not
}

var (
	errAway    = errors.New("the database is not running")                     // look again later, nothing is wrong
	errStopped = errors.New("the database stopped without sending everything") // the same; the rest comes when it runs again
	errGone    = errors.New("the database was deleted")                        // never look again
	errNext    = errors.New("the archive goes on in a new session")            // soon
	errMore    = errors.New("the spool was full and is archived now")          // at once: it is catching up
)

func (m *Manager) startWorker(ctx context.Context, c *Config, wait time.Duration) *worker {
	ctx, cancel := context.WithCancel(ctx)
	w := &worker{m: m, env: c.EnvironmentID, res: c.ResourceID, project: c.ProjectID, cancel: cancel, done: make(chan struct{}), now: make(chan struct{}, 1), phase: "connecting", since: time.Now(), stale: true}
	go func() {
		defer close(w.done)
		defer cancel()
		if pause(ctx, wait) {
			w.loop(ctx)
		}
	}()
	return w
}

func (w *worker) ended() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// loop runs one session after another. A session ends when the database
// stops, the connection breaks, or the chain ends.
func (w *worker) loop(ctx context.Context) {
	limit := setBackoff.Get(w.m.cfg, config.Instance)
	wait := time.Second
	for ctx.Err() == nil {
		began := time.Now()
		err := w.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > limit {
			wait = time.Second
		}
		var d time.Duration
		switch {
		case errors.Is(err, errGone):
			return
		case errors.Is(err, errAway), errors.Is(err, errStopped):
			d, wait = setCheck.Get(w.m.cfg, config.Instance), time.Second
		case errors.Is(err, errMore):
			d, wait = 0, time.Second
		default:
			if err != nil && !errors.Is(err, errNext) {
				w.problem(asError(err, "The archive stopped"))
				w.m.log.Info("archive session ended", "resource", w.res, "err", err, "again_in", wait)
			}
			d = wait/2 + rand.N(wait/2+1)
			wait = min(wait*2, limit)
		}
		select {
		case <-ctx.Done():
		case <-time.After(d):
		case <-w.now: // somebody is waiting for the archive
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (w *worker) set(f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f()
}

// proved is the newest moment on our own clock before which everything is
// archived. CoveredAt says the same on the database's clock, which can differ.
func (w *worker) proved() time.Time { // with w.mu
	switch {
	case w.chain == nil || w.chain.CoveredAt.IsZero():
		return time.Time{}
	case w.skew == nil:
		return w.chain.CoveredAt
	}
	return w.chain.CoveredAt.Add(*w.skew)
}

func (w *worker) problem(p *store.BackupError) { w.set(func() { w.prob = p }) }

func (w *worker) failing() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.prob != nil
}

// runs reports whether the database runs now. An error means that Kild can't tell.
func (m *Manager) runs(ctx context.Context, envID, resID string) (bool, error) {
	l, err := m.bk.Live(ctx, envID, resID) // not a kept one: it may be another deployment by now
	if err != nil {
		return false, err
	}
	return runs(ctx, l)
}

func runs(ctx context.Context, l *backup.Live) (bool, error) {
	if l.DeploymentID == "" || l.Asleep {
		return false, nil
	}
	_, err := l.Workload(ctx)
	if p := backup.AsProblem(err, "", ""); err != nil && (p.Code == "workload_not_running" || p.Code == "not_deployed") {
		return false, nil // restarting or crashed: it writes nothing either
	}
	return err == nil, err
}

// toPhase keeps since at the last time the database started or stopped writing:
// a stream that breaks again and again must not look young forever.
func (w *worker) toPhase(p string) {
	quiet := func(p string) bool { return p == "asleep" || p == "stopped" }
	w.set(func() {
		if quiet(w.phase) != quiet(p) {
			w.since = time.Now()
		}
		if !quiet(p) {
			w.complete = false
		}
		w.phase = p
	})
}

// session connects, makes sure the chain still fits the database, and streams.
func (w *worker) session(ctx context.Context) error {
	m := w.m
	conf, err := getConfig(ctx, m.st, w.env, w.res)
	if errors.Is(err, store.ErrNotFound) || err == nil && !conf.Enabled {
		return errGone
	}
	if err != nil {
		return err
	}
	var open *Chain
	if conf.ChainID != "" { // known before the database can be reached: it may sleep for days
		if ch, err := getChain(ctx, m.st, conf.ChainID); err == nil && ch.Start > 0 {
			open = ch
			w.set(func() { w.chain = clone(ch) })
		}
	}
	l, err := m.bk.Live(ctx, w.env, w.res)
	if errors.Is(err, store.ErrNotFound) && m.held(ctx, w.env, w.res) {
		w.toPhase("stopped")
		return errAway
	}
	if errors.Is(err, store.ErrNotFound) {
		// Deleted: the archive ends and stays as long as its base backups do.
		if conf.ChainID != "" {
			ch, err := getChain(ctx, m.st, conf.ChainID)
			if err == nil {
				err = m.endChain(ctx, ch, "deleted", "The database was deleted.")
			}
			if ignoreNotFound(err) != nil {
				return err
			}
		}
		if _, err := m.updateConfig(ctx, w.env, w.res, func(c *Config) { c.Enabled, c.DropSlots = false, nil }); err != nil {
			return err
		}
		return errGone
	}
	if err != nil {
		return err
	}
	if up, err := runs(ctx, l); err != nil {
		return err
	} else if !up {
		w.toPhase(map[bool]string{true: "asleep", false: "stopped"}[l.Asleep])
		return errAway
	}
	w.toPhase("connecting")
	side, err := m.connect(ctx, l, "kild-pitr", false)
	if err != nil {
		if open != nil && pgCode(err) != "" && m.low(ctx, l) { // it runs and does not let us in: free its log another way
			if e := w.giveUp(ctx, open, "disk_low", diskLowReason); e != nil {
				return e
			}
			return errors.Join(err, m.dropPending(ctx, w.env, w.res, false))
		}
		return err
	}
	defer func() { closeConn(ctx, side) }()
	f, err := m.facts(ctx, side)
	if err != nil {
		return err
	}
	// Before anything else that can fail: whatever keeps the archive from
	// running (a destination that is down, no free connection), the log it
	// holds must not fill the disk.
	if open != nil && f.held(open.Slot) > heldSegments*open.SegmentSize && m.low(ctx, l) {
		return w.finish(ctx, side, nil, open, "disk_low", diskLowReason)
	}
	if f.Standby && l.Group { // the one that was the primary a moment ago
		return backup.NewProblem("no_primary", "The archive waits for the primary of "+l.Name, "The member Kild last knew as the primary is a replica now, so the group is failing over or has no primary. Nothing is missing: the next primary keeps the log.",
			"Nothing to do when this goes away in a minute. If it stays, look at the group (kild db ha "+l.Name+"): it may need a member to be promoted.", nil)
	}
	if p := check(l.Name, f); p != nil {
		if open != nil { // changed since it was turned on: nobody would read the slot again
			if err := w.finish(ctx, side, nil, open, p.Code, p.What+". "+p.Why+" "+p.Fix); err != errNext {
				return errors.Join(p, err)
			}
		}
		return p
	}
	repl, id, err := m.identify(ctx, l)
	if err != nil {
		return err
	}
	defer func() { closeConn(ctx, repl) }()

	ch, err := w.openChain(ctx, conf, l, f, id)
	if err != nil {
		return err
	}
	if ch != nil {
		if ch, err = w.follow(ctx, l, side, f, ch, id); err != nil {
			return err
		}
	}
	if !l.Group {
		w.kept = ""
	} else if ch != nil && w.kept != ch.Slot { // made before this was a group, or by a Kild that ran before
		if err := m.keepSlot(ctx, ch); err != nil {
			return err
		}
		w.kept = ch.Slot
	}
	if conf, err = getConfig(ctx, m.st, w.env, w.res); err != nil {
		return err
	}
	if ch != nil && ch.End > f.Pos {
		return w.finish(ctx, side, repl, ch, "history_changed", "The database is older than its archive: its files were put back to an older state.")
	}
	if err := m.dropSlots(ctx, m.asks(side), conf, false); err != nil {
		m.log.Warn("removing an old replication slot failed", "resource", w.res, "err", err)
	}
	if ch == nil {
		if err := m.room(ctx, l); err != nil {
			return err
		}
	}
	keep, err := m.setKeep(ctx, side, l, f, conf, ch)
	warn := warnings(f, keep)
	if err != nil {
		p := backup.AsProblem(err, "", "")
		switch {
		case ch != nil && p.Code == "disk_low":
			return errors.Join(err, ignoreNext(w.finish(ctx, side, repl, ch, "disk_low", diskLowReason)))
		case ch != nil && p.Code == "limit_not_applied": // reading the slot is better than leaving it alone
			warn = append(warn, p.What+". "+p.Why+" "+p.Fix)
		default:
			return err
		}
	}
	w.set(func() { w.keep, w.warn = keep, warn })
	if ch == nil {
		if ch, err = w.newChain(ctx, side, conf, l, f, id); err != nil {
			return err
		}
	}
	confirmed := ch.End
	if s := f.slot(ch.Slot); s != nil {
		confirmed = s.Restart
	}
	limit := f.Settings["wal_sender_shutdown_timeout"].Value // new in 19: it may then say goodbye before it sent everything
	w.patient = limit == "" || limit == "-1"
	return w.stream(ctx, l, side, repl, ch, f.num("wal_block_size"), confirmed)
}

func ignoreNext(err error) error {
	if errors.Is(err, errNext) {
		return nil
	}
	return err
}

func closeConn(ctx context.Context, pc *pgconn.PgConn) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_ = pc.Close(ctx)
}

func (m *Manager) identify(ctx context.Context, l *backup.Live) (*pgconn.PgConn, identity, error) {
	pc, err := m.connect(ctx, l, "kild-pitr-stream", true)
	if err != nil {
		return nil, identity{}, err
	}
	r, err := m.row(ctx, pc, "IDENTIFY_SYSTEM", 4) // Postgres wants it before START_REPLICATION
	if err != nil {
		closeConn(ctx, pc)
		if pgCode(err) == "42501" {
			env, _ := l.Vars(ctx)
			cfg, _, _ := login(env, "", true)
			err = loginProblem(l, cfg.User, true, err)
		}
		return nil, identity{}, err
	}
	tli, err := strconv.ParseUint(r[1], 10, 32)
	if err != nil {
		closeConn(ctx, pc)
		return nil, identity{}, fmt.Errorf("the database reports the timeline %q", r[1])
	}
	id := identity{System: r[0], Timeline: uint32(tli)}
	if err := m.history(ctx, pc, &id); err != nil {
		closeConn(ctx, pc)
		return nil, identity{}, err
	}
	return pc, id, nil
}

// openChain returns the chain that goes on, or nil when a new one is needed.
// It ends the current one when the database is not the same run of log any more.
func (w *worker) openChain(ctx context.Context, conf *Config, l *backup.Live, f *facts, id identity) (*Chain, error) {
	if conf.ChainID == "" {
		return nil, nil
	}
	ch, err := getChain(ctx, w.m.st, conf.ChainID)
	if errors.Is(err, store.ErrNotFound) {
		_, err := w.m.updateConfig(ctx, w.env, w.res, func(c *Config) { c.ChainID = "" })
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if ch.Start == 0 { // Kild stopped between writing the record and making the slot
		return nil, w.m.endChain(ctx, ch, "", "")
	}
	slot := f.slot(ch.Slot)
	// A failover changes the volume and the timeline of a group, and so does
	// becoming one or going back to a single database.
	group := l.Group || ch.Group
	moved := ch.VolumeKey != l.VolumeKey
	if moved && group {
		if moved, err = w.m.swapped(ctx, ch); err != nil {
			return nil, err
		}
	}
	code, reason, planned := "", "", true
	switch {
	case ch.DestinationID != conf.DestinationID:
		code, reason = "destination_changed", "The archive moved to another destination."
	case moved:
		code, reason = "volume_changed", "The database moved to another volume: a restore was swapped in, or its volume was replaced."
	case ch.Major != f.Version/10000:
		code, reason = "upgraded", fmt.Sprintf("The database was upgraded from Postgres %d to %d.", ch.Major, f.Version/10000)
	case ch.SystemID != id.System:
		code, reason = "new_cluster", "The database's files were replaced by another cluster."
	case !group && ch.Timeline != id.Timeline:
		code, reason = "new_timeline", "The database was restored or promoted, and writes a new history since."
	case group && !ch.goesOn(id):
		code, reason, planned = "new_timeline", "The group's primary writes a history that does not continue the archive: it began from an older state of the data, or Postgres lost the file that says where.", false
	case slot == nil:
		code, reason, planned = "slot_gone", "Its replication slot "+ch.Slot+" was removed from the database.", false
	case slot.Status == "lost" || slot.Restart == 0:
		code, reason, planned = "slot_lost", "The archive was behind for so long that Postgres dropped the log it still needed (max_slot_wal_keep_size), to keep the disk from filling up.", false
	default:
		w.set(func() { w.chain = clone(ch) })
		return ch, nil
	}
	if planned {
		w.set(func() { w.chain = nil })
		return nil, w.m.endChain(ctx, ch, code, reason)
	}
	return nil, w.giveUp(ctx, ch, code, reason)
}

func clone[T any](v *T) *T { c := *v; return &c }

// giveUp ends a chain nobody wanted to end, and tells people.
func (w *worker) giveUp(ctx context.Context, ch *Chain, code, reason string) error {
	if err := w.m.endChain(ctx, ch, code, reason); err != nil {
		return err
	}
	body := " It had no finished base backup yet. A new archive starts by itself."
	if !ch.until().IsZero() {
		body = " Moments after " + ch.until().UTC().Format(time.RFC3339) + " can't be restored until the next base backup is done, which starts by itself. Earlier ones still can."
	}
	w.m.notify(ctx, ch, "pitr.gap", "error", ch.Name+" has a gap in its archive", reason+body)
	w.set(func() { w.chain = nil })
	return nil
}

// room refuses to start an archive on a disk that is nearly full.
func (m *Manager) room(ctx context.Context, l *backup.Live) error {
	_, _, free, err := m.usage(ctx, l)
	if err != nil {
		return err
	}
	if least := int64(setMinFree.Get(m.cfg, m.chain(ctx, l.ProjectID, l.EnvironmentID))); free > 0 && free < 2*least {
		return backup.NewProblem("disk_low", "Too little disk space to archive "+l.Name, fmt.Sprintf("Its disk has %s free, and an archive only starts with twice pitr.min_free (%s).", backup.HumanBytes(free), backup.HumanBytes(2*least)),
			"Free space on the host or give the volume more room. The archive then starts by itself.", nil)
	}
	return nil
}

// newChain writes the record first and makes the slot second, so that a crash
// in between leaves a record to clean up and never a slot nobody knows of.
func (w *worker) newChain(ctx context.Context, side *pgconn.PgConn, conf *Config, l *backup.Live, f *facts, id identity) (*Chain, error) {
	dst, err := w.m.st.GetBackupDestination(ctx, conf.DestinationID)
	if err != nil {
		return nil, backup.NewProblem("destination_gone", "The archive's destination is gone", "Backup destination "+conf.DestinationID+" was removed.", "Turn point-in-time recovery off and on again with another destination.", err)
	}
	cid := newChainID()
	for f.slot(slotName(cid)) != nil { // left by another Kild server
		cid = newChainID()
	}
	ch := &Chain{ID: cid, ProjectID: l.ProjectID, EnvironmentID: w.env, ResourceID: w.res, Name: l.Name, DestinationID: dst.ID, Slot: slotName(cid),
		Prefix:   fmt.Sprintf("%s/%s/%s/pitr/%s", backup.SafeKey(l.ProjectID), backup.SafeKey(w.env), backup.SafeKey(w.res), backup.SafeKey(cid)),
		SystemID: id.System, Timeline: id.Timeline, Major: f.Version / 10000, SegmentSize: f.num("wal_segment_size"), VolumeKey: l.VolumeKey, Group: l.Group, StartedAt: time.Now().UTC()}
	if ch.SegmentSize < 1<<20 || ch.SegmentSize&(ch.SegmentSize-1) != 0 {
		return nil, fmt.Errorf("the database reports a log segment size of %d bytes", ch.SegmentSize)
	}
	od, _, err := w.m.bk.OpenDestination(ctx, dst.ID)
	if err == nil {
		_, err = listPieces(ctx, od, ch)
	}
	if err != nil { // no slot before the destination answers: its log would only pile up
		return nil, fmt.Errorf("the destination %s does not answer: %w", dst.Name, err)
	}
	if err := putChain(ctx, w.m.st, ch); err != nil {
		return nil, err
	}
	if _, err := w.m.updateConfig(ctx, w.env, w.res, func(c *Config) { c.ChainID, c.BaseFails = cid, 0 }); err != nil {
		return nil, err
	}
	if err := w.m.keepSlot(ctx, ch); err != nil {
		return nil, err
	}
	w.kept = ch.Slot
	r, err := w.m.row(ctx, side, "SELECT lsn::text FROM pg_create_physical_replication_slot("+quoteLit(ch.Slot)+", true)", 1)
	if pgCode(err) == "42710" { // the group was told, and was faster
		r, err = w.m.row(ctx, side, "SELECT restart_lsn::text FROM pg_replication_slots WHERE slot_name = "+quoteLit(ch.Slot), 1)
	}
	if err != nil {
		if pgCode(err) == "53400" {
			return nil, backup.NewProblem("max_replication_slots", l.Name+" has no free replication slot", pgMessage(err), "Drop one nobody needs, or run in it: ALTER SYSTEM SET max_replication_slots = 10; and restart it.", err)
		}
		return nil, fmt.Errorf("make the replication slot: %w", err)
	}
	at, err := parseLSN(r[0])
	if err != nil {
		return nil, err
	}
	start := at.segStart(ch.SegmentSize)
	if ch, err = w.m.updateChain(ctx, cid, func(c *Chain) { c.Start, c.KeepFrom, c.End = start, start, start }); err != nil {
		return nil, err
	}
	w.set(func() { w.chain, w.stale = clone(ch), true })
	w.m.log.Info("new archive", "resource", w.res, "chain", cid, "from", start.String())
	return ch, nil
}

// dropSlots removes the slots Kild does not read any more: those on the list,
// and inactive ones named like ours that this database's volume brought along
// when it was cloned. last: no archive follows, and Kild's own limit on the
// kept log goes too. A group is told only then: one that would make a slot again
// drops it by itself once it does not know it. What it does not take stays on
// the list for the next time.
func (m *Manager) dropSlots(ctx context.Context, ask asker, c *Config, last bool) error {
	mine := ""
	if c.ChainID != "" {
		ch, err := getChain(ctx, m.st, c.ChainID)
		if err != nil {
			return err
		}
		mine = ch.Slot
	}
	slots, err := slotsOf(ctx, ask)
	if err != nil {
		return err
	}
	dropped := false
	forget := slices.Clone(c.DropSlots)
	for _, s := range slots {
		if s.Name == mine || !s.Physical || !isOurs(s.Name) || s.Active && !slices.Contains(c.DropSlots, s.Name) {
			continue
		}
		if err := dropSlot(ctx, ask, s.Name); err != nil {
			return err
		}
		if dropped = true; !slices.Contains(forget, s.Name) {
			forget = append(forget, s.Name)
		}
	}
	var left []string
	for i, name := range forget {
		if m.o.KeepSlot == nil {
			break
		}
		if err := m.o.KeepSlot(ctx, c.EnvironmentID, c.ResourceID, name, false); err != nil {
			left = forget[i:] // the others would wait for the same answer
			m.log.Warn("the group still keeps replication slots of archives that ended; it is told again later", "resource", c.ResourceID, "slots", left, "err", err)
			break
		}
	}
	reset := last && c.ChainID == "" && len(c.Keeps) > 0
	if reset {
		n, err := keepNow(ctx, ask)
		if err != nil {
			return err
		}
		if slices.Contains(c.Keeps, n) { // still Kild's value
			if _, err := ask(ctx, "ALTER SYSTEM RESET max_slot_wal_keep_size"); err != nil {
				return err
			}
			if _, err := ask(ctx, "SELECT pg_reload_conf()"); err != nil {
				return err
			}
		}
	}
	if dropped { // Postgres frees the log with the next checkpoint: soon, but not now, which would cost the database a write burst
		m.log.Info("removed replication slots", "resource", c.ResourceID)
	}
	if len(c.DropSlots) == 0 && len(left) == 0 && !reset {
		return nil
	}
	_, err = m.updateConfig(ctx, c.EnvironmentID, c.ResourceID, func(c *Config) {
		c.DropSlots = left
		if reset {
			c.Keeps = nil
		}
	})
	return err
}

func isOurs(slot string) bool {
	return len(slot) > len(slotPrefix) && slot[:len(slotPrefix)] == slotPrefix
}

// dropSlot removes a slot. Postgres refuses while a connection reads it, and a
// connection that just ended needs a moment to let go.
func dropSlot(ctx context.Context, ask asker, name string) error {
	for try := 0; ; try++ {
		_, err := ask(ctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = "+quoteLit(name))
		if pgCode(err) != "55006" || try == 10 {
			if pgCode(err) == "42704" {
				return nil
			}
			return err
		}
		if try == 2 { // a dead connection of ours still holds it
			if _, err := ask(ctx, "SELECT pg_terminate_backend(active_pid) FROM pg_replication_slots WHERE active_pid IS NOT NULL AND slot_name = "+quoteLit(name)); err != nil {
				return err
			}
		}
		if !pause(ctx, 300*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// dropAfter removes what giveUp just put on the list, without waiting for the next session.
func (m *Manager) dropAfter(ctx context.Context, side *pgconn.PgConn, w *worker) error {
	c, err := getConfig(ctx, m.st, w.env, w.res)
	if err != nil {
		return err
	}
	if err := m.dropSlots(ctx, m.asks(side), c, false); err != nil {
		return err
	}
	_, _ = m.rows(ctx, side, "CHECKPOINT") // frees the log now; one that takes longer than our timeout still finishes
	return nil
}

func (m *Manager) notify(ctx context.Context, ch *Chain, kind, severity, title, body string) {
	if m.o.Notify != nil {
		m.o.Notify(ctx, backup.Notice{ProjectID: ch.ProjectID, EnvironmentID: ch.EnvironmentID, ResourceID: ch.ResourceID, Kind: kind, Severity: severity, Title: title, Body: body})
	}
}
