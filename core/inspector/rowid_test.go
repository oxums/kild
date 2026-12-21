package inspector

import (
	"testing"
	"time"
)

func TestRowIDsIncrease(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	prev := newRowID(now)
	for i := range 1000 {
		at := now
		if i%300 == 0 {
			at = now.Add(-time.Second) // a clock step back still sorts after
		}
		id := newRowID(at)
		if len(id) != 23 || id <= prev {
			t.Fatalf("id %d %q after %q", i, id, prev)
		}
		prev = id
	}
}
