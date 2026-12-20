package api

import (
	"context"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/statuspage"
)

// TestUptimeRecorder: samples count the time between them per state, a
// long gap counts as no data, midnight rolls the day over, and records of
// several servers for one day merge on load instead of adding up.
func TestUptimeRecorder(t *testing.T) {
	s, _ := newInternal(t)
	ctx := context.Background()
	must(t, s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "statuspage.page.enabled", true, "test"))
	must(t, s.loadUptime(ctx))
	u := &s.statusCache().up
	today := u.today
	items := []statuspage.Item{{Key: "a", Health: statuspage.Operational}, {Key: "b", Health: statuspage.Paused}}
	t0 := time.Now()
	u.count(items, t0, today, 2*time.Minute)
	if len(u.counts) != 0 {
		t.Fatalf("the first sample has nothing to measure: %v", u.counts)
	}
	u.count(items, t0.Add(time.Minute), today, 2*time.Minute)
	items[0].Health = statuspage.MajorOutage
	u.count(items, t0.Add(2*time.Minute), today, 2*time.Minute)
	u.count(items, t0.Add(10*time.Minute), today, 2*time.Minute) // a gap: no data
	if u.counts["a"] != (statuspage.Counts{60, 0, 0, 60}) || u.counts["b"] != (statuspage.Counts{5: 120}) {
		t.Fatalf("counts: %v", u.counts)
	}

	must(t, s.flushUptime(ctx))
	// Another server recorded more of item a today, and something yesterday.
	yesterday := time.Now().In(s.statusZone()).AddDate(0, 0, -1).Format(time.DateOnly)
	must(t, s.putDay(ctx, "other", &statuspage.DayDoc{Date: today, Items: map[string]statuspage.Counts{"a": {600}}}))
	must(t, s.putDay(ctx, "other", &statuspage.DayDoc{Date: yesterday, Items: map[string]statuspage.Counts{"a": {86400 - 7200, 0, 0, 7200}}}))
	u.loaded = false
	must(t, s.loadUptime(ctx))
	if u.counts["a"] != (statuspage.Counts{600}) || u.counts["b"] != (statuspage.Counts{5: 120}) {
		t.Fatalf("merged today: %v", u.counts)
	}
	p := &statuspage.Page{Items: []statuspage.Item{{Key: "a"}}}
	s.attachUptime(p)
	h := p.Items[0].History
	if h == nil || len(h.Days) != 90 || h.Days[88:] != "xo" || p.Items[0].Uptime.ObservedDays != 2 {
		t.Fatalf("bars: %+v %+v", p.Items[0].Uptime, h)
	}

	// Midnight: today moves to the past and its last counts are handed back to be saved.
	old, rolled, _ := u.count(items, time.Now(), "2999-01-01", 2*time.Minute)
	if !rolled || old != nil || u.past[today] == nil || len(u.counts) != 0 {
		t.Fatalf("rollover: rolled=%v old=%v", rolled, old)
	}
}
