package projdb

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

func init() {
	Register(Schema{Name: "ptest", Family: true, Migrations: []string{
		`CREATE TABLE kv (k TEXT PRIMARY KEY, v BLOB)`,
		`CREATE TABLE log (n INTEGER)`,
	}})
	Register(Schema{Name: "pfamily", Family: true})
}

func newTest(t *testing.T, set map[string]any) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for k, v := range set {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	m := New(Options{Dir: dir, Config: cfg})
	t.Cleanup(func() { _ = m.Close() })
	return m, dir
}

func put(m *Manager, project, k string, v []byte) error {
	return m.Write(context.Background(), project, "ptest", func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT OR REPLACE INTO kv (k, v) VALUES (?, ?)`, k, v)
		return err
	})
}

func get(t *testing.T, m *Manager, project, k string) string {
	t.Helper()
	var v []byte
	err := m.Read(context.Background(), project, "ptest", func(q Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT v FROM kv WHERE k = ?`, k).Scan(&v)
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(v)
}

func TestOpenMigrate(t *testing.T) {
	m, dir := newTest(t, nil)
	if err := put(m, "prj_a", "x", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if got := get(t, m, "prj_a", "x"); got != "1" {
		t.Fatalf("got %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "prj_a", "ptest.db")); err != nil {
		t.Fatal(err)
	}
	var v int
	_ = m.Read(context.Background(), "prj_a", "ptest", func(q Querier) error {
		return q.QueryRowContext(context.Background(), `PRAGMA user_version`).Scan(&v)
	})
	if v != 2 {
		t.Fatalf("user_version %d, want 2", v)
	}
	// Reopening after close keeps the data and runs no migration twice.
	_ = m.Close()
	m2 := New(Options{Dir: dir})
	defer func() { _ = m2.Close() }()
	if got := get(t, m2, "prj_a", "x"); got != "1" {
		t.Fatalf("after reopen got %q", got)
	}
}

func TestRejectsBadNames(t *testing.T) {
	m, _ := newTest(t, nil)
	for _, p := range []string{"../x", "a/b", "", "prj a"} {
		if err := put(m, p, "x", nil); err == nil {
			t.Fatalf("project %q accepted", p)
		}
	}
	if err := m.Write(context.Background(), "prj_a", "nope", func(*sql.Tx) error { return nil }); err == nil {
		t.Fatal("unregistered schema accepted")
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	m, _ := newTest(t, nil)
	if err := put(m, "prj_a", "x", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(context.Background(), "prj_a", "ptest", func(tx *sql.Tx) error {
		_, err := tx.Exec(`PRAGMA user_version = 9`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = m.Delete(context.Background(), "prj_none", "ptest") // closes nothing of prj_a
	m.closeWhere(func(k key) bool { return k.project == "prj_a" })
	err := put(m, "prj_a", "y", nil)
	if err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("err %v", err)
	}
}

// An update brings a table to a file that is full to its last page: the file opens, and is as full as before.
func TestFullFileIsMigrated(t *testing.T) {
	m, _ := newTest(t, map[string]any{"projdb.file.max_bytes": float64(1 << 20)})
	if err := put(m, "prj_a", "x", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(context.Background(), "prj_a", "ptest", func(tx *sql.Tx) error {
		_, err := tx.Exec(`DROP TABLE log; PRAGMA user_version = 1`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, size := range []int{64 << 10, 4 << 10, 100} {
		var err error
		for ; err == nil; n++ {
			err = put(m, "prj_a", fmt.Sprint(n), make([]byte, size))
		}
		if !errors.Is(err, ErrFull) {
			t.Fatal(err)
		}
	}
	m.closeWhere(func(k key) bool { return k.project == "prj_a" })
	if got := get(t, m, "prj_a", "x"); got != "1" {
		t.Fatalf("got %q", got)
	}
	if err := m.Read(context.Background(), "prj_a", "ptest", func(q Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT count(*) FROM log`).Scan(new(int))
	}); err != nil {
		t.Fatal(err)
	}
	if err := put(m, "prj_a", "big", make([]byte, 64<<10)); !errors.Is(err, ErrFull) || !strings.Contains(err.Error(), "projdb.file.max_bytes") {
		t.Fatalf("err %v, want ErrFull naming the setting", err)
	}
}

func TestQuota(t *testing.T) {
	m, _ := newTest(t, map[string]any{"projdb.file.max_bytes": float64(1 << 20)})
	big := make([]byte, 64<<10)
	var err error
	for i := 0; i < 40 && err == nil; i++ {
		err = put(m, "prj_a", string(rune('a'+i)), big)
	}
	if !errors.Is(err, ErrFull) || !strings.Contains(err.Error(), "projdb.file.max_bytes") {
		t.Fatalf("err %v, want ErrFull naming the setting", err)
	}
	// Reads still work and deleting frees room for writes again.
	if got := get(t, m, "prj_a", "a"); len(got) != len(big) {
		t.Fatal("read after full failed")
	}
	if err := m.Write(context.Background(), "prj_a", "ptest", func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM kv`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := put(m, "prj_a", "z", big); err != nil {
		t.Fatalf("write after delete: %v", err)
	}
}

func TestQuarantineCorrupt(t *testing.T) {
	var mu sync.Mutex
	var moved []string
	dir := t.TempDir()
	m := New(Options{Dir: dir, OnQuarantine: func(_, _, to string, _ error) {
		mu.Lock()
		moved = append(moved, to)
		mu.Unlock()
	}})
	defer func() { _ = m.Close() }()
	p := filepath.Join(dir, "prj_a", "ptest.db")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Repeat("not a database ", 400)), 0o600); err != nil {
		t.Fatal(err)
	}
	damaged := func(project, name string) time.Time {
		t.Helper()
		at, err := m.Damaged(project, name)
		if err != nil {
			t.Error(err)
		}
		return at
	}
	if at := damaged("prj_a", "ptest"); !at.IsZero() {
		t.Errorf("damaged %s, before anybody has looked", at)
	}
	if err := put(m, "prj_a", "x", []byte("ok")); err != nil {
		t.Fatalf("write after quarantine: %v", err)
	}
	if got := get(t, m, "prj_a", "x"); got != "ok" {
		t.Fatalf("got %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(moved) != 1 {
		t.Fatalf("quarantined %d times", len(moved))
	}
	if b, err := os.ReadFile(moved[0]); err != nil || !strings.HasPrefix(string(b), "not a database") {
		t.Fatalf("moved file: %v", err)
	}
	if err := os.WriteFile(moved[0]+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if at := damaged("prj_a", "ptest"); time.Since(at).Abs() > time.Minute {
		t.Errorf("damaged %s", at)
	}
	if a, b := damaged("prj_a", "ptest_2"), damaged("prj_b", "ptest"); !a.IsZero() || !b.IsZero() {
		t.Errorf("others were damaged %s and %s", a, b)
	}
	if err := os.Remove(moved[0]); err != nil {
		t.Fatal(err)
	}
	if at := damaged("prj_a", "ptest"); !at.IsZero() {
		t.Errorf("damaged %s, and what was moved is deleted", at)
	}
}

// Only a disk that says so means that there is no file. Anything else is no reason to do as if there was none.
func TestExistsWhenTheDiskDoesNotTell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows says that there is no file when its folder is none")
	}
	m, dir := newTest(t, nil)
	if err := os.WriteFile(filepath.Join(dir, "prj_a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !m.Exists("prj_a", "ptest") || m.Exists("prj_b", "ptest") {
		t.Errorf("not known: %v, not there: %v", m.Exists("prj_a", "ptest"), m.Exists("prj_b", "ptest"))
	}
}

func TestBackup(t *testing.T) {
	m, dir := newTest(t, nil)
	if err := put(m, "prj_a", "x", []byte("snap")); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "backups", "a.db")
	if err := m.Backup(context.Background(), "prj_a", "ptest", dest); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var v string
	if err := db.QueryRow(`SELECT v FROM kv WHERE k = 'x'`).Scan(&v); err != nil || v != "snap" {
		t.Fatalf("backup read %q %v", v, err)
	}
	if err := m.Backup(context.Background(), "prj_a", "ptest", dest); err == nil {
		t.Fatal("backup over an existing file accepted")
	}
}

// TestWritesSerialized: concurrent writers never overlap and each sees the one before.
// TestCopy: a copy made while the file is written holds one moment, half a copy
// of an earlier try is no copy, and damage is found without touching the file.
func TestCopy(t *testing.T) {
	m, dir := newTest(t, nil)
	ctx := context.Background()
	if err := m.Copy(ctx, "prj_a", "ptest", "ptest_2"); !errors.Is(err, os.ErrNotExist) || m.Exists("prj_a", "ptest") {
		t.Fatalf("copying a file that is not there: %v (made: %v)", err, m.Exists("prj_a", "ptest"))
	}
	for _, k := range []string{"x", "y"} {
		if err := put(m, "prj_a", k, []byte("1")); err != nil {
			t.Fatal(err)
		}
	}
	part := filepath.Join(dir, "prj_a", "ptest_2.db.part")
	if err := os.WriteFile(part, []byte("half a copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	stop, busy := make(chan struct{}), make(chan error, 1)
	go func() { // both keys change in one transaction, all the time
		for {
			select {
			case <-stop:
				busy <- nil
				return
			default:
			}
			if err := m.Write(ctx, "prj_a", "ptest", func(tx *sql.Tx) error {
				_, err := tx.Exec(`UPDATE kv SET v = v + 1`)
				return err
			}); err != nil {
				busy <- err
				return
			}
		}
	}()
	err := m.Copy(ctx, "prj_a", "ptest", "ptest_2")
	close(stop)
	if werr := <-busy; err != nil || werr != nil {
		t.Fatalf("copy: %v; writes meanwhile: %v", err, werr)
	}
	if x, y := get2(t, m, "x"), get2(t, m, "y"); x != y || x == "" {
		t.Fatalf("the copy holds x=%s and y=%s, want one moment", x, y)
	}
	if _, err := os.Stat(part); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the half copy is still there: %v", err)
	}
	if err := m.Copy(ctx, "prj_a", "ptest", "ptest_2"); err == nil {
		t.Fatal("a copy replaced a file that was there")
	}
	if err := m.Check(ctx, "prj_a", "ptest_2"); err != nil {
		t.Fatalf("a whole copy: %v", err)
	}
	if err := m.Delete(ctx, "prj_a", "ptest_2"); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "prj_a", "ptest_2.db")
	if err := os.WriteFile(bad, bytes.Repeat([]byte("no database "), 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Check(ctx, "prj_a", "ptest_2"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a damaged file: %v, want ErrCorrupt", err)
	}
	if _, err := os.Stat(bad); err != nil {
		t.Fatalf("the check moved the file: %v", err)
	}
}

// get2 reads a key of the copy.
func get2(t *testing.T, m *Manager, k string) string {
	t.Helper()
	var v string
	if err := m.Read(context.Background(), "prj_a", "ptest_2", func(q Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT v FROM kv WHERE k = ?`, k).Scan(&v)
	}); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestWritesSerialized(t *testing.T) {
	m, _ := newTest(t, nil)
	var running, peak atomic.Int32
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := m.Write(context.Background(), "prj_a", "ptest", func(tx *sql.Tx) error {
				if n := running.Add(1); n > peak.Load() {
					peak.Store(n)
				}
				defer running.Add(-1)
				_, err := tx.Exec(`INSERT INTO log (n) VALUES (?)`, i)
				return err
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() != 1 {
		t.Fatalf("%d writes ran at once", peak.Load())
	}
	var n int
	_ = m.Read(context.Background(), "prj_a", "ptest", func(q Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM log`).Scan(&n)
	})
	if n != 40 {
		t.Fatalf("%d rows", n)
	}
}

func TestLRUEviction(t *testing.T) {
	m, _ := newTest(t, map[string]any{"projdb.open.max": float64(2)})
	for _, p := range []string{"prj_a", "prj_b", "prj_c", "prj_a"} {
		if err := put(m, p, "x", []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	m.mu.Lock()
	n := len(m.open)
	_, hasB := m.open[key{"prj_b", "ptest"}]
	m.mu.Unlock()
	if n > 2 || hasB {
		t.Fatalf("open %d, b open %v", n, hasB)
	}
	if got := get(t, m, "prj_b", "x"); got != "prj_b" {
		t.Fatalf("reopened b: %q", got)
	}
}

func TestDeleteProject(t *testing.T) {
	m, dir := newTest(t, nil)
	if err := put(m, "prj_a", "x", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteProject(context.Background(), "prj_a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "prj_a")); !os.IsNotExist(err) {
		t.Fatalf("project dir still there: %v", err)
	}
	if m.Exists("prj_a", "ptest") {
		t.Fatal("file still exists")
	}
}

// A family has a file for each of its members, with names as long as an id needs.
func TestFamilyFiles(t *testing.T) {
	m, dir := newTest(t, nil)
	long := "pfamily_env_01jgabcdefghjkmnpqrstvwxyz"
	for project, names := range map[string][]string{"prj_a": {"pfamily_env_1", long}, "prj_b": {"pfamily"}, "prj_c": {"ptest"}} {
		for _, name := range names {
			if err := m.Write(context.Background(), project, name, func(*sql.Tx) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "prj_a", "pfamily_env_2.db.corrupt-20261228T100000.000"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := m.Files("prj_a", "pfamily"); !slices.Equal(got, []string{long, "pfamily_env_1"}) {
		t.Errorf("files of prj_a: %v", got)
	}
	if got := m.Files("prj_c", "pfamily"); len(got) != 0 {
		t.Errorf("files of prj_c: %v", got)
	}
	if got := m.Files("../prj_a", "pfamily"); len(got) != 0 {
		t.Errorf("files outside: %v", got)
	}
	if got := m.Projects("pfamily"); !slices.Equal(got, []string{"prj_a", "prj_b"}) {
		t.Errorf("projects %v", got)
	}
}

// Whoever raises the limit for a full file is not told to restart Kild: it helps at once, also while somebody reads.
func TestRaisedLimitHelpsAtOnce(t *testing.T) {
	m, _ := newTest(t, map[string]any{"projdb.file.max_bytes": float64(1 << 20)})
	fill := func() (err error) {
		for i := 0; i < 40 && err == nil; i++ {
			err = put(m, "prj_a", string(rune('a'+i)), make([]byte, 64<<10))
		}
		return err
	}
	if err := fill(); !IsFull(err) {
		t.Fatalf("err %v", err)
	}
	reading, read := make(chan struct{}), make(chan struct{})
	go func() {
		_ = m.Read(context.Background(), "prj_a", "ptest", func(Querier) error { close(reading); <-read; return nil })
	}()
	<-reading
	if err := m.o.Config.Set(config.Ref{Scope: config.ScopeInstance}, "projdb.file.max_bytes", float64(8<<20), "test"); err != nil {
		t.Fatal(err)
	}
	close(read)
	if err := fill(); err != nil {
		t.Fatalf("after the limit was raised: %v", err)
	}
}

// Whoever is told that a file is full learns what has to grow: the limit, or the disk. Only the first is helped by deleting.
func TestFullFileOrDisk(t *testing.T) {
	m, _ := newTest(t, map[string]any{"projdb.file.max_bytes": float64(4 << 20)})
	if err := put(m, "prj_a", "a", make([]byte, 2<<20)); err != nil {
		t.Fatal(err)
	}
	much := make([]byte, 3<<20) // far from the limit until this
	if err := put(m, "prj_a", "b", much); !IsFull(err) || errors.Is(err, ErrDiskFull) || !strings.Contains(err.Error(), "projdb.file.max_bytes") {
		t.Errorf("the file is at its limit, and the error is: %v", err)
	}
	m.o.free = func(string) (uint64, error) { return 1 << 20, nil }
	if err := put(m, "prj_a", "b", much); !IsFull(err) || !errors.Is(err, ErrDiskFull) || !strings.Contains(err.Error(), "the disk holding") {
		t.Errorf("the disk is full, and the error is: %v", err)
	}
}

// Errors of the disk are told apart from errors of a statement, also before the file knows of them.
func TestPassingErrors(t *testing.T) {
	m, _ := newTest(t, map[string]any{"projdb.file.max_bytes": float64(1 << 20)})
	var full, readOnly, twice error
	_ = m.Write(context.Background(), "prj_a", "ptest", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO kv (k) VALUES ('a')`); err != nil {
			return err
		}
		_, twice = tx.Exec(`INSERT INTO kv (k) VALUES ('a')`)
		_, full = tx.Exec(`INSERT INTO kv (k, v) VALUES ('b', zeroblob(2000000))`)
		return full
	})
	_ = m.Read(context.Background(), "prj_a", "ptest", func(q Querier) error {
		var n int
		readOnly = q.QueryRowContext(context.Background(), `INSERT INTO log (n) VALUES (1) RETURNING n`).Scan(&n)
		return readOnly
	})
	for name, err := range map[string]error{"full": full, "read only": readOnly, "told by the file": ErrFull, "no permission": &os.PathError{Op: "mkdir", Err: os.ErrPermission}} {
		if !IsPassing(fmt.Errorf("while storing: %w", err)) {
			t.Errorf("%s: %v is taken for a mistake in the statement", name, err)
		}
	}
	for name, err := range map[string]error{"the same key twice": twice, "damaged": ErrCorrupt, "nothing found": sql.ErrNoRows, "nothing": nil} {
		if IsPassing(err) {
			t.Errorf("%s: %v is taken for a passing error", name, err)
		}
	}
}
