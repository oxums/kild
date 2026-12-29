// Package projdb keeps application data in per-project SQLite files, never in
// the system database (D202): `<data>/appdata/<project id>/<name>.db`.
// Analytics rollups use it first; built-in queues, key-value stores and the
// webhook inspector follow. Application traffic therefore never runs a query
// on the control plane, and a feature built on it adds no system migration.
//
// Using it:
//
//	func init() {
//		projdb.Register(projdb.Schema{Name: "analytics", Migrations: []string{
//			`CREATE TABLE hours (...)`, // 1: never edit or reorder a shipped step
//			`ALTER TABLE hours ADD COLUMN x INTEGER`, // 2
//		}})
//	}
//	m := projdb.New(projdb.Options{Dir: filepath.Join(dataDir, "appdata"), Config: cfg})
//	err := m.Write(ctx, projectID, "analytics", func(tx *sql.Tx) error { ... })
//	err = m.Read(ctx, projectID, "analytics", func(q projdb.Querier) error { ... })
//
// Each file has one writer: writes queue on a channel and a goroutine of the
// file runs them one at a time, in the order they were asked, each in its own
// transaction. Reads use a pool of read-only connections next to it (WAL lets
// them run during a write). At most projdb.open.max files are open; the
// least recently used idle one is closed to make room, and one in use is
// never closed under its caller. Each file is capped at
// projdb.file.max_bytes through SQLite's max_page_count, so a full file
// fails the write (ErrFull) instead of filling the disk. A file SQLite
// reports corrupt is quarantined: renamed next to itself with a
// `.corrupt-<time>` suffix, a fresh one made, and Options.OnQuarantine
// called (the core sends an alert).
//
// Sources: SQLite's WAL, pragma (max_page_count, user_version), VACUUM INTO
// and "How To Corrupt An SQLite Database File" pages (sqlite.org).
package projdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	sqlite "modernc.org/sqlite"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/helpers"
)

