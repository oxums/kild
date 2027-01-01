package hostmem

import (
	"testing"
	"time"
)

// week plays a machine whose disk is so busy at each minute, and says at which of the last day something could move.
func week(r QuietRules, percent func(minute int) int) (quiet []int) {
	var b Busy
	at, n := t0, time.Duration(0)
	b.Add(at, n, false, r)
	const days = 8
	for i := range days * 24 * 60 {
		for range 6 { // a reading every 10 s
			at, n = at.Add(10*time.Second), n+10*time.Second*time.Duration(percent(i%(24*60)))/100
			b.Add(at, n, false, r)
		}
		if yes, _, _ := b.Quiet(r); yes && i >= (days-1)*24*60 {
			quiet = append(quiet, i%(24*60))
		}
	}
	return quiet
}

var week7 = QuietRules{For: time.Minute, Learn: 3 * time.Hour, Memory: 7 * 24 * time.Hour, Margin: 2, Max: 40}

// An hour that is busy every night is no quiet one, however usual that is, and the rest of the day is not worse for it.
// A machine that always does the same has quiet moments too, one that is always at its limit has none.
func TestQuietWeek(t *testing.T) {
	nights := week(week7, func(minute int) int {
		if minute/60 == 3 {
			return 35
		}
		return 5 + minute/60%2
	})
	for _, minute := range nights {
		if minute/60 == 3 {
			t.Fatalf("at 03:%02d the backup of each night runs", minute%60)
		}
	}
	if len(nights) < 20*60 {
		t.Errorf("%d minutes of a calm day are quiet", len(nights))
	}
	if n := len(week(week7, func(int) int { return 20 })); n != 24*60 {
		t.Errorf("one that always does the same is quiet for %d minutes", n)
	}
	if n := len(week(week7, func(int) int { return 95 })); n != 0 {
		t.Errorf("one at its limit is quiet for %d minutes", n)
	}
}

// What is usual can be learned even if it is to be forgotten sooner than that (memory.quiet.remember, memory.quiet.learn).
func TestLearnLongerThanRemember(t *testing.T) {
	r := week7
	r.Memory = time.Hour
	if n := len(week(r, func(int) int { return 5 })); n == 0 {
		t.Error("it never stops learning")
	}
}
