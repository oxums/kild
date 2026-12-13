package postgres_test

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/postgres"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/store/sqlite/enginetest"
	"github.com/lu2000luk/kild/core/store/storetest"
)

func open(t *testing.T) *sqlite.Store { return enginetest.OpenPostgres(t) }

func TestStore(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store { return open(t) })
}

func TestSchemaParity(t *testing.T) {
	enginetest.CheckParity(t, open(t), "migrations")
}

func TestReopenIsIdempotent(t *testing.T) {
	u := enginetest.PostgresURL(t)
	ctx := context.Background()
	s, err := postgres.Open(ctx, postgres.Options{URL: u})
	if err != nil {
		t.Fatal(err)
	}
	i1, _ := s.GetInstance(ctx)
	_ = s.Close()
	s, err = postgres.Open(ctx, postgres.Options{URL: u})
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
		{"postgres://kild:x@127.0.0.1:1/kild", "cannot reach Postgres"},
	} {
		_, err := postgres.Open(ctx, postgres.Options{URL: tc.url})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: want an error mentioning %q, got %v", tc.url, tc.want, err)
		}
	}
	if admin := os.Getenv("KILD_TEST_POSTGRES_URL"); admin != "" {
		u, _ := url.Parse(admin)
		u.Path = "/kild_missing_db"
		if _, err := postgres.Open(ctx, postgres.Options{URL: u.String()}); err == nil || !strings.Contains(err.Error(), "CREATE DATABASE kild_missing_db") {
			t.Errorf("missing database: got %v", err)
		}
		u.User = url.UserPassword(u.User.Username(), "wrong")
		if _, err := postgres.Open(ctx, postgres.Options{URL: u.String()}); err == nil || !strings.Contains(err.Error(), "refused user") {
			t.Errorf("wrong password: got %v", err)
		}
	}
}
