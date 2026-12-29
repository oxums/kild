package pitr

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// States of a database's archive.
const (
	StateOff       = "off"
	StateStarting  = "starting"  // no finished base backup yet: nothing can be restored
	StateProtected = "protected" // to the second
	StateBehind    = "behind"    // running, but further back than pitr.lag_warn
	StateAsleep    = "asleep"    // the database sleeps: nothing is written, nothing is missing
	StateStopped   = "stopped"   // the database does not run
	StateAttention = "attention" // it cannot run until a person changes something
)

// LiveStatus is what changes all the time: the payload of pitr.status on env.<id>.
type LiveStatus struct {
	ResourceID string             `json:"resourceId"`
	State      string             `json:"state" enum:"off,starting,protected,behind,asleep,stopped,attention"`
	ChainID    string             `json:"chainId,omitempty"`
	CoveredAt  *time.Time         `json:"coveredAt" doc:"The newest moment that can be restored."`
	Earliest   *time.Time         `json:"earliest" doc:"The oldest moment that can be restored."`
	Problem    *store.BackupError `json:"problem" doc:"Why the archive is behind or stopped."`
}

// Status is one database's point-in-time recovery.
type Status struct {
	LiveStatus
	Enabled       bool       `json:"enabled"`
	Available     bool       `json:"available" doc:"This is a Postgres database and pitr.enabled is on."`
	WindowMs      int64      `json:"windowMs" doc:"How far back it can be restored."`
	DestinationID string     `json:"destinationId"`
	Destination   string     `json:"destination" doc:"The destination's name."`
	Keep          *Keep      `json:"keep" doc:"The log Postgres keeps at most while the archive is behind."`
	StoredBytes   int64      `json:"storedBytes" doc:"Log and base backups kept now: base backups as stored, log before compression."`
	Estimate      *Estimate  `json:"estimate" doc:"What it costs, from what the database wrote so far. Null when the database is not running or too little is known."`
	Warnings      []string   `json:"warnings" nullable:"false"`
	NextBaseAt    *time.Time `json:"nextBaseAt"`
}

// Estimate is what an archive costs, before compression.
type Estimate struct {
	LogPerDay int64 `json:"logPerDay" doc:"Bytes of log written per day."`
	BaseBytes int64 `json:"baseBytes" doc:"Size of one base backup."`
	PerDay    int64 `json:"perDay" doc:"Bytes per day: the log and the base backups."`
	Total     int64 `json:"total" doc:"Bytes kept once the window is full."`
}

func estimate(logPerDay, data int64, every, window time.Duration) *Estimate {
	if logPerDay < 0 {
		return nil
	}
	e := &Estimate{LogPerDay: logPerDay, BaseBytes: data}
	e.PerDay = logPerDay + int64(float64(data)*float64(24*time.Hour)/float64(every))
	// Bases inside the window, plus the one before it, and the log between.
	e.Total = data*(int64(window/every)+2) + int64(float64(logPerDay)*float64(window+every)/float64(24*time.Hour))
	return e
}

// live computes the moving part from the worker.
func (w *worker) live(ctx context.Context, now time.Time) LiveStatus {
	bases := w.refresh(ctx)
	c := w.m.chain(ctx, w.project, w.env)
	w.mu.Lock()
	defer w.mu.Unlock()
	s := LiveStatus{ResourceID: w.res, Problem: w.prob}
	hasBase := false
	if w.chain != nil {
		s.ChainID = w.chain.ID
		if bs := basesOf(w.chain, bases); len(bs) > 0 {
			hasBase = true
			at := w.chain.CoveredAt
			s.CoveredAt = &at
		}
	}
	warn := setLagWarn.Get(w.m.cfg, c)
	late := now.Sub(w.proved()) > warn+setFlush.Get(w.m.cfg, c)
	switch {
	case w.phase == "asleep":
		s.State, s.Problem = StateAsleep, nil
	case w.phase == "stopped":
		s.State, s.Problem = StateStopped, nil
	case w.prob != nil && w.chain == nil:
		s.State = StateAttention
	case !hasBase:
		s.State = StateStarting
	case late:
		s.State = StateBehind
	default:
		s.State, s.Problem = StateProtected, nil
	}
	return s
}