var (
	SetOpenMax = config.NewInt("projdb.open.max", 64,
		config.Desc("Open project data files", "Most per-project data files (analytics, queues, key-value stores) kept open at once. Past this the least recently used idle file is closed; it opens again on its next use."),
		config.Range(2, 10_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Project data"))
	SetFileMax = config.NewInt("projdb.file.max_bytes", 2<<30,
		config.Desc("Project data file size limit", "Largest one per-project data file may grow (for example a project's analytics). Writes past it fail and say so; shorten the feature's retention or raise this."),
		config.UnitOf("bytes"), config.Range(1<<20, 1<<40), config.In(config.ScopeInstance), config.GroupOf("Project data"))
	SetBusyTimeout = config.NewDuration("projdb.busy_timeout", 5*time.Second,
		config.Desc("Project data busy timeout", "How long a read waits for a project data file that is locked (by a checkpoint, say) before it fails."),
		config.UnitOf("ms"), config.Range(100, 120_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Project data"))
	SetReaders = config.NewInt("projdb.readers", 4,
		config.Desc("Readers per project data file", "Read-only connections each open project data file keeps, so pages can read while it is written."),
		config.Range(1, 64), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Project data"))
)

// pageSize is the page size of every file this package creates (SQLite's
// default); max_page_count is projdb.file.max_bytes divided by it.
const pageSize = 4096

var (
	// ErrFull: the file reached projdb.file.max_bytes, or the disk is full.
	ErrFull = errors.New("project data file is full")
	// ErrDiskFull is the ErrFull of a disk. Deleting something from the file does not help then.
	ErrDiskFull = fmt.Errorf("%w", ErrFull)
	// ErrCorrupt: SQLite found the file damaged; it is quarantined once its
	// current users are done, and the next call gets a fresh file.
	ErrCorrupt = errors.New("project data file is corrupt")
	// ErrClosed: the manager was closed, or the file is being deleted.
	ErrClosed = errors.New("project data files are closed")
)

// IsFull reports whether err means the file or the disk ran out of room.
func IsFull(err error) bool { return errors.Is(err, ErrFull) }

// IsPassing reports whether err is about the disk, a lock or memory and not
// about what was asked: the same may work later. SQLite may have taken the
// whole transaction back by then, so inside of one there is nothing left to do
// but return it.
func IsPassing(err error) bool {
	if IsFull(err) || errors.As(err, new(*os.PathError)) {
		return true
	}
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code() & 0xff {
	case 5, 6, 7, 8, 10, 13, 14: // BUSY, LOCKED, NOMEM, READONLY, IOERR, FULL, CANTOPEN
		return true
	}
	return false
}

// Schema is one named file kind: its migrations, applied in order, each once,
// recorded in the file's user_version. Never edit or reorder a shipped step:
// add a new one.
type Schema struct {
	Name       string
	Migrations []string
	// Family makes the schema serve every file named "<Name>_<suffix>" too
	// (suffix: lowercase letters, digits, underscores), for features that keep
	// one file per resource or environment: built-in queues use "queue_<resource>" (D251).
	Family bool
	// Options, when set, is read each time a file opens (its size limit and
	// durability); nil: projdb.file.max_bytes and synchronous NORMAL.
	Options func(cfg *config.Resolver) FileOptions
}

// FileOptions tune the files of one schema.
type FileOptions struct {
	MaxBytes        int64  // the file's size limit; 0: projdb.file.max_bytes
	MaxBytesSetting string // the setting MaxBytes comes from, named in ErrFull
	// Synchronous is SQLite's synchronous pragma for the writer: "FULL" syncs
	// the write-ahead log on every commit, so an acknowledged write survives
	// a power cut; "" or "NORMAL" syncs at checkpoints only.
	Synchronous string
}

var (
	regMu    sync.RWMutex
	registry = map[string]Schema{}
	validID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	validNm  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`) // a family's name and an id
)

// Register adds a file kind. Call it from init; a bad or repeated name panics.
func Register(s Schema) {
	if !validNm.MatchString(s.Name) {
		panic("projdb: bad schema name " + s.Name)
	}
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[s.Name]; dup {
		panic("projdb: schema registered twice: " + s.Name)
	}
	registry[s.Name] = s
}

func schema(name string) (Schema, error) {
	regMu.RLock()
	defer regMu.RUnlock()
	if s, ok := registry[name]; ok {
		return s, nil
	}
	if fam, _, ok := strings.Cut(name, "_"); ok {
		if s, ok := registry[fam]; ok && s.Family {
			return s, nil
		}
	}
	return Schema{}, fmt.Errorf("projdb: no schema %q is registered", name)
}

// Querier is what a read gets: queries on the file's read-only connections.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Options configure a Manager.
type Options struct {
	Dir    string // the appdata directory: files live at Dir/<project>/<name>.db
	Config *config.Resolver
	Log    *slog.Logger
	// OnQuarantine is told a corrupt file was moved aside (to moved) and a
	// fresh one made. It must not block.
	OnQuarantine func(project, name, moved string, cause error)
	now          func() time.Time
	free         func(dir string) (uint64, error) // bytes on its disk
}

type key struct{ project, name string }

// Manager opens, caches and closes the files. Safe for concurrent use.
type Manager struct {
	o    Options
	mu   sync.Mutex
	cond *sync.Cond // signalled when a file's refs drop
	open map[key]*file
	tick uint64 // use clock for LRU
	done bool
}

type job struct {
	ctx context.Context
	fn  func(ctx context.Context, db *sql.DB) error
	res chan error
}

type file struct {
	k        key
	path     string
	w, r     *sql.DB
	jobs     chan job
	stopped  chan struct{}
	refs     int
	used     uint64
	evict    bool // close once idle (over the open limit, or being deleted)
	corrupt  error
	maxPages int
	setting  string // the size limit's setting, for ErrFull
}

// New makes a Manager. Nothing is opened until first use.
func New(o Options) *Manager {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.now == nil {
		o.now = time.Now
	}
	if o.free == nil {
		o.free = helpers.FreeSpace
	}
	m := &Manager{o: o, open: map[key]*file{}}
	m.cond = sync.NewCond(&m.mu)
	o.Config.OnChange(func(_ config.Ref, key string) { m.limitChanged(key) })
	return m
}

// limitChanged closes the files whose size limit is this setting, busy ones
// once they are idle: the limit is read when a file opens, and whoever raises
// it for a full file waits for it to help.
func (m *Manager) limitChanged(setting string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, f := range m.open {
		if f.setting != setting {
			continue
		}
		f.evict = true
		if f.refs == 0 {
			delete(m.open, k)
			f.close()
		}
	}
}

// Path is where a project's file lives (whether or not it exists yet).
func (m *Manager) Path(project, name string) (string, error) {
	if !validID.MatchString(project) {
		return "", fmt.Errorf("projdb: %q is not a project id", project)
	}
	if !validNm.MatchString(name) {
		return "", fmt.Errorf("projdb: %q is not a file name", name)
	}
	return filepath.Join(m.o.Dir, project, name+".db"), nil
}

// Write runs fn in a transaction on the file's single writer, after every
// write asked for before it. fn's error rolls the transaction back.
func (m *Manager) Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error {
	return m.exec(ctx, project, name, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback() // fn's error is the one to report
			return err
		}
		return tx.Commit()
	})
}

// Read runs fn with the file's read-only connections. Don't keep q after fn returns.
func (m *Manager) Read(ctx context.Context, project, name string, fn func(q Querier) error) error {
	f, err := m.acquire(ctx, project, name)
	if err != nil {
		return err
	}
	err = m.classify(f, fn(f.r))
	m.release(f)
	return err
}

// Snapshot runs fn in one read-only transaction: every query in it sees the
// file as it was when the first one ran (WAL snapshot isolation), whatever
// is written meanwhile. Key-value exports and batch reads use it (D271).
// Keep it short when the file is busy: a long snapshot holds back checkpoints.
func (m *Manager) Snapshot(ctx context.Context, project, name string, fn func(q Querier) error) error {
	f, err := m.acquire(ctx, project, name)
	if err != nil {
		return err
	}
	defer m.release(f)
	tx, err := f.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return m.classify(f, err)
	}
	defer func() { _ = tx.Rollback() }() // read only: nothing to keep
	return m.classify(f, fn(tx))
}

// Backup copies a consistent snapshot of the file to dest (which must not
// exist) with VACUUM INTO, queued like a write so it sees every write before it.
func (m *Manager) Backup(ctx context.Context, project, name, dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("projdb: backup target %s already exists; pick a new file name", dest)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	return m.exec(ctx, project, name, func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, `VACUUM INTO ?`, dest)
		return err
	})
}

// Copy makes a second file, next to the first, out of a consistent snapshot of
// it. Unlike Backup it holds up no writer, and what it makes is whole or not
// there: an interrupted VACUUM INTO leaves half a database behind.
func (m *Manager) Copy(ctx context.Context, project, from, to string) error {
	src, err := m.there(project, from)
	if err != nil {
		return err
	}
	dst, err := m.Path(project, to)
	if err != nil {
		return err
	}
	if m.Exists(project, to) {
		return fmt.Errorf("projdb: %s already exists; pick a new file name", dst)
	}
	part := dst + ".part"
	if err := removeFiles(part); err != nil {
		return err
	}
	if err := m.alone(ctx, src, func(db *sql.DB) error {
		_, err := db.ExecContext(ctx, `VACUUM INTO ?`, part)
		return err
	}); err != nil {
		return errors.Join(err, removeFiles(part))
	}
	f, err := os.OpenFile(part, os.O_RDWR, 0) //nolint:gosec // a path of this package
	if err == nil {
		err = errors.Join(f.Sync(), f.Close())
	}
	if err == nil {
		err = os.Rename(part, dst)
	}
	if err != nil {
		return errors.Join(err, removeFiles(part))
	}
	if d, err := os.Open(filepath.Dir(dst)); err == nil { // the new name survives a power cut; Windows can't sync a folder
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Check reads a whole file and reports damage (ErrCorrupt). It changes
// nothing: a file opened by Read that is damaged is set aside for an empty one.
func (m *Manager) Check(ctx context.Context, project, name string) error {
	path, err := m.there(project, name)
	if err != nil {
		return err
	}
	return m.alone(ctx, path, func(db *sql.DB) error {
		var said string
		if err := db.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&said); err != nil {
			return err
		}
		if said != "ok" {
			return fmt.Errorf("%w: %s (%s)", ErrCorrupt, path, said)
		}
		return nil
	})
}

// there is the path of a file that must be on disk: opening one that is not would make it.
func (m *Manager) there(project, name string) (string, error) {
	path, err := m.Path(project, name)
	if err == nil && !m.Exists(project, name) {
		err = fmt.Errorf("projdb: %s: %w", path, os.ErrNotExist)
	}
	return path, err
}

// alone runs fn on a connection of its own, next to the file's writer and readers.
func (m *Manager) alone(ctx context.Context, path string, fn func(db *sql.DB) error) error {
	db, err := sql.Open("sqlite", fmt.Sprintf("%s?_pragma=busy_timeout(%d)", path, SetBusyTimeout.Get(m.o.Config, config.Instance).Milliseconds()))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }() // fn's error is the one to report
	db.SetMaxOpenConns(1)
	err = fn(db)
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case 13: // SQLITE_FULL
			return fmt.Errorf("%w: the disk holding %s is full; free space there (%v)", ErrFull, path, err)
		case 11, 26: // SQLITE_CORRUPT, SQLITE_NOTADB
			return fmt.Errorf("%w: %s (%v)", ErrCorrupt, path, err)
		}
	}
	return err
}

// Size is the file's size on disk with its write-ahead log (0 when it does not exist).
func (m *Manager) Size(project, name string) (int64, error) {
	p, err := m.Path(project, name)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, s := range []string{"", "-wal"} {
		if st, err := os.Stat(p + s); err == nil {
			n += st.Size()
		}
	}
	return n, nil
}

// Exists reports whether the file is on disk (a read never creates one: callers check first to skip empty projects).
// One that the disk does not tell about counts as there: reading it says what is wrong.
func (m *Manager) Exists(project, name string) bool {
	p, err := m.Path(project, name)
	if err != nil {
		return false
	}
	_, err = os.Stat(p)
	return !errors.Is(err, os.ErrNotExist)
}

// movedAt is the end of the name of a damaged file that was moved aside.
const movedAt = "20060102T150405.000"

// Damaged is when the file was last found damaged and moved aside. It is zero if that never happened, and once
// somebody has deleted what was moved.
func (m *Manager) Damaged(project, name string) (last time.Time, err error) {
	p, err := m.Path(project, name)
	if err != nil {
		return last, err
	}
	ents, err := os.ReadDir(filepath.Dir(p))
	if errors.Is(err, os.ErrNotExist) {
		return last, nil
	}
	for _, e := range ents {
		s, moved := strings.CutPrefix(e.Name(), filepath.Base(p)+".corrupt-")
		if at, bad := time.Parse(movedAt, s); moved && bad == nil && at.After(last) { // -wal and -shm are no times
			last = at
		}
	}
	return last, err
}

// Files lists the names of a project's files on disk that a schema serves: its
// own, and those of its family.
func (m *Manager) Files(project, name string) []string {
	if !validID.MatchString(project) {
		return nil
	}
	ents, err := os.ReadDir(filepath.Join(m.o.Dir, project))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		f, ok := strings.CutSuffix(e.Name(), ".db")
		if !ok || !validNm.MatchString(f) {
			continue
		}
		if sc, err := schema(f); err == nil && sc.Name == name {
			out = append(out, f)
		}
	}
	return out
}

// Projects lists the projects that have a file of this name, or of this family, on disk.
func (m *Manager) Projects(name string) []string {
	ents, err := os.ReadDir(m.o.Dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && len(m.Files(e.Name(), name)) > 0 {
			out = append(out, e.Name())
		}
	}
	return out
}

// Delete closes a file once its current users are done and removes it.
func (m *Manager) Delete(ctx context.Context, project, name string) error {
	p, err := m.Path(project, name)
	if err != nil {
		return err
	}
	m.closeWhere(func(k key) bool { return k.project == project && k.name == name })
	return removeFiles(p)
}

// DeleteProject closes and removes every file of a project (the project was deleted).
func (m *Manager) DeleteProject(ctx context.Context, project string) error {
	if !validID.MatchString(project) {
		return fmt.Errorf("projdb: %q is not a project id", project)
	}
	m.closeWhere(func(k key) bool { return k.project == project })
	return os.RemoveAll(filepath.Join(m.o.Dir, project))
}

// Close closes every file, waiting for current users.
func (m *Manager) Close() error {
	m.mu.Lock()
	m.done = true
	m.mu.Unlock()
	m.closeWhere(func(key) bool { return true })
	return nil
}

// closeWhere marks the matching files to close, waits until each is idle, and closes it.
func (m *Manager) closeWhere(match func(key) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		busy := false
		for k, f := range m.open {
			if !match(k) {
				continue
			}
			f.evict = true
			if f.refs > 0 {
				busy = true
				continue
			}
			delete(m.open, k)
			f.close()
		}
		if !busy {
			return
		}
		m.cond.Wait()
	}
}

func (m *Manager) exec(ctx context.Context, project, name string, fn func(ctx context.Context, db *sql.DB) error) error {
	f, err := m.acquire(ctx, project, name)
	if err != nil {
		return err
	}
	defer m.release(f)
	j := job{ctx: ctx, fn: fn, res: make(chan error, 1)}
	select {
	case f.jobs <- j:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err = <-j.res:
	case <-ctx.Done():
		// The job may still run; its result is dropped (res is buffered).
		return ctx.Err()
	}
	return m.classify(f, err)
}

// classify turns SQLite's full and corrupt codes into ErrFull and ErrCorrupt
// with what to do, and marks a corrupt file for quarantine.
func (m *Manager) classify(f *file, err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return err
	}
	switch se.Code() & 0xff {
	case 13: // SQLITE_FULL: of the file with its limit and the disk, the one that has less left has run out
		limit, used := int64(f.maxPages)*pageSize, int64(0)
		_ = f.w.QueryRowContext(context.Background(), `SELECT (page_count - freelist_count) * page_size FROM pragma_page_count, pragma_freelist_count, pragma_page_size`).Scan(&used) // when not even this works, it is the disk
		if free, e := m.o.free(filepath.Dir(f.path)); e == nil && int64(free) < limit-used {
			return fmt.Errorf("%w: the disk holding %s is full; free space there (%v)", ErrDiskFull, f.path, err)
		}
		return fmt.Errorf("%w: %s reached %s (%d bytes); shorten the retention of what it keeps or raise the setting (%v)", ErrFull, f.path, f.setting, limit, err)
	case 11, 26: // SQLITE_CORRUPT, SQLITE_NOTADB
		m.mu.Lock()
		if f.corrupt == nil {
			f.corrupt = err
		}
		f.evict = true
		m.mu.Unlock()
		return fmt.Errorf("%w: %s (%v); it is moved aside and a fresh file made", ErrCorrupt, f.path, err)
	}
	return err
}

func (m *Manager) acquire(ctx context.Context, project, name string) (*file, error) {
	p, err := m.Path(project, name)
	if err != nil {
		return nil, err
	}
	sc, err := schema(name)
	if err != nil {
		return nil, err
	}
	k := key{project, name}
	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		if m.done {
			return nil, ErrClosed
		}
		f := m.open[k]
		if f == nil {
			break
		}
		if !f.evict {
			m.tick++
			f.used, f.refs = m.tick, f.refs+1
			return f, nil
		}
		// Closing (evicted, corrupt or deleted): wait for it to go, then open afresh.
		m.cond.Wait()
	}
	m.makeRoom()
	f, err := m.openFile(ctx, k, p, sc)
	if err != nil {
		return nil, err
	}
	m.tick++
	f.used, f.refs = m.tick, 1
	m.open[k] = f
	return f, nil
}

// makeRoom closes least recently used idle files past projdb.open.max. Holds m.mu.
func (m *Manager) makeRoom() {
	limit := SetOpenMax.Get(m.o.Config, config.Instance)
	for len(m.open) >= limit {
		var lru *file
		for _, f := range m.open {
			if f.refs == 0 && (lru == nil || f.used < lru.used) {
				lru = f
			}
		}
		if lru == nil {
			// shortcut: every open file is in use, so the limit is passed for a moment; busy ones close on release.
			for _, f := range m.open {
				f.evict = true
			}
			return
		}
		delete(m.open, lru.k)
		lru.close()
	}
}

func (m *Manager) release(f *file) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f.refs--
	if f.refs > 0 || !f.evict {
		return
	}
	if m.open[f.k] == f {
		delete(m.open, f.k)
	}
	f.close()
	if f.corrupt != nil {
		m.quarantine(f.k, f.path, f.corrupt)
	}
	m.cond.Broadcast()
}

// quarantine moves a damaged file (and its WAL and shared memory) aside. Holds m.mu.
func (m *Manager) quarantine(k key, path string, cause error) {
	moved := fmt.Sprintf("%s.corrupt-%s", path, m.o.now().UTC().Format(movedAt))
	for _, s := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(path+s, moved+s); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.o.Log.Error("projdb: could not move a corrupt file aside", "path", path+s, "err", err)
		}
	}
	m.o.Log.Error("projdb: corrupt file quarantined; a fresh one is used", "project", k.project, "name", k.name, "moved", moved, "cause", cause)
	if m.o.OnQuarantine != nil {
		m.o.OnQuarantine(k.project, k.name, moved, cause)
	}
}

// openFile opens (creating) a file and migrates it; a file SQLite cannot read
// as a database is quarantined and replaced at once. Holds m.mu.
func (m *Manager) openFile(ctx context.Context, k key, path string, sc Schema) (*file, error) {
	f, err := m.tryOpen(ctx, k, path, sc)
	if err == nil {
		return f, nil
	}
	var se *sqlite.Error
	if errors.As(err, &se) && (se.Code()&0xff == 11 || se.Code()&0xff == 26) {
		m.quarantine(k, path, err)
		return m.tryOpen(ctx, k, path, sc)
	}
	return nil, err
}

func (m *Manager) tryOpen(ctx context.Context, k key, path string, sc Schema) (*file, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("projdb: create %s: %w; check that the Kild service user can write the data directory", filepath.Dir(path), err)
	}
	cfg := m.o.Config
	fo := FileOptions{}
	if sc.Options != nil {
		fo = sc.Options(cfg)
	}
	if fo.MaxBytes <= 0 {
		fo.MaxBytes, fo.MaxBytesSetting = int64(SetFileMax.Get(cfg, config.Instance)), SetFileMax.Key
	}
	if fo.MaxBytesSetting == "" {
		fo.MaxBytesSetting = SetFileMax.Key
	}
	sync := "NORMAL"
	if strings.EqualFold(fo.Synchronous, "FULL") {
		sync = "FULL"
	}
	maxPages := int(max(16, fo.MaxBytes/pageSize))
	dsn := func(extra ...string) string {
		q := url.Values{}
		for _, p := range append([]string{
			fmt.Sprintf("busy_timeout(%d)", SetBusyTimeout.Get(cfg, config.Instance).Milliseconds()),
			fmt.Sprintf("page_size(%d)", pageSize),
			"journal_mode(WAL)",
			"synchronous(" + sync + ")",
			fmt.Sprintf("max_page_count(%d)", maxPages),
		}, extra...) {
			q.Add("_pragma", p)
		}
		return path + "?" + q.Encode()
	}
	w, err := sql.Open("sqlite", dsn()+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	w.SetConnMaxIdleTime(0)
	if err := migrate(ctx, w, sc, maxPages); err != nil {
		_ = w.Close() // the migration error is the one to report
		return nil, err
	}
	r, err := sql.Open("sqlite", dsn("query_only(1)"))
	if err != nil {
		_ = w.Close() // the open error is the one to report
		return nil, err
	}
	n := SetReaders.Get(cfg, config.Instance)
	r.SetMaxOpenConns(n)
	r.SetMaxIdleConns(n)
	f := &file{k: k, path: path, w: w, r: r, jobs: make(chan job), stopped: make(chan struct{}), maxPages: maxPages, setting: fo.MaxBytesSetting}
	go f.writer()
	return f, nil
}

// writer runs the file's writes one at a time, in arrival order (a channel's
// blocked senders are served first in, first out).
func (f *file) writer() {
	defer close(f.stopped)
	for j := range f.jobs {
		if err := j.ctx.Err(); err != nil {
			j.res <- err
			continue
		}
		j.res <- j.fn(j.ctx, f.w)
	}
}

func (f *file) close() {
	close(f.jobs)
	<-f.stopped
	_ = f.r.Close() // closing: nothing left to report to
	_ = f.w.Close()
}

// migrate applies the schema's missing steps, each in its own transaction
// with the user_version bump, so a crash leaves a whole step or none. It may
// go over the limit: a file that is full to its last page has to open too.
func migrate(ctx context.Context, db *sql.DB, sc Schema, maxPages int) error {
	var v int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(sc.Migrations) {
		return fmt.Errorf("projdb: %s.db is at schema version %d, newer than this Kild knows (%d); it was written by a newer Kild: update Kild, or restore the file from before the downgrade", sc.Name, v, len(sc.Migrations))
	}
	if v == len(sc.Migrations) {
		return nil
	}
	if _, err := db.ExecContext(ctx, `PRAGMA max_page_count = 4294967294`); err != nil {
		return err
	}
	for i := v; i < len(sc.Migrations); i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, sc.Migrations[i]); err != nil {
			_ = tx.Rollback() // the migration error is the one to report
			return fmt.Errorf("projdb: %s.db migration %d: %w", sc.Name, i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, fmt.Sprintf(`PRAGMA max_page_count = %d`, maxPages))
	return err
}

func removeFiles(path string) error {
	var errs []error
	for _, s := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + s); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
