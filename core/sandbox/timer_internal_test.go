package sandbox

import (
	"testing"
	"time"
)

const mins = int64(time.Minute / time.Millisecond)

// TestClockAdvance: extra runs down first, then base; a reset refills only the base (the owner's example).
func TestClockAdvance(t *testing.T) {
	t0 := time.UnixMilli(1_000_000_000)
	c := clock{BaseMs: 20 * mins, BaseLeftMs: 20 * mins, At: t0}
	c.ExtraLeftMs += 10 * mins // add 10 min
	c = c.advance(t0.Add(2*time.Minute), false, time.Hour)
	if c.ExtraLeftMs != 8*mins || c.BaseLeftMs != 20*mins {
		t.Fatalf("after 2 min: extra %d base %d, want 8 and 20 min", c.ExtraLeftMs/mins, c.BaseLeftMs/mins)
	}
	c.BaseLeftMs = c.BaseMs // keep_alive
	if c.leftMs() != 28*mins {
		t.Fatalf("after keep_alive: %d min left, want 28", c.leftMs()/mins)
	}
	c = c.advance(t0.Add(15*time.Minute), false, time.Hour) // 13 more: extra 8 gone, base -5
	if c.ExtraLeftMs != 0 || c.BaseLeftMs != 15*mins {
		t.Fatalf("extra first: extra %d base %d", c.ExtraLeftMs/mins, c.BaseLeftMs/mins)
	}
	c = c.advance(t0.Add(2*time.Hour), false, time.Hour)
	if c.leftMs() != 0 {
		t.Fatal("ran past 0")
	}
	frozen := clock{BaseMs: mins, BaseLeftMs: mins, At: t0}.advance(t0.Add(time.Hour), true, time.Hour)
	if frozen.BaseLeftMs != mins || !frozen.At.Equal(t0.Add(time.Hour)) {
		t.Fatalf("frozen ticked: %+v", frozen)
	}
}

// TestClockHold: a hold stops the time until hold_idle after the last request, then it runs from there.
func TestClockHold(t *testing.T) {
	t0 := time.UnixMilli(1_000_000_000)
	c := clock{BaseMs: 20 * mins, BaseLeftMs: 20 * mins, At: t0, Held: true, ActiveAt: t0}
	c = c.advance(t0.Add(50*time.Minute), false, time.Hour)
	if !c.Held || c.BaseLeftMs != 20*mins {
		t.Fatalf("held: %+v", c)
	}
	c.ActiveAt = t0.Add(50 * time.Minute) // a request
	c = c.advance(t0.Add(115*time.Minute), false, time.Hour)
	if c.Held || c.BaseLeftMs != 15*mins {
		t.Fatalf("the hold ends at 110 min, 5 ticked since: held %v base %d", c.Held, c.BaseLeftMs/mins)
	}
}

// TestSettleAttached: a restart ends the attached sessions: no time lost, base refilled.
func TestSettleAttached(t *testing.T) {
	t0 := time.UnixMilli(1_000_000_000)
	c := settleAttached(clock{BaseMs: 20 * mins, BaseLeftMs: 3 * mins, ExtraLeftMs: mins, At: t0, Attached: true}, t0.Add(time.Hour), time.Hour)
	if c.Attached || c.BaseLeftMs != 20*mins || c.ExtraLeftMs != mins {
		t.Fatalf("%+v", c)
	}
}
