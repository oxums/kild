package mysql_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/mysql"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/store/sqlite/enginetest"
	"github.com/lu2000luk/kild/core/store/storetest"
)

func open(t *testing.T) *sqlite.Store { return enginetest.OpenMariaDB(t) }

func TestStore(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store { return open(t) })
}

func TestSchemaParity(t *testing.T) {
	enginetest.CheckParity(t, open(t), "migrations")
}

func TestReopenIsIdempotent(t *testing.T) {
	u := enginetest.MariaDBURL(t)
	ctx := context.Background()
	s, err := mysql.Open(ctx, mysql.Options{URL: u})
	if err != nil {
		t.Fatal(err)
	}
	i1, _ := s.GetInstance(ctx)
	_ = s.Close()
	s, err = mysql.Open(ctx, mysql.Options{URL: u})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if i2, _ := s.GetInstance(ctx); i1.ID != i2.ID {
		t.Fatal("instance row recreated on reopen")
	}
}

func TestFriendlyErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, tc := range []struct{ url, want string }{
		{"", "KILD_STORE_URL"},
		{"mariadb://kild:x@127.0.0.1:1/kild", "cannot reach MariaDB"},
		{"mariadb://kild:x@127.0.0.1:1/", "names no database"},
	} {
		_, err := mysql.Open(ctx, mysql.Options{URL: tc.url})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: want an error mentioning %q, got %v", tc.url, tc.want, err)
		}
	}
	if admin := os.Getenv("KILD_TEST_MARIADB_URL"); admin != "" {
		mc, _ := mysql.ParseURL(admin)
		mc.DBName = "kild_missing_db"
		if _, err := mysql.Open(ctx, mysql.Options{URL: mc.FormatDSN()}); err == nil || !strings.Contains(err.Error(), "CREATE DATABASE kild_missing_db") {
			t.Errorf("missing database: got %v", err)
		}
		mc.Passwd = "wrong"
		if _, err := mysql.Open(ctx, mysql.Options{URL: mc.FormatDSN()}); err == nil || !strings.Contains(err.Error(), "refused user") {
			t.Errorf("wrong password: got %v", err)
		}
	}
}
