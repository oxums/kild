package projdb

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

func init() {
	Register(Schema{Name: "ptest", Migrations: []string{
		`CREATE TABLE kv (k TEXT PRIMARY KEY, v BLOB)`,
		`CREATE TABLE log (n INTEGER)`,
	}})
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
