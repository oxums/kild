package backup

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestRetentionGFS(t *testing.T) {
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) // a Sunday
	// One backup every 6 hours for 70 days, newest first ids b0, b1, …
	var items []RetentionItem
	for i := 0; i < 70*4; i++ {
		items = append(items, RetentionItem{ID: fmt.Sprintf("b%d", i), Time: base.Add(-time.Duration(i) * 6 * time.Hour)})
	}
	count := func(p Retention, items []RetentionItem) (int, map[string][]string, []string) {
		tiers, rm := ApplyRetention(p, items, time.UTC)
		return len(tiers), tiers, rm
	}
	cases := []struct {
		name string
		p    Retention
		keep int
	}{
		{"empty keeps all", Retention{}, 280},
		{"last 5", Retention{KeepLast: 5}, 5},
		{"daily 7", Retention{Daily: 7}, 7},
		{"hourly 3 at 6h spacing", Retention{Hourly: 3}, 3},
		{"weekly 4", Retention{Weekly: 4}, 4},
		{"monthly 3", Retention{Monthly: 3}, 3},
		// last 2 (b0,b1) overlap with daily 7 (b0 is newest of today) and weekly.
		{"union", Retention{KeepLast: 2, Daily: 7, Weekly: 4, Monthly: 3}, 2 + 6 + 3 + 2},
	}
	for _, c := range cases {
		n, _, rm := count(c.p, items)
		if n != c.keep || n+len(rm) != len(items) {
			t.Errorf("%s: kept %d removed %d, want kept %d", c.name, n, len(rm), c.keep)
		}
	}
	_, tiers, _ := count(Retention{KeepLast: 1, Daily: 2, Weekly: 1, Monthly: 1}, items)
	if got := tiers["b0"]; !slices.Equal(got, []string{TierLast, TierDaily, TierWeekly, TierMonthly}) {
		t.Errorf("b0 tiers = %v", got)
	}
	// Daily keeps the newest of each day: 2026-12-12's newest is 18:00 = b3.
	if got := tiers["b3"]; !slices.Equal(got, []string{TierDaily}) {
		t.Errorf("b3 tiers = %v", got)
	}
	// Protected backups are never removed, but take no tier.
	items[100].Protected = true
	_, tiers, rm := count(Retention{KeepLast: 1}, items)
	if _, ok := tiers["b100"]; !ok || slices.Contains(rm, "b100") {
		t.Errorf("protected b100 removed")
	}
	// Periods follow the policy's timezone: 23:30 UTC on Dec 12 is Dec 13 in Rome.
	rome, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	two := []RetentionItem{
		{ID: "late", Time: time.Date(2026, 12, 12, 23, 30, 0, 0, time.UTC)},
		{ID: "early", Time: time.Date(2026, 12, 12, 22, 30, 0, 0, time.UTC)},
	}
	if _, rm := ApplyRetention(Retention{Daily: 5}, two, time.UTC); len(rm) != 1 {
		t.Errorf("UTC: same day, want one removed, got %v", rm)
	}
	if _, rm := ApplyRetention(Retention{Daily: 5}, two, rome); len(rm) != 0 {
		t.Errorf("Rome: two days, want none removed, got %v", rm)
	}
}
