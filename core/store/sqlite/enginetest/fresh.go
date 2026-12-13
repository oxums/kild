package enginetest

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" driver for admin connections

	"github.com/lu2000luk/kild/core/store/mysql"
	"github.com/lu2000luk/kild/core/store/postgres"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

var seq atomic.Int64

func dbName() string {
	return fmt.Sprintf("kild_test_%d_%d", time.Now().UnixNano()%1e9, seq.Add(1))
}

// PostgresURL creates an empty database on the server in KILD_TEST_POSTGRES_URL
// (e.g. postgres://kild:pw@localhost:19401/postgres) and drops it after the
// test. It skips the test when the variable is unset.
func PostgresURL(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("KILD_TEST_POSTGRES_URL")
	if admin == "" {
		t.Skip("set KILD_TEST_POSTGRES_URL to run the Postgres store tests")
	}
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	name := dbName()
	if _, err := db.Exec(`CREATE DATABASE ` + name + ` ENCODING 'UTF8' TEMPLATE template0`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`)
		_ = db.Close()
	})
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// MariaDBURL creates an empty database on the server in KILD_TEST_MARIADB_URL
// (e.g. mariadb://root:pw@localhost:19402/mysql) and drops it after the test.
func MariaDBURL(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("KILD_TEST_MARIADB_URL")
	if admin == "" {
		t.Skip("set KILD_TEST_MARIADB_URL to run the MariaDB store tests")
	}
	mc, err := mysql.ParseURL(admin)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", mc.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	name := dbName()
	if _, err := db.Exec(`CREATE DATABASE ` + name + ` CHARACTER SET utf8mb4 COLLATE ` + mysql.Collation); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP DATABASE IF EXISTS ` + name)
		_ = db.Close()
	})
	mc.DBName = name
	return mc.FormatDSN()
}

// OpenPostgres opens a store on a fresh Postgres database.
func OpenPostgres(t *testing.T) *sqlite.Store {
	t.Helper()
	return closing(t)(postgres.Open(context.Background(), postgres.Options{URL: PostgresURL(t)}))
}

// OpenMariaDB opens a store on a fresh MariaDB database.
func OpenMariaDB(t *testing.T) *sqlite.Store {
	t.Helper()
	return closing(t)(mysql.Open(context.Background(), mysql.Options{URL: MariaDBURL(t)}))
}

func closing(t *testing.T) func(*sqlite.Store, error) *sqlite.Store {
	return func(s *sqlite.Store, err error) *sqlite.Store {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
}
