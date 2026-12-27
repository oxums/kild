package container

import (
	"testing"
	"time"
)

// A quick start is seen at once, a slow one costs few checks, and a running
// service is asked at its interval only.
func TestProbeWait(t *testing.T) {
	const first, interval = 100 * time.Millisecond, 10 * time.Second
	asks, ran := 0, time.Duration(0)
	for ran < time.Minute {
		w := probeWait(interval, first, ran, true)
		if w < first || w > interval {
			t.Fatalf("after %s: %s", ran, w)
		}
		ran, asks = ran+w, asks+1
	}
	if asks > 35 {
		t.Fatalf("%d checks in the first minute", asks)
	}
	if w := probeWait(interval, first, time.Second, false); w != interval {
		t.Fatalf("running: %s", w)
	}
	if w := probeWait(50*time.Millisecond, first, 0, true); w != 50*time.Millisecond {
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
	for _, ready := range []time.Duration{50 * time.Millisecond, 400 * time.Millisecond, 2 * time.Second, 8 * time.Second} {
		seen := time.Duration(0)
		for seen < ready {
			seen += probeWait(interval, 100*time.Millisecond, seen, true)
		}
		if late := seen - ready; late > max(100*time.Millisecond, ready/4) {
			t.Errorf("ready after %s, seen %s later", ready, late)
		}
		t.Logf("ready after %s: seen after %s", ready, seen)
	}
}
