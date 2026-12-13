package storetest

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

func testIdempotencyKeys(t *testing.T, s store.Store) {
	now := time.Now().Truncate(time.Millisecond)
	claim := func(key, fp string, at time.Time) *store.IdempotencyKey {
		return &store.IdempotencyKey{Owner: "usr_1", Key: key, Fingerprint: fp, CreatedAt: at, ExpiresAt: at.Add(time.Minute)}
	}

	// Exactly one of several concurrent claims wins.
	var wins int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := s.ClaimIdempotencyKey(ctx, claim("k1", "fp", now))
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d claims won", wins)
	}

	// A second claim sees the running row.
	c1 := claim("k1", "fp", now)
	e, ok, err := s.ClaimIdempotencyKey(ctx, claim("k1", "fp", now.Add(time.Second)))
	must(t, err)
	if ok || e == nil || e.Done || e.Fingerprint != "fp" {
		t.Fatalf("running row: %+v %v", e, ok)
	}

	// Finish stores the answer; a claim then returns it.
	c1.Done, c1.Status, c1.Header, c1.Body, c1.ExpiresAt = true, 201, map[string][]string{"Location": {"/x"}}, []byte(`{"a":1}`), now.Add(time.Hour)
	must(t, s.FinishIdempotencyKey(ctx, c1))
	e, ok, err = s.ClaimIdempotencyKey(ctx, claim("k1", "other", now.Add(time.Second)))
	must(t, err)
	if ok || !e.Done || e.Status != 201 || e.Header["Location"][0] != "/x" || !bytes.Equal(e.Body, []byte(`{"a":1}`)) || e.Fingerprint != "fp" {
		t.Fatalf("done row: %+v %v", e, ok)
	}

	// After the TTL the key may be used again.
	if _, ok, err = s.ClaimIdempotencyKey(ctx, claim("k1", "new", now.Add(2*time.Hour))); err != nil || !ok {
		t.Fatalf("expired answer not taken over: %v %v", ok, err)
	}

	// An abandoned run (lease over) is taken over; the stale owner can no longer finish it.
	stale := claim("k2", "fp", now)
	_, _, err = s.ClaimIdempotencyKey(ctx, stale)
	must(t, err)
	if _, ok, err = s.ClaimIdempotencyKey(ctx, claim("k2", "fp", now.Add(2*time.Minute))); err != nil || !ok {
		t.Fatalf("abandoned run not taken over: %v %v", ok, err)
	}
	stale.ExpiresAt = now.Add(time.Hour)
	wantErr(t, s.FinishIdempotencyKey(ctx, stale), store.ErrConflict)

	// Release frees the key at once.
	r := claim("k3", "fp", now)
	_, _, err = s.ClaimIdempotencyKey(ctx, r)
	must(t, err)
	must(t, s.ReleaseIdempotencyKey(ctx, r))
	if _, ok, err = s.ClaimIdempotencyKey(ctx, claim("k3", "fp2", now.Add(time.Second))); err != nil || !ok {
		t.Fatalf("released key not free: %v %v", ok, err)
	}

	// Keys are per owner.
	other := claim("k3", "fp", now)
	other.Owner = "usr_2"
	if _, ok, err = s.ClaimIdempotencyKey(ctx, other); err != nil || !ok {
		t.Fatalf("other owner blocked: %v %v", ok, err)
	}

	// Prune deletes what has expired: k1 (lease to +2h1m), k2 (+3m), k3 rows (+1m1s, +1m).
	n, err := s.PruneIdempotencyKeys(ctx, now.Add(90*time.Second))
	must(t, err)
	if n != 2 {
		t.Fatalf("pruned %d, want 2", n)
	}
	if n, err = s.PruneIdempotencyKeys(ctx, now.Add(24*time.Hour)); err != nil || n != 2 {
		t.Fatalf("pruned %d (%v), want 2", n, err)
	}
}
