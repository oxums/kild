package postgres_test

import (
	"context"
	"testing"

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
