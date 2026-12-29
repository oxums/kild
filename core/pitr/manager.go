// Package pitr keeps a continuous archive of Postgres databases and restores
// them to a moment (D351, docs/33).
//
// The server connects as a replication client and archives the write-ahead log
// as it is written, in encrypted pieces at an ordinary backup destination,
// with a base backup every day. Nothing is installed in the database's image
// and nothing restarts. Three rules keep it honest:
//
//   - The slot is confirmed only after an upload succeeded, so a crash of
//     Kild, the network or the destination loses nothing: Postgres still has it.
//   - The log Postgres keeps for the slot is limited, and Kild gives the slot
//     up when the disk runs low. The database always wins over its archive.
//   - A moment is only offered when the database's own clock and flush position
//     proved that every commit before it is archived without a hole. Anything
//     that breaks the run of log ends the chain, shows a gap and starts a new one.
//
// A high-availability group's archive goes on over failovers, see failover.go.
//
// Designs used: PostgreSQL's streaming replication protocol, continuous
// archiving and pg_receivewal documentation, and its walsender source (how a
// status with flush 0 is treated); Barman (streaming over archive_command),
// WAL-G, pgBackRest and CloudNativePG (base backups plus segments, retention
// by window); Neon's restore page (look at a copy before switching).
package pitr

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Options wire a Manager.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Backups *backup.Service
	DataDir string
	Logger  *slog.Logger
	Publish func(domain.Event)                         // live only, not logged
	Notify  func(ctx context.Context, n backup.Notice) // people's channels
	// KeepSlot makes a replication slot follow the primary of a database that is
	// a high-availability group, or stops that (core/pgha, D360). nil: there are no groups.
	KeepSlot func(ctx context.Context, envID, resID, slot string, keep bool) error
	// Held says that undoing a way back in time may bring a deleted database back as
	// it was (D379): its archive waits, as for one that is stopped. nil: nothing does.
	Held func(ctx context.Context, envID, resID string) bool
}

// Manager runs one worker per database whose switch is on.
type Manager struct {
	st    store.Store
	cfg   *config.Resolver
	bk    *backup.Service
	o     Options
	log   *slog.Logger
	spool string

	recMu sync.Mutex // read-change-write of the records

	recoveryLimit time.Duration // tests; 0 = pitr.recovery.timeout

	started   time.Time        // with its monotonic reading, see now
	wall      func() time.Time // time.Now, except in tests
	clockTold atomic.Bool

	mu      sync.Mutex
	workers map[string]*worker
	over    map[string]bool          // switched on, but above pitr.max_streams
	uploads map[string]chan struct{} // per destination
	sent    map[string]LiveStatus    // last published
	sweeps  map[string]bool          // databases whose leftovers are being removed: no worker starts
	wake    chan struct{}
	running bool

	bg sync.WaitGroup // sweeps and the previews' clock
}

// New builds the manager and connects it to the backup service.
func New(o Options) *Manager {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	m := &Manager{st: o.Store, cfg: o.Config, bk: o.Backups, o: o, log: o.Logger.With("area", "pitr"), spool: setSpoolDir.Get(o.Config, config.Instance), started: time.Now(), wall: time.Now,
		workers: map[string]*worker{}, over: map[string]bool{}, uploads: map[string]chan struct{}{}, sent: map[string]LiveStatus{}, sweeps: map[string]bool{}, wake: make(chan struct{}, 1)}
	if m.spool == "" {
		m.spool = filepath.Join(o.DataDir, "pitr-spool")
	} else { // Run empties it: never the directory itself, which may hold anything
		m.spool = filepath.Join(m.spool, "kild-pitr-spool")
	}
	if o.Backups != nil {
		o.Backups.SetPITR(m)
	}
	return m
}

// Run keeps the workers going until ctx ends, then stops them.
func (m *Manager) Run(ctx context.Context) {
	// What a crash left there was never confirmed: the database sends it again.
	if err := os.RemoveAll(m.spool); err != nil {
		m.log.Warn("the archive spool could not be cleaned", "dir", m.spool, "err", err)
	}
	m.mu.Lock()
	m.running = true
	m.mu.Unlock()
	defer m.bg.Wait()
	defer m.stopAll()
	m.bg.Go(func() { // apart from the loop: stopping a copy can take minutes
		for pause(ctx, time.Minute) {
			if err := m.bk.ExpirePreviews(ctx, time.Now()); err != nil && ctx.Err() == nil {
				m.log.Warn("stopping an expired restored copy failed", "err", err)
			}
		}
	})
	var checked time.Time
	for {
		now := time.Now()
		if now.Sub(checked) >= setCheck.Get(m.cfg, config.Instance) {
			checked = now
			if err := m.reconcile(ctx, false); err != nil && ctx.Err() == nil {
				m.log.Warn("archive check failed", "err", err)
			}
		}
		m.publish(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
			checked = time.Time{}
		case <-time.After(setStatusEvery.Get(m.cfg, config.Instance)):
		}
	}
}