// publish sends what changed since the last time, and tells people once when
// an archive falls behind and once when it is back.
func (m *Manager) publish(ctx context.Context) {
	m.mu.Lock()
	ws := make([]*worker, 0, len(m.workers))
	for _, w := range m.workers {
		ws = append(ws, w)
	}
	m.mu.Unlock()
	now := time.Now()
	for _, w := range ws {
		if ctx.Err() != nil {
			return
		}
		s := w.live(ctx, now)
		id := confID(w.env, w.res)
		m.mu.Lock()
		same := reflect.DeepEqual(m.sent[id], s)
		m.sent[id] = s
		m.mu.Unlock()
		if !same && m.o.Publish != nil {
			ev := store.NewEvent(ctx, domain.TopicEnv(w.env), "pitr.status", w.res, s)
			m.o.Publish(ev)
		}
		m.tellLag(ctx, w, s, now)
	}
}

func (m *Manager) tellLag(ctx context.Context, w *worker, s LiveStatus, now time.Time) {
	w.mu.Lock()
	ch, since, told := w.chain, w.since, w.told
	w.mu.Unlock()
	// After a start or a wake-up the archive needs a moment before late means anything.
	bad := s.State == StateBehind && ch != nil && now.Sub(since) > setLagWarn.Get(m.cfg, m.chain(ctx, ch.ProjectID, w.env))
	good := s.State == StateProtected
	if !bad && !good || told != nil && *told == bad {
		return
	}
	was := false
	if _, err := m.updateConfig(ctx, w.env, w.res, func(c *Config) { was, c.Lagging = c.Lagging, bad }); err != nil {
		return
	}
	w.set(func() { w.told = &bad })
	if was == bad || ch == nil {
		return
	}
	if bad {
		why := "Kild does not get the log fast enough."
		if s.Problem != nil {
			why = s.Problem.What + ". " + s.Problem.Why + " " + s.Problem.Fix
		}
		m.notify(ctx, ch, "pitr.lagging", "warning", "The archive of "+ch.Name+" is behind", fmt.Sprintf("Moments after %s can't be restored yet. %s", ch.CoveredAt.UTC().Format(time.RFC3339), why))
		return
	}
	m.notify(ctx, ch, "pitr.recovered", "info", "The archive of "+ch.Name+" caught up", "Every second is protected again, without a gap.")
}

