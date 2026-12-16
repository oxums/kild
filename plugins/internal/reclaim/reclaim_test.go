package reclaim

import "testing"

func TestTake(t *testing.T) {
	closed := 0
	release1 := Take("k", func() { closed++ })
	Take("k", func() { closed += 10 })
	if closed != 1 {
		t.Fatalf("the earlier holder was not closed: %d", closed)
	}
	release1() // stale: must not drop the newer holder
	Take("k", func() {})
	if closed != 11 {
		t.Fatalf("the newer holder was not closed in turn: %d", closed)
	}
}
