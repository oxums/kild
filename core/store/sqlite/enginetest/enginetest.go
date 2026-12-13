// Package enginetest holds checks shared by the Postgres and MariaDB store
// tests: schema parity with SQLite and cross-engine dump round trips.
package enginetest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/store/sqlite"
)

// OpenSQLite opens a fresh SQLite store in a temp dir.
func OpenSQLite(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// CheckParity fails unless st (migrated by its twins in twinDir, relative to
// the engine package) has every SQLite migration's twin and every SQLite table
// and column, with the same value types.
func CheckParity(t *testing.T, st *sqlite.Store, twinDir string) {
	t.Helper()
	ctx := context.Background()
	sqliteDir := filepath.Join("..", "sqlite", "migrations")
	files := func(dir string) map[string]string {
		es, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, e := range es {
			if v, _, ok := strings.Cut(e.Name(), "_"); ok && strings.HasSuffix(e.Name(), ".sql") {
				out[v] = e.Name()
			}
		}
		return out
	}
	twins := files(twinDir)
	for v, name := range files(sqliteDir) {
		if _, ok := twins[v]; !ok {
			t.Errorf("SQLite migration %s has no %s twin: add %s with the same tables and columns in this engine's dialect", name, st.Engine(), filepath.Join(twinDir, name))
		}
	}
	ref := OpenSQLite(t)
	want, err := ref.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]map[string]sqlite.ColumnType{}
	for _, tb := range got {
		have[tb.Name] = map[string]sqlite.ColumnType{}
		for _, c := range tb.Columns {
			have[tb.Name][c.Name] = c.Type
		}
	}
	for _, tb := range want {
		cols, ok := have[tb.Name]
		if !ok {
			t.Errorf("table %s exists in SQLite but not in %s: add it to the %s twin migration", tb.Name, st.Engine(), twinDir)
			continue
		}
		for _, c := range tb.Columns {
			if typ, ok := cols[c.Name]; !ok {
				t.Errorf("column %s.%s exists in SQLite but not in %s: add it to the %s twin migration", tb.Name, c.Name, st.Engine(), twinDir)
			} else if typ != c.Type {
				t.Errorf("column %s.%s is %s in SQLite but %s in %s", tb.Name, c.Name, c.Type, typ, st.Engine())
			}
		}
	}
	v1, err := ref.SchemaVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v2, err := st.SchemaVersion(ctx); err != nil || v1 != v2 {
		t.Errorf("schema version: SQLite %d, %s %d (%v)", v1, st.Engine(), v2, err)
	}
}
