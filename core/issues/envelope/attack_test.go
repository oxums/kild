package envelope

import (
	"runtime"
	"strings"
	"testing"
)

// TestAttackManyItems: 116 bytes of Brotli are 2.6 million items, and half a second of a processor. The format has a
// handful in one envelope. A tenth of that will do here.
func TestAttackManyItems(t *testing.T) {
	b := []byte("{}\n" + strings.Repeat("{}\n\n", 1<<18))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := Read(b, 1<<20)
	runtime.ReadMemStats(&after)
	if n := after.Mallocs - before.Mallocs; n > 100_000 {
		t.Errorf("%d allocations of %d MB for one envelope, %v", n, (after.TotalAlloc-before.TotalAlloc)>>20, err)
	}
}