// Status is one database's point-in-time recovery, whether it is on or not.
// measure also asks the running database what turning it on would cost.
func (m *Manager) Status(ctx context.Context, envID, resID string, measure bool) (*Status, error) {
	l, err := m.bk.Live(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	c := m.chain(ctx, l.ProjectID, envID)
	s := &Status{LiveStatus: LiveStatus{ResourceID: resID, State: StateOff}, Available: l.Postgres && SetEnabled.Get(m.cfg, config.Instance), Warnings: []string{}, WindowMs: setWindow.Get(m.cfg, c).Milliseconds()}
	conf, err := getConfig(ctx, m.st, envID, resID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if conf != nil && !conf.Enabled && len(conf.DropSlots) > 0 {
		s.Warnings = append(s.Warnings, slotLeft(conf.DropSlots))
	}
	if conf != nil && conf.Enabled {
		s.Enabled, s.DestinationID, s.WindowMs = true, conf.DestinationID, m.window(ctx, conf).Milliseconds()
		if !SetEnabled.Get(m.cfg, config.Instance) {
			s.State, s.Problem = StateAttention, asError(featureOff(), "")
		} else if w := m.worker(envID, resID); w != nil {
			s.LiveStatus = w.live(ctx, time.Now())
			w.set(func() {
				k := w.keep
				if k.Source != "" {
					s.Keep = &k
				}
				s.Warnings = append(s.Warnings, w.warn...)
			})
		} else {
			s.State = StateStarting
			m.mu.Lock()
			over := m.over[conf.id()]
			m.mu.Unlock()
			if over {
				s.State, s.Problem = StateAttention, asError(m.tooMany(), "")
			}
		}
	}
	var dst *store.BackupDestination
	if s.DestinationID != "" {
		dst, err = m.st.GetBackupDestination(ctx, s.DestinationID)
	} else {
		dst, err = m.bk.DefaultDestination(ctx)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if dst != nil {
		s.DestinationID, s.Destination = dst.ID, dst.Name
	}
	chains, err := listChains(ctx, m.st, envID, resID)
	if err != nil {
		return nil, err
	}
	bases, err := listBases(ctx, m.st, envID, resID)
	if err != nil {
		return nil, err
	}
	if ws, _ := windows(chains, bases); len(ws) > 0 {
		from, to := ws[0].From, ws[0].To
		for _, w := range ws {
			if w.To.After(to) {
				to = w.To
			}
		}
		s.Earliest, s.CoveredAt = &from, &to
	}
	for _, x := range chains {
		if span := int64(x.End - x.Start); span > 0 {
			s.StoredBytes += int64(float64(x.Bytes) * float64(x.End-max(x.KeepFrom, x.Start)) / float64(span))
		}
	}
	var newest *store.Backup
	var open Chain
	after := false // a failover, without a base backup since
	if i := slices.IndexFunc(chains, func(x *Chain) bool { return s.Enabled && x.ID == conf.ChainID }); i >= 0 {
		open = *chains[i]
		if conf.BaseFails >= int(setBaseWarn.Get(m.cfg, config.Instance)) && len(basesOf(&open, bases)) == 0 {
			s.Warnings = append(s.Warnings, noBaseYet(conf))
		}
		if after = open.needsBase(bases); after {
			s.Warnings = append(s.Warnings, "The database failed over to another machine, so a new base backup is taken now. Until it is done, a restore starts from the one before and takes longer.")
		}
	}
	for _, b := range bases {
		s.StoredBytes += b.StoredBytes
		if b.State == store.BackupSucceeded && conf != nil && b.Meta["chain"] == conf.ChainID && !slices.Contains(open.Gone, b.ID) {
			newest = b
		}
	}
	every := setBaseEvery.Get(m.cfg, c)
	if s.Enabled && newest != nil && newest.StartedAt != nil && !after {
		next := newest.StartedAt.Add(every)
		s.NextBaseAt = &next
	}
	window := time.Duration(s.WindowMs) * time.Millisecond
	switch {
	case s.Enabled:
		for _, x := range chains { // what it really writes
			if conf.ChainID == x.ID && newest != nil && x.CoveredAt.Sub(x.StartedAt) > time.Hour {
				s.Estimate = estimate(int64(float64(x.Bytes)*float64(24*time.Hour)/float64(x.CoveredAt.Sub(x.StartedAt))), newest.SizeBytes, every, window)
			}
		}
	case measure && s.Available && l.DeploymentID != "" && !l.Asleep:
		if pc, err := m.connect(ctx, l, "kild-pitr", false); err == nil { // only an estimate: turning it on says what is wrong
			if f, err := m.facts(ctx, pc); err == nil {
				s.Estimate = estimate(f.WALPerDay, m.dataSize(ctx, pc), every, window)
				s.Warnings = append(s.Warnings, warnings(f, Keep{})...)
			}
			closeConn(ctx, pc)
		}
	}
	return s, nil
}

// Change is what a person sets.
type Change struct {
	Enabled       bool
	WindowMs      *int64 // nil = as it is, 0 = pitr.window
	DestinationID string // "" = the default destination
	// Accept says the person knows that the limit on the kept log also applies
	// to replication slots of their own.
	Accept bool
}

// AcceptError asks for Change.Accept.
type AcceptError struct{ Slots []string }

func (e *AcceptError) Error() string {
	return "the limit Kild sets on kept log also applies to the replication slots " + strings.Join(e.Slots, ", ")
}

// Set turns point-in-time recovery on or off, or changes its window.
func (m *Manager) Set(ctx context.Context, envID, resID string, ch Change) error {
	l, err := m.bk.Live(ctx, envID, resID)
	if err != nil {
		return err
	}
	conf, err := getConfig(ctx, m.st, envID, resID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if ch.WindowMs != nil && *ch.WindowMs != 0 && *ch.WindowMs < time.Hour.Milliseconds() {
		return backup.NewProblem("bad_window", "That window is too short", "A window under an hour holds less than one base backup.", "Choose an hour or more (kild backup pitr on <database> --window 7d).", nil)
	}
	if !ch.Enabled {
		if conf == nil || !conf.Enabled {
			return nil
		}
		return m.off(ctx, conf)
	}
	if !SetEnabled.Get(m.cfg, config.Instance) {
		return featureOff()
	}
	dst, err := m.destination(ctx, ch.DestinationID, conf)
	if err != nil {
		return err
	}
	fresh := conf == nil || !conf.Enabled || conf.DestinationID != dst
	if fresh {
		cs, err := m.configs(ctx)
		if err != nil {
			return err
		}
		others := 0
		for _, c := range cs {
			if c.Enabled && c.id() != confID(envID, resID) {
				others++
			}
		}
		if others >= setMaxStreams.Get(m.cfg, config.Instance) {
			return m.tooMany()
		}
		if err := m.preflight(ctx, l, conf, ch.Accept); err != nil {
			return err
		}
	}
	m.recMu.Lock()
	cur, err := getConfig(ctx, m.st, envID, resID)
	if errors.Is(err, store.ErrNotFound) {
		cur, err = &Config{ProjectID: l.ProjectID, EnvironmentID: envID, ResourceID: resID}, nil
	}
	if err == nil {
		cur.Name, cur.Enabled, cur.DestinationID = l.Name, true, dst
		if ch.WindowMs != nil {
			cur.WindowMs = *ch.WindowMs
		}
		err = putConfig(ctx, m.st, cur)
	}
	m.recMu.Unlock()
	if err != nil {
		return err
	}
	if fresh { // a running session still has the old destination: the next one ends its archive
		m.halt(envID, resID)
	}
	m.kick()
	return nil
}

func (m *Manager) tooMany() *backup.Problem {
	return backup.NewProblem("too_many_streams", "This server archives as many databases as it may", fmt.Sprintf("pitr.max_streams is %d.", setMaxStreams.Get(m.cfg, config.Instance)),
		"Raise it (kild config set pitr.max_streams <number>), or turn point-in-time recovery off for another database.", nil)
}

func slotLeft(slots []string) string {
	sql := make([]string, len(slots))
	for i, s := range slots {
		sql[i] = "SELECT pg_drop_replication_slot('" + s + "');"
	}
	return "The archive ended, and its replication slot is still in the database, which keeps log for it. Kild removes it as soon as the database runs and lets Kild log in. By hand: " + strings.Join(sql, " ")
}

func featureOff() *backup.Problem {
	return backup.NewProblem("feature_off", "Point-in-time recovery is off on this server", "An admin turned the setting pitr.enabled off.", "Turn it on: kild config set pitr.enabled true.", nil)
}

func (m *Manager) destination(ctx context.Context, id string, conf *Config) (string, error) {
	if id == "" && conf != nil && conf.Enabled {
		return conf.DestinationID, nil
	}
	if id == "" {
		d, err := m.bk.DefaultDestination(ctx)
		if err != nil {
			return "", err
		}
		return d.ID, nil
	}
	if _, err := m.st.GetBackupDestination(ctx, id); err != nil {
		return "", fmt.Errorf("%w: destination %s does not exist (list them: kild backup destinations list)", store.ErrInvalid, id)
	}
	return id, nil
}

// preflight finds everything that would stop an archive, before anything changes.
func (m *Manager) preflight(ctx context.Context, l *backup.Live, conf *Config, accept bool) error {
	switch {
	case !l.Postgres:
		return backup.NewProblem("not_postgres", l.Name+" is not a Postgres database", "Point-in-time recovery replays Postgres' write-ahead log; other engines have none that Kild can read.", "Use scheduled backups for it: they can run every hour (its Backups setting).", nil)
	case l.DeploymentID == "" || l.Asleep:
		return backup.NewProblem("not_running", l.Name+" is not running", "Kild checks the running database before it starts an archive.", "Deploy it, or wake it by connecting to it, then turn this on.", nil)
	case l.VolumeKey == "":
		return backup.NewProblem("no_volume", l.Name+" has no data volume", "Its data is gone with every deployment, so there is nothing to recover into.", "Attach a volume at the data path (database templates do) and deploy.", nil)
	}
	w, err := l.Workload(ctx)
	if err != nil {
		return err
	}
	pc, err := m.connect(ctx, l, "kild-pitr", false)
	if err != nil {
		return notReady(ctx, l, err)
	}
	defer closeConn(ctx, pc)
	f, err := m.facts(ctx, pc)
	if err != nil {
		return notReady(ctx, l, err)
	}
	if p := check(l.Name, f); p != nil {
		return p
	}
	if err := tools(ctx, w, l.Name); err != nil {
		return err
	}
	repl, _, err := m.identify(ctx, l)
	if err != nil {
		return notReady(ctx, l, err)
	}
	closeConn(ctx, repl)
	if err := m.room(ctx, l); err != nil {
		return err
	}
	if f.Settings["max_slot_wal_keep_size"].Source == "default" {
		used, size, free, err := m.usage(ctx, l)
		if err != nil {
			return err
		}
		if _, p := KeepMB(int64(setRetained.Get(m.cfg, m.chain(ctx, l.ProjectID, l.EnvironmentID))), size, used, free, 0); p != nil {
			return p
		}
		if others := f.foreign(); len(others) > 0 && !accept {
			return &AcceptError{Slots: others}
		}
	}
	return nil
}

// notReady tells a person that the database does not answer. One that starts for
// the first time takes a while. An archive that runs only tries again.
func notReady(ctx context.Context, l *backup.Live, err error) error {
	var p *backup.Problem
	if ctx.Err() != nil || errors.As(err, &p) {
		return err
	}
	return backup.NewProblem("not_ready", l.Name+" takes no connections", strings.TrimSpace("Its container runs, but Postgres does not answer in it: it starts for the first time, restarts, or listens on another port than its variable PGPORT says. "+pgMessage(err)),
		"Wait until its log says that it is ready to accept connections, then turn this on again.", errors.Join(store.ErrConflict, err))
}

// halt stops a database's worker and waits for it.
func (m *Manager) halt(envID, resID string) {
	m.mu.Lock()
	w := m.workers[confID(envID, resID)]
	delete(m.workers, confID(envID, resID))
	m.mu.Unlock()
	if w != nil {
		w.cancel()
		<-w.done
	}
}

// off archives the last changes, ends the archive and removes the slot. The
// stream goes first: Postgres refuses to drop a slot that is being read.
func (m *Manager) off(ctx context.Context, conf *Config) error {
	m.catchUp(ctx, conf.EnvironmentID, conf.ResourceID)
	conf, err := m.updateConfig(ctx, conf.EnvironmentID, conf.ResourceID, func(c *Config) { c.Enabled, c.Lagging = false, false })
	if err != nil {
		return err
	}
	m.halt(conf.EnvironmentID, conf.ResourceID)
	if conf, err = getConfig(ctx, m.st, conf.EnvironmentID, conf.ResourceID); err != nil {
		return err
	}
	if _, err := m.retire(ctx, conf, "turned_off", "Point-in-time recovery was turned off."); err != nil {
		return err
	}
	if err := m.dropPending(ctx, conf.EnvironmentID, conf.ResourceID, true); err != nil {
		// The switch is off; the slot is on the list and goes when the database can be reached.
		m.log.Info("a replication slot is removed later", "resource", conf.ResourceID, "err", err)
		if c, e := getConfig(ctx, m.st, conf.EnvironmentID, conf.ResourceID); e == nil && len(c.DropSlots) > 0 {
			m.notify(ctx, &Chain{ProjectID: c.ProjectID, EnvironmentID: c.EnvironmentID, ResourceID: c.ResourceID}, "pitr.slot_left", "warning", "A replication slot is left in "+c.Name, slotLeft(c.DropSlots))
		}
	}
	if m.o.Publish != nil {
		m.o.Publish(store.NewEvent(ctx, domain.TopicEnv(conf.EnvironmentID), "pitr.status", conf.ResourceID, LiveStatus{ResourceID: conf.ResourceID, State: StateOff}))
	}
	return nil
}

// TakeBase starts a base backup now.
func (m *Manager) TakeBase(ctx context.Context, envID, resID, note string) (*store.Backup, error) {
	conf, err := getConfig(ctx, m.st, envID, resID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if conf == nil || !conf.Enabled || conf.ChainID == "" {
		return nil, backup.NewProblem("no_archive", "There is no archive to take a base backup for", "Point-in-time recovery is off for this database, or its archive is only starting.",
			"Turn it on (kild backup pitr on <database>); it takes one by itself. For a backup without an archive: kild backup now <database>.", nil)
	}
	ch, err := getChain(ctx, m.st, conf.ChainID)
	if err != nil {
		return nil, err
	}
	return m.takeBase(ctx, ch, backup.TriggerManual, note)
}

// Timeline is what the band shows.
type Timeline struct {
	Windows []Window    `json:"windows" nullable:"false"`
	Gaps    []Gap       `json:"gaps" nullable:"false"`
	Bases   []BasePoint `json:"bases" nullable:"false"`
	Now     time.Time   `json:"now"`
}

// BasePoint is a base backup on the band.
type BasePoint struct {
	BackupID string    `json:"backupId"`
	ChainID  string    `json:"chainId"`
	At       time.Time `json:"at"`
	Pinned   bool      `json:"pinned"`
}

// Timeline returns what can be restored between from and to (zero: no limit).
func (m *Manager) Timeline(ctx context.Context, envID, resID string, from, to time.Time) (*Timeline, error) {
	chains, err := listChains(ctx, m.st, envID, resID)
	if err != nil {
		return nil, err
	}
	bases, err := listBases(ctx, m.st, envID, resID)
	if err != nil {
		return nil, err
	}
	return timeline(chains, bases, from, to), nil
}

// Timelines is the whole Timeline of every database of an environment that has
// an archive, in two queries.
func (m *Manager) Timelines(ctx context.Context, envID string) (map[string]*Timeline, error) {
	chains, err := listChains(ctx, m.st, envID, "")
	if err != nil || len(chains) == 0 {
		return nil, err
	}
	bases, err := listBases(ctx, m.st, envID, "")
	if err != nil {
		return nil, err
	}
	by := map[string][]*Chain{}
	for _, c := range chains {
		by[c.ResourceID] = append(by[c.ResourceID], c)
	}
	out := make(map[string]*Timeline, len(by))
	for id, cs := range by {
		out[id] = timeline(cs, bases, time.Time{}, time.Time{})
	}
	return out, nil
}

func timeline(chains []*Chain, bases []*store.Backup, from, to time.Time) *Timeline {
	in := func(a, b time.Time) bool { return (to.IsZero() || !a.After(to)) && (from.IsZero() || !b.Before(from)) }
	t := &Timeline{Windows: []Window{}, Gaps: []Gap{}, Bases: []BasePoint{}, Now: time.Now().UTC()}
	ws, gaps := windows(chains, bases)
	for _, w := range ws {
		if in(w.From, w.To) {
			t.Windows = append(t.Windows, w)
		}
	}
	for _, g := range gaps {
		if in(g.From, g.To) {
			t.Gaps = append(t.Gaps, g)
		}
	}
	for _, c := range chains {
		for _, b := range basesOf(c, bases) {
			if in(b.EndTime, b.EndTime) {
				t.Bases = append(t.Bases, BasePoint{BackupID: b.ID, ChainID: c.ID, At: b.EndTime, Pinned: b.Pinned})
			}
		}
	}
	return t
}

// OrphanSlotsSQL removes slots of ours from a database Kild keeps no archive
// of: a cloned volume brings the original's slot along, and Postgres would keep
// log for it until the clone's disk is full.
const OrphanSlotsSQL = `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_type = 'physical' AND NOT active AND left(slot_name, 10) = '` + slotPrefix + `'`

// Managed reports whether a database's own worker looks after its slots.
func (m *Manager) Managed(ctx context.Context, envID, resID string) (bool, error) {
	c, err := getConfig(ctx, m.st, envID, resID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil && c.Enabled, err
}
