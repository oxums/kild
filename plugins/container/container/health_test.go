package container

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// A quick start is seen at once, a slow one at most half a second late, from
// five seconds on a second, also where the check itself runs every 30 seconds
// (liveness). A running service is asked at its interval only.
func TestPace(t *testing.T) {
	var d HealthDefaults // a config saved before these fields
	const interval = 30 * time.Second
	for ran := time.Duration(0); ran < time.Minute; {
		w, most := d.pace(interval, ran, true), 500*time.Millisecond
		if ran >= 5*time.Second {
			most = time.Second
		}
		if w < 100*time.Millisecond || w > most || ran >= 2500*time.Millisecond && w != most {
			t.Fatalf("after %s: %s", ran, w)
		}
		ran += w
	}
	if w := d.pace(interval, time.Second, false); w != interval {
		t.Fatalf("running: %s", w)
	}
	if w := d.pace(50*time.Millisecond, 0, true); w != 50*time.Millisecond {
		t.Fatalf("an interval shorter than the first check: %s", w)
	}
}

// How long after a service is ready its health is seen, with the core's interval
// of 2 s. Before D373 the component's default of 10 s won over it, and the first
// check came after a whole interval: 10 s for all of these.
func TestReadyIsSeenSoon(t *testing.T) {
	interval := orDefault(2000, 10_000)
	if interval != 2*time.Second || orDefault(0, 10_000) != 10*time.Second {
		t.Fatalf("interval %s", interval)
	}
	for _, ready := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 400 * time.Millisecond, time.Second, 3 * time.Second, 6 * time.Second, 20 * time.Second} {
		seen := time.Duration(0)
		for seen < ready {
			seen += HealthDefaults{}.pace(interval, seen, true)
		}
		if late := seen - ready; late > min(max(100*time.Millisecond, ready/4), time.Second) || ready < 5*time.Second && late > 500*time.Millisecond {
			t.Errorf("ready after %s, seen %s later", ready, late)
		}
		t.Logf("ready after %s: seen after %s", ready, seen)
	}
}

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