func (m *Manager) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	m.running = false
	ws := make([]*worker, 0, len(m.workers))
	for _, w := range m.workers {
		w.cancel()
		ws = append(ws, w)
	}
	clear(m.workers)
	m.mu.Unlock()
	for _, w := range ws {
		<-w.done
	}
}

func (m *Manager) configs(ctx context.Context) ([]*Config, error) {
	var out []*Config
	for after := ""; ; {
		page, err := m.st.ListRecords(ctx, store.RecordFilter{Kind: KindConfig}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, r := range page.Items {
			if c, err := decodeConfig(r); err != nil {
				m.log.Error("a point-in-time recovery record is damaged", "id", r.ID, "err", err)
			} else {
				out = append(out, c)
			}
		}
		if page.Next == "" {
			return out, nil
		}
		after = page.Next
	}
}

// reconcile starts and stops workers so that they match the switches, and
// removes the slots of archives that were turned off while their database was
// down. now skips the start-up jitter.
func (m *Manager) reconcile(ctx context.Context, now bool) error {
	cs, err := m.configs(ctx)
	if err != nil {
		return err
	}
	// Above pitr.max_streams the archives that run already go first.
	slices.SortStableFunc(cs, func(a, b *Config) int {
		switch {
		case (a.ChainID == "") == (b.ChainID == ""):
			return 0
		case a.ChainID != "":
			return -1
		}
		return 1
	})
	on := SetEnabled.Get(m.cfg, config.Instance)
	limit := setMaxStreams.Get(m.cfg, config.Instance)
	want := map[string]bool{}
	for _, c := range cs {
		if on && c.Enabled && len(want) < limit {
			want[c.id()] = true
		}
	}
	m.mu.Lock()
	clear(m.over)
	for _, c := range cs {
		if on && c.Enabled && !want[c.id()] {
			m.over[c.id()] = true
		}
	}
	var gone []*worker
	for id, w := range m.workers {
		if w.ended() || !want[id] {
			w.cancel()
			gone = append(gone, w)
			delete(m.workers, id)
		}
	}
	first := len(m.workers) == 0
	if m.running {
		for _, c := range cs {
			if want[c.id()] && m.workers[c.id()] == nil && !m.sweeps[c.id()] {
				var wait time.Duration
				if first && !now { // fifty databases must not all connect in the same second
					wait = rand.N(time.Duration(len(want)) * 200 * time.Millisecond)
				}
				m.workers[c.id()] = m.startWorker(ctx, c, wait)
			}
		}
	}
	m.mu.Unlock()
	for _, w := range gone {
		<-w.done
	}
	for _, c := range cs {
		if want[c.id()] {
			continue
		}
		if c.ChainID != "" { // the feature was turned off for everybody, or pitr.max_streams was lowered
			reason := "Point-in-time recovery was turned off."
			if c.Enabled {
				reason = "Point-in-time recovery was turned off for this server, or pitr.max_streams was lowered."
			}
			ch, err := m.retire(ctx, c, "turned_off", reason)
			if err != nil {
				m.log.Warn("ending an archive failed", "resource", c.ResourceID, "err", err)
				continue
			}
			if c.Enabled && ch != nil {
				m.notify(ctx, ch, "pitr.gap", "warning", "The archive of "+ch.Name+" ended", reason+" What is archived can still be restored.")
			}
		}
		if c.ChainID != "" || len(c.DropSlots) > 0 || len(c.Keeps) > 0 {
			m.sweep(ctx, c)
		}
	}
	return nil
}

// sweep removes what an ended archive left in its database, beside the loop:
// one database that does not answer must not hold up the others.
func (m *Manager) sweep(ctx context.Context, c *Config) {
	m.mu.Lock()
	busy := m.sweeps[c.id()]
	m.sweeps[c.id()] = true
	m.mu.Unlock()
	if busy {
		return
	}
	m.bg.Go(func() {
		defer func() {
			m.mu.Lock()
			delete(m.sweeps, c.id())
			m.mu.Unlock()
		}()
		if err := m.dropPending(ctx, c.EnvironmentID, c.ResourceID, true); err != nil && ctx.Err() == nil {
			m.log.Debug("removing a replication slot has to wait", "resource", c.ResourceID, "err", err)
		}
	})
}

func (m *Manager) worker(envID, resID string) *worker {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.workers[confID(envID, resID)]
}

// updateConfig changes a database's record under the lock.
func (m *Manager) updateConfig(ctx context.Context, envID, resID string, f func(*Config)) (*Config, error) {
	m.recMu.Lock()
	defer m.recMu.Unlock()
	c, err := getConfig(ctx, m.st, envID, resID)
	if err != nil {
		return nil, err
	}
	f(c)
	return c, putConfig(ctx, m.st, c)
}

func (m *Manager) updateChain(ctx context.Context, id string, f func(*Chain)) (*Chain, error) {
	m.recMu.Lock()
	defer m.recMu.Unlock()
	c, err := getChain(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	f(c)
	return c, putChain(ctx, m.st, c)
}

// uploadSlot takes one of the destination's upload places. They are apart from
// backup.concurrency's own places, with the same number: a dump that runs for
// an hour must not hold up the log of every database.
func (m *Manager) uploadSlot(ctx context.Context, destID string) (func(), error) {
	m.mu.Lock()
	sem := m.uploads[destID]
	if sem == nil {
		sem = make(chan struct{}, backup.Concurrency(m.cfg))
		m.uploads[destID] = sem
	}
	m.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// endChain closes an archive. Its slot goes on the list to remove, in the same
// write as the record that forgets it: a crash can never leave a slot nobody
// knows, nor an archive that looks open though nothing goes on with it.
func (m *Manager) endChain(ctx context.Context, c *Chain, code, reason string) error {
	now := time.Now().UTC()
	m.recMu.Lock()
	defer m.recMu.Unlock()
	return m.st.Tx(ctx, func(tx store.Tx) error {
		cf, err := getConfig(ctx, tx, c.EnvironmentID, c.ResourceID)
		if err == nil {
			if cf.ChainID == c.ID {
				cf.ChainID = ""
			}
			if !slices.Contains(cf.DropSlots, c.Slot) {
				cf.DropSlots = append(cf.DropSlots, c.Slot)
			}
			err = putConfig(ctx, tx, cf)
		}
		if ignoreNotFound(err) != nil {
			return err
		}
		x, err := getChain(ctx, tx, c.ID)
		switch {
		case err != nil:
			return ignoreNotFound(err)
		case x.Start == 0: // its slot was never made: nothing to keep
			return ignoreNotFound(tx.DeleteRecord(ctx, KindChain, c.ID))
		case x.EndedAt != nil:
			return nil
		}
		x.EndedAt, x.EndCode, x.EndReason = &now, code, reason
		return putChain(ctx, tx, x)
	})
}

func ignoreNotFound(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// retire ends a database's open archive on purpose, and returns it. Its slot goes with dropPending.
func (m *Manager) retire(ctx context.Context, c *Config, code, reason string) (*Chain, error) {
	if c.ChainID == "" {
		return nil, nil
	}
	ch, err := getChain(ctx, m.st, c.ChainID)
	if err != nil {
		return nil, ignoreNotFound(err)
	}
	return ch, m.endChain(ctx, ch, code, reason)
}

func (m *Manager) held(ctx context.Context, envID, resID string) bool {
	return m.o.Held != nil && m.o.Held(ctx, envID, resID)
}

// dropPending removes slots Kild no longer reads and, with last, Kild's own
// limit on the kept log. It does nothing while the database is not running.
func (m *Manager) dropPending(ctx context.Context, envID, resID string, last bool) error {
	c, err := getConfig(ctx, m.st, envID, resID)
	if err != nil || len(c.DropSlots) == 0 && (len(c.Keeps) == 0 || !last) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*setConnect.Get(m.cfg, config.Instance))
	defer cancel()
	l, err := m.bk.Live(ctx, envID, resID)
	if errors.Is(err, store.ErrNotFound) { // deleted, with its slots
		if m.held(ctx, envID, resID) {
			return nil
		}
		_, err = m.updateConfig(ctx, envID, resID, func(c *Config) { c.DropSlots, c.Keeps = nil, nil })
		return err
	}
	if err != nil || l.DeploymentID == "" || l.Asleep {
		return err
	}
	pc, err := m.connect(ctx, l, "kild-pitr", false)
	switch {
	case err == nil:
		defer func() { closeConn(ctx, pc) }()
		return m.dropSlots(ctx, m.asks(pc), c, last)
	case pgCode(err) == "": // it does not answer
		return err
	}
	if e := m.dropSlots(ctx, m.asksLocally(l), c, last); e != nil {
		return errors.Join(err, e)
	}
	return nil
}
