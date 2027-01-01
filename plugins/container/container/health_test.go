package container

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// An app that takes the first connection and never answers it is seen soon after
// it is ready all the same; a check that honestly takes long still passes.
func TestBeside(t *testing.T) {
	var asked atomic.Int32
	hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	began := time.Now()
	err := beside(t.Context(), 20*time.Millisecond, func(ctx context.Context) error {
		if asked.Add(1) < 3 {
			return hang(ctx)
		}
		return nil
	})
	if err != nil || asked.Load() < 3 || time.Since(began) > 5*time.Second {
		t.Fatalf("%v after %d checks in %s", err, asked.Load(), time.Since(began))
	}
	if err := beside(t.Context(), 20*time.Millisecond, func(ctx context.Context) error {
		select {
		case <-time.After(150 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}); err != nil {
		t.Fatalf("a slow check: %v", err)
	}
	no := errors.New("503")
	asked.Store(0)
	if err := beside(t.Context(), 20*time.Millisecond, func(ctx context.Context) error {
		if asked.Add(1) > 1 {
			return no
		}
		time.Sleep(150 * time.Millisecond)
		return ctx.Err()
	}); err != nil {
		t.Fatalf("a slow check whose app refuses a second one: %v", err)
	}
	if err := beside(t.Context(), time.Hour, func(context.Context) error { return no }); !errors.Is(err, no) {
		t.Fatalf("an answer that says no: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := beside(ctx, 20*time.Millisecond, hang); err == nil {
		t.Fatal("it went on after its workload was gone")
	}
}
