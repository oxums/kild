package container

import (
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
	for _, ready := range []time.Duration{50 * time.Millisecond, 400 * time.Millisecond, 2 * time.Second, 8 * time.Second} {
		seen := time.Duration(0)
		for seen < ready {
			seen += HealthDefaults{}.pace(interval, seen, true)
		}
		if late := seen - ready; late > max(100*time.Millisecond, ready/4) {
			t.Errorf("ready after %s, seen %s later", ready, late)
		}
		t.Logf("ready after %s: seen after %s", ready, seen)
	}
}
