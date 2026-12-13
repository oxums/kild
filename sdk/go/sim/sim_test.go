package sim

import (
	"math"
	"testing"
	"time"
)

// Consecutive 1 s samples must move far less than white noise would, while
// still covering a useful part of the range over time.
func TestSmoothIsSmoothAndVaried(t *testing.T) {
	seed := Seed("workload-1")
	start := time.Unix(1_700_000_000, 0)
	lo, hi, maxStep := 1.0, 0.0, 0.0
	prev := Smooth(seed, start, 40*time.Second)
	for i := 1; i < 3600; i++ {
		v := Smooth(seed, start.Add(time.Duration(i)*time.Second), 40*time.Second)
		if v < 0 || v > 1 {
			t.Fatalf("out of range: %v", v)
		}
		lo, hi = math.Min(lo, v), math.Max(hi, v)
		maxStep = math.Max(maxStep, math.Abs(v-prev))
		prev = v
	}
	if maxStep > 0.2 {
		t.Errorf("largest 1 s step %.3f: too jumpy", maxStep)
	}
	if hi-lo < 0.4 {
		t.Errorf("range %.3f–%.3f: too flat to look alive", lo, hi)
	}
	if Smooth(seed, start, time.Minute) != Smooth(seed, start, time.Minute) {
		t.Error("not deterministic")
	}
}
