package sqlite_test

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/store/storetest"
)

func open(t *testing.T) store.Store {
	s, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStore(t *testing.T) { storetest.Run(t, open) }

func TestReopenKeepsDataAndMigrationsAreIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kild.db")
	ctx := context.Background()
	s, err := sqlite.Open(ctx, sqlite.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	i1, _ := s.GetInstance(ctx)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.Open(ctx, sqlite.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	i2, _ := s.GetInstance(ctx)
	if i1.ID != i2.ID {
		t.Fatal("instance row recreated on reopen")
	}
}

// The event bus skips seqs at or below the last it delivered, so hooks must
// see commits in seq order even when the first writer is slow to announce.
func TestCommitHooksRunInSeqOrder(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	var mu sync.Mutex
	var seen []uint64
	first := make(chan struct{})
	var slow atomic.Bool
	s.AfterCommit(func(c store.Commit) { // a slow first announcement
		if slow.CompareAndSwap(false, true) {
			close(first)
			time.Sleep(100 * time.Millisecond)
		}
	})
	s.AfterCommit(func(c store.Commit) {
		mu.Lock()
		for _, e := range c.Events {
			seen = append(seen, e.Seq)
		}
		mu.Unlock()
	})
	emit := func() error {
		return s.Tx(ctx, func(tx store.Tx) error { return tx.Emit(domain.Event{Topic: domain.TopicInstance, Kind: "test"}) })
	}
	done := make(chan error, 1)
	go func() { done <- emit() }()
	<-first // the first writer has committed and is announcing
	if err := emit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] >= seen[1] {
		t.Fatalf("hooks saw seqs %v, want increasing", seen)
	}
}
